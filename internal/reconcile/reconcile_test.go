package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

func day(s string) time.Time {
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

func entry(seq uint64, posted string, amt money.Amount, ref string) LedgerEntry {
	return LedgerEntry{TxID: fmt.Sprintf("tx_%012d", seq), Seq: seq, PostedAt: day(posted).Add(10 * time.Hour), Amount: amt, Reference: ref}
}

func TestReconcileRules(t *testing.T) {
	t.Parallel()
	stmt := []StatementLine{
		{ExternalID: "b1", Date: day("2026-03-01"), Amount: 500, Reference: "INV-1"},
		{ExternalID: "b2", Date: day("2026-03-02"), Amount: 250},                    // amount/date
		{ExternalID: "b3", Date: day("2026-03-10"), Amount: 999},                    // no counterpart
		{ExternalID: "b4", Date: day("2026-03-05"), Amount: 75, Reference: "WRONG"}, // ref misses, date hits
		{ExternalID: "b5", Date: day("2026-03-20"), Amount: 250},                    // outside window
	}
	entries := []LedgerEntry{
		entry(1, "2026-03-01", 500, "INV-1"),
		entry(2, "2026-03-03", 250, ""),
		entry(3, "2026-03-04", 75, "INV-9"),
		entry(4, "2026-03-01", 40, ""), // unmatched
		entry(5, "2026-03-09", 250, ""),
	}
	r, err := Reconcile(context.Background(), stmt, entries, Options{})
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, m := range r.Matched {
		got[m.Statement.ExternalID] = fmt.Sprintf("%s/%s/%d", m.Entry.TxID[len(m.Entry.TxID)-1:], m.Rule, m.DayDelta)
	}
	want := map[string]string{
		"b1": "1/reference/0",
		"b2": "2/amount_date/1",
		"b4": "3/amount_date/-1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matches = %v, want %v", got, want)
	}
	if len(r.UnmatchedStatement) != 2 || r.UnmatchedStatement[0].ExternalID != "b3" || r.UnmatchedStatement[1].ExternalID != "b5" {
		t.Fatalf("unmatched statement = %+v", r.UnmatchedStatement)
	}
	if len(r.UnmatchedLedger) != 2 || r.UnmatchedLedger[0].Seq != 4 || r.UnmatchedLedger[1].Seq != 5 {
		t.Fatalf("unmatched ledger = %+v", r.UnmatchedLedger)
	}
	if r.StatementTotal != 2074 || r.LedgerTotal != 1115 || r.Difference != 959 || r.Balanced() {
		t.Fatalf("totals = %d/%d/%d", r.StatementTotal, r.LedgerTotal, r.Difference)
	}
}

func TestEmptyResultsEncodeAsArrays(t *testing.T) {
	t.Parallel()
	r, err := Reconcile(context.Background(), nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "null") {
		t.Fatalf("empty report contains null: %s", b)
	}
}

func TestClosestDateWinsThenLowestSeq(t *testing.T) {
	t.Parallel()
	stmt := []StatementLine{{ExternalID: "x", Date: day("2026-05-10"), Amount: 100}}
	entries := []LedgerEntry{
		entry(7, "2026-05-08", 100, ""),
		entry(3, "2026-05-12", 100, ""),
		entry(9, "2026-05-11", 100, ""),
		entry(8, "2026-05-09", 100, ""),
	}
	r, err := Reconcile(context.Background(), stmt, entries, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Matched[0].Entry.Seq != 8 { // seq 8 and 9 are both 1 day away; 8 is lower
		t.Fatalf("matched seq %d, want 8", r.Matched[0].Entry.Seq)
	}
}

func TestWindowDisabled(t *testing.T) {
	t.Parallel()
	stmt := []StatementLine{{ExternalID: "x", Date: day("2026-05-10"), Amount: 100}}
	entries := []LedgerEntry{entry(1, "2026-05-10", 100, "")}
	r, err := Reconcile(context.Background(), stmt, entries, Options{WindowDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Matched) != 0 {
		t.Fatalf("amount/date pass ran with window disabled")
	}
}

func TestDuplicateInputsRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dupStmt := []StatementLine{{ExternalID: "a", Date: day("2026-01-01"), Amount: 1}, {ExternalID: "a", Date: day("2026-01-02"), Amount: 2}}
	if _, err := Reconcile(ctx, dupStmt, nil, Options{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dup statement: %v", err)
	}
	dupEntries := []LedgerEntry{entry(1, "2026-01-01", 1, ""), entry(1, "2026-01-01", 1, "")}
	if _, err := Reconcile(ctx, nil, dupEntries, Options{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dup entries: %v", err)
	}
}

func TestReconcileHonoursContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Reconcile(ctx, []StatementLine{{ExternalID: "a", Date: day("2026-01-01"), Amount: 1}}, nil, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// TestDeterministicAndPartitioning checks two properties on random inputs:
// the report does not depend on input order, and every input item appears
// in the report exactly once.
func TestDeterministicAndPartitioning(t *testing.T) {
	t.Parallel()
	for seed := range uint64(50) {
		rng := rand.New(rand.NewPCG(seed, 99))
		base := day("2026-01-01")
		var stmt []StatementLine
		var ents []LedgerEntry
		for i := range 60 {
			amt := money.Amount(1 + rng.IntN(8)*100)
			ref := ""
			if rng.IntN(3) == 0 {
				ref = fmt.Sprintf("R%d", rng.IntN(10))
			}
			stmt = append(stmt, StatementLine{
				ExternalID: fmt.Sprintf("s%03d", i), Date: base.AddDate(0, 0, rng.IntN(20)), Amount: amt, Reference: ref,
			})
			ents = append(ents, LedgerEntry{
				TxID: fmt.Sprint("tx", i), Seq: uint64(i + 1), PostedAt: base.AddDate(0, 0, rng.IntN(20)).Add(time.Hour),
				Amount: money.Amount(1 + rng.IntN(8)*100), Reference: ref,
			})
		}
		r1, err := Reconcile(context.Background(), stmt, ents, Options{})
		if err != nil {
			t.Fatal(err)
		}
		rng.Shuffle(len(stmt), func(i, j int) { stmt[i], stmt[j] = stmt[j], stmt[i] })
		rng.Shuffle(len(ents), func(i, j int) { ents[i], ents[j] = ents[j], ents[i] })
		r2, err := Reconcile(context.Background(), stmt, ents, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(r1, r2) {
			t.Fatalf("seed %d: report depends on input order", seed)
		}

		if n := len(r1.Matched) + len(r1.UnmatchedStatement); n != len(stmt) {
			t.Fatalf("seed %d: statement lines accounted %d of %d", seed, n, len(stmt))
		}
		if n := len(r1.Matched) + len(r1.UnmatchedLedger); n != len(ents) {
			t.Fatalf("seed %d: ledger entries accounted %d of %d", seed, n, len(ents))
		}
		usedSeq := map[uint64]bool{}
		for _, m := range r1.Matched {
			if usedSeq[m.Entry.Seq] {
				t.Fatalf("seed %d: entry %d matched twice", seed, m.Entry.Seq)
			}
			usedSeq[m.Entry.Seq] = true
			if m.Statement.Amount != m.Entry.Amount {
				t.Fatalf("seed %d: matched differing amounts", seed)
			}
		}
	}
}

func TestParseCSV(t *testing.T) {
	t.Parallel()
	in := "\ufeffDate,Amount,External_ID,Reference,Narrative\n" +
		"2026-03-01,12.50,bank-1,INV-1,card\n" +
		"2026-03-02,-3.00,bank-2,,fee\n"
	lines, err := ParseCSV(strings.NewReader(in), "USD")
	if err != nil {
		t.Fatal(err)
	}
	want := []StatementLine{
		{ExternalID: "bank-1", Date: day("2026-03-01"), Amount: 1250, Reference: "INV-1"},
		{ExternalID: "bank-2", Date: day("2026-03-02"), Amount: -300},
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("got %+v", lines)
	}
}

func TestParseCSVErrors(t *testing.T) {
	t.Parallel()
	hdr := "external_id,date,amount,reference\n"
	tests := []struct {
		name, in, column string
		line             int
	}{
		{"empty", "", "", 1},
		{"missing column", "external_id,date,amount\n", "reference", 1},
		{"duplicate column", "external_id,date,amount,reference,date\n", "date", 1},
		{"bad date", hdr + "a,03/01/2026,1.00,\n", "date", 2},
		{"bad amount", hdr + "a,2026-03-01,1.001,\n", "amount", 2},
		{"zero amount", hdr + "a,2026-03-01,0,\n", "amount", 2},
		{"empty id", hdr + " ,2026-03-01,1,\n", "external_id", 2},
		{"duplicate id", hdr + "a,2026-03-01,1,\na,2026-03-02,2,\n", "external_id", 3},
		{"ragged row", hdr + "a,2026-03-01\n", "", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseCSV(strings.NewReader(tt.in), "USD")
			var pe *ParseError
			if !errors.As(err, &pe) || !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ParseError", err)
			}
			if pe.Line != tt.line || pe.Column != tt.column {
				t.Fatalf("located at line %d column %q, want %d %q (%v)", pe.Line, pe.Column, tt.line, tt.column, err)
			}
		})
	}
}

func FuzzParseCSV(f *testing.F) {
	f.Add("external_id,date,amount,reference\na,2026-01-01,1.00,r\n")
	f.Add("reference,amount,date,external_id\n\"x,y\",-0.01,2026-12-31,id\n")
	f.Add("external_id,date,amount,reference\n\"unterminated")
	f.Fuzz(func(t *testing.T, in string) {
		lines, err := ParseCSV(strings.NewReader(in), "USD")
		if err != nil {
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("error outside ErrInvalid class: %v", err)
			}
			return
		}
		ids := map[string]bool{}
		for _, l := range lines {
			if l.ExternalID == "" || l.Amount == 0 || ids[l.ExternalID] {
				t.Fatalf("parser accepted invalid line %+v", l)
			}
			ids[l.ExternalID] = true
		}
		// Anything parseable must reconcile without error against itself.
		var ents []LedgerEntry
		for i, l := range lines {
			ents = append(ents, LedgerEntry{Seq: uint64(i + 1), PostedAt: l.Date, Amount: l.Amount, Reference: l.Reference})
		}
		r, err := Reconcile(context.Background(), lines, ents, Options{})
		if err != nil {
			if errors.Is(err, money.ErrOverflow) {
				return
			}
			t.Fatalf("Reconcile: %v", err)
		}
		if !r.Balanced() {
			t.Fatalf("self-reconciliation not balanced: %+v", r)
		}
	})
}
