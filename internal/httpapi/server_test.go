package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/ledger"
)

func fixedClock(start time.Time) func() time.Time {
	var mu sync.Mutex
	t := start
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t = t.Add(time.Minute)
		return t
	}
}

func newTestServer(t *testing.T) (*Server, *ledger.Engine) {
	t.Helper()
	eng, err := ledger.Open(context.Background(), ledger.NewMemoryJournal(), ledger.Options{
		Clock: fixedClock(time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(eng, Options{MaxBodyBytes: 4 << 10, MaxStatementBytes: 4 << 10}), eng
}

type result struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func do(t *testing.T, h http.Handler, method, path, body string, hdr map[string]string) result {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := result{status: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &res.body); err != nil {
			t.Fatalf("%s %s: response is not JSON: %q", method, path, rec.Body.String())
		}
	}
	return res
}

func errCode(r result) string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func seed(t *testing.T, h http.Handler) {
	t.Helper()
	for _, a := range []string{
		`{"id":"mint","currency":"USD","allow_negative":true}`,
		`{"id":"alice","currency":"USD"}`,
		`{"id":"bob","currency":"USD"}`,
	} {
		if r := do(t, h, "POST", "/v1/accounts", a, nil); r.status != http.StatusCreated {
			t.Fatalf("create %s: %d %s", a, r.status, r.raw)
		}
	}
	r := do(t, h, "POST", "/v1/transactions",
		`{"reference":"seed","postings":[{"account":"mint","amount":-10000},{"account":"alice","amount":10000}]}`,
		map[string]string{IdempotencyKeyHeader: "seed"})
	if r.status != http.StatusCreated {
		t.Fatalf("seed transfer: %d %s", r.status, r.raw)
	}
}

func TestAccountLifecycle(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)

	r := do(t, s, "POST", "/v1/accounts", `{"id":"acc-1","currency":"KES"}`, map[string]string{"Content-Type": "application/json"})
	if r.status != http.StatusCreated || r.header.Get("Location") != "/v1/accounts/acc-1" {
		t.Fatalf("create: %d %v", r.status, r.header)
	}
	if r.body["balance_display"] != "0.00" || r.body["currency"] != "KES" {
		t.Fatalf("body = %v", r.body)
	}
	if r := do(t, s, "POST", "/v1/accounts", `{"id":"acc-1","currency":"KES"}`, nil); r.status != http.StatusOK {
		t.Fatalf("identical re-create: %d", r.status)
	}
	if r := do(t, s, "POST", "/v1/accounts", `{"id":"acc-1","currency":"USD"}`, nil); r.status != http.StatusConflict || errCode(r) != "already_exists" {
		t.Fatalf("conflicting create: %d %s", r.status, r.raw)
	}
	if r := do(t, s, "GET", "/v1/accounts/acc-1", "", nil); r.status != http.StatusOK || r.body["id"] != "acc-1" {
		t.Fatalf("get: %d %s", r.status, r.raw)
	}
	if r := do(t, s, "GET", "/v1/accounts/missing", "", nil); r.status != http.StatusNotFound {
		t.Fatalf("missing: %d", r.status)
	}
}

func TestPostTransactionAndIdempotency(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	seed(t, s)
	body := `{"reference":"INV-7","postings":[{"account":"alice","amount":-2500},{"account":"bob","amount":2500}]}`
	hdr := map[string]string{IdempotencyKeyHeader: "pay-7"}

	first := do(t, s, "POST", "/v1/transactions", body, hdr)
	if first.status != http.StatusCreated || first.header.Get(ReplayedHeader) != "" {
		t.Fatalf("first: %d %s", first.status, first.raw)
	}
	retry := do(t, s, "POST", "/v1/transactions", body, hdr)
	if retry.status != http.StatusOK || retry.header.Get(ReplayedHeader) != "true" || retry.body["id"] != first.body["id"] {
		t.Fatalf("retry: %d %v %s", retry.status, retry.header, retry.raw)
	}
	changed := strings.Replace(body, "2500", "2600", 2)
	if r := do(t, s, "POST", "/v1/transactions", changed, hdr); r.status != http.StatusConflict || errCode(r) != "idempotency_conflict" {
		t.Fatalf("changed body: %d %s", r.status, r.raw)
	}

	bob := do(t, s, "GET", "/v1/accounts/bob", "", nil)
	if bob.body["balance_display"] != "25.00" {
		t.Fatalf("bob = %v", bob.body)
	}
	id, _ := first.body["id"].(string)
	if r := do(t, s, "GET", "/v1/transactions/"+id, "", nil); r.status != http.StatusOK || r.body["reference"] != "INV-7" {
		t.Fatalf("get tx: %d %s", r.status, r.raw)
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	seed(t, s)
	key := map[string]string{IdempotencyKeyHeader: "k"}

	tests := []struct {
		name, method, path, body string
		hdr                      map[string]string
		status                   int
		code, field              string
	}{
		{"missing key", "POST", "/v1/transactions", `{}`, nil, 400, "bad_request", IdempotencyKeyHeader},
		{"malformed json", "POST", "/v1/transactions", `{"postings":`, key, 400, "bad_request", ""},
		{"unknown field", "POST", "/v1/transactions", `{"postings":[],"extra":1}`, key, 400, "bad_request", ""},
		{"trailing data", "POST", "/v1/accounts", `{"id":"x","currency":"USD"} {}`, nil, 400, "bad_request", ""},
		{"wrong content type", "POST", "/v1/accounts", `{}`, map[string]string{"Content-Type": "text/plain"}, 400, "bad_request", "Content-Type"},
		{"validation", "POST", "/v1/transactions", `{"postings":[{"account":"alice","amount":-1}]}`, key, 400, "invalid_argument", "postings"},
		{"bad currency", "POST", "/v1/accounts", `{"id":"x","currency":"XYZ"}`, nil, 400, "invalid_argument", "currency"},
		{"unbalanced", "POST", "/v1/transactions", `{"postings":[{"account":"alice","amount":-1},{"account":"bob","amount":2}]}`, key, 422, "unbalanced", ""},
		{"insufficient", "POST", "/v1/transactions", `{"postings":[{"account":"bob","amount":-1},{"account":"alice","amount":1}]}`, key, 422, "insufficient_funds", "bob"},
		{"unknown account", "POST", "/v1/transactions", `{"postings":[{"account":"zed","amount":-1},{"account":"alice","amount":1}]}`, key, 404, "not_found", ""},
		{"amount overflow", "POST", "/v1/transactions", `{"postings":[{"account":"alice","amount":99999999999999999999},{"account":"bob","amount":1}]}`, key, 400, "bad_request", ""},
		{"body too large", "POST", "/v1/accounts", `{"id":"` + strings.Repeat("a", 5000) + `"}`, nil, 413, "body_too_large", ""},
		{"bad cursor", "GET", "/v1/accounts/alice/transactions?after=-1", "", nil, 400, "bad_request", "after"},
		{"unknown tx", "GET", "/v1/transactions/tx_999999999999", "", nil, 404, "not_found", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := do(t, s, tt.method, tt.path, tt.body, tt.hdr)
			if r.status != tt.status || errCode(r) != tt.code {
				t.Fatalf("got %d %q, want %d %q: %s", r.status, errCode(r), tt.status, tt.code, r.raw)
			}
			if tt.field != "" {
				e := r.body["error"].(map[string]any)
				if e["field"] != tt.field {
					t.Fatalf("field = %v, want %q", e["field"], tt.field)
				}
			}
		})
	}
}

func TestMethodNotAllowedAndNotFound(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	req := httptest.NewRequest("DELETE", "/v1/accounts/x", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "/nope", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /nope = %d", rec.Code)
	}
}

func TestHistoryPagination(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	seed(t, s)
	for i := range 5 {
		r := do(t, s, "POST", "/v1/transactions",
			`{"postings":[{"account":"alice","amount":-1},{"account":"bob","amount":1}]}`,
			map[string]string{IdempotencyKeyHeader: "h" + string(rune('a'+i))})
		if r.status != http.StatusCreated {
			t.Fatal(r.raw)
		}
	}
	r := do(t, s, "GET", "/v1/accounts/bob/transactions?limit=3", "", nil)
	txs := r.body["transactions"].([]any)
	if len(txs) != 3 || r.body["next_after"] == nil {
		t.Fatalf("page 1: %s", r.raw)
	}
	next := int(r.body["next_after"].(float64))
	r = do(t, s, "GET", "/v1/accounts/bob/transactions?limit=3&after="+itoa(next), "", nil)
	if txs := r.body["transactions"].([]any); len(txs) != 2 || r.body["next_after"] != nil {
		t.Fatalf("page 2: %s", r.raw)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestReconcileEndpoint(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	seed(t, s)
	// The test clock starts 2026-03-01 09:00 and advances a minute per write.
	for _, b := range []struct{ key, body string }{
		{"r1", `{"reference":"INV-1","postings":[{"account":"alice","amount":-1250},{"account":"bob","amount":1250}]}`},
		{"r2", `{"reference":"","postings":[{"account":"alice","amount":-300},{"account":"bob","amount":300}]}`},
	} {
		if r := do(t, s, "POST", "/v1/transactions", b.body, map[string]string{IdempotencyKeyHeader: b.key}); r.status != 201 {
			t.Fatal(r.raw)
		}
	}
	csv := "external_id,date,amount,reference\n" +
		"bank-1,2026-03-01,12.50,INV-1\n" +
		"bank-2,2026-03-02,3.00,\n"
	r := do(t, s, "POST", "/v1/accounts/bob/reconcile", csv, map[string]string{"Content-Type": "text/csv"})
	if r.status != http.StatusOK || r.body["balanced"] != true || r.body["difference_display"] != "0.00" {
		t.Fatalf("reconcile: %d %s", r.status, r.raw)
	}
	if got := len(r.body["matched"].([]any)); got != 2 {
		t.Fatalf("matched %d", got)
	}

	bad := "external_id,date,amount,reference\nbank-1,2026-03-01,12.505,INV-1\n"
	r = do(t, s, "POST", "/v1/accounts/bob/reconcile", bad, nil)
	if r.status != 400 || errCode(r) != "invalid_statement" || r.body["error"].(map[string]any)["line"] != float64(2) {
		t.Fatalf("bad csv: %d %s", r.status, r.raw)
	}
	if r := do(t, s, "POST", "/v1/accounts/bob/reconcile", csv, map[string]string{"Content-Type": "application/json"}); r.status != http.StatusUnsupportedMediaType {
		t.Fatalf("content type: %d", r.status)
	}
	if r := do(t, s, "POST", "/v1/accounts/bob/reconcile?window_days=x", csv, nil); r.status != 400 {
		t.Fatalf("window: %d", r.status)
	}
	if r := do(t, s, "POST", "/v1/accounts/bob/reconcile?from=2026-03-05&to=2026-03-01", csv, nil); r.status != 400 {
		t.Fatalf("inverted range: %d", r.status)
	}
	var big strings.Builder
	big.WriteString("external_id,date,amount,reference\n")
	for i := range 400 {
		fmt.Fprintf(&big, "x%d,2026-03-01,1.00,\n", i)
	}
	if r := do(t, s, "POST", "/v1/accounts/bob/reconcile", big.String(), nil); r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized statement: %d %s", r.status, r.raw)
	}
}

func TestReadyzReflectsEngineHealth(t *testing.T) {
	t.Parallel()
	j := &failingJournal{MemoryJournal: ledger.NewMemoryJournal()}
	eng, err := ledger.Open(context.Background(), j, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(eng, Options{})
	if r := do(t, s, "GET", "/readyz", "", nil); r.status != 200 {
		t.Fatalf("readyz healthy: %d", r.status)
	}
	j.fail = true
	if r := do(t, s, "POST", "/v1/accounts", `{"id":"a","currency":"USD"}`, nil); r.status != 503 || errCode(r) != "unavailable" {
		t.Fatalf("write on failing disk: %d %s", r.status, r.raw)
	}
	if strings.Contains(do(t, s, "GET", "/readyz", "", nil).raw, "disk on fire") {
		t.Fatal("internal error text leaked to client")
	}
	if r := do(t, s, "GET", "/readyz", "", nil); r.status != 503 {
		t.Fatalf("readyz after failure: %d", r.status)
	}
	if r := do(t, s, "GET", "/healthz", "", nil); r.status != 200 {
		t.Fatalf("healthz must stay up for liveness: %d", r.status)
	}
}

type failingJournal struct {
	*ledger.MemoryJournal
	fail bool
}

func (f *failingJournal) Append(ctx context.Context, p []byte) error {
	if f.fail {
		return errors.New("disk on fire")
	}
	return f.MemoryJournal.Append(ctx, p)
}

func TestRequestIDPropagation(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t)
	r := do(t, s, "GET", "/healthz", "", map[string]string{RequestIDHeader: "abc-123"})
	if r.header.Get(RequestIDHeader) != "abc-123" {
		t.Fatalf("client ID not echoed: %v", r.header)
	}
	r = do(t, s, "GET", "/healthz", "", map[string]string{RequestIDHeader: "bad id with spaces"})
	if got := r.header.Get(RequestIDHeader); got == "" || strings.Contains(got, " ") {
		t.Fatalf("invalid client ID not replaced: %q", got)
	}
}

func TestPanicIsRecovered(t *testing.T) {
	t.Parallel()
	h := withAccessLog(discardLogger(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	b, _ := io.ReadAll(rec.Body)
	if strings.Contains(string(b), "boom") {
		t.Fatal("panic value leaked to client")
	}
}

func TestRequestTimeoutPropagatesToEngine(t *testing.T) {
	t.Parallel()
	j := &slowJournal{MemoryJournal: ledger.NewMemoryJournal()}
	eng, err := ledger.Open(context.Background(), j, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(eng, Options{RequestTimeout: 20 * time.Millisecond})
	r := do(t, s, "POST", "/v1/accounts", `{"id":"a","currency":"USD"}`, nil)
	if r.status != http.StatusGatewayTimeout || errCode(r) != "timeout" {
		t.Fatalf("got %d %s", r.status, r.raw)
	}
	if err := eng.Healthy(); err != nil {
		t.Fatalf("timeout must not fail the engine: %v", err)
	}
}

// slowJournal waits for the context to expire, then reports nothing written.
type slowJournal struct{ *ledger.MemoryJournal }

func (s *slowJournal) Append(ctx context.Context, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}
