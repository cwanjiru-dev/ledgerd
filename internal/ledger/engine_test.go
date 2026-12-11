package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
	"github.com/cwanjiru-dev/ledgerd/internal/wal"
)

// stepClock returns a deterministic clock that advances one second per call.
func stepClock() func() time.Time {
	var mu sync.Mutex
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t = t.Add(time.Second)
		return t
	}
}

func newEngine(t *testing.T, j Journal) *Engine {
	t.Helper()
	e, err := Open(context.Background(), j, Options{Clock: stepClock()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return e
}

func mustAccount(t *testing.T, e *Engine, id string, cur money.Currency, allowNeg bool) {
	t.Helper()
	if _, _, err := e.CreateAccount(context.Background(), AccountSpec{ID: AccountID(id), Currency: cur, AllowNegative: allowNeg}); err != nil {
		t.Fatalf("CreateAccount(%s): %v", id, err)
	}
}

func transfer(key, from, to string, amt money.Amount) TransactionRequest {
	return TransactionRequest{
		IdempotencyKey: key,
		Reference:      "ref-" + key,
		Postings: []Posting{
			{Account: AccountID(from), Amount: -amt},
			{Account: AccountID(to), Amount: amt},
		},
	}
}

func mustPost(t *testing.T, e *Engine, req TransactionRequest) Transaction {
	t.Helper()
	res, err := e.Post(context.Background(), req)
	if err != nil {
		t.Fatalf("Post(%s): %v", req.IdempotencyKey, err)
	}
	return res.Transaction
}

func balance(t *testing.T, e *Engine, id string) money.Amount {
	t.Helper()
	v, err := e.Account(AccountID(id))
	if err != nil {
		t.Fatalf("Account(%s): %v", id, err)
	}
	return v.Balance
}

func fundedEngine(t *testing.T) *Engine {
	t.Helper()
	e := newEngine(t, NewMemoryJournal())
	mustAccount(t, e, "mint", "USD", true)
	mustAccount(t, e, "alice", "USD", false)
	mustAccount(t, e, "bob", "USD", false)
	mustPost(t, e, transfer("fund-alice", "mint", "alice", 10_000))
	return e
}

func TestCreateAccount(t *testing.T) {
	t.Parallel()
	e := newEngine(t, NewMemoryJournal())
	ctx := context.Background()
	spec := AccountSpec{ID: "wallet:1", Currency: "KES"}

	a, created, err := e.CreateAccount(ctx, spec)
	if err != nil || !created {
		t.Fatalf("first create: created=%v err=%v", created, err)
	}
	again, created, err := e.CreateAccount(ctx, spec)
	if err != nil || created || !again.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("identical re-create: created=%v err=%v", created, err)
	}
	_, _, err = e.CreateAccount(ctx, AccountSpec{ID: "wallet:1", Currency: "USD"})
	if !errors.Is(err, ErrAccountExists) {
		t.Fatalf("conflicting create: %v", err)
	}

	for _, bad := range []AccountSpec{
		{ID: "", Currency: "USD"},
		{ID: "has space", Currency: "USD"},
		{ID: "ok", Currency: "ZZZ"},
	} {
		_, _, err := e.CreateAccount(ctx, bad)
		var ve *ValidationError
		if !errors.As(err, &ve) || !errors.Is(err, ErrInvalid) {
			t.Errorf("CreateAccount(%+v) = %v, want ValidationError", bad, err)
		}
	}
}

func TestPostMovesMoney(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	tx := mustPost(t, e, transfer("t1", "alice", "bob", 2_500))

	if tx.ID != "tx_000000000002" || tx.Seq != 2 {
		t.Fatalf("unexpected tx identity %s/%d", tx.ID, tx.Seq)
	}
	if got := balance(t, e, "alice"); got != 7_500 {
		t.Errorf("alice = %d", got)
	}
	if got := balance(t, e, "bob"); got != 2_500 {
		t.Errorf("bob = %d", got)
	}
	if got := balance(t, e, "mint"); got != -10_000 {
		t.Errorf("mint = %d", got)
	}
	got, err := e.Transaction(tx.ID)
	if err != nil || !reflect.DeepEqual(got, tx) {
		t.Fatalf("Transaction(%s) = %+v, %v", tx.ID, got, err)
	}
}

func TestPostRejections(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	mustAccount(t, e, "eur", "EUR", true)

	tests := []struct {
		name  string
		req   TransactionRequest
		want  error
		field string
	}{
		{"missing key", transfer("", "alice", "bob", 1), ErrInvalid, "idempotency_key"},
		{"key with space", transfer("a b", "alice", "bob", 1), ErrInvalid, "idempotency_key"},
		{"single posting", TransactionRequest{IdempotencyKey: "k", Postings: []Posting{{"alice", 1}}}, ErrInvalid, "postings"},
		{"zero amount", TransactionRequest{IdempotencyKey: "k", Postings: []Posting{{"alice", 0}, {"bob", 0}}}, ErrInvalid, "postings[0].amount"},
		{"unknown account", transfer("k", "alice", "carol", 1), ErrNotFound, ""},
		{"unbalanced", TransactionRequest{IdempotencyKey: "k", Postings: []Posting{{"alice", -5}, {"bob", 4}}}, ErrUnbalanced, ""},
		{"cross currency", transfer("k", "alice", "eur", 1), ErrUnbalanced, ""},
		{"insufficient", transfer("k", "bob", "alice", 1), ErrInsufficientFunds, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.Post(context.Background(), tt.req)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.field != "" {
				var ve *ValidationError
				if !errors.As(err, &ve) || ve.Field != tt.field {
					t.Fatalf("field = %+v, want %q", ve, tt.field)
				}
			}
		})
	}
	if s := e.Stats(); s.Transactions != 1 {
		t.Fatalf("rejected requests changed state: %+v", s)
	}
}

func TestInsufficientFundsDetail(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	_, err := e.Post(context.Background(), transfer("over", "alice", "bob", 10_001))
	var ife *InsufficientFundsError
	if !errors.As(err, &ife) {
		t.Fatalf("err = %v", err)
	}
	if ife.Account != "alice" || ife.Balance != 10_000 || ife.Resulting != -1 {
		t.Fatalf("detail = %+v", ife)
	}
}

func TestSameAccountNettingAndMultiCurrency(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	mustAccount(t, e, "fx-usd", "USD", true)
	mustAccount(t, e, "fx-eur", "EUR", true)
	mustAccount(t, e, "alice-eur", "EUR", false)

	// alice appears twice; the net (-100) is what is checked and recorded.
	mustPost(t, e, TransactionRequest{
		IdempotencyKey: "fx-1",
		Postings: []Posting{
			{"alice", -150}, {"alice", 50}, {"fx-usd", 100},
			{"fx-eur", -90}, {"alice-eur", 90},
		},
	})
	if got := balance(t, e, "alice"); got != 9_900 {
		t.Errorf("alice = %d", got)
	}
	if got := balance(t, e, "alice-eur"); got != 90 {
		t.Errorf("alice-eur = %d", got)
	}
	entries, err := e.Entries("alice", time.Time{}, time.Time{})
	if err != nil || len(entries) != 2 || entries[1].Amount != -100 {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	ctx := context.Background()
	req := transfer("pay-1", "alice", "bob", 300)

	first, err := e.Post(ctx, req)
	if err != nil || first.Replayed {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := e.Post(ctx, req)
	if err != nil || !second.Replayed || second.Transaction.ID != first.Transaction.ID {
		t.Fatalf("retry: %+v %v", second, err)
	}
	if got := balance(t, e, "bob"); got != 300 {
		t.Fatalf("retry moved money twice: bob = %d", got)
	}

	changed := transfer("pay-1", "alice", "bob", 301)
	if _, err := e.Post(ctx, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed body: %v", err)
	}
}

func TestReturnedValuesAreCopies(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	tx := mustPost(t, e, transfer("t", "alice", "bob", 1))
	tx.Postings[0].Amount = 1 << 40
	again, _ := e.Transaction(tx.ID)
	if again.Postings[0].Amount != -1 {
		t.Fatal("caller mutation leaked into engine state")
	}
}

func TestHistoryPaging(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	for i := range 25 {
		mustPost(t, e, transfer(fmt.Sprintf("h%d", i), "alice", "bob", 1))
	}
	var seqs []uint64
	after := uint64(0)
	pages := 0
	for {
		p, err := e.History("bob", after, 10)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, tx := range p.Transactions {
			seqs = append(seqs, tx.Seq)
		}
		if p.NextAfter == 0 {
			break
		}
		after = p.NextAfter
	}
	if pages != 3 || len(seqs) != 25 || seqs[0] != 2 || seqs[24] != 26 {
		t.Fatalf("pages=%d seqs=%v", pages, seqs)
	}
	if _, err := e.History("nobody", 0, 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
}

func TestTransactionLookupRejectsNonCanonicalIDs(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	for _, id := range []string{"tx_1", "tx_000000000000", "tx_+00000000001", "1", "tx_000000000002"} {
		if _, err := e.Transaction(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Transaction(%q) err = %v, want ErrNotFound", id, err)
		}
	}
}

func TestClockGoingBackwardsKeepsTimestampsMonotonic(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	times := []time.Time{base, base.Add(time.Hour), base.Add(-time.Hour), base.Add(2 * time.Hour)}
	i := 0
	e, err := Open(context.Background(), NewMemoryJournal(), Options{Clock: func() time.Time {
		t := times[min(i, len(times)-1)]
		i++
		return t
	}})
	if err != nil {
		t.Fatal(err)
	}
	mustAccount(t, e, "m", "USD", true)
	mustAccount(t, e, "a", "USD", false)
	t1 := mustPost(t, e, transfer("1", "m", "a", 1))
	t2 := mustPost(t, e, transfer("2", "m", "a", 1))
	if t2.PostedAt.Before(t1.PostedAt) {
		t.Fatalf("timestamps went backwards: %v then %v", t1.PostedAt, t2.PostedAt)
	}
}

// snapshot captures all observable state for determinism comparisons.
func snapshot(t *testing.T, e *Engine, ids ...string) map[string]any {
	t.Helper()
	out := map[string]any{"stats": e.Stats()}
	for _, id := range ids {
		v, err := e.Account(AccountID(id))
		if err != nil {
			t.Fatal(err)
		}
		h, _ := e.History(AccountID(id), 0, maxPageLimit)
		out[id] = v
		out[id+"/history"] = h
	}
	return out
}

func TestReplayReproducesStateExactly(t *testing.T) {
	t.Parallel()
	j := NewMemoryJournal()
	e := newEngine(t, j)
	mustAccount(t, e, "mint", "USD", true)
	mustAccount(t, e, "alice", "USD", false)
	mustAccount(t, e, "bob", "USD", false)
	mustPost(t, e, transfer("f", "mint", "alice", 1000))
	mustPost(t, e, transfer("p", "alice", "bob", 400))
	_, _ = e.Post(context.Background(), transfer("x", "bob", "alice", 9999)) // rejected, not journaled

	// Replay with a clock that would produce different times if consulted.
	replayed, err := Open(context.Background(), j, Options{Clock: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"mint", "alice", "bob"}
	if a, b := snapshot(t, e, ids...), snapshot(t, replayed, ids...); !reflect.DeepEqual(a, b) {
		t.Fatalf("replayed state differs:\n%v\n%v", a, b)
	}
	// Idempotency survives restart.
	res, err := replayed.Post(context.Background(), transfer("p", "alice", "bob", 400))
	if err != nil || !res.Replayed {
		t.Fatalf("idempotent retry after restart: %+v %v", res, err)
	}
}

func TestReplayFromWALFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ledger.wal")
	log, err := wal.Open(path, wal.Options{Sync: wal.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	e := newEngine(t, log)
	mustAccount(t, e, "mint", "USD", true)
	mustAccount(t, e, "alice", "USD", false)
	mustPost(t, e, transfer("f", "mint", "alice", 777))
	before := snapshot(t, e, "mint", "alice")
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	log2, err := wal.Open(path, wal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer log2.Close()
	e2 := newEngine(t, log2)
	if after := snapshot(t, e2, "mint", "alice"); !reflect.DeepEqual(before, after) {
		t.Fatalf("state differs after reopening WAL:\n%v\n%v", before, after)
	}
}

func TestCorruptJournalIsRejected(t *testing.T) {
	t.Parallel()
	acct := Account{AccountSpec: AccountSpec{ID: "a", Currency: "USD", AllowNegative: true}}
	acct2 := Account{AccountSpec: AccountSpec{ID: "b", Currency: "USD"}}
	good := []record{{Kind: recordKindAccount, Account: &acct}, {Kind: recordKindAccount, Account: &acct2}}
	tx := func(seq uint64, amt money.Amount) record {
		return record{Kind: recordKindTx, Tx: &Transaction{
			ID: formatTxID(seq), Seq: seq, IdempotencyKey: fmt.Sprint("k", seq),
			Postings: []Posting{{"a", -amt}, {"b", amt}},
		}}
	}
	cases := map[string][]record{
		"sequence gap":       append(append([]record{}, good...), tx(2, 1)),
		"overdraws b":        append(append([]record{}, good...), tx(1, -5)),
		"unknown kind":       {{Kind: "mystery"}},
		"duplicate account":  {good[0], good[0]},
		"tx without payload": {{Kind: recordKindTx}},
	}
	for name, recs := range cases {
		t.Run(name, func(t *testing.T) {
			j := NewMemoryJournal()
			for _, r := range recs {
				b, _ := json.Marshal(r)
				_ = j.Append(context.Background(), b)
			}
			if _, err := Open(context.Background(), j, Options{}); !errors.Is(err, ErrCorruptJournal) {
				t.Fatalf("err = %v, want ErrCorruptJournal", err)
			}
		})
	}
}

// faultyJournal fails Append with a configured error.
type faultyJournal struct {
	*MemoryJournal
	mu  sync.Mutex
	err error
}

func (f *faultyJournal) Append(ctx context.Context, p []byte) error {
	f.mu.Lock()
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.MemoryJournal.Append(ctx, p)
}

func (f *faultyJournal) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func TestJournalFailureIsFailStop(t *testing.T) {
	t.Parallel()
	j := &faultyJournal{MemoryJournal: NewMemoryJournal()}
	e := newEngine(t, j)
	mustAccount(t, e, "mint", "USD", true)
	mustAccount(t, e, "a", "USD", false)

	diskErr := errors.New("EIO")
	j.setErr(diskErr)
	_, err := e.Post(context.Background(), transfer("1", "mint", "a", 5))
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, diskErr) {
		t.Fatalf("err = %v, want ErrUnavailable wrapping EIO", err)
	}

	j.setErr(nil) // even if the disk "recovers", the engine must stay stopped
	if _, err := e.Post(context.Background(), transfer("2", "mint", "a", 5)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("post after failure: %v", err)
	}
	if _, _, err := e.CreateAccount(context.Background(), AccountSpec{ID: "z", Currency: "USD"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("create after failure: %v", err)
	}
	if err := e.Healthy(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Healthy = %v", err)
	}
	if got := balance(t, e, "a"); got != 0 {
		t.Fatalf("failed append was applied: balance %d", got)
	}
}

func TestCanceledAppendIsNotFatal(t *testing.T) {
	t.Parallel()
	j := &faultyJournal{MemoryJournal: NewMemoryJournal()}
	e := newEngine(t, j)
	mustAccount(t, e, "mint", "USD", true)
	mustAccount(t, e, "a", "USD", false)

	j.setErr(fmt.Errorf("waiting for disk: %w", context.DeadlineExceeded))
	if _, err := e.Post(context.Background(), transfer("1", "mint", "a", 5)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	j.setErr(nil)
	if err := e.Healthy(); err != nil {
		t.Fatalf("engine failed on a context error: %v", err)
	}
	mustPost(t, e, transfer("1", "mint", "a", 5))
}

func TestCanceledContextShortCircuits(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Post(ctx, transfer("c", "alice", "bob", 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
