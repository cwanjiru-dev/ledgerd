package money

import (
	"errors"
	"math"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		cur     Currency
		want    Amount
		wantErr error
	}{
		{"0", "USD", 0, nil},
		{"12", "USD", 1200, nil},
		{"12.3", "USD", 1230, nil},
		{"12.34", "USD", 1234, nil},
		{"-0.01", "USD", -1, nil},
		{"1500", "JPY", 1500, nil},
		{"1.005", "BHD", 1005, nil},
		{"92233720368547758.07", "USD", math.MaxInt64, nil},
		{"-92233720368547758.08", "USD", math.MinInt64, nil},
		{"92233720368547758.08", "USD", 0, ErrOverflow},
		{"12.345", "USD", 0, ErrInvalidAmount},
		{"1.5", "JPY", 0, ErrInvalidAmount},
		{"", "USD", 0, ErrInvalidAmount},
		{"-", "USD", 0, ErrInvalidAmount},
		{".5", "USD", 0, ErrInvalidAmount},
		{"5.", "USD", 0, ErrInvalidAmount},
		{"+5", "USD", 0, ErrInvalidAmount},
		{"1,000", "USD", 0, ErrInvalidAmount},
		{"1e3", "USD", 0, ErrInvalidAmount},
		{"-0", "USD", 0, ErrInvalidAmount},
		{"1", "XXX", 0, ErrUnknownCurrency},
	}
	for _, tt := range tests {
		got, err := Parse(tt.in, tt.cur)
		if tt.wantErr != nil {
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Parse(%q, %s) error = %v, want %v", tt.in, tt.cur, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("Parse(%q, %s) = %d, %v; want %d", tt.in, tt.cur, got, err, tt.want)
		}
	}
}

func TestFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a    Amount
		cur  Currency
		want string
	}{
		{0, "USD", "0.00"},
		{5, "USD", "0.05"},
		{-5, "USD", "-0.05"},
		{123456, "USD", "1234.56"},
		{1500, "JPY", "1500"},
		{1005, "BHD", "1.005"},
		{math.MinInt64, "USD", "-92233720368547758.08"},
	}
	for _, tt := range tests {
		if got := Format(tt.a, tt.cur); got != tt.want {
			t.Errorf("Format(%d, %s) = %q, want %q", tt.a, tt.cur, got, tt.want)
		}
	}
}

func TestAddOverflow(t *testing.T) {
	t.Parallel()
	if _, err := Amount(math.MaxInt64).Add(1); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected overflow, got %v", err)
	}
	if _, err := Amount(math.MinInt64).Add(-1); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected overflow, got %v", err)
	}
	if _, err := Amount(math.MinInt64).Neg(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected overflow, got %v", err)
	}
	if got, err := Sum(1, 2, -3, 10); err != nil || got != 10 {
		t.Fatalf("Sum = %d, %v", got, err)
	}
}

func FuzzParseFormatRoundTrip(f *testing.F) {
	for _, seed := range []int64{0, 1, -1, 99, -100, math.MaxInt64, math.MinInt64} {
		f.Add(seed, uint8(0))
	}
	currencies := []Currency{"USD", "JPY", "BHD"}
	f.Fuzz(func(t *testing.T, v int64, ci uint8) {
		c := currencies[int(ci)%len(currencies)]
		s := Format(Amount(v), c)
		got, err := Parse(s, c)
		if err != nil {
			t.Fatalf("Parse(Format(%d)) = %q: %v", v, s, err)
		}
		if got != Amount(v) {
			t.Fatalf("round trip %d -> %q -> %d", v, s, got)
		}
	})
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{"0", "1.23", "-9.99", "92233720368547758.08", "abc", "1..2", "-"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		a, err := Parse(s, "USD")
		if err != nil {
			return
		}
		// Anything accepted must re-parse from its canonical form to the same value.
		again, err := Parse(Format(a, "USD"), "USD")
		if err != nil || again != a {
			t.Fatalf("canonical form of %q does not round-trip: %d vs %d (%v)", s, a, again, err)
		}
	})
}
