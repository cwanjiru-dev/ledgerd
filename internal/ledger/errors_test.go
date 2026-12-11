package ledger

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestValidationErrorMatchesErrInvalid(t *testing.T) {
	err := invalid("amount", "must be non-zero, got %d", 0)

	if got, want := err.Error(), "ledger: invalid amount: must be non-zero, got 0"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Error("errors.Is(err, ErrInvalid) = false")
	}
	if errors.Is(err, ErrNotFound) {
		t.Error("a ValidationError must not match unrelated sentinels")
	}

	// Still matchable after further wrapping.
	wrapped := fmt.Errorf("post transaction: %w", err)
	var ve *ValidationError
	if !errors.As(wrapped, &ve) || ve.Field != "amount" {
		t.Errorf("errors.As(wrapped) = %v, field %q", ve, ve.Field)
	}
	if !errors.Is(wrapped, ErrInvalid) {
		t.Error("wrapped ValidationError lost its ErrInvalid identity")
	}
}

func TestMemoryJournalLen(t *testing.T) {
	var j MemoryJournal
	if j.Len() != 0 {
		t.Fatalf("empty journal Len() = %d", j.Len())
	}
	for _, payload := range []string{"a", "b", "c"} {
		if err := j.Append(context.Background(), []byte(payload)); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if j.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", j.Len())
	}
}
