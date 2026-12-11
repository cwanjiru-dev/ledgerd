package wal

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// The default policy fsyncs on every append; exercise that path end to end,
// including reopening the file.
func TestSyncEveryAppendPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.wal")
	l, err := Open(path, Options{Sync: SyncEveryAppend})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, p := range []string{"a", "bb", "ccc"} {
		if err := l.Append(context.Background(), []byte(p)); err != nil {
			t.Fatalf("Append(%q): %v", p, err)
		}
	}
	if l.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", l.Len())
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(path, Options{Sync: SyncEveryAppend})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := readAll(t, reopened); len(got) != 3 || string(got[2]) != "ccc" {
		t.Fatalf("replayed %q, want [a bb ccc]", got)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	l, _ := openTemp(t)
	if err := l.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := l.Append(context.Background(), []byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append after Close err = %v, want ErrClosed", err)
	}
}

func TestOpenInMissingDirectoryFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no", "such", "dir", "x.wal")
	if _, err := Open(path, Options{}); err == nil {
		t.Fatal("Open in a missing directory succeeded")
	}
}
