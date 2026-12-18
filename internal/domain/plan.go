package domain

import "time"

// Plan statuses.
const (
	PlanActive    = "active"
	PlanCancelled = "cancelled"
)

// Installment is one scheduled payment of a plan.
type Installment struct {
	Number      int       `json:"number"`
	DueDate     time.Time `json:"due_date"`
	AmountCents int64     `json:"amount_cents"`
}

// Plan is a payment agreement that splits the current balance into N monthly
// instalments and puts the assessment in the in_plan state until cancelled
// or fully paid.
type Plan struct {
	ID           string        `json:"id"`
	AssessmentID string        `json:"assessment_id"`
	Installments int           `json:"installments"`
	FirstDueDate time.Time     `json:"first_due_date"`
	TotalCents   int64         `json:"total_cents"`
	Status       string        `json:"status"`
	CreatedAt    time.Time     `json:"created_at"`
	Schedule     []Installment `json:"schedule"`
}

const (
	minInstallments = 1
	maxInstallments = 60
)

// BuildSchedule splits total into n monthly instalments starting at firstDue.
// All instalments are equal except the last one, which absorbs the rounding.
func BuildSchedule(totalCents int64, n int, firstDue time.Time) ([]Installment, error) {
	if n < minInstallments || n > maxInstallments {
		return nil, errf(ErrValidation, "installments must be between %d and %d", minInstallments, maxInstallments)
	}
	if totalCents <= 0 {
		return nil, errf(ErrValidation, "total to finance must be greater than zero")
	}
	base := totalCents / int64(n)
	remainder := totalCents - base*int64(n)

	schedule := make([]Installment, n)
	for i := 0; i < n; i++ {
		amount := base
		if i == n-1 {
			amount += remainder
		}
		schedule[i] = Installment{
			Number:      i + 1,
			DueDate:     AddMonths(firstDue, i),
			AmountCents: amount,
		}
	}
	return schedule, nil
}

// StartPlan accrues interest up to asOf, freezes the total due (principal
// outstanding + interest arrears) and returns an active plan. The caller is
// responsible for persisting it.
func (a *Assessment) StartPlan(installments int, firstDue, asOf time.Time) (*Plan, error) {
	switch {
	case a.Status == StatusPaid:
		return nil, errf(ErrInvalidTransition, "a paid assessment cannot start a payment plan")
	case a.Status == StatusInPlan:
		return nil, errf(ErrInvalidTransition, "assessment already has an active payment plan")
	case firstDue.IsZero():
		return nil, errf(ErrValidation, "first_due_date is required (YYYY-MM-DD)")
	}

	a.accrueTo(asOf)
	total := a.OutstandingPrincipal() + a.InterestArrears()
	schedule, err := BuildSchedule(total, installments, firstDue)
	if err != nil {
		return nil, err
	}

	a.Status = StatusInPlan
	return &Plan{
		AssessmentID: a.ID,
		Installments: installments,
		FirstDueDate: DateOnly(firstDue),
		TotalCents:   total,
		Status:       PlanActive,
		Schedule:     schedule,
	}, nil
}

// CancelPlan moves an assessment out of in_plan back to its natural state.
func (a *Assessment) CancelPlan() error {
	if a.Status != StatusInPlan {
		return errf(ErrInvalidTransition, "assessment has no active payment plan")
	}
	switch {
	case a.OutstandingPrincipal() == 0 && a.InterestArrears() == 0:
		a.Status = StatusPaid
	case a.PrincipalPaidCents > 0 || a.InterestPaidCents > 0:
		a.Status = StatusPartiallyPaid
	default:
		a.Status = StatusOpen
	}
	return nil
}
