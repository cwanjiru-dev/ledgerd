package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func openTemp(t *testing.T) (*Log, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.wal")
	l, err := Open(path, Options{Sync: SyncNever})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, path
}

func readAll(t *testing.T, l *Log) [][]byte {
	t.Helper()
	var out [][]byte
	err := l.Replay(context.Background(), func(p []byte) error {
		out = append(out, bytes.Clone(p))
		return nil
	})
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return out
}

func TestAppendReplayReopen(t *testing.T) {
	t.Parallel()
	l, path := openTemp(t)
	ctx := context.Background()
	want := [][]byte{[]byte("alpha"), {}, []byte("gamma")}
	for _, p := range want {
		if err := l.Append(ctx, p); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	l2, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer l2.Close()
	if got := l2.Recovery(); got.Records != 3 || got.TruncatedBytes != 0 {
		t.Fatalf("recovery = %+v", got)
	}
	got := readAll(t, l2)
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("record %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestTornTailIsTruncated(t *testing.T) {
	t.Parallel()
	l, path := openTemp(t)
	ctx := context.Background()
	for i := range 3 {
		if err := l.Append(ctx, []byte(fmt.Sprintf("rec-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	full, _ := os.Stat(path)

	// Simulate a crash mid-write: a frame header promising more bytes than exist.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0, 0, 0, 50, 1, 2, 3, 4, 'x', 'y'}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	l2, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("Open with torn tail: %v", err)
	}
	defer l2.Close()
	rec := l2.Recovery()
	if rec.Records != 3 || rec.TruncatedBytes != 10 {
		t.Fatalf("recovery = %+v", rec)
	}
	after, _ := os.Stat(path)
	if after.Size() != full.Size() {
		t.Fatalf("size after recovery %d, want %d", after.Size(), full.Size())
	}
	if err := l2.Append(ctx, []byte("rec-3")); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, l2); len(got) != 4 || string(got[3]) != "rec-3" {
		t.Fatalf("after append: %q", got)
	}
}

func TestBadChecksumOnFinalFrameIsTornTail(t *testing.T) {
	t.Parallel()
	l, path := openTemp(t)
	ctx := context.Background()
	_ = l.Append(ctx, []byte("keep"))
	_ = l.Append(ctx, []byte("lose"))
	_ = l.Close()

	flipLastByte(t, path)
	l2, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer l2.Close()
	if got := readAll(t, l2); len(got) != 1 || string(got[0]) != "keep" {
		t.Fatalf("records = %q", got)
	}
}

func TestMidLogCorruptionIsFatal(t *testing.T) {
	t.Parallel()
	l, path := openTemp(t)
	ctx := context.Background()
	_ = l.Append(ctx, []byte("first"))
	_ = l.Append(ctx, []byte("second"))
	_ = l.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[headerSize+frameHeader] ^= 0xff // first byte of the first payload
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Open(path, Options{})
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open error = %v, want ErrCorrupt", err)
	}
}

func TestBadMagic(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.wal")
	if err := os.WriteFile(path, []byte("NOTAWAL!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
}

func TestAppendHonoursContextAndClose(t *testing.T) {
	t.Parallel()
	l, _ := openTemp(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Append(ctx, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if l.Len() != 0 {
		t.Fatalf("canceled append wrote a record")
	}
	if err := l.Append(context.Background(), make([]byte, MaxPayload+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	_ = l.Close()
	if err := l.Append(context.Background(), []byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestReplayCallbackErrorIsWrapped(t *testing.T) {
	t.Parallel()
	l, _ := openTemp(t)
	_ = l.Append(context.Background(), []byte("a"))
	sentinel := errors.New("boom")
	err := l.Replay(context.Background(), func([]byte) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want wrapped sentinel", err)
	}
}

func TestConcurrentAppends(t *testing.T) {
	t.Parallel()
	l, path := openTemp(t)
	const writers, each = 8, 50
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := l.Append(context.Background(), []byte(fmt.Sprintf("%d-%d", w, i))); err != nil {
					t.Errorf("Append: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	_ = l.Close()

	l2, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	got := readAll(t, l2)
	if len(got) != writers*each {
		t.Fatalf("got %d records, want %d", len(got), writers*each)
	}
	seen := make(map[string]bool, len(got))
	for _, r := range got {
		if seen[string(r)] {
			t.Fatalf("duplicate record %q", r)
		}
		seen[string(r)] = true
	}
}

func flipLastByte(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// FuzzOpen feeds arbitrary bytes after a valid header. Open must never panic,
// and whenever it succeeds the recovered log must be self-consistent and
// appendable.
func FuzzOpen(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 1, 0, 0, 0, 0, 'a'})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, tail []byte) {
		path := filepath.Join(t.TempDir(), "fuzz.wal")
		if err := os.WriteFile(path, append([]byte(magic), tail...), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := Open(path, Options{Sync: SyncNever})
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("unexpected error class: %v", err)
			}
			return
		}
		defer l.Close()
		n := 0
		if err := l.Replay(context.Background(), func([]byte) error { n++; return nil }); err != nil {
			t.Fatalf("Replay after successful Open: %v", err)
		}
		if n != l.Recovery().Records {
			t.Fatalf("replayed %d, recovery says %d", n, l.Recovery().Records)
		}
		if err := l.Append(context.Background(), []byte("post-recovery")); err != nil {
			t.Fatalf("Append after recovery: %v", err)
		}
		if l.Len() != n+1 {
			t.Fatalf("Len = %d, want %d", l.Len(), n+1)
		}
	})
}
