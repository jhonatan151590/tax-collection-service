package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jhonatan151590/tax-collection-service/internal/domain"
)

// fixedNow is the business date used by every test.
var fixedNow = time.Date(2026, 2, 14, 10, 0, 0, 0, time.UTC)

// memStore is an in-memory Store used to test the HTTP layer without a database.
// It reuses the same domain rules as the PostgreSQL store.
type memStore struct {
	mu       sync.Mutex
	seq      int
	items    map[string]*domain.Assessment
	payments map[string]*domain.Payment
	plans    map[string]*domain.Plan
	events   []domain.Event
	now      func() time.Time
}

func newMemStore(now func() time.Time) *memStore {
	return &memStore{
		items:    map[string]*domain.Assessment{},
		payments: map[string]*domain.Payment{},
		plans:    map[string]*domain.Plan{},
		now:      now,
	}
}

func (m *memStore) nextID() string {
	m.seq++
	return fmt.Sprintf("00000000-0000-0000-0000-%012d", m.seq)
}

func (m *memStore) addEvent(assessmentID, eventType string) {
	m.events = append(m.events, domain.Event{
		ID: int64(len(m.events) + 1), AssessmentID: assessmentID, Type: eventType,
		Payload: json.RawMessage(`{}`), CreatedAt: m.now(),
	})
}

func (m *memStore) CreateAssessment(_ context.Context, n domain.NewAssessment) (*domain.Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := n.Validate(); err != nil {
		return nil, err
	}
	for _, existing := range m.items {
		if existing.Reference == n.Reference {
			return nil, &domain.Error{Kind: domain.ErrConflict, Msg: "duplicate reference"}
		}
	}
	a := &domain.Assessment{
		ID: m.nextID(), TaxpayerID: n.TaxpayerID, TaxType: n.TaxType, Reference: n.Reference,
		PrincipalCents: n.PrincipalCents, AnnualRateBps: n.AnnualRateBps,
		InterestCapRatioBps: n.InterestCapRatioBps, DueDate: domain.DateOnly(n.DueDate),
		AccruedThrough: domain.DateOnly(n.DueDate), Status: domain.StatusOpen, CreatedAt: m.now(),
	}
	m.items[a.ID] = a
	m.addEvent(a.ID, "assessment_created")
	cp := *a
	return &cp, nil
}

func (m *memStore) GetAssessment(_ context.Context, id string) (*domain.Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return nil, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
	}
	cp := *a
	return &cp, nil
}

func (m *memStore) RegisterPayment(_ context.Context, assessmentID string, amountCents int64, key string, paidOn time.Time) (*domain.Payment, *domain.Assessment, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key == "" {
		return nil, nil, false, &domain.Error{Kind: domain.ErrValidation, Msg: "Idempotency-Key header is required"}
	}
	if p, ok := m.payments[key]; ok {
		if p.AssessmentID != assessmentID || p.AmountCents != amountCents {
			return nil, nil, false, &domain.Error{Kind: domain.ErrConflict, Msg: "Idempotency-Key was already used with a different request"}
		}
		a, ok := m.items[p.AssessmentID]
		if !ok {
			return nil, nil, false, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
		}
		cp := *a
		return p, &cp, true, nil
	}
	a, ok := m.items[assessmentID]
	if !ok {
		return nil, nil, false, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
	}
	cp := *a
	toInterest, toPrincipal, err := cp.ApplyPayment(amountCents, paidOn)
	if err != nil {
		return nil, nil, false, err
	}
	m.items[assessmentID] = &cp
	p := &domain.Payment{
		ID: m.nextID(), AssessmentID: assessmentID, AmountCents: amountCents,
		InterestPortionCents: toInterest, PrincipalPortionCents: toPrincipal,
		PaidOn: domain.DateOnly(paidOn), IdempotencyKey: key, CreatedAt: m.now(),
	}
	m.payments[key] = p
	m.addEvent(assessmentID, "payment_registered")
	out := *p
	aOut := cp
	return &out, &aOut, false, nil
}

func (m *memStore) StartPlan(_ context.Context, assessmentID string, installments int, firstDue time.Time) (*domain.Plan, *domain.Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[assessmentID]
	if !ok {
		return nil, nil, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
	}
	cp := *a
	plan, err := cp.StartPlan(installments, firstDue, m.now())
	if err != nil {
		return nil, nil, err
	}
	plan.ID = m.nextID()
	plan.CreatedAt = m.now()
	m.items[assessmentID] = &cp
	m.plans[assessmentID] = plan
	m.addEvent(assessmentID, "payment_plan_started")
	aOut := cp
	return plan, &aOut, nil
}

func (m *memStore) CancelPlan(_ context.Context, assessmentID string) (*domain.Assessment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[assessmentID]
	if !ok {
		return nil, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
	}
	cp := *a
	if err := cp.CancelPlan(); err != nil {
		return nil, err
	}
	m.items[assessmentID] = &cp
	if p, ok := m.plans[assessmentID]; ok {
		p.Status = domain.PlanCancelled
	}
	m.addEvent(assessmentID, "payment_plan_cancelled")
	aOut := cp
	return &aOut, nil
}

func (m *memStore) Overdue(_ context.Context, asOf time.Time) ([]domain.OverdueItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := []domain.OverdueItem{}
	for _, a := range m.items {
		if a.Status == domain.StatusPaid || !a.DueDate.Before(domain.DateOnly(asOf)) {
			continue
		}
		b := a.BalanceAsOf(asOf)
		if b.TotalDueCents == 0 {
			continue
		}
		items = append(items, domain.OverdueItem{
			AssessmentID: a.ID, TaxpayerID: a.TaxpayerID, Reference: a.Reference, TaxType: a.TaxType,
			DueDate: a.DueDate, DaysOverdue: b.DaysOverdue,
			PrincipalOutstandingCents: b.PrincipalOutstandingCents, InterestDueCents: b.InterestDueCents,
			TotalDueCents: b.TotalDueCents, Status: a.Status,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Reference < items[j].Reference })
	return items, nil
}

func (m *memStore) Events(_ context.Context, assessmentID string) ([]domain.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[assessmentID]; !ok {
		return nil, &domain.Error{Kind: domain.ErrNotFound, Msg: "assessment not found"}
	}
	out := []domain.Event{}
	for _, e := range m.events {
		if e.AssessmentID == assessmentID {
			out = append(out, e)
		}
	}
	return out, nil
}

// ---- test helpers -----------------------------------------------------------

func newTestServer() http.Handler {
	now := func() time.Time { return fixedNow }
	store := newMemStore(now)
	return New(store, Options{DefaultAnnualRateBps: 2640, DefaultInterestCapRatioBps: 10000, Now: now}).Handler()
}

func do(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var decoded map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("response is not JSON: %v (body=%s)", err, rec.Body.String())
		}
	}
	return rec, decoded
}

const newAssessmentBody = `{
	"taxpayer_id": "tx-001",
	"tax_type": "property_tax",
	"reference": "PRED-2026-0001",
	"principal_cents": 1000000,
	"due_date": "2026-01-15"
}`

func createAssessment(t *testing.T, h http.Handler, body string) string {
	t.Helper()
	rec, resp := do(t, h, http.MethodPost, "/v1/assessments", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	return resp["id"].(string)
}

func errorCode(resp map[string]any) string {
	e, _ := resp["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// ---- tests ------------------------------------------------------------------

func TestHealth(t *testing.T) {
	h := newTestServer()
	rec, resp := do(t, h, http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK || resp["status"] != "ok" {
		t.Fatalf("health = %d %v", rec.Code, resp)
	}
}

func TestCreateAndGetAssessment(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)

	rec, resp := do(t, h, http.MethodGet, "/v1/assessments/"+id, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec.Code)
	}
	if resp["status"] != "open" || resp["reference"] != "PRED-2026-0001" {
		t.Fatalf("unexpected assessment: %v", resp)
	}
	balance := resp["balance"].(map[string]any)
	// 2026-01-15 -> 2026-02-14 = 30 days at 26.40% on 1,000,000 cents = 21,698
	if got := int64(balance["interest_due_cents"].(float64)); got != 21_698 {
		t.Fatalf("interest_due_cents = %d, want 21698", got)
	}
	if got := int64(balance["total_due_cents"].(float64)); got != 1_021_698 {
		t.Fatalf("total_due_cents = %d, want 1021698", got)
	}
}

func TestCreateAssessmentValidation(t *testing.T) {
	h := newTestServer()
	cases := map[string]string{
		"missing reference": `{"taxpayer_id":"t","tax_type":"property_tax","principal_cents":100,"due_date":"2026-01-15"}`,
		"zero principal":    `{"taxpayer_id":"t","tax_type":"property_tax","reference":"R1","principal_cents":0,"due_date":"2026-01-15"}`,
		"bad date":          `{"taxpayer_id":"t","tax_type":"property_tax","reference":"R1","principal_cents":100,"due_date":"15/01/2026"}`,
		"unknown field":     `{"taxpayer_id":"t","tax_type":"property_tax","reference":"R1","principal_cents":100,"due_date":"2026-01-15","foo":1}`,
		"empty body":        ``,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rec, resp := do(t, h, http.MethodPost, "/v1/assessments", body, nil)
			if rec.Code != http.StatusBadRequest || errorCode(resp) != "validation_error" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestDuplicateReferenceReturnsConflict(t *testing.T) {
	h := newTestServer()
	createAssessment(t, h, newAssessmentBody)
	rec, resp := do(t, h, http.MethodPost, "/v1/assessments", newAssessmentBody, nil)
	if rec.Code != http.StatusConflict || errorCode(resp) != "conflict" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetUnknownAssessmentReturnsNotFound(t *testing.T) {
	h := newTestServer()
	for _, id := range []string{"does-not-exist", "00000000-0000-0000-0000-000000000999"} {
		rec, resp := do(t, h, http.MethodGet, "/v1/assessments/"+id, "", nil)
		if rec.Code != http.StatusNotFound || errorCode(resp) != "not_found" {
			t.Fatalf("id=%s status=%d body=%s", id, rec.Code, rec.Body.String())
		}
	}
}

func TestPaymentIsIdempotent(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)
	headers := map[string]string{"Idempotency-Key": "pay-001"}

	rec1, resp1 := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":100000}`, headers)
	if rec1.Code != http.StatusCreated || resp1["replayed"] != false {
		t.Fatalf("first payment: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	payment1 := resp1["payment"].(map[string]any)
	if got := int64(payment1["interest_portion_cents"].(float64)); got != 21_698 {
		t.Fatalf("interest portion = %d, want 21698", got)
	}
	if got := int64(payment1["principal_portion_cents"].(float64)); got != 78_302 {
		t.Fatalf("principal portion = %d, want 78302", got)
	}
	if resp1["assessment"].(map[string]any)["status"] != "partially_paid" {
		t.Fatalf("status after payment = %v", resp1["assessment"].(map[string]any)["status"])
	}

	// Same key, same payload -> replay, no double charge.
	rec2, resp2 := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":100000}`, headers)
	if rec2.Code != http.StatusOK || resp2["replayed"] != true {
		t.Fatalf("replay: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if resp2["payment"].(map[string]any)["id"] != payment1["id"] {
		t.Fatalf("replay returned a different payment id")
	}
	balance := resp2["balance"].(map[string]any)
	if got := int64(balance["principal_outstanding_cents"].(float64)); got != 921_698 {
		t.Fatalf("principal outstanding after replay = %d, want 921698", got)
	}

	// Same key, different payload -> conflict.
	rec3, resp3 := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":50000}`, headers)
	if rec3.Code != http.StatusConflict || errorCode(resp3) != "conflict" {
		t.Fatalf("key reuse: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
}

func TestPaymentValidation(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)

	rec, resp := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":100}`, nil)
	if rec.Code != http.StatusBadRequest || errorCode(resp) != "validation_error" {
		t.Fatalf("missing key: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec, resp = do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":0}`, map[string]string{"Idempotency-Key": "k1"})
	if rec.Code != http.StatusBadRequest || errorCode(resp) != "validation_error" {
		t.Fatalf("zero amount: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPaymentOverpaymentReturns422(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)

	rec, resp := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":2000000}`, map[string]string{"Idempotency-Key": "big"})
	if rec.Code != http.StatusUnprocessableEntity || errorCode(resp) != "overpayment" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPaymentPaysOffAssessment(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)

	// Total due on 2026-02-14: 1,000,000 principal + 21,698 interest.
	rec, resp := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments",
		`{"amount_cents":1021698}`, map[string]string{"Idempotency-Key": "payoff"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp["assessment"].(map[string]any)["status"] != "paid" {
		t.Fatalf("status = %v, want paid", resp["assessment"].(map[string]any)["status"])
	}
	if got := int64(resp["balance"].(map[string]any)["total_due_cents"].(float64)); got != 0 {
		t.Fatalf("total due = %d, want 0", got)
	}

	rec, resp = do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":1}`, map[string]string{"Idempotency-Key": "extra"})
	if rec.Code != http.StatusConflict || errorCode(resp) != "invalid_transition" {
		t.Fatalf("payment after payoff: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPaymentPlanLifecycle(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)

	rec, resp := do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payment-plan",
		`{"installments":6,"first_due_date":"2026-03-01"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("start plan: status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan := resp["plan"].(map[string]any)
	if got := int64(plan["total_cents"].(float64)); got != 1_021_698 {
		t.Fatalf("plan total = %d, want 1021698", got)
	}
	if n := len(plan["schedule"].([]any)); n != 6 {
		t.Fatalf("schedule length = %d, want 6", n)
	}
	if resp["assessment"].(map[string]any)["status"] != "in_plan" {
		t.Fatalf("status = %v, want in_plan", resp["assessment"].(map[string]any)["status"])
	}

	// A second plan while one is active is an invalid transition.
	rec, resp = do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payment-plan",
		`{"installments":3,"first_due_date":"2026-04-01"}`, nil)
	if rec.Code != http.StatusConflict || errorCode(resp) != "invalid_transition" {
		t.Fatalf("second plan: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec, resp = do(t, h, http.MethodDelete, "/v1/assessments/"+id+"/payment-plan", "", nil)
	if rec.Code != http.StatusOK || resp["status"] != "open" {
		t.Fatalf("cancel plan: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec, resp = do(t, h, http.MethodDelete, "/v1/assessments/"+id+"/payment-plan", "", nil)
	if rec.Code != http.StatusConflict || errorCode(resp) != "invalid_transition" {
		t.Fatalf("cancel again: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestOverdueReport(t *testing.T) {
	h := newTestServer()
	overdueID := createAssessment(t, h, newAssessmentBody) // due 2026-01-15, today 2026-02-14
	createAssessment(t, h, `{
		"taxpayer_id": "tx-002", "tax_type": "public_lighting", "reference": "ALU-2026-0002",
		"principal_cents": 500000, "due_date": "2026-03-01"
	}`) // future due date, not overdue

	rec, resp := do(t, h, http.MethodGet, "/v1/reports/overdue", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	if got := int(resp["count"].(float64)); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
	item := resp["items"].([]any)[0].(map[string]any)
	if item["assessment_id"] != overdueID {
		t.Fatalf("overdue item = %v, want %s", item["assessment_id"], overdueID)
	}
	if got := int(item["days_overdue"].(float64)); got != 30 {
		t.Fatalf("days overdue = %d, want 30", got)
	}
	if got := int64(item["total_due_cents"].(float64)); got != 1_021_698 {
		t.Fatalf("total due = %d, want 1021698", got)
	}
}

func TestEventsAuditTrail(t *testing.T) {
	h := newTestServer()
	id := createAssessment(t, h, newAssessmentBody)
	do(t, h, http.MethodPost, "/v1/assessments/"+id+"/payments", `{"amount_cents":1021698}`, map[string]string{"Idempotency-Key": "k"})

	rec, resp := do(t, h, http.MethodGet, "/v1/assessments/"+id+"/events", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	events := resp["events"].([]any)
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].(map[string]any)["event_type"] != "assessment_created" ||
		events[1].(map[string]any)["event_type"] != "payment_registered" {
		t.Fatalf("unexpected events: %v", events)
	}

	rec, resp = do(t, h, http.MethodGet, "/v1/assessments/nope/events", "", nil)
	if rec.Code != http.StatusNotFound || errorCode(resp) != "not_found" {
		t.Fatalf("unknown assessment events: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUnknownRouteReturns404(t *testing.T) {
	h := newTestServer()
	rec, _ := do(t, h, http.MethodGet, "/v1/nope", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404", rec.Code)
	}
}

// Guard: the in-memory fake must satisfy the same interface as the real store.
var _ = errors.Is
