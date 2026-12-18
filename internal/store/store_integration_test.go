//go:build integration

// Integration tests run against a real PostgreSQL instance.
//
//	docker compose up -d db
//	TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/tax?sslmode=disable \
//	  go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jhonatan151590/tax-collection-service/internal/domain"
	"github.com/jhonatan151590/tax-collection-service/internal/store"
)

func TestStoreLifecycleAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	asOf := time.Date(2026, 2, 14, 12, 0, 0, 0, time.UTC)
	st := store.New(pool).WithClock(func() time.Time { return asOf })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Migrate must be idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	// Start from a clean slate.
	if _, err := pool.Exec(ctx, `TRUNCATE assessments, payments, payment_plans, plan_installments, assessment_events RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	a, err := st.CreateAssessment(ctx, domain.NewAssessment{
		TaxpayerID: "tx-001", TaxType: "property_tax", Reference: "PRED-2026-0001",
		PrincipalCents: 1_000_000, DueDate: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		AnnualRateBps: 2640, InterestCapRatioBps: 10000,
	})
	if err != nil {
		t.Fatalf("create assessment: %v", err)
	}
	if a.Status != domain.StatusOpen {
		t.Fatalf("status = %s, want open", a.Status)
	}

	// Duplicate reference is rejected by the unique index.
	_, err = st.CreateAssessment(ctx, domain.NewAssessment{
		TaxpayerID: "tx-002", TaxType: "property_tax", Reference: "PRED-2026-0001",
		PrincipalCents: 500, DueDate: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		AnnualRateBps: 2640, InterestCapRatioBps: 10000,
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate reference err = %v, want ErrConflict", err)
	}

	// First payment: 100,000 cents, 30 days late -> 21,698 interest + 78,302 principal.
	p1, a1, replayed, err := st.RegisterPayment(ctx, a.ID, 100_000, "pay-001", asOf)
	if err != nil {
		t.Fatalf("first payment: %v", err)
	}
	if replayed {
		t.Fatalf("first payment reported as replay")
	}
	if p1.InterestPortionCents != 21_698 || p1.PrincipalPortionCents != 78_302 {
		t.Fatalf("allocation = (%d, %d)", p1.InterestPortionCents, p1.PrincipalPortionCents)
	}
	if a1.Status != domain.StatusPartiallyPaid || a1.PrincipalPaidCents != 78_302 {
		t.Fatalf("assessment after payment = %+v", a1)
	}

	// Replaying the same key returns the same payment and does not charge twice.
	p1b, a1b, replayed, err := st.RegisterPayment(ctx, a.ID, 100_000, "pay-001", asOf)
	if err != nil || !replayed {
		t.Fatalf("replay: err=%v replayed=%v", err, replayed)
	}
	if p1b.ID != p1.ID || a1b.PrincipalPaidCents != 78_302 {
		t.Fatalf("replay changed state: %s vs %s, paid=%d", p1b.ID, p1.ID, a1b.PrincipalPaidCents)
	}

	// Same key with a different amount is a conflict.
	if _, _, _, err := st.RegisterPayment(ctx, a.ID, 50_000, "pay-001", asOf); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("key reuse err = %v, want ErrConflict", err)
	}

	// Start a 6-instalment plan.
	plan, a2, err := st.StartPlan(ctx, a.ID, 6, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("start plan: %v", err)
	}
	var sum int64
	for _, inst := range plan.Schedule {
		sum += inst.AmountCents
	}
	if plan.TotalCents != sum || len(plan.Schedule) != 6 {
		t.Fatalf("plan total=%d sum=%d len=%d", plan.TotalCents, sum, len(plan.Schedule))
	}
	if a2.Status != domain.StatusInPlan {
		t.Fatalf("status = %s, want in_plan", a2.Status)
	}

	// A second active plan is rejected by the domain and by the partial unique index.
	if _, _, err := st.StartPlan(ctx, a.ID, 3, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("second plan err = %v, want ErrInvalidTransition", err)
	}

	// Cancel the plan.
	cancelled, err := st.CancelPlan(ctx, a.ID)
	if err != nil {
		t.Fatalf("cancel plan: %v", err)
	}
	if cancelled.Status != domain.StatusPartiallyPaid {
		t.Fatalf("status after cancel = %s, want partially_paid", cancelled.Status)
	}

	// Overdue report: the assessment is past due and unpaid.
	overdue, err := st.Overdue(ctx, asOf)
	if err != nil {
		t.Fatalf("overdue: %v", err)
	}
	if len(overdue) != 1 || overdue[0].AssessmentID != a.ID || overdue[0].DaysOverdue != 30 {
		t.Fatalf("overdue = %+v", overdue)
	}

	// Audit trail: created, payment, plan started, plan cancelled.
	events, err := st.Events(ctx, a.ID)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	want := []string{"assessment_created", "payment_registered", "payment_plan_started", "payment_plan_cancelled"}
	if len(events) != len(want) {
		t.Fatalf("events = %d, want %d (%+v)", len(events), len(want), events)
	}
	for i, w := range want {
		if events[i].Type != w {
			t.Fatalf("event[%d] = %s, want %s", i, events[i].Type, w)
		}
	}

	// Pay the rest: interest on the remaining principal plus what is still owed.
	balance := cancelled.BalanceAsOf(asOf)
	if _, _, _, err := st.RegisterPayment(ctx, a.ID, balance.TotalDueCents, "pay-final", asOf); err != nil {
		t.Fatalf("final payment: %v", err)
	}
	final, err := st.GetAssessment(ctx, a.ID)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	if final.Status != domain.StatusPaid || final.BalanceAsOf(asOf).TotalDueCents != 0 {
		t.Fatalf("final assessment = %+v", final)
	}
	if items, _ := st.Overdue(ctx, asOf); len(items) != 0 {
		t.Fatalf("overdue after payoff = %d, want 0", len(items))
	}

	// Invalid ids and unknown ids are not found.
	if _, err := st.GetAssessment(ctx, "not-a-uuid"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("invalid uuid err = %v, want ErrNotFound", err)
	}
}
