// Package store implements persistence for the tax collection service on
// PostgreSQL. Every state-changing operation runs in a single transaction,
// locks the assessment row and appends an audit event.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jhonatan151590/tax-collection-service/internal/domain"
	"github.com/jhonatan151590/tax-collection-service/internal/store/migrations"
)

// Store is a PostgreSQL-backed repository.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// New wraps a connection pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, now: time.Now}
}

// WithClock overrides the clock used for business dates (used in tests).
func (s *Store) WithClock(now func() time.Time) *Store {
	s.now = now
	return s
}

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

// Pool exposes the underlying pool (used by integration tests).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Migrate applies the embedded SQL migrations in lexical order.
func (s *Store) Migrate(ctx context.Context) error {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		script, err := migrations.FS.ReadFile(entry.Name())
		if err != nil {
			return fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		if _, err := s.pool.Exec(ctx, string(script)); err != nil {
			return fmt.Errorf("apply migration %s: %w", entry.Name(), err)
		}
	}
	return nil
}

const assessmentColumns = `id::text, taxpayer_id, tax_type, reference, principal_cents,
	principal_paid_cents, interest_accrued_cents, interest_paid_cents,
	annual_interest_rate_bps, interest_cap_ratio_bps, due_date, accrued_through,
	status, created_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanAssessment(row scanner) (*domain.Assessment, error) {
	var a domain.Assessment
	var status string
	err := row.Scan(
		&a.ID, &a.TaxpayerID, &a.TaxType, &a.Reference, &a.PrincipalCents,
		&a.PrincipalPaidCents, &a.InterestAccruedCents, &a.InterestPaidCents,
		&a.AnnualRateBps, &a.InterestCapRatioBps, &a.DueDate, &a.AccruedThrough,
		&status, &a.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	a.Status = domain.Status(status)
	return &a, nil
}

// CreateAssessment inserts a new assessment and its audit event atomically.
func (s *Store) CreateAssessment(ctx context.Context, n domain.NewAssessment) (*domain.Assessment, error) {
	if err := n.Validate(); err != nil {
		return nil, err
	}
	due := domain.DateOnly(n.DueDate)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	const q = `
		INSERT INTO assessments
			(taxpayer_id, tax_type, reference, principal_cents, annual_interest_rate_bps,
			 interest_cap_ratio_bps, due_date, accrued_through, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, 'open')
		RETURNING ` + assessmentColumns
	a, err := scanAssessment(tx.QueryRow(ctx, q,
		n.TaxpayerID, n.TaxType, n.Reference, n.PrincipalCents,
		n.AnnualRateBps, n.InterestCapRatioBps, due))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, &domain.Error{Kind: domain.ErrConflict, Msg: fmt.Sprintf("an assessment with reference %q already exists", n.Reference)}
		}
		return nil, err
	}
	if err := recordEvent(ctx, tx, a.ID, "assessment_created", map[string]any{
		"principal_cents": a.PrincipalCents, "tax_type": a.TaxType, "reference": a.Reference,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// GetAssessment returns one assessment by id.
func (s *Store) GetAssessment(ctx context.Context, id string) (*domain.Assessment, error) {
	if !validUUID(id) {
		return nil, notFound()
	}
	a, err := scanAssessment(s.pool.QueryRow(ctx,
		`SELECT `+assessmentColumns+` FROM assessments WHERE id = $1::uuid`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound()
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// RegisterPayment records a payment idempotently. It returns the payment, the
// updated assessment and whether the call was an idempotent replay.
func (s *Store) RegisterPayment(ctx context.Context, assessmentID string, amountCents int64, idempotencyKey string, paidOn time.Time) (*domain.Payment, *domain.Assessment, bool, error) {
	if idempotencyKey == "" {
		return nil, nil, false, &domain.Error{Kind: domain.ErrValidation, Msg: "Idempotency-Key header is required"}
	}
	if amountCents <= 0 {
		return nil, nil, false, &domain.Error{Kind: domain.ErrValidation, Msg: "amount_cents must be greater than zero"}
	}
	if !validUUID(assessmentID) {
		return nil, nil, false, notFound()
	}
	paidOn = domain.DateOnly(paidOn)

	// Fast path: the key was already processed.
	if p, a, ok, err := s.findPaymentByKey(ctx, idempotencyKey, assessmentID, amountCents); err != nil || ok {
		return p, a, ok, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	defer tx.Rollback(ctx)

	a, err := scanAssessment(tx.QueryRow(ctx,
		`SELECT `+assessmentColumns+` FROM assessments WHERE id = $1::uuid FOR UPDATE`, assessmentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, false, notFound()
	}
	if err != nil {
		return nil, nil, false, err
	}

	interestPortion, principalPortion, err := a.ApplyPayment(amountCents, paidOn)
	if err != nil {
		return nil, nil, false, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE assessments
		SET principal_paid_cents = $2, interest_accrued_cents = $3,
		    interest_paid_cents = $4, accrued_through = $5, status = $6
		WHERE id = $1::uuid`,
		a.ID, a.PrincipalPaidCents, a.InterestAccruedCents, a.InterestPaidCents, a.AccruedThrough, string(a.Status),
	); err != nil {
		return nil, nil, false, err
	}

	var p domain.Payment
	err = tx.QueryRow(ctx, `
		INSERT INTO payments
			(assessment_id, amount_cents, interest_portion_cents, principal_portion_cents, paid_on, idempotency_key)
		VALUES ($1::uuid, $2, $3, $4, $5, $6)
		RETURNING id::text, created_at`,
		a.ID, amountCents, interestPortion, principalPortion, paidOn, idempotencyKey,
	).Scan(&p.ID, &p.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			// A concurrent request with the same key won the race.
			_ = tx.Rollback(ctx)
			if ep, ea, ok, ferr := s.findPaymentByKey(ctx, idempotencyKey, assessmentID, amountCents); ferr == nil && ok {
				return ep, ea, true, nil
			}
			return nil, nil, false, &domain.Error{Kind: domain.ErrConflict, Msg: "Idempotency-Key was already used with a different request"}
		}
		return nil, nil, false, err
	}
	p.AssessmentID = a.ID
	p.AmountCents = amountCents
	p.InterestPortionCents = interestPortion
	p.PrincipalPortionCents = principalPortion
	p.PaidOn = paidOn
	p.IdempotencyKey = idempotencyKey

	if err := recordEvent(ctx, tx, a.ID, "payment_registered", map[string]any{
		"payment_id":              p.ID,
		"amount_cents":            amountCents,
		"interest_portion_cents":  interestPortion,
		"principal_portion_cents": principalPortion,
		"paid_on":                 paidOn.Format("2006-01-02"),
		"status":                  a.Status,
	}); err != nil {
		return nil, nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, false, err
	}
	return &p, a, false, nil
}

// StartPlan creates a payment plan that finances the current balance and puts
// the assessment in the in_plan state.
func (s *Store) StartPlan(ctx context.Context, assessmentID string, installments int, firstDue time.Time) (*domain.Plan, *domain.Assessment, error) {
	if !validUUID(assessmentID) {
		return nil, nil, notFound()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)

	a, err := scanAssessment(tx.QueryRow(ctx,
		`SELECT `+assessmentColumns+` FROM assessments WHERE id = $1::uuid FOR UPDATE`, assessmentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, notFound()
	}
	if err != nil {
		return nil, nil, err
	}

	plan, err := a.StartPlan(installments, firstDue, s.now())
	if err != nil {
		return nil, nil, err
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO payment_plans (assessment_id, installments, first_due_date, total_cents, status)
		VALUES ($1::uuid, $2, $3, $4, 'active')
		RETURNING id::text, created_at`,
		a.ID, plan.Installments, plan.FirstDueDate, plan.TotalCents,
	).Scan(&plan.ID, &plan.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, nil, &domain.Error{Kind: domain.ErrInvalidTransition, Msg: "assessment already has an active payment plan"}
		}
		return nil, nil, err
	}
	plan.AssessmentID = a.ID

	for _, inst := range plan.Schedule {
		if _, err := tx.Exec(ctx, `
			INSERT INTO plan_installments (plan_id, number, due_date, amount_cents)
			VALUES ($1::uuid, $2, $3, $4)`,
			plan.ID, inst.Number, inst.DueDate, inst.AmountCents,
		); err != nil {
			return nil, nil, err
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE assessments
		SET interest_accrued_cents = $2, accrued_through = $3, status = $4
		WHERE id = $1::uuid`,
		a.ID, a.InterestAccruedCents, a.AccruedThrough, string(a.Status),
	); err != nil {
		return nil, nil, err
	}

	if err := recordEvent(ctx, tx, a.ID, "payment_plan_started", map[string]any{
		"plan_id": plan.ID, "installments": plan.Installments,
		"total_cents": plan.TotalCents, "first_due_date": plan.FirstDueDate.Format("2006-01-02"),
	}); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return plan, a, nil
}

// CancelPlan cancels the active plan, if any, and restores the assessment status.
func (s *Store) CancelPlan(ctx context.Context, assessmentID string) (*domain.Assessment, error) {
	if !validUUID(assessmentID) {
		return nil, notFound()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	a, err := scanAssessment(tx.QueryRow(ctx,
		`SELECT `+assessmentColumns+` FROM assessments WHERE id = $1::uuid FOR UPDATE`, assessmentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound()
	}
	if err != nil {
		return nil, err
	}

	if err := a.CancelPlan(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payment_plans SET status = 'cancelled'
		WHERE assessment_id = $1::uuid AND status = 'active'`, a.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE assessments SET status = $2 WHERE id = $1::uuid`, a.ID, string(a.Status)); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, a.ID, "payment_plan_cancelled", map[string]any{"status": a.Status}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// Overdue returns every unpaid, past-due assessment with its balance as of asOf.
func (s *Store) Overdue(ctx context.Context, asOf time.Time) ([]domain.OverdueItem, error) {
	asOf = domain.DateOnly(asOf)
	rows, err := s.pool.Query(ctx, `
		SELECT `+assessmentColumns+`
		FROM assessments
		WHERE status <> 'paid' AND due_date < $1::date
		ORDER BY due_date, id`, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]domain.OverdueItem, 0)
	for rows.Next() {
		a, err := scanAssessment(rows)
		if err != nil {
			return nil, err
		}
		b := a.BalanceAsOf(asOf)
		if b.TotalDueCents == 0 {
			continue
		}
		items = append(items, domain.OverdueItem{
			AssessmentID:              a.ID,
			TaxpayerID:                a.TaxpayerID,
			Reference:                 a.Reference,
			TaxType:                   a.TaxType,
			DueDate:                   a.DueDate,
			DaysOverdue:               b.DaysOverdue,
			PrincipalOutstandingCents: b.PrincipalOutstandingCents,
			InterestDueCents:          b.InterestDueCents,
			TotalDueCents:             b.TotalDueCents,
			Status:                    a.Status,
		})
	}
	return items, rows.Err()
}

// Events returns the audit trail of an assessment in chronological order.
func (s *Store) Events(ctx context.Context, assessmentID string) ([]domain.Event, error) {
	if !validUUID(assessmentID) {
		return nil, notFound()
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assessments WHERE id = $1::uuid)`, assessmentID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, notFound()
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, assessment_id::text, event_type, payload, created_at
		FROM assessment_events
		WHERE assessment_id = $1::uuid
		ORDER BY id`, assessmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := make([]domain.Event, 0)
	for rows.Next() {
		var e domain.Event
		if err := rows.Scan(&e.ID, &e.AssessmentID, &e.Type, &e.Payload, &e.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// ---- internals --------------------------------------------------------------

type execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func recordEvent(ctx context.Context, ex execer, assessmentID, eventType string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = ex.Exec(ctx, `
		INSERT INTO assessment_events (assessment_id, event_type, payload)
		VALUES ($1::uuid, $2, $3::jsonb)`, assessmentID, eventType, string(raw))
	return err
}

func (s *Store) findPaymentByKey(ctx context.Context, key, assessmentID string, amountCents int64) (*domain.Payment, *domain.Assessment, bool, error) {
	var p domain.Payment
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, assessment_id::text, amount_cents, interest_portion_cents,
		       principal_portion_cents, paid_on, idempotency_key, created_at
		FROM payments WHERE idempotency_key = $1`, key,
	).Scan(&p.ID, &p.AssessmentID, &p.AmountCents, &p.InterestPortionCents,
		&p.PrincipalPortionCents, &p.PaidOn, &p.IdempotencyKey, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if p.AssessmentID != assessmentID || p.AmountCents != amountCents {
		return nil, nil, false, &domain.Error{Kind: domain.ErrConflict, Msg: "Idempotency-Key was already used with a different request"}
	}
	a, err := s.GetAssessment(ctx, p.AssessmentID)
	if err != nil {
		return nil, nil, false, err
	}
	return &p, a, true, nil
}

func notFound() error {
	return &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}
