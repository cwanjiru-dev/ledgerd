package ledger

import (
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

// AccountID identifies an account. Valid IDs are 1-64 characters drawn from
// [A-Za-z0-9_.:-].
type AccountID string

// AccountSpec is the client-supplied definition of an account.
type AccountSpec struct {
	ID       AccountID      `json:"id"`
	Currency money.Currency `json:"currency"`
	// AllowNegative permits the balance to go below zero. Use it for
	// funding, settlement, and fee accounts; leave it false for customer
	// wallets so the engine enforces non-negativity.
	AllowNegative bool `json:"allow_negative"`
}

// Account is a created account.
type Account struct {
	AccountSpec
	CreatedAt time.Time `json:"created_at"`
}

// AccountView is an account together with its current balance.
type AccountView struct {
	Account
	Balance money.Amount `json:"balance"`
	// LastSeq is the sequence number of the most recent transaction that
	// touched the account, or 0 if none has.
	LastSeq uint64 `json:"last_seq"`
}

// Posting moves Amount into (positive) or out of (negative) Account.
// The postings of a transaction must sum to zero per currency.
type Posting struct {
	Account AccountID    `json:"account"`
	Amount  money.Amount `json:"amount"`
}

// TransactionRequest is a request to post a balanced transaction.
type TransactionRequest struct {
	// IdempotencyKey makes retries safe: posting the same key and body
	// twice returns the original transaction instead of moving money again.
	IdempotencyKey string    `json:"-"`
	Reference      string    `json:"reference"`
	Memo           string    `json:"memo,omitempty"`
	Postings       []Posting `json:"postings"`
}

// Transaction is a posted, immutable transaction.
type Transaction struct {
	ID             string    `json:"id"`
	Seq            uint64    `json:"seq"`
	IdempotencyKey string    `json:"idempotency_key"`
	Reference      string    `json:"reference"`
	Memo           string    `json:"memo,omitempty"`
	Postings       []Posting `json:"postings"`
	PostedAt       time.Time `json:"posted_at"`
}

// clone returns a deep copy so callers cannot mutate engine state.
func (t *Transaction) clone() Transaction {
	c := *t
	c.Postings = append([]Posting(nil), t.Postings...)
	return c
}

// Entry is one account's net movement within a transaction.
type Entry struct {
	TxID      string       `json:"tx_id"`
	Seq       uint64       `json:"seq"`
	PostedAt  time.Time    `json:"posted_at"`
	Amount    money.Amount `json:"amount"`
	Reference string       `json:"reference"`
}

// PostResult is returned by Engine.Post.
type PostResult struct {
	Transaction Transaction
	// Replayed is true when the idempotency key matched an earlier
	// identical request and no new transaction was posted.
	Replayed bool
}

// Stats summarises engine state for health and metrics endpoints.
type Stats struct {
	Accounts     int    `json:"accounts"`
	Transactions int    `json:"transactions"`
	LastSeq      uint64 `json:"last_seq"`
}
