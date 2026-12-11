package ledger

import (
	"errors"
	"fmt"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

var (
	// ErrInvalid is the class of all request validation failures.
	ErrInvalid = errors.New("ledger: invalid request")
	// ErrNotFound is returned for unknown accounts or transactions.
	ErrNotFound = errors.New("ledger: not found")
	// ErrAccountExists is returned when an account ID is reused with a
	// different specification.
	ErrAccountExists = errors.New("ledger: account already exists")
	// ErrIdempotencyConflict is returned when an idempotency key is reused
	// with a different request body.
	ErrIdempotencyConflict = errors.New("ledger: idempotency key reused with different request")
	// ErrUnbalanced is returned when postings do not sum to zero per currency.
	ErrUnbalanced = errors.New("ledger: postings do not balance")
	// ErrInsufficientFunds is the class of InsufficientFundsError.
	ErrInsufficientFunds = errors.New("ledger: insufficient funds")
	// ErrUnavailable is returned once the engine has stopped accepting
	// writes after a journal failure.
	ErrUnavailable = errors.New("ledger: unavailable")
	// ErrCorruptJournal is returned by Open when a replayed record violates
	// ledger invariants.
	ErrCorruptJournal = errors.New("ledger: journal violates invariants")
)

// ValidationError identifies the offending field of an invalid request.
// errors.Is(err, ErrInvalid) is true for every ValidationError.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("ledger: invalid %s: %s", e.Field, e.Reason)
}

// Is makes every ValidationError match ErrInvalid.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalid }

func invalid(field, format string, args ...any) error {
	return &ValidationError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// InsufficientFundsError reports the account that would go negative.
// errors.Is(err, ErrInsufficientFunds) is true.
type InsufficientFundsError struct {
	Account   AccountID
	Currency  money.Currency
	Balance   money.Amount
	Resulting money.Amount
}

func (e *InsufficientFundsError) Error() string {
	return fmt.Sprintf("ledger: insufficient funds in %s: balance %s %s, would become %s",
		e.Account, money.Format(e.Balance, e.Currency), e.Currency, money.Format(e.Resulting, e.Currency))
}

// Is makes InsufficientFundsError match ErrInsufficientFunds.
func (e *InsufficientFundsError) Is(target error) bool { return target == ErrInsufficientFunds }
