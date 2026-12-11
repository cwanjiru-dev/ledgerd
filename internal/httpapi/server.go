// Package httpapi exposes the ledger over a JSON HTTP API.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/ledger"
	"github.com/cwanjiru-dev/ledgerd/internal/money"
	"github.com/cwanjiru-dev/ledgerd/internal/reconcile"
)

// IdempotencyKeyHeader is required on POST /v1/transactions.
const IdempotencyKeyHeader = "Idempotency-Key"

// ReplayedHeader is set to "true" when a response replays an earlier
// transaction for the same idempotency key.
const ReplayedHeader = "Idempotent-Replayed"

// Options configures the API handler.
type Options struct {
	Logger *slog.Logger
	// MaxBodyBytes caps JSON request bodies. Default 1 MiB.
	MaxBodyBytes int64
	// MaxStatementBytes caps reconciliation CSV uploads. Default 16 MiB.
	MaxStatementBytes int64
	// RequestTimeout bounds each request's context. Zero disables it.
	RequestTimeout time.Duration
}

// Server serves the ledger API.
type Server struct {
	eng     *ledger.Engine
	log     *slog.Logger
	maxBody int64
	maxStmt int64
	timeout time.Duration
	mux     *http.ServeMux
	handler http.Handler
}

const dateLayout = "2006-01-02"

// New returns a Server backed by eng.
func New(eng *ledger.Engine, opts Options) *Server {
	s := &Server{
		eng:     eng,
		log:     opts.Logger,
		maxBody: opts.MaxBodyBytes,
		maxStmt: opts.MaxStatementBytes,
		timeout: opts.RequestTimeout,
		mux:     http.NewServeMux(),
	}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.maxBody <= 0 {
		s.maxBody = 1 << 20
	}
	if s.maxStmt <= 0 {
		s.maxStmt = 16 << 20
	}

	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("POST /v1/accounts", s.handleCreateAccount)
	s.mux.HandleFunc("GET /v1/accounts/{id}", s.handleGetAccount)
	s.mux.HandleFunc("GET /v1/accounts/{id}/transactions", s.handleAccountHistory)
	s.mux.HandleFunc("POST /v1/accounts/{id}/reconcile", s.handleReconcile)
	s.mux.HandleFunc("POST /v1/transactions", s.handlePostTransaction)
	s.mux.HandleFunc("GET /v1/transactions/{id}", s.handleGetTransaction)

	s.handler = withRequestID(withAccessLog(s.log, withTimeout(s.timeout, s.mux)))
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// accountResponse adds a formatted balance to the account view.
type accountResponse struct {
	ledger.AccountView
	BalanceDisplay string `json:"balance_display"`
}

func viewResponse(v ledger.AccountView) accountResponse {
	return accountResponse{AccountView: v, BalanceDisplay: money.Format(v.Balance, v.Currency)}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := s.eng.Healthy(); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Status string `json:"status"`
		ledger.Stats
	}{"ready", s.eng.Stats()})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var spec ledger.AccountSpec
	if err := s.decodeJSON(w, r, &spec); err != nil {
		s.writeError(w, r, err)
		return
	}
	_, created, err := s.eng.CreateAccount(r.Context(), spec)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	view, err := s.eng.Account(spec.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/v1/accounts/"+string(spec.ID))
	}
	writeJSON(w, status, viewResponse(view))
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	view, err := s.eng.Account(ledger.AccountID(r.PathValue("id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewResponse(view))
}

func (s *Server) handleAccountHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, err := uintParam(q.Get("after"), "after")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	limit, err := uintParam(q.Get("limit"), "limit")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	page, err := s.eng.History(ledger.AccountID(r.PathValue("id")), after, int(min(limit, 1<<20)))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

type postTransactionBody struct {
	Reference string           `json:"reference"`
	Memo      string           `json:"memo"`
	Postings  []ledger.Posting `json:"postings"`
}

func (s *Server) handlePostTransaction(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get(IdempotencyKeyHeader)
	if key == "" {
		s.writeError(w, r, badRequest(IdempotencyKeyHeader, fmt.Errorf("%s header is required", IdempotencyKeyHeader)))
		return
	}
	var body postTransactionBody
	if err := s.decodeJSON(w, r, &body); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.eng.Post(r.Context(), ledger.TransactionRequest{
		IdempotencyKey: key,
		Reference:      body.Reference,
		Memo:           body.Memo,
		Postings:       body.Postings,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
		w.Header().Set(ReplayedHeader, "true")
	}
	w.Header().Set("Location", "/v1/transactions/"+res.Transaction.ID)
	writeJSON(w, status, res.Transaction)
}

func (s *Server) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	tx, err := s.eng.Transaction(r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tx)
}

type reconcileResponse struct {
	Account  ledger.AccountID `json:"account"`
	Currency money.Currency   `json:"currency"`
	From     string           `json:"from,omitempty"`
	To       string           `json:"to,omitempty"`
	Balanced bool             `json:"balanced"`
	reconcile.Report
	DifferenceDisplay string `json:"difference_display"`
}

// handleReconcile accepts a CSV statement and reconciles it against the
// account's ledger entries. Without explicit from/to (inclusive calendar
// dates), the ledger side is limited to the statement's date range padded
// by the matching window, so older history is not reported as unmatched.
func (s *Server) handleReconcile(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || (mt != "text/csv" && mt != "text/plain") {
			writeProblem(w, http.StatusUnsupportedMediaType, problem{Code: "unsupported_media_type", Message: "statement must be text/csv"})
			return
		}
	}
	id := ledger.AccountID(r.PathValue("id"))
	view, err := s.eng.Account(id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	q := r.URL.Query()
	window := reconcile.DefaultWindowDays
	if v := q.Get("window_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 366 {
			s.writeError(w, r, badRequest("window_days", errors.New("window_days must be an integer in [0, 366]")))
			return
		}
		window = n
	}
	from, err := dateParam(q.Get("from"), "from")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	to, err := dateParam(q.Get("to"), "to")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !to.IsZero() {
		to = to.AddDate(0, 0, 1) // inclusive date -> exclusive instant
	}
	if !from.IsZero() && !to.IsZero() && !from.Before(to) {
		s.writeError(w, r, badRequest("to", errors.New("to must not be before from")))
		return
	}

	lines, err := reconcile.ParseCSV(http.MaxBytesReader(w, r.Body, s.maxStmt), view.Currency)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(lines) > 0 {
		lo, hi := lines[0].Date, lines[0].Date
		for _, l := range lines[1:] {
			if l.Date.Before(lo) {
				lo = l.Date
			}
			if l.Date.After(hi) {
				hi = l.Date
			}
		}
		if from.IsZero() {
			from = lo.AddDate(0, 0, -window)
		}
		if to.IsZero() {
			to = hi.AddDate(0, 0, window+1)
		}
	}

	entries, err := s.eng.Entries(id, from, to)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ledgerSide := make([]reconcile.LedgerEntry, len(entries))
	for i, e := range entries {
		ledgerSide[i] = reconcile.LedgerEntry{TxID: e.TxID, Seq: e.Seq, PostedAt: e.PostedAt, Amount: e.Amount, Reference: e.Reference}
	}
	opts := reconcile.Options{WindowDays: window}
	if window == 0 {
		opts.WindowDays = -1 // explicit 0 disables date matching
	}
	report, err := reconcile.Reconcile(r.Context(), lines, ledgerSide, opts)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp := reconcileResponse{
		Account:           id,
		Currency:          view.Currency,
		Balanced:          report.Balanced(),
		Report:            report,
		DifferenceDisplay: money.Format(report.Difference, view.Currency),
	}
	if !from.IsZero() {
		resp.From = from.Format(dateLayout)
	}
	if !to.IsZero() {
		resp.To = to.AddDate(0, 0, -1).Format(dateLayout)
	}
	writeJSON(w, http.StatusOK, resp)
}

// decodeJSON strictly decodes exactly one JSON object from the body.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
			return badRequest("Content-Type", errors.New("content type must be application/json"))
		}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return err
		}
		return badRequest("", fmt.Errorf("invalid JSON body: %w", err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return badRequest("", errors.New("invalid JSON body: unexpected data after object"))
	}
	return nil
}

func dateParam(v, name string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(dateLayout, v)
	if err != nil {
		return time.Time{}, badRequest(name, fmt.Errorf("%s must be YYYY-MM-DD", name))
	}
	return t, nil
}

func uintParam(v, name string) (uint64, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, badRequest(name, fmt.Errorf("%s must be a non-negative integer", name))
	}
	return n, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
