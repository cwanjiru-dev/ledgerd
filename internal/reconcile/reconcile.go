// Package reconcile matches external statement lines (for example, a bank
// statement for a settlement account) against ledger entries.
//
// Matching is deterministic: the same inputs, in any order, always yield
// the same report. It runs in two passes:
//
//  1. Reference pass: a statement line with a non-empty reference matches
//     the lowest-sequence unmatched entry with the same reference and the
//     same amount.
//  2. Amount/date pass: each remaining line, in (date, external ID) order,
//     matches the unmatched entry with the same amount whose posting date
//     is closest, within the configured window. Ties go to the lower
//     sequence number.
//
// The second pass is greedy, not a globally optimal assignment. Greedy
// matching in a fixed order is predictable and explainable to an operator,
// which matters more here than the rare case where an optimal bipartite
// matching would pair one more line.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

// ErrInvalid reports malformed reconciliation input.
var ErrInvalid = errors.New("reconcile: invalid input")

// DefaultWindowDays is the default amount/date matching window.
const DefaultWindowDays = 3

// StatementLine is one line of an external statement.
type StatementLine struct {
	ExternalID string       `json:"external_id"`
	Date       time.Time    `json:"date"` // calendar date, midnight UTC
	Amount     money.Amount `json:"amount"`
	Reference  string       `json:"reference,omitempty"`
}

// LedgerEntry is an account's net movement in one ledger transaction.
type LedgerEntry struct {
	TxID      string       `json:"tx_id"`
	Seq       uint64       `json:"seq"`
	PostedAt  time.Time    `json:"posted_at"`
	Amount    money.Amount `json:"amount"`
	Reference string       `json:"reference,omitempty"`
}

// Rule names the pass that produced a match.
type Rule string

// Matching rules.
const (
	RuleReference  Rule = "reference"
	RuleAmountDate Rule = "amount_date"
)

// Match pairs a statement line with a ledger entry.
type Match struct {
	Statement StatementLine `json:"statement"`
	Entry     LedgerEntry   `json:"entry"`
	Rule      Rule          `json:"rule"`
	// DayDelta is entry date minus statement date, in days.
	DayDelta int `json:"day_delta"`
}

// Report is the outcome of a reconciliation.
type Report struct {
	Matched            []Match         `json:"matched"`
	UnmatchedStatement []StatementLine `json:"unmatched_statement"`
	UnmatchedLedger    []LedgerEntry   `json:"unmatched_ledger"`
	StatementTotal     money.Amount    `json:"statement_total"`
	LedgerTotal        money.Amount    `json:"ledger_total"`
	// Difference is StatementTotal - LedgerTotal. Zero with no unmatched
	// items means the account is fully reconciled.
	Difference money.Amount `json:"difference"`
}

// Balanced reports whether every item matched and the totals agree.
func (r Report) Balanced() bool {
	return r.Difference == 0 && len(r.UnmatchedStatement) == 0 && len(r.UnmatchedLedger) == 0
}

// Options tunes matching.
type Options struct {
	// WindowDays is the maximum date distance for the amount/date pass.
	// Zero means DefaultWindowDays; negative disables the pass.
	WindowDays int
}

// checkEvery bounds how often the main loops poll ctx.
const checkEvery = 1024

// Reconcile matches statement lines against ledger entries.
func Reconcile(ctx context.Context, stmt []StatementLine, entries []LedgerEntry, opts Options) (Report, error) {
	window := opts.WindowDays
	if window == 0 {
		window = DefaultWindowDays
	}

	lines := append([]StatementLine(nil), stmt...)
	sort.Slice(lines, func(i, j int) bool {
		if !lines[i].Date.Equal(lines[j].Date) {
			return lines[i].Date.Before(lines[j].Date)
		}
		return lines[i].ExternalID < lines[j].ExternalID
	})
	seenExt := make(map[string]struct{}, len(lines))
	for _, l := range lines {
		if _, dup := seenExt[l.ExternalID]; dup {
			return Report{}, fmt.Errorf("%w: duplicate external_id %q", ErrInvalid, l.ExternalID)
		}
		seenExt[l.ExternalID] = struct{}{}
	}

	ents := append([]LedgerEntry(nil), entries...)
	sort.Slice(ents, func(i, j int) bool { return ents[i].Seq < ents[j].Seq })
	for i := 1; i < len(ents); i++ {
		if ents[i].Seq == ents[i-1].Seq {
			return Report{}, fmt.Errorf("%w: duplicate ledger seq %d", ErrInvalid, ents[i].Seq)
		}
	}

	type refKey struct {
		ref    string
		amount money.Amount
	}
	byRef := make(map[refKey][]int)
	byAmount := make(map[money.Amount][]int)
	for i, en := range ents {
		if en.Reference != "" {
			k := refKey{en.Reference, en.Amount}
			byRef[k] = append(byRef[k], i)
		}
		byAmount[en.Amount] = append(byAmount[en.Amount], i)
	}

	usedEntry := make([]bool, len(ents))
	lineMatch := make([]int, len(lines)) // index into ents, or -1
	lineRule := make([]Rule, len(lines))
	for i := range lineMatch {
		lineMatch[i] = -1
	}

	// Pass 1: reference + amount.
	for i, l := range lines {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return Report{}, err
			}
		}
		if l.Reference == "" {
			continue
		}
		for _, j := range byRef[refKey{l.Reference, l.Amount}] {
			if !usedEntry[j] {
				usedEntry[j], lineMatch[i], lineRule[i] = true, j, RuleReference
				break
			}
		}
	}

	// Pass 2: amount + nearest date.
	if window >= 0 {
		for i, l := range lines {
			if i%checkEvery == 0 {
				if err := ctx.Err(); err != nil {
					return Report{}, err
				}
			}
			if lineMatch[i] >= 0 {
				continue
			}
			best, bestDist := -1, 0
			for _, j := range byAmount[l.Amount] { // ascending seq: first wins ties
				if usedEntry[j] {
					continue
				}
				d := abs(dayDelta(l.Date, ents[j].PostedAt))
				if d <= window && (best < 0 || d < bestDist) {
					best, bestDist = j, d
				}
			}
			if best >= 0 {
				usedEntry[best], lineMatch[i], lineRule[i] = true, best, RuleAmountDate
			}
		}
	}

	// Non-nil slices so empty results encode as [] rather than null.
	r := Report{
		Matched:            make([]Match, 0, len(lines)),
		UnmatchedStatement: []StatementLine{},
		UnmatchedLedger:    []LedgerEntry{},
	}
	var err error
	for i, l := range lines {
		if r.StatementTotal, err = r.StatementTotal.Add(l.Amount); err != nil {
			return Report{}, fmt.Errorf("reconcile: statement total: %w", err)
		}
		if j := lineMatch[i]; j >= 0 {
			r.Matched = append(r.Matched, Match{
				Statement: l, Entry: ents[j], Rule: lineRule[i],
				DayDelta: dayDelta(l.Date, ents[j].PostedAt),
			})
		} else {
			r.UnmatchedStatement = append(r.UnmatchedStatement, l)
		}
	}
	for j, en := range ents {
		if r.LedgerTotal, err = r.LedgerTotal.Add(en.Amount); err != nil {
			return Report{}, fmt.Errorf("reconcile: ledger total: %w", err)
		}
		if !usedEntry[j] {
			r.UnmatchedLedger = append(r.UnmatchedLedger, en)
		}
	}
	negLedger, err := r.LedgerTotal.Neg()
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: difference: %w", err)
	}
	if r.Difference, err = r.StatementTotal.Add(negLedger); err != nil {
		return Report{}, fmt.Errorf("reconcile: difference: %w", err)
	}
	return r, nil
}

// dayDelta returns the number of calendar days (UTC) from statement date to
// the ledger posting date.
func dayDelta(stmtDate, postedAt time.Time) int {
	a := truncateDay(stmtDate)
	b := truncateDay(postedAt)
	return int(b.Sub(a).Hours() / 24)
}

func truncateDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
