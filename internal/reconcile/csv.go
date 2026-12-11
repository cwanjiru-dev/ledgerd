package reconcile

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

// MaxStatementLines caps the size of a parsed statement.
const MaxStatementLines = 100_000

const dateLayout = "2006-01-02"

var requiredColumns = []string{"external_id", "date", "amount", "reference"}

// ParseError locates a problem in statement CSV input.
// errors.Is(err, ErrInvalid) is true for every ParseError.
type ParseError struct {
	Line   int    // 1-based line in the input
	Column string // empty when the error concerns the whole row
	Err    error
}

func (e *ParseError) Error() string {
	if e.Column == "" {
		return fmt.Sprintf("reconcile: line %d: %v", e.Line, e.Err)
	}
	return fmt.Sprintf("reconcile: line %d, column %s: %v", e.Line, e.Column, e.Err)
}

func (e *ParseError) Unwrap() error { return e.Err }

// Is makes every ParseError match ErrInvalid.
func (e *ParseError) Is(target error) bool { return target == ErrInvalid }

// ParseCSV reads a statement in CSV form. The header row must name the
// columns external_id, date (YYYY-MM-DD), amount (decimal in cur), and
// reference, in any order; additional columns are ignored.
func ParseCSV(r io.Reader, cur money.Currency) ([]StatementLine, error) {
	if !cur.Valid() {
		return nil, fmt.Errorf("%w: currency %q", ErrInvalid, cur)
	}
	cr := csv.NewReader(r)
	cr.ReuseRecord = true

	header, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &ParseError{Line: 1, Err: errors.New("missing header row")}
		}
		return nil, csvError(err, 1)
	}
	col := make(map[string]int, len(header))
	for i, h := range header {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff")))
		if _, dup := col[name]; dup {
			return nil, &ParseError{Line: 1, Column: name, Err: errors.New("duplicate column")}
		}
		col[name] = i
	}
	for _, c := range requiredColumns {
		if _, ok := col[c]; !ok {
			return nil, &ParseError{Line: 1, Column: c, Err: errors.New("missing required column")}
		}
	}

	var lines []StatementLine
	seen := make(map[string]int)
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, csvError(err, 0)
		}
		line, _ := cr.FieldPos(0) // only valid after a successful Read
		if len(lines) == MaxStatementLines {
			return nil, &ParseError{Line: line, Err: fmt.Errorf("more than %d statement lines", MaxStatementLines)}
		}

		id := strings.TrimSpace(rec[col["external_id"]])
		if id == "" {
			return nil, &ParseError{Line: line, Column: "external_id", Err: errors.New("empty")}
		}
		if first, dup := seen[id]; dup {
			return nil, &ParseError{Line: line, Column: "external_id", Err: fmt.Errorf("duplicate of line %d", first)}
		}
		seen[id] = line

		date, err := time.Parse(dateLayout, strings.TrimSpace(rec[col["date"]]))
		if err != nil {
			return nil, &ParseError{Line: line, Column: "date", Err: fmt.Errorf("want YYYY-MM-DD: %w", err)}
		}
		amt, err := money.Parse(strings.TrimSpace(rec[col["amount"]]), cur)
		if err != nil {
			return nil, &ParseError{Line: line, Column: "amount", Err: err}
		}
		if amt == 0 {
			return nil, &ParseError{Line: line, Column: "amount", Err: errors.New("must be non-zero")}
		}
		lines = append(lines, StatementLine{
			ExternalID: id,
			Date:       date,
			Amount:     amt,
			Reference:  strings.TrimSpace(rec[col["reference"]]),
		})
	}
	return lines, nil
}

func csvError(err error, line int) error {
	var pe *csv.ParseError
	if errors.As(err, &pe) {
		line = pe.Line
	}
	return &ParseError{Line: line, Err: err}
}
