package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/cwanjiru-dev/ledgerd/internal/ledger"
	"github.com/cwanjiru-dev/ledgerd/internal/money"
	"github.com/cwanjiru-dev/ledgerd/internal/reconcile"
)

// problem is the JSON error body: {"error": {...}}.
type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
	Line    int    `json:"line,omitempty"`
}

// badRequestError marks client errors detected in this package
// (malformed JSON, bad query parameters, missing headers).
type badRequestError struct {
	field string
	err   error
}

func (e *badRequestError) Error() string { return e.err.Error() }
func (e *badRequestError) Unwrap() error { return e.err }

func badRequest(field string, err error) error { return &badRequestError{field: field, err: err} }

// classify maps an error to an HTTP status and public problem. Internal
// error text is never exposed for 5xx responses.
func classify(err error) (int, problem) {
	var (
		mbe *http.MaxBytesError
		ve  *ledger.ValidationError
		ife *ledger.InsufficientFundsError
		pe  *reconcile.ParseError
		bre *badRequestError
	)
	switch {
	case errors.As(err, &mbe):
		return http.StatusRequestEntityTooLarge, problem{Code: "body_too_large", Message: "request body too large"}
	case errors.As(err, &bre):
		return http.StatusBadRequest, problem{Code: "bad_request", Message: bre.Error(), Field: bre.field}
	case errors.As(err, &ve):
		return http.StatusBadRequest, problem{Code: "invalid_argument", Message: ve.Reason, Field: ve.Field}
	case errors.As(err, &pe):
		return http.StatusBadRequest, problem{Code: "invalid_statement", Message: pe.Error(), Field: pe.Column, Line: pe.Line}
	case errors.As(err, &ife):
		return http.StatusUnprocessableEntity, problem{Code: "insufficient_funds", Message: ife.Error(), Field: string(ife.Account)}
	case errors.Is(err, ledger.ErrUnbalanced):
		return http.StatusUnprocessableEntity, problem{Code: "unbalanced", Message: err.Error()}
	case errors.Is(err, ledger.ErrNotFound):
		return http.StatusNotFound, problem{Code: "not_found", Message: err.Error()}
	case errors.Is(err, ledger.ErrAccountExists):
		return http.StatusConflict, problem{Code: "already_exists", Message: err.Error()}
	case errors.Is(err, ledger.ErrIdempotencyConflict):
		return http.StatusConflict, problem{Code: "idempotency_conflict", Message: err.Error()}
	case errors.Is(err, ledger.ErrInvalid), errors.Is(err, reconcile.ErrInvalid):
		return http.StatusBadRequest, problem{Code: "invalid_argument", Message: err.Error()}
	case errors.Is(err, money.ErrOverflow):
		return http.StatusUnprocessableEntity, problem{Code: "overflow", Message: "amount out of range"}
	case errors.Is(err, ledger.ErrUnavailable):
		return http.StatusServiceUnavailable, problem{Code: "unavailable", Message: "ledger is not accepting writes"}
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, problem{Code: "timeout", Message: "request timed out"}
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, problem{Code: "canceled", Message: "request canceled"}
	default:
		return http.StatusInternalServerError, problem{Code: "internal", Message: "internal error"}
	}
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, p := classify(err)
	level := slog.LevelDebug
	if status >= 500 {
		level = slog.LevelError
	}
	s.log.Log(r.Context(), level, "request failed",
		"request_id", RequestID(r.Context()), "status", status, "code", p.Code, "err", err)
	writeProblem(w, status, p)
}

func writeProblem(w http.ResponseWriter, status int, p problem) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error problem `json:"error"`
	}{p})
}
