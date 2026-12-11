// Package money provides exact, overflow-checked fixed-point amounts.
//
// Amounts are stored as signed 64-bit integers of a currency's minor unit
// (cents for USD, whole yen for JPY). Floating point is never used: every
// conversion between decimal strings and Amount values is exact or fails.
package money

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

var (
	// ErrOverflow is returned when an operation would exceed the int64 range.
	ErrOverflow = errors.New("money: arithmetic overflow")
	// ErrInvalidAmount is returned when a decimal string cannot be parsed.
	ErrInvalidAmount = errors.New("money: invalid amount")
	// ErrUnknownCurrency is returned for currency codes not in the registry.
	ErrUnknownCurrency = errors.New("money: unknown currency")
)

// Currency is an ISO 4217 alphabetic code such as "USD".
type Currency string

// exponents maps supported currencies to their number of minor-unit digits.
// The registry is intentionally closed: accepting arbitrary codes would make
// formatting ambiguous and silently corrupt reconciliation input.
var exponents = map[Currency]int{
	"BHD": 3,
	"EUR": 2,
	"GBP": 2,
	"JPY": 0,
	"KES": 2,
	"TZS": 2,
	"UGX": 0,
	"USD": 2,
}

// ParseCurrency validates a currency code against the registry.
func ParseCurrency(code string) (Currency, error) {
	c := Currency(code)
	if _, ok := exponents[c]; !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownCurrency, code)
	}
	return c, nil
}

// Valid reports whether c is a registered currency.
func (c Currency) Valid() bool {
	_, ok := exponents[c]
	return ok
}

// Exponent returns the number of minor-unit digits, or -1 if c is unknown.
func (c Currency) Exponent() int {
	e, ok := exponents[c]
	if !ok {
		return -1
	}
	return e
}

// Amount is a signed quantity of a currency's minor unit.
type Amount int64

// Add returns a+b or ErrOverflow.
func (a Amount) Add(b Amount) (Amount, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, fmt.Errorf("%w: %d + %d", ErrOverflow, a, b)
	}
	return a + b, nil
}

// Neg returns -a or ErrOverflow for math.MinInt64.
func (a Amount) Neg() (Amount, error) {
	if a == math.MinInt64 {
		return 0, fmt.Errorf("%w: -(%d)", ErrOverflow, a)
	}
	return -a, nil
}

// Sum adds amounts with overflow checking.
func Sum(amounts ...Amount) (Amount, error) {
	var total Amount
	for _, a := range amounts {
		var err error
		if total, err = total.Add(a); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Parse converts a decimal string such as "-12.30" into minor units of c.
//
// The accepted grammar is: optional '-', one or more digits, optionally
// followed by '.' and between 1 and Exponent() digits. Exponents, grouping
// separators, a leading '+', and excess precision are rejected rather than
// rounded, because silently rounding money is a correctness bug.
func Parse(s string, c Currency) (Amount, error) {
	exp := c.Exponent()
	if exp < 0 {
		return 0, fmt.Errorf("%w: %q", ErrUnknownCurrency, string(c))
	}
	invalid := func(reason string) error {
		return fmt.Errorf("%w: %q: %s", ErrInvalidAmount, s, reason)
	}

	neg := strings.HasPrefix(s, "-")
	body := strings.TrimPrefix(s, "-")
	intPart, fracPart, hasDot := strings.Cut(body, ".")
	if intPart == "" {
		return 0, invalid("missing integer digits")
	}
	if hasDot && fracPart == "" {
		return 0, invalid("missing fractional digits")
	}
	if len(fracPart) > exp {
		return 0, invalid(fmt.Sprintf("more than %d fractional digits for %s", exp, c))
	}

	// Accumulate the magnitude as uint64 so that math.MinInt64 is representable.
	limit := uint64(math.MaxInt64)
	if neg {
		limit++
	}
	var mag uint64
	push := func(d byte) error {
		if d < '0' || d > '9' {
			return invalid("non-digit character")
		}
		if mag > (limit-uint64(d-'0'))/10 {
			return fmt.Errorf("%w: %q", ErrOverflow, s)
		}
		mag = mag*10 + uint64(d-'0')
		return nil
	}
	for i := 0; i < len(intPart); i++ {
		if err := push(intPart[i]); err != nil {
			return 0, err
		}
	}
	for i := 0; i < exp; i++ {
		d := byte('0')
		if i < len(fracPart) {
			d = fracPart[i]
		}
		if err := push(d); err != nil {
			return 0, err
		}
	}

	if neg {
		if mag == 0 {
			return 0, invalid("negative zero")
		}
		// mag <= 1<<63 here; this conversion is exact including MinInt64.
		return Amount(-int64(mag-1) - 1), nil
	}
	return Amount(mag), nil
}

// Format renders a in canonical decimal form for c, e.g. "-12.30".
// It is the exact inverse of Parse for every Amount.
func Format(a Amount, c Currency) string {
	exp := c.Exponent()
	if exp < 0 {
		exp = 0
	}
	var mag uint64
	neg := a < 0
	if neg {
		mag = uint64(-(a + 1)) + 1
	} else {
		mag = uint64(a)
	}
	digits := fmt.Sprintf("%0*d", exp+1, mag)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	split := len(digits) - exp
	b.WriteString(digits[:split])
	if exp > 0 {
		b.WriteByte('.')
		b.WriteString(digits[split:])
	}
	return b.String()
}
