// Package domain contains the business rules for municipal tax collection:
// assessments (tax debts), simple daily interest with a cap, payment allocation
// (interest first, then principal), payment plans and lifecycle transitions.
//
// All monetary amounts are integer cents. Floating point is never used for money.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Status is the lifecycle state of an assessment.
type Status string

const (
	StatusOpen          Status = "open"
	StatusPartiallyPaid Status = "partially_paid"
	StatusInPlan        Status = "in_plan"
	StatusPaid          Status = "paid"
)

// Sentinel errors. Callers use errors.Is to map them to transport errors.
var (
	ErrValidation        = errors.New("validation")
	ErrInvalidTransition = errors.New("invalid transition")
	ErrOverpayment       = errors.New("overpayment")
	ErrNotFound          = errors.New("not found")
	ErrConflict          = errors.New("conflict")
)

// Error carries a sentinel kind plus a human readable message.
type Error struct {
	Kind error
	Msg  string
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Kind }

func errf(kind error, format string, args ...any) error {
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, args...)}
}

// Assessment is a tax debt owed by a taxpayer for a given tax and reference.
type Assessment struct {
	ID                   string    `json:"id"`
	TaxpayerID           string    `json:"taxpayer_id"`
	TaxType              string    `json:"tax_type"`
	Reference            string    `json:"reference"`
	PrincipalCents       int64     `json:"principal_cents"`
	PrincipalPaidCents   int64     `json:"principal_paid_cents"`
	InterestAccruedCents int64     `json:"interest_accrued_cents"`
	InterestPaidCents    int64     `json:"interest_paid_cents"`
	AnnualRateBps        int       `json:"annual_interest_rate_bps"`
	InterestCapRatioBps  int       `json:"interest_cap_ratio_bps"`
	DueDate              time.Time `json:"due_date"`
	AccruedThrough       time.Time `json:"accrued_through"`
	Status               Status    `json:"status"`
	CreatedAt            time.Time `json:"created_at"`
}

// NewAssessment is the input to create an assessment.
type NewAssessment struct {
	TaxpayerID          string
	TaxType             string
	Reference           string
	PrincipalCents      int64
	DueDate             time.Time
	AnnualRateBps       int
	InterestCapRatioBps int
}

// Validate checks the fields required to create an assessment.
func (n NewAssessment) Validate() error {
	if n.TaxpayerID == "" {
		return errf(ErrValidation, "taxpayer_id is required")
	}
	if n.TaxType == "" {
		return errf(ErrValidation, "tax_type is required")
	}
	if n.Reference == "" {
		return errf(ErrValidation, "reference is required")
	}
	if n.PrincipalCents <= 0 {
		return errf(ErrValidation, "principal_cents must be greater than zero")
	}
	if n.DueDate.IsZero() {
		return errf(ErrValidation, "due_date is required (YYYY-MM-DD)")
	}
	if n.AnnualRateBps < 0 || n.AnnualRateBps > 20000 {
		return errf(ErrValidation, "annual_interest_rate_bps must be between 0 and 20000")
	}
	if n.InterestCapRatioBps < 0 || n.InterestCapRatioBps > 30000 {
		return errf(ErrValidation, "interest_cap_ratio_bps must be between 0 and 30000")
	}
	return nil
}

// OutstandingPrincipal is the unpaid part of the original principal.
func (a *Assessment) OutstandingPrincipal() int64 {
	return a.PrincipalCents - a.PrincipalPaidCents
}

// InterestArrears is the accrued interest that has not been paid yet.
func (a *Assessment) InterestArrears() int64 {
	return a.InterestAccruedCents - a.InterestPaidCents
}

// accrueTo adds simple daily interest on the outstanding principal from
// AccruedThrough up to asOf, capped so lifetime interest never exceeds
// principal * InterestCapRatioBps.
func (a *Assessment) accrueTo(asOf time.Time) {
	asOf = DateOnly(asOf)
	if !asOf.After(a.AccruedThrough) {
		return
	}
	days := DaysBetween(a.AccruedThrough, asOf)
	principal := a.OutstandingPrincipal()
	if principal > 0 && days > 0 {
		add := InterestCents(principal, a.AnnualRateBps, days)
		capTotal := a.PrincipalCents * int64(a.InterestCapRatioBps) / 10000
		remaining := capTotal - a.InterestAccruedCents
		if remaining < 0 {
			remaining = 0
		}
		if add > remaining {
			add = remaining
		}
		a.InterestAccruedCents += add
	}
	a.AccruedThrough = asOf
}

// ApplyPayment accrues interest up to paidOn and allocates the payment:
// accrued interest first, then outstanding principal. It mutates the assessment.
func (a *Assessment) ApplyPayment(amountCents int64, paidOn time.Time) (interestPortion, principalPortion int64, err error) {
	if amountCents <= 0 {
		return 0, 0, errf(ErrValidation, "amount_cents must be greater than zero")
	}
	if a.Status == StatusPaid {
		return 0, 0, errf(ErrInvalidTransition, "assessment is already paid")
	}

	a.accrueTo(paidOn)

	arrears := a.InterestArrears()
	totalDue := a.OutstandingPrincipal() + arrears
	if amountCents > totalDue {
		return 0, 0, errf(ErrOverpayment, "payment of %d cents exceeds total amount due (%d cents)", amountCents, totalDue)
	}

	toInterest := min(amountCents, arrears)
	toPrincipal := amountCents - toInterest

	a.InterestPaidCents += toInterest
	a.PrincipalPaidCents += toPrincipal

	switch {
	case a.OutstandingPrincipal() == 0 && a.InterestArrears() == 0:
		a.Status = StatusPaid
	case a.Status != StatusInPlan:
		a.Status = StatusPartiallyPaid
	}
	return toInterest, toPrincipal, nil
}

// Balance is a point-in-time view of what the taxpayer owes.
type Balance struct {
	AsOf                      time.Time `json:"as_of"`
	PrincipalOutstandingCents int64     `json:"principal_outstanding_cents"`
	InterestDueCents          int64     `json:"interest_due_cents"`
	TotalDueCents             int64     `json:"total_due_cents"`
	DaysOverdue               int       `json:"days_overdue"`
}

// BalanceAsOf projects accrued interest up to asOf without mutating the assessment.
func (a *Assessment) BalanceAsOf(asOf time.Time) Balance {
	projected := *a
	projected.accrueTo(asOf)
	principal := projected.OutstandingPrincipal()
	interest := projected.InterestArrears()
	return Balance{
		AsOf:                      DateOnly(asOf),
		PrincipalOutstandingCents: principal,
		InterestDueCents:          interest,
		TotalDueCents:             principal + interest,
		DaysOverdue:               DaysOverdue(a.DueDate, asOf),
	}
}

// Payment is an immutable ledger entry. Rows are never updated or deleted.
type Payment struct {
	ID                    string    `json:"id"`
	AssessmentID          string    `json:"assessment_id"`
	AmountCents           int64     `json:"amount_cents"`
	InterestPortionCents  int64     `json:"interest_portion_cents"`
	PrincipalPortionCents int64     `json:"principal_portion_cents"`
	PaidOn                time.Time `json:"paid_on"`
	IdempotencyKey        string    `json:"idempotency_key"`
	CreatedAt             time.Time `json:"created_at"`
}

// OverdueItem is one row of the overdue portfolio report.
type OverdueItem struct {
	AssessmentID              string    `json:"assessment_id"`
	TaxpayerID                string    `json:"taxpayer_id"`
	Reference                 string    `json:"reference"`
	TaxType                   string    `json:"tax_type"`
	DueDate                   time.Time `json:"due_date"`
	DaysOverdue               int       `json:"days_overdue"`
	PrincipalOutstandingCents int64     `json:"principal_outstanding_cents"`
	InterestDueCents          int64     `json:"interest_due_cents"`
	TotalDueCents             int64     `json:"total_due_cents"`
	Status                    Status    `json:"status"`
}

// Event is an audit trail entry.
type Event struct {
	ID           int64           `json:"id"`
	AssessmentID string          `json:"assessment_id"`
	Type         string          `json:"event_type"`
	Payload      json.RawMessage `json:"payload"`
	CreatedAt    time.Time       `json:"created_at"`
}

// ---- date helpers -----------------------------------------------------------

// DateOnly truncates a time to midnight UTC.
func DateOnly(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// DaysBetween returns whole days from a to b (both truncated to dates).
func DaysBetween(a, b time.Time) int {
	return int(DateOnly(b).Sub(DateOnly(a)).Hours() / 24)
}

// DaysOverdue returns days elapsed since dueDate, or 0 if not yet overdue.
func DaysOverdue(dueDate, asOf time.Time) int {
	days := DaysBetween(dueDate, asOf)
	if days < 0 {
		return 0
	}
	return days
}
