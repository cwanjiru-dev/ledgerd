package money

import (
	"errors"
	"math"
	"testing"
)

func TestParseCurrency(t *testing.T) {
	for code, exp := range map[string]int{"USD": 2, "KES": 2, "JPY": 0, "UGX": 0, "BHD": 3} {
		c, err := ParseCurrency(code)
		if err != nil {
			t.Fatalf("ParseCurrency(%q) = %v", code, err)
		}
		if !c.Valid() || c.Exponent() != exp {
			t.Errorf("%s: Valid=%v Exponent=%d, want true, %d", code, c.Valid(), c.Exponent(), exp)
		}
	}

	// The registry is closed and case-sensitive: lower-case or unknown codes
	// are rejected rather than guessed at.
	for _, code := range []string{"", "usd", "XXX", "US", "USDX", " USD"} {
		if _, err := ParseCurrency(code); !errors.Is(err, ErrUnknownCurrency) {
			t.Errorf("ParseCurrency(%q) err = %v, want ErrUnknownCurrency", code, err)
		}
		if c := Currency(code); c.Valid() || c.Exponent() != -1 {
			t.Errorf("Currency(%q): Valid=%v Exponent=%d, want false, -1", code, c.Valid(), c.Exponent())
		}
	}
}

func TestNeg(t *testing.T) {
	for _, a := range []Amount{0, 1, -1, math.MaxInt64, math.MinInt64 + 1} {
		got, err := a.Neg()
		if err != nil || got != -a {
			t.Errorf("(%d).Neg() = %d, %v; want %d, nil", a, got, err, -a)
		}
	}
	if _, err := Amount(math.MinInt64).Neg(); !errors.Is(err, ErrOverflow) {
		t.Errorf("MinInt64.Neg() err = %v, want ErrOverflow", err)
	}
}

func TestSum(t *testing.T) {
	if got, err := Sum(); err != nil || got != 0 {
		t.Errorf("Sum() = %d, %v; want 0, nil", got, err)
	}
	if got, err := Sum(150, -50, 25); err != nil || got != 125 {
		t.Errorf("Sum(150, -50, 25) = %d, %v; want 125, nil", got, err)
	}
	// Overflow part-way through is reported even if later terms would bring
	// the total back into range: intermediate results must be representable.
	if _, err := Sum(math.MaxInt64, 1, -1); !errors.Is(err, ErrOverflow) {
		t.Errorf("Sum(MaxInt64, 1, -1) err = %v, want ErrOverflow", err)
	}
}

func TestParseRejectsUnknownCurrency(t *testing.T) {
	if _, err := Parse("1.00", "XXX"); !errors.Is(err, ErrUnknownCurrency) {
		t.Errorf("err = %v, want ErrUnknownCurrency", err)
	}
}
