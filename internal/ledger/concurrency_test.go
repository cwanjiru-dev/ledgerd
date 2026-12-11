package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

// TestConcurrentTransfersConserveFunds hammers the engine with concurrent
// writers and readers and checks the ledger invariants afterwards:
// balances sum to zero, no restricted account is negative, every accepted
// transaction is recorded exactly once, and replay reproduces the state.
func TestConcurrentTransfersConserveFunds(t *testing.T) {
	t.Parallel()
	const (
		wallets   = 10
		writers   = 8
		perWriter = 250
		readers   = 4
	)
	j := NewMemoryJournal()
	e := newEngine(t, j)
	mustAccount(t, e, "mint", "USD", true)
	ids := make([]string, wallets)
	for i := range ids {
		ids[i] = fmt.Sprintf("w%02d", i)
		mustAccount(t, e, ids[i], "USD", false)
		mustPost(t, e, transfer("seed-"+ids[i], "mint", ids[i], 1_000))
	}

	var accepted, rejected atomic.Int64
	stop := make(chan struct{})
	var readWG sync.WaitGroup
	for range readers {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, id := range ids {
					v, err := e.Account(AccountID(id))
					if err != nil {
						t.Errorf("Account: %v", err)
						return
					}
					if v.Balance < 0 {
						t.Errorf("observed negative balance %d on %s", v.Balance, id)
						return
					}
				}
				_ = e.Stats()
				runtime.Gosched()
			}
		}()
	}

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(42, uint64(w)))
			for i := range perWriter {
				from, to := ids[rng.IntN(wallets)], ids[rng.IntN(wallets)]
				if from == to {
					continue
				}
				amt := money.Amount(1 + rng.IntN(400))
				_, err := e.Post(context.Background(), transfer(fmt.Sprintf("w%d-%d", w, i), from, to, amt))
				switch {
				case err == nil:
					accepted.Add(1)
				case errors.Is(err, ErrInsufficientFunds):
					rejected.Add(1)
				default:
					t.Errorf("unexpected Post error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readWG.Wait()

	var total money.Amount
	for _, id := range append([]string{"mint"}, ids...) {
		b := balance(t, e, id)
		if id != "mint" && b < 0 {
			t.Errorf("%s negative: %d", id, b)
		}
		var err error
		if total, err = total.Add(b); err != nil {
			t.Fatal(err)
		}
	}
	if total != 0 {
		t.Fatalf("funds not conserved: total = %d", total)
	}
	want := int64(wallets) + accepted.Load()
	if got := int64(e.Stats().Transactions); got != want {
		t.Fatalf("transactions = %d, want %d (rejected %d)", got, want, rejected.Load())
	}
	if accepted.Load() == 0 || rejected.Load() == 0 {
		t.Logf("weak test run: accepted=%d rejected=%d", accepted.Load(), rejected.Load())
	}

	replayed, err := Open(context.Background(), j, Options{})
	if err != nil {
		t.Fatal(err)
	}
	all := append([]string{"mint"}, ids...)
	if a, b := snapshot(t, e, all...), snapshot(t, replayed, all...); !reflect.DeepEqual(a, b) {
		t.Fatal("replay of concurrent history diverged from live state")
	}
}

// TestConcurrentRetriesWithSameKey models a client that retries aggressively:
// exactly one request may post, and every caller must see the same tx.
func TestConcurrentRetriesWithSameKey(t *testing.T) {
	t.Parallel()
	e := fundedEngine(t)
	const callers = 32
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		ids      = map[string]int{}
		original atomic.Int32
	)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.Post(context.Background(), transfer("same-key", "alice", "bob", 10))
			if err != nil {
				t.Errorf("Post: %v", err)
				return
			}
			if !res.Replayed {
				original.Add(1)
			}
			mu.Lock()
			ids[res.Transaction.ID]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if original.Load() != 1 || len(ids) != 1 {
		t.Fatalf("originals=%d distinct ids=%v", original.Load(), ids)
	}
	if got := balance(t, e, "bob"); got != 10 {
		t.Fatalf("bob = %d, want 10", got)
	}
}
