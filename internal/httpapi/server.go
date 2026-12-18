// Package httpapi exposes the tax collection service over JSON/HTTP.
//
// It uses only the standard library router (Go 1.22+ method and wildcard
// patterns). Errors are mapped from domain sentinel errors to status codes.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/jhonatan151590/tax-collection-service/internal/domain"
)

// Store is the persistence port required by the HTTP layer.
type Store interface {
	CreateAssessment(ctx context.Context, n domain.NewAssessment) (*domain.Assessment, error)
	GetAssessment(ctx context.Context, id string) (*domain.Assessment, error)
	RegisterPayment(ctx context.Context, assessmentID string, amountCents int64, idempotencyKey string, paidOn time.Time) (*domain.Payment, *domain.Assessment, bool, error)
	StartPlan(ctx context.Context, assessmentID string, installments int, firstDue time.Time) (*domain.Plan, *domain.Assessment, error)
	CancelPlan(ctx context.Context, assessmentID string) (*domain.Assessment, error)
	Overdue(ctx context.Context, asOf time.Time) ([]domain.OverdueItem, error)
	Events(ctx context.Context, assessmentID string) ([]domain.Event, error)
}

// Options configures the HTTP server and request defaults.
type Options struct {
	DefaultAnnualRateBps       int
	DefaultInterestCapRatioBps int
	Now                        func() time.Time
}

// Server wires routes to a Store.
type Server struct {
	store          Store
	now            func() time.Time
	defaultRateBps int
	defaultCapBps  int
	handler        http.Handler
}

// New builds the HTTP handler.
func New(st Store, opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{
		store:          st,
		now:            opts.Now,
		defaultRateBps: opts.DefaultAnnualRateBps,
		defaultCapBps:  opts.DefaultInterestCapRatioBps,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("POST /v1/assessments", s.handleCreateAssessment)
	mux.HandleFunc("GET /v1/assessments/{id}", s.handleGetAssessment)
	mux.HandleFunc("GET /v1/assessments/{id}/events", s.handleEvents)
	mux.HandleFunc("POST /v1/assessments/{id}/payments", s.handleRegisterPayment)
	mux.HandleFunc("POST /v1/assessments/{id}/payment-plan", s.handleStartPlan)
	mux.HandleFunc("DELETE /v1/assessments/{id}/payment-plan", s.handleCancelPlan)
	mux.HandleFunc("GET /v1/reports/overdue", s.handleOverdue)
	// Catch-all: unknown routes answer with the same JSON error shape.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, errorBody{Error: errorDetail{Code: "not_found", Message: "route not found"}})
	})

	s.handler = recoverJSON(logRequests(mux))
	return s
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler { return s.handler }

// ---- handlers ---------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type createAssessmentRequest struct {
	TaxpayerID            string `json:"taxpayer_id"`
	TaxType               string `json:"tax_type"`
	Reference             string `json:"reference"`
	PrincipalCents        int64  `json:"principal_cents"`
	DueDate               string `json:"due_date"`
	AnnualInterestRateBps *int   `json:"annual_interest_rate_bps"`
	InterestCapRatioBps   *int   `json:"interest_cap_ratio_bps"`
}

func (s *Server) handleCreateAssessment(w http.ResponseWriter, r *http.Request) {
	var req createAssessmentRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	due, err := parseDate(req.DueDate, "due_date")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rate := s.defaultRateBps
	if req.AnnualInterestRateBps != nil {
		rate = *req.AnnualInterestRateBps
	}
	capRatio := s.defaultCapBps
	if req.InterestCapRatioBps != nil {
		capRatio = *req.InterestCapRatioBps
	}

	a, err := s.store.CreateAssessment(r.Context(), domain.NewAssessment{
		TaxpayerID:          req.TaxpayerID,
		TaxType:             req.TaxType,
		Reference:           req.Reference,
		PrincipalCents:      req.PrincipalCents,
		DueDate:             due,
		AnnualRateBps:       rate,
		InterestCapRatioBps: capRatio,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.assessmentView(a))
}

func (s *Server) handleGetAssessment(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.GetAssessment(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.assessmentView(a))
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.store.Events(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assessment_id": r.PathValue("id"),
		"events":        events,
	})
}

type paymentRequest struct {
	AmountCents int64  `json:"amount_cents"`
	PaidOn      string `json:"paid_on,omitempty"`
}

type paymentResponse struct {
	Payment    *domain.Payment    `json:"payment"`
	Assessment *domain.Assessment `json:"assessment"`
	Balance    domain.Balance     `json:"balance"`
	Replayed   bool               `json:"replayed"`
}

func (s *Server) handleRegisterPayment(w http.ResponseWriter, r *http.Request) {
	var req paymentRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	paidOn := s.now()
	if req.PaidOn != "" {
		d, err := parseDate(req.PaidOn, "paid_on")
		if err != nil {
			s.fail(w, r, err)
			return
		}
		paidOn = d
	}

	key := r.Header.Get("Idempotency-Key")
	p, a, replayed, err := s.store.RegisterPayment(r.Context(), r.PathValue("id"), req.AmountCents, key, paidOn)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, paymentResponse{
		Payment:    p,
		Assessment: a,
		Balance:    a.BalanceAsOf(paidOn),
		Replayed:   replayed,
	})
}

type startPlanRequest struct {
	Installments int    `json:"installments"`
	FirstDueDate string `json:"first_due_date"`
}

func (s *Server) handleStartPlan(w http.ResponseWriter, r *http.Request) {
	var req startPlanRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	firstDue, err := parseDate(req.FirstDueDate, "first_due_date")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	plan, a, err := s.store.StartPlan(r.Context(), r.PathValue("id"), req.Installments, firstDue)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"plan":       plan,
		"assessment": a,
	})
}

func (s *Server) handleCancelPlan(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.CancelPlan(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.assessmentView(a))
}

func (s *Server) handleOverdue(w http.ResponseWriter, r *http.Request) {
	asOf := domain.DateOnly(s.now())
	items, err := s.store.Overdue(r.Context(), asOf)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"as_of": asOf.Format("2006-01-02"),
		"count": len(items),
		"items": items,
	})
}

// ---- view helpers -----------------------------------------------------------

type assessmentView struct {
	*domain.Assessment
	Balance domain.Balance `json:"balance"`
}

func (s *Server) assessmentView(a *domain.Assessment) assessmentView {
	return assessmentView{Assessment: a, Balance: a.BalanceAsOf(s.now())}
}

// ---- transport helpers ------------------------------------------------------

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := classify(err)
	if status == http.StatusInternalServerError {
		log.Printf("ERROR %s %s: %v", r.Method, r.URL.Path, err)
		msg = "internal server error"
	}
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: msg}})
}

func classify(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, domain.ErrValidation):
		return http.StatusBadRequest, "validation_error", err.Error()
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, "not_found", err.Error()
	case errors.Is(err, domain.ErrInvalidTransition):
		return http.StatusConflict, "invalid_transition", err.Error()
	case errors.Is(err, domain.ErrConflict):
		return http.StatusConflict, "conflict", err.Error()
	case errors.Is(err, domain.ErrOverpayment):
		return http.StatusUnprocessableEntity, "overpayment", err.Error()
	default:
		return http.StatusInternalServerError, "internal_error", "internal server error"
	}
}

// errBadRequest marks malformed JSON payloads.
var errBadRequest = errors.New("malformed request")

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	body := http.MaxBytesReader(w, r.Body, 1<<20)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return &domain.Error{Kind: domain.ErrValidation, Msg: "request body is required"}
		}
		return &domain.Error{Kind: domain.ErrValidation, Msg: "invalid JSON body: " + err.Error()}
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return &domain.Error{Kind: domain.ErrValidation, Msg: "request body must contain a single JSON object"}
	}
	return nil
}

func parseDate(value, field string) (time.Time, error) {
	if value == "" {
		return time.Time{}, &domain.Error{Kind: domain.ErrValidation, Msg: field + " is required (YYYY-MM-DD)"}
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, &domain.Error{Kind: domain.ErrValidation, Msg: field + " must use YYYY-MM-DD format"}
	}
	return t, nil
}

// ---- middleware -------------------------------------------------------------

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s -> %d (%s)", r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

func recoverJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				writeJSON(w, http.StatusInternalServerError, errorBody{Error: errorDetail{Code: "internal_error", Message: "internal server error"}})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
