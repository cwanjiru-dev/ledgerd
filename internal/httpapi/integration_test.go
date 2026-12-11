package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/ledger"
	"github.com/cwanjiru-dev/ledgerd/internal/testutil"
	"github.com/cwanjiru-dev/ledgerd/internal/wal"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// liveServer is a WAL-backed ledger behind a real HTTP listener.
type liveServer struct {
	t      *testing.T
	log    *wal.Log
	srv    *httptest.Server
	client *http.Client
}

func startLive(t *testing.T, path string) *liveServer {
	t.Helper()
	log, err := wal.Open(path, wal.Options{Sync: wal.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ledger.Open(context.Background(), log, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, Options{Logger: discardLogger(), RequestTimeout: 5 * time.Second}))
	return &liveServer{t: t, log: log, srv: srv, client: srv.Client()}
}

func (l *liveServer) stop() {
	l.client.CloseIdleConnections()
	l.srv.Close()
	if err := l.log.Close(); err != nil {
		l.t.Fatalf("closing WAL: %v", err)
	}
}

func (l *liveServer) call(method, path, body string, hdr map[string]string) (int, http.Header, map[string]any) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, l.srv.URL+path, bytes.NewBufferString(body))
	if err != nil {
		l.t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		l.t.Errorf("%s %s: %v", method, path, err)
		return 0, nil, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		l.t.Errorf("%s %s: decode: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, out
}

// TestRestartPreservesStateOverHTTP exercises the full stack: HTTP ->
// engine -> WAL file, then a cold restart from the same file.
func TestRestartPreservesStateOverHTTP(t *testing.T) {
	testutil.CheckGoroutineLeaks(t)
	path := filepath.Join(t.TempDir(), "ledger.wal")

	a := startLive(t, path)
	for _, acct := range []string{
		`{"id":"settlement","currency":"KES","allow_negative":true}`,
		`{"id":"merchant-42","currency":"KES"}`,
	} {
		if code, _, body := a.call("POST", "/v1/accounts", acct, nil); code != 201 {
			t.Fatalf("create: %d %v", code, body)
		}
	}
	for i := range 20 {
		code, _, body := a.call("POST", "/v1/transactions",
			fmt.Sprintf(`{"reference":"M-%d","postings":[{"account":"settlement","amount":-%d},{"account":"merchant-42","amount":%d}]}`, i, 100+i, 100+i),
			map[string]string{IdempotencyKeyHeader: fmt.Sprintf("settle-%d", i)})
		if code != 201 {
			t.Fatalf("post %d: %d %v", i, code, body)
		}
	}
	_, _, before := a.call("GET", "/v1/accounts/merchant-42", "", nil)
	a.stop()

	b := startLive(t, path)
	defer b.stop()
	_, _, after := b.call("GET", "/v1/accounts/merchant-42", "", nil)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("state changed across restart:\nbefore %v\nafter  %v", before, after)
	}
	if after["balance_display"] != "21.90" { // sum(100..119) = 2190 cents
		t.Fatalf("balance = %v", after["balance_display"])
	}
	// A client retrying a request it sent before the restart must not double-post.
	code, hdr, _ := b.call("POST", "/v1/transactions",
		`{"reference":"M-0","postings":[{"account":"settlement","amount":-100},{"account":"merchant-42","amount":100}]}`,
		map[string]string{IdempotencyKeyHeader: "settle-0"})
	if code != 200 || hdr.Get(ReplayedHeader) != "true" {
		t.Fatalf("retry after restart: %d %v", code, hdr)
	}
}

// TestConcurrentClientsSameKey races many HTTP clients on one idempotency
// key; exactly one may get 201 and all must see the same transaction.
func TestConcurrentClientsSameKey(t *testing.T) {
	testutil.CheckGoroutineLeaks(t)
	l := startLive(t, filepath.Join(t.TempDir(), "ledger.wal"))
	defer l.stop()
	l.call("POST", "/v1/accounts", `{"id":"m","currency":"USD","allow_negative":true}`, nil)
	l.call("POST", "/v1/accounts", `{"id":"a","currency":"USD"}`, nil)

	const clients = 24
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		ids     = map[any]bool{}
	)
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, body := l.call("POST", "/v1/transactions",
				`{"postings":[{"account":"m","amount":-5},{"account":"a","amount":5}]}`,
				map[string]string{IdempotencyKeyHeader: "race"})
			mu.Lock()
			defer mu.Unlock()
			if code == 201 {
				created++
			}
			ids[body["id"]] = true
		}()
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 {
		t.Fatalf("created=%d distinct ids=%v", created, ids)
	}
	if _, _, a := l.call("GET", "/v1/accounts/a", "", nil); a["balance"] != float64(5) {
		t.Fatalf("balance = %v", a["balance"])
	}
}
