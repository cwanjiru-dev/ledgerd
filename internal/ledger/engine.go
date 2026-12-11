// Package ledger implements a deterministic double-entry ledger.
//
// Every state change is first appended to a Journal and only then applied
// in memory, so replaying the journal reproduces the exact state: the same
// balances, the same sequence numbers, the same transaction IDs and
// timestamps. Nothing in the apply path reads the clock, random numbers, or
// map iteration order.
//
// Concurrency: writers are serialised by writeMu, which is held across
// validation, journal append (including fsync), and apply. The state lock
// mu is taken exclusively only for the brief apply step, so reads are not
// blocked while a writer waits on disk.
package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

const (
	maxPostings       = 256
	maxReferenceLen   = 128
	maxMemoLen        = 1024
	maxIdemKeyLen     = 128
	maxAccountIDLen   = 64
	defaultPageLimit  = 100
	maxPageLimit      = 1000
	txIDPrefix        = "tx_"
	txIDDigits        = 12
	recordKindAccount = "account.created"
	recordKindTx      = "tx.posted"
)

// Options configures an Engine.
type Options struct {
	// Clock returns the current time. Defaults to time.Now. It is consulted
	// only when a new transaction or account is created, never on replay.
	Clock func() time.Time
}

type accountEntry struct {
	seq    uint64
	amount money.Amount
}

type accountState struct {
	acct    Account
	balance money.Amount
	entries []accountEntry // ascending by seq
}

type idemRecord struct {
	seq         uint64
	fingerprint [sha256.Size]byte
}

// record is the journal payload. Exactly one of Account or Tx is set.
type record struct {
	Kind    string       `json:"kind"`
	Account *Account     `json:"account,omitempty"`
	Tx      *Transaction `json:"tx,omitempty"`
}

// Engine is the ledger state machine. It is safe for concurrent use.
type Engine struct {
	journal Journal
	clock   func() time.Time

	writeMu sync.Mutex // serialises all writers end to end

	mu       sync.RWMutex // guards the fields below
	accounts map[AccountID]*accountState
	txs      []*Transaction // txs[i].Seq == i+1
	byKey    map[string]idemRecord
	lastTime time.Time
	failed   error
}

// Open replays journal into a new Engine.
func Open(ctx context.Context, journal Journal, opts Options) (*Engine, error) {
	if journal == nil {
		return nil, errors.New("ledger: nil journal")
	}
	e := &Engine{
		journal:  journal,
		clock:    opts.Clock,
		accounts: make(map[AccountID]*accountState),
		byKey:    make(map[string]idemRecord),
	}
	if e.clock == nil {
		e.clock = time.Now
	}

	n := 0
	err := journal.Replay(ctx, func(payload []byte) error {
		n++
		var rec record
		if err := json.Unmarshal(payload, &rec); err != nil {
			return fmt.Errorf("%w: record %d: decode: %w", ErrCorruptJournal, n, err)
		}
		if err := e.replayRecord(rec); err != nil {
			return fmt.Errorf("%w: record %d: %w", ErrCorruptJournal, n, err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: replay: %w", err)
	}
	return e, nil
}

func (e *Engine) replayRecord(rec record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch rec.Kind {
	case recordKindAccount:
		if rec.Account == nil {
			return errors.New("account record without account")
		}
		if err := validateSpec(rec.Account.AccountSpec); err != nil {
			return err
		}
		if _, ok := e.accounts[rec.Account.ID]; ok {
			return fmt.Errorf("duplicate account %q", rec.Account.ID)
		}
		e.applyAccount(*rec.Account)
		return nil
	case recordKindTx:
		if rec.Tx == nil {
			return errors.New("tx record without tx")
		}
		tx := rec.Tx
		if want := uint64(len(e.txs)) + 1; tx.Seq != want {
			return fmt.Errorf("sequence gap: got %d, want %d", tx.Seq, want)
		}
		if tx.ID != formatTxID(tx.Seq) {
			return fmt.Errorf("tx id %q does not match seq %d", tx.ID, tx.Seq)
		}
		req := TransactionRequest{
			IdempotencyKey: tx.IdempotencyKey,
			Reference:      tx.Reference,
			Memo:           tx.Memo,
			Postings:       tx.Postings,
		}
		if err := validateRequest(req); err != nil {
			return err
		}
		if _, dup := e.byKey[tx.IdempotencyKey]; dup {
			return fmt.Errorf("duplicate idempotency key %q", tx.IdempotencyKey)
		}
		deltas, err := e.plan(tx.Postings)
		if err != nil {
			return err
		}
		e.applyTx(tx, deltas, fingerprint(req))
		return nil
	default:
		return fmt.Errorf("unknown record kind %q", rec.Kind)
	}
}

// Healthy returns nil while the engine accepts writes.
func (e *Engine) Healthy() error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.failed != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, e.failed)
	}
	return nil
}

// CreateAccount creates an account. Creating an account that already exists
// with an identical spec is a no-op that returns the existing account and
// created=false; a differing spec returns ErrAccountExists.
func (e *Engine) CreateAccount(ctx context.Context, spec AccountSpec) (acct Account, created bool, err error) {
	if err := ctx.Err(); err != nil {
		return Account{}, false, err
	}
	if err := validateSpec(spec); err != nil {
		return Account{}, false, err
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := e.Healthy(); err != nil {
		return Account{}, false, err
	}
	// Reading state without mu is safe here: only writers mutate it, and
	// writeMu excludes every other writer.
	if existing, ok := e.accounts[spec.ID]; ok {
		if existing.acct.AccountSpec == spec {
			return existing.acct, false, nil
		}
		return Account{}, false, fmt.Errorf("%w: %q", ErrAccountExists, spec.ID)
	}

	acct = Account{AccountSpec: spec, CreatedAt: e.nextTime()}
	if err := e.appendRecord(ctx, record{Kind: recordKindAccount, Account: &acct}); err != nil {
		return Account{}, false, err
	}
	e.mu.Lock()
	e.applyAccount(acct)
	e.mu.Unlock()
	return acct, true, nil
}

// Post validates and posts a balanced transaction.
func (e *Engine) Post(ctx context.Context, req TransactionRequest) (PostResult, error) {
	if err := ctx.Err(); err != nil {
		return PostResult{}, err
	}
	if err := validateRequest(req); err != nil {
		return PostResult{}, err
	}
	fp := fingerprint(req)

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := e.Healthy(); err != nil {
		return PostResult{}, err
	}

	if prev, ok := e.byKey[req.IdempotencyKey]; ok {
		if prev.fingerprint != fp {
			return PostResult{}, fmt.Errorf("%w: key %q", ErrIdempotencyConflict, req.IdempotencyKey)
		}
		return PostResult{Transaction: e.txs[prev.seq-1].clone(), Replayed: true}, nil
	}

	deltas, err := e.plan(req.Postings)
	if err != nil {
		return PostResult{}, err
	}

	seq := uint64(len(e.txs)) + 1
	tx := &Transaction{
		ID:             formatTxID(seq),
		Seq:            seq,
		IdempotencyKey: req.IdempotencyKey,
		Reference:      req.Reference,
		Memo:           req.Memo,
		Postings:       append([]Posting(nil), req.Postings...),
		PostedAt:       e.nextTime(),
	}
	if err := e.appendRecord(ctx, record{Kind: recordKindTx, Tx: tx}); err != nil {
		return PostResult{}, err
	}
	e.mu.Lock()
	e.applyTx(tx, deltas, fp)
	e.mu.Unlock()
	return PostResult{Transaction: tx.clone()}, nil
}

// appendRecord journals rec. On an error of unknown durability the engine
// enters the failed state. Caller must hold writeMu.
func (e *Engine) appendRecord(ctx context.Context, rec record) error {
	payload, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("ledger: encode record: %w", err)
	}
	if err := e.journal.Append(ctx, payload); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err // contract: nothing was written
		}
		e.mu.Lock()
		e.failed = err
		e.mu.Unlock()
		return fmt.Errorf("%w: journal append: %w", ErrUnavailable, err)
	}
	return nil
}

// nextTime returns a UTC timestamp that never moves backwards, so PostedAt
// is monotonic in Seq even if the wall clock is stepped back. Caller must
// hold writeMu.
func (e *Engine) nextTime() time.Time {
	t := e.clock().Round(0).UTC()
	if t.Before(e.lastTime) {
		t = e.lastTime
	}
	return t
}

type delta struct {
	state *accountState
	next  money.Amount
	net   money.Amount
}

// plan resolves postings against current state and returns the per-account
// changes in first-appearance order. It does not mutate state. Caller must
// hold writeMu or mu.
func (e *Engine) plan(postings []Posting) ([]delta, error) {
	sums := make(map[money.Currency]money.Amount, 1)
	index := make(map[AccountID]int, len(postings))
	var deltas []delta

	for i, p := range postings {
		st, ok := e.accounts[p.Account]
		if !ok {
			return nil, fmt.Errorf("%w: account %q (posting %d)", ErrNotFound, p.Account, i)
		}
		cur := st.acct.Currency
		s, err := sums[cur].Add(p.Amount)
		if err != nil {
			return nil, invalid(fmt.Sprintf("postings[%d].amount", i), "overflow: %v", err)
		}
		sums[cur] = s

		j, seen := index[p.Account]
		if !seen {
			j = len(deltas)
			index[p.Account] = j
			deltas = append(deltas, delta{state: st})
		}
		if deltas[j].net, err = deltas[j].net.Add(p.Amount); err != nil {
			return nil, invalid(fmt.Sprintf("postings[%d].amount", i), "overflow: %v", err)
		}
	}

	// Report imbalances in a stable order.
	currencies := make([]string, 0, len(sums))
	for c := range sums {
		currencies = append(currencies, string(c))
	}
	sort.Strings(currencies)
	for _, c := range currencies {
		if s := sums[money.Currency(c)]; s != 0 {
			return nil, fmt.Errorf("%w: %s postings sum to %s", ErrUnbalanced, c, money.Format(s, money.Currency(c)))
		}
	}

	for i := range deltas {
		d := &deltas[i]
		next, err := d.state.balance.Add(d.net)
		if err != nil {
			return nil, invalid("postings", "balance of %q would overflow", d.state.acct.ID)
		}
		if next < 0 && d.net < 0 && !d.state.acct.AllowNegative {
			return nil, &InsufficientFundsError{
				Account:   d.state.acct.ID,
				Currency:  d.state.acct.Currency,
				Balance:   d.state.balance,
				Resulting: next,
			}
		}
		d.next = next
	}
	return deltas, nil
}

// Caller must hold mu exclusively.
func (e *Engine) applyAccount(a Account) {
	e.accounts[a.ID] = &accountState{acct: a}
	if a.CreatedAt.After(e.lastTime) {
		e.lastTime = a.CreatedAt
	}
}

// Caller must hold mu exclusively.
func (e *Engine) applyTx(tx *Transaction, deltas []delta, fp [sha256.Size]byte) {
	for _, d := range deltas {
		d.state.balance = d.next
		d.state.entries = append(d.state.entries, accountEntry{seq: tx.Seq, amount: d.net})
	}
	e.txs = append(e.txs, tx)
	e.byKey[tx.IdempotencyKey] = idemRecord{seq: tx.Seq, fingerprint: fp}
	if tx.PostedAt.After(e.lastTime) {
		e.lastTime = tx.PostedAt
	}
}

// Account returns an account and its balance.
func (e *Engine) Account(id AccountID) (AccountView, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	st, ok := e.accounts[id]
	if !ok {
		return AccountView{}, fmt.Errorf("%w: account %q", ErrNotFound, id)
	}
	v := AccountView{Account: st.acct, Balance: st.balance}
	if n := len(st.entries); n > 0 {
		v.LastSeq = st.entries[n-1].seq
	}
	return v, nil
}

// Transaction looks up a transaction by ID.
func (e *Engine) Transaction(id string) (Transaction, error) {
	seq, ok := parseTxID(id)
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !ok || seq == 0 || seq > uint64(len(e.txs)) {
		return Transaction{}, fmt.Errorf("%w: transaction %q", ErrNotFound, id)
	}
	return e.txs[seq-1].clone(), nil
}

// Page is one page of an account's transaction history.
type Page struct {
	Transactions []Transaction `json:"transactions"`
	// NextAfter is the cursor for the next page, or 0 if there is none.
	NextAfter uint64 `json:"next_after,omitempty"`
}

// History returns transactions touching id with Seq > after, oldest first.
// limit <= 0 selects the default page size.
func (e *Engine) History(id AccountID, after uint64, limit int) (Page, error) {
	if limit <= 0 {
		limit = defaultPageLimit
	}
	limit = min(limit, maxPageLimit)

	e.mu.RLock()
	defer e.mu.RUnlock()
	st, ok := e.accounts[id]
	if !ok {
		return Page{}, fmt.Errorf("%w: account %q", ErrNotFound, id)
	}
	start := sort.Search(len(st.entries), func(i int) bool { return st.entries[i].seq > after })
	end := min(start+limit, len(st.entries))
	p := Page{Transactions: make([]Transaction, 0, end-start)}
	for _, en := range st.entries[start:end] {
		p.Transactions = append(p.Transactions, e.txs[en.seq-1].clone())
	}
	if end < len(st.entries) && end > start {
		p.NextAfter = st.entries[end-1].seq
	}
	return p, nil
}

// Entries returns the account's net movement per transaction with PostedAt
// in [from, to). A zero bound is open.
func (e *Engine) Entries(id AccountID, from, to time.Time) ([]Entry, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	st, ok := e.accounts[id]
	if !ok {
		return nil, fmt.Errorf("%w: account %q", ErrNotFound, id)
	}
	var out []Entry
	for _, en := range st.entries {
		tx := e.txs[en.seq-1]
		if !from.IsZero() && tx.PostedAt.Before(from) {
			continue
		}
		if !to.IsZero() && !tx.PostedAt.Before(to) {
			break // PostedAt is monotonic in seq
		}
		out = append(out, Entry{
			TxID:      tx.ID,
			Seq:       tx.Seq,
			PostedAt:  tx.PostedAt,
			Amount:    en.amount,
			Reference: tx.Reference,
		})
	}
	return out, nil
}

// Stats returns summary counts.
func (e *Engine) Stats() Stats {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return Stats{Accounts: len(e.accounts), Transactions: len(e.txs), LastSeq: uint64(len(e.txs))}
}

func validateSpec(s AccountSpec) error {
	if err := validateAccountID("id", s.ID); err != nil {
		return err
	}
	if !s.Currency.Valid() {
		return invalid("currency", "unsupported currency %q", s.Currency)
	}
	return nil
}

func validateAccountID(field string, id AccountID) error {
	if len(id) == 0 || len(id) > maxAccountIDLen {
		return invalid(field, "must be 1-%d characters", maxAccountIDLen)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.' || r == ':':
		default:
			return invalid(field, "contains invalid character %q", r)
		}
	}
	return nil
}

func validateRequest(r TransactionRequest) error {
	if n := len(r.IdempotencyKey); n == 0 || n > maxIdemKeyLen {
		return invalid("idempotency_key", "must be 1-%d characters", maxIdemKeyLen)
	}
	for i := 0; i < len(r.IdempotencyKey); i++ {
		if c := r.IdempotencyKey[i]; c < 0x21 || c > 0x7e {
			return invalid("idempotency_key", "must be printable ASCII without spaces")
		}
	}
	if len(r.Reference) > maxReferenceLen {
		return invalid("reference", "longer than %d bytes", maxReferenceLen)
	}
	if len(r.Memo) > maxMemoLen {
		return invalid("memo", "longer than %d bytes", maxMemoLen)
	}
	if n := len(r.Postings); n < 2 || n > maxPostings {
		return invalid("postings", "must contain 2-%d postings", maxPostings)
	}
	for i, p := range r.Postings {
		if err := validateAccountID(fmt.Sprintf("postings[%d].account", i), p.Account); err != nil {
			return err
		}
		if p.Amount == 0 {
			return invalid(fmt.Sprintf("postings[%d].amount", i), "must be non-zero")
		}
	}
	return nil
}

// fingerprint hashes the semantic content of a request for idempotency
// comparison. Posting order is significant.
func fingerprint(r TransactionRequest) [sha256.Size]byte {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(s))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(s))
	}
	writeField(r.Reference)
	writeField(r.Memo)
	for _, p := range r.Postings {
		writeField(string(p.Account))
		writeField(strconv.FormatInt(int64(p.Amount), 10))
	}
	var out [sha256.Size]byte
	h.Sum(out[:0])
	return out
}

func formatTxID(seq uint64) string {
	return fmt.Sprintf("%s%0*d", txIDPrefix, txIDDigits, seq)
}

func parseTxID(id string) (uint64, bool) {
	digits, ok := strings.CutPrefix(id, txIDPrefix)
	if !ok || len(digits) < txIDDigits {
		return 0, false
	}
	seq, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || formatTxID(seq) != id { // reject non-canonical forms
		return 0, false
	}
	return seq, true
}
