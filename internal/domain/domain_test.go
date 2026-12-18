package domain

import (
	"errors"
	"testing"
	"time"
)

func date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func testAssessment() *Assessment {
	return &Assessment{
		ID:                  "a1",
		PrincipalCents:      1_000_000,
		DueDate:             date(2026, 1, 15),
		AccruedThrough:      date(2026, 1, 15),
		AnnualRateBps:       2640, // 26.40% effective annual
		InterestCapRatioBps: 10000,
		Status:              StatusOpen,
	}
}

func TestInterestCents(t *testing.T) {
	tests := []struct {
		name      string
		principal int64
		rateBps   int
		days      int
		want      int64
	}{
		{"full year at 26.40%", 1_000_000, 2640, 365, 264_000},
		{"ten days truncates", 1_000_000, 2640, 10, 7_232},
		{"zero principal", 0, 2640, 30, 0},
		{"zero rate", 1_000_000, 0, 30, 0},
		{"negative days", 1_000_000, 2640, -5, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := InterestCents(tc.principal, tc.rateBps, tc.days); got != tc.want {
				t.Fatalf("InterestCents(%d, %d, %d) = %d, want %d", tc.principal, tc.rateBps, tc.days, got, tc.want)
			}
		})
	}
}

func TestBalanceNoInterestBeforeDueDate(t *testing.T) {
	a := testAssessment()
	b := a.BalanceAsOf(date(2026, 1, 10))

	if b.InterestDueCents != 0 {
		t.Fatalf("interest before due date = %d, want 0", b.InterestDueCents)
	}
	if b.DaysOverdue != 0 {
		t.Fatalf("days overdue = %d, want 0", b.DaysOverdue)
	}
	if b.TotalDueCents != a.PrincipalCents {
		t.Fatalf("total due = %d, want %d", b.TotalDueCents, a.PrincipalCents)
	}
}

func TestBalanceAsOfDoesNotMutate(t *testing.T) {
	a := testAssessment()
	_ = a.BalanceAsOf(date(2026, 6, 1))

	if a.InterestAccruedCents != 0 || !a.AccruedThrough.Equal(date(2026, 1, 15)) {
		t.Fatalf("BalanceAsOf mutated assessment: accrued=%d through=%s", a.InterestAccruedCents, a.AccruedThrough)
	}
}

func TestInterestIsCapped(t *testing.T) {
	a := testAssessment()
	a.PrincipalCents = 100_000
	a.InterestCapRatioBps = 5000 // cap at 50% of principal = 50,000

	b := a.BalanceAsOf(date(2029, 1, 15)) // 3 years at 100%
	a.AnnualRateBps = 10000

	b = a.BalanceAsOf(date(2029, 1, 15))
	if b.InterestDueCents != 50_000 {
		t.Fatalf("capped interest = %d, want 50000", b.InterestDueCents)
	}
}

func TestApplyPaymentAllocatesInterestFirst(t *testing.T) {
	a := testAssessment()

	toInterest, toPrincipal, err := a.ApplyPayment(100_000, date(2026, 2, 14)) // 30 days late
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantInterest := InterestCents(1_000_000, 2640, 30) // 21,698
	if toInterest != wantInterest {
		t.Fatalf("interest portion = %d, want %d", toInterest, wantInterest)
	}
	if toPrincipal != 100_000-wantInterest {
		t.Fatalf("principal portion = %d, want %d", toPrincipal, 100_000-wantInterest)
	}
	if a.Status != StatusPartiallyPaid {
		t.Fatalf("status = %s, want %s", a.Status, StatusPartiallyPaid)
	}
	if a.InterestArrears() != 0 {
		t.Fatalf("arrears after payment = %d, want 0", a.InterestArrears())
	}
	if !a.AccruedThrough.Equal(date(2026, 2, 14)) {
		t.Fatalf("accrued through = %s, want 2026-02-14", a.AccruedThrough)
	}

	// Pay the rest 30 days later: interest accrues only on the new outstanding principal.
	asOf := date(2026, 3, 16)
	remaining := a.BalanceAsOf(asOf)
	wantInterest2 := InterestCents(remaining.PrincipalOutstandingCents, 2640, 30)
	if remaining.InterestDueCents != wantInterest2 {
		t.Fatalf("projected interest = %d, want %d", remaining.InterestDueCents, wantInterest2)
	}

	toInterest, toPrincipal, err = a.ApplyPayment(remaining.TotalDueCents, asOf)
	if err != nil {
		t.Fatalf("final payment error: %v", err)
	}
	if toInterest != wantInterest2 || toPrincipal != remaining.PrincipalOutstandingCents {
		t.Fatalf("final allocation = (%d, %d), want (%d, %d)", toInterest, toPrincipal, wantInterest2, remaining.PrincipalOutstandingCents)
	}
	if a.Status != StatusPaid {
		t.Fatalf("status = %s, want %s", a.Status, StatusPaid)
	}
	if b := a.BalanceAsOf(asOf); b.TotalDueCents != 0 {
		t.Fatalf("balance after payoff = %d, want 0", b.TotalDueCents)
	}
}

func TestPartialPaymentCoversInterestOnly(t *testing.T) {
	a := testAssessment()
	accrued := InterestCents(1_000_000, 2640, 30)

	toInterest, toPrincipal, err := a.ApplyPayment(accrued-100, date(2026, 2, 14))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if toInterest != accrued-100 || toPrincipal != 0 {
		t.Fatalf("allocation = (%d, %d), want (%d, 0)", toInterest, toPrincipal, accrued-100)
	}
	if a.InterestArrears() != 100 {
		t.Fatalf("arrears = %d, want 100", a.InterestArrears())
	}
	if a.OutstandingPrincipal() != a.PrincipalCents {
		t.Fatalf("principal should not change when payment does not cover interest")
	}
}

func TestApplyPaymentRejectsOverpayment(t *testing.T) {
	a := testAssessment()
	balance := a.BalanceAsOf(date(2026, 2, 14))

	_, _, err := a.ApplyPayment(balance.TotalDueCents+1, date(2026, 2, 14))
	if !errors.Is(err, ErrOverpayment) {
		t.Fatalf("err = %v, want ErrOverpayment", err)
	}
}

func TestApplyPaymentOnDueDateChargesNoInterest(t *testing.T) {
	a := testAssessment()
	toInterest, toPrincipal, err := a.ApplyPayment(a.PrincipalCents, date(2026, 1, 15))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if toInterest != 0 || toPrincipal != a.PrincipalCents {
		t.Fatalf("allocation = (%d, %d), want (0, %d)", toInterest, toPrincipal, a.PrincipalCents)
	}
	if a.Status != StatusPaid {
		t.Fatalf("status = %s, want paid", a.Status)
	}
}

func TestApplyPaymentToPaidAssessmentFails(t *testing.T) {
	a := testAssessment()
	if _, _, err := a.ApplyPayment(a.PrincipalCents, date(2026, 1, 15)); err != nil {
		t.Fatal(err)
	}
	_, _, err := a.ApplyPayment(1, date(2026, 1, 16))
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("err = %v, want ErrInvalidTransition", err)
	}
}

func TestBuildSchedule(t *testing.T) {
	schedule, err := BuildSchedule(100_000, 3, date(2026, 1, 31))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(schedule) != 3 {
		t.Fatalf("len = %d, want 3", len(schedule))
	}
	wantDates := []time.Time{date(2026, 1, 31), date(2026, 2, 28), date(2026, 3, 31)}
	var sum int64
	for i, inst := range schedule {
		if !inst.DueDate.Equal(wantDates[i]) {
			t.Errorf("instalment %d date = %s, want %s", i+1, inst.DueDate.Format("2006-01-02"), wantDates[i].Format("2006-01-02"))
		}
		sum += inst.AmountCents
	}
	if sum != 100_000 {
		t.Fatalf("sum = %d, want 100000", sum)
	}
	if schedule[0].AmountCents != 33_333 || schedule[2].AmountCents != 33_334 {
		t.Fatalf("amounts = %d, %d, %d", schedule[0].AmountCents, schedule[1].AmountCents, schedule[2].AmountCents)
	}
}

func TestBuildScheduleValidation(t *testing.T) {
	if _, err := BuildSchedule(100_000, 0, date(2026, 1, 1)); !errors.Is(err, ErrValidation) {
		t.Fatalf("installments 0: err = %v, want ErrValidation", err)
	}
	if _, err := BuildSchedule(100_000, 61, date(2026, 1, 1)); !errors.Is(err, ErrValidation) {
		t.Fatalf("installments 61: err = %v, want ErrValidation", err)
	}
	if _, err := BuildSchedule(0, 3, date(2026, 1, 1)); !errors.Is(err, ErrValidation) {
		t.Fatalf("zero total: err = %v, want ErrValidation", err)
	}
}

func TestPlanLifecycle(t *testing.T) {
	a := testAssessment()
	plan, err := a.StartPlan(6, date(2026, 3, 1), date(2026, 2, 14))
	if err != nil {
		t.Fatalf("StartPlan error: %v", err)
	}
	if a.Status != StatusInPlan {
		t.Fatalf("status = %s, want in_plan", a.Status)
	}
	var sum int64
	for _, inst := range plan.Schedule {
		sum += inst.AmountCents
	}
	if plan.TotalCents != sum {
		t.Fatalf("plan total = %d, schedule sum = %d", plan.TotalCents, sum)
	}
	if want := InterestCents(a.PrincipalCents, a.AnnualRateBps, 30); plan.TotalCents != a.PrincipalCents+want {
		t.Fatalf("plan total = %d, want %d", plan.TotalCents, a.PrincipalCents+want)
	}

	if _, err := a.StartPlan(3, date(2026, 4, 1), date(2026, 2, 14)); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("second StartPlan err = %v, want ErrInvalidTransition", err)
	}

	// Paying part of the debt while in plan keeps the in_plan status.
	if _, _, err := a.ApplyPayment(50_000, date(2026, 2, 20)); err != nil {
		t.Fatal(err)
	}
	if a.Status != StatusInPlan {
		t.Fatalf("status after partial payment in plan = %s, want in_plan", a.Status)
	}

	if err := a.CancelPlan(); err != nil {
		t.Fatalf("CancelPlan error: %v", err)
	}
	if a.Status != StatusPartiallyPaid {
		t.Fatalf("status after cancel = %s, want partially_paid", a.Status)
	}
	if err := a.CancelPlan(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("cancel without plan err = %v, want ErrInvalidTransition", err)
	}
}

func TestStartPlanRejectsPaidAssessment(t *testing.T) {
	a := testAssessment()
	if _, _, err := a.ApplyPayment(a.PrincipalCents, date(2026, 1, 15)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartPlan(3, date(2026, 2, 1), date(2026, 1, 20)); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("err = %v, want ErrInvalidTransition", err)
	}
}

func TestNewAssessmentValidate(t *testing.T) {
	valid := NewAssessment{
		TaxpayerID: "tx-1", TaxType: "property_tax", Reference: "REF-1",
		PrincipalCents: 500_000, DueDate: date(2026, 1, 15),
		AnnualRateBps: 2640, InterestCapRatioBps: 10000,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid assessment rejected: %v", err)
	}

	mutations := map[string]func(*NewAssessment){
		"missing taxpayer":  func(n *NewAssessment) { n.TaxpayerID = "" },
		"missing tax type":  func(n *NewAssessment) { n.TaxType = "" },
		"missing reference": func(n *NewAssessment) { n.Reference = "" },
		"zero principal":    func(n *NewAssessment) { n.PrincipalCents = 0 },
		"missing due date":  func(n *NewAssessment) { n.DueDate = time.Time{} },
		"negative rate":     func(n *NewAssessment) { n.AnnualRateBps = -1 },
		"excessive rate":    func(n *NewAssessment) { n.AnnualRateBps = 30000 },
		"negative cap":      func(n *NewAssessment) { n.InterestCapRatioBps = -1 },
		"excessive cap":     func(n *NewAssessment) { n.InterestCapRatioBps = 40000 },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			n := valid
			mutate(&n)
			if err := n.Validate(); !errors.Is(err, ErrValidation) {
				t.Fatalf("err = %v, want ErrValidation", err)
			}
		})
	}
}
