package reconcile

import (
	"errors"
	"testing"
)

func TestParseErrorFormattingAndMatching(t *testing.T) {
	cause := errors.New("not a date")
	cases := []struct {
		err  *ParseError
		want string
	}{
		{&ParseError{Line: 3, Column: "date", Err: cause}, "reconcile: line 3, column date: not a date"},
		{&ParseError{Line: 1, Err: cause}, "reconcile: line 1: not a date"},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("Error() = %q, want %q", got, tc.want)
		}
		if !errors.Is(tc.err, ErrInvalid) {
			t.Errorf("%v does not match ErrInvalid", tc.err)
		}
		if !errors.Is(tc.err, cause) {
			t.Errorf("%v does not unwrap to its cause", tc.err)
		}
	}
}
