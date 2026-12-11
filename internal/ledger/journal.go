package ledger

import (
	"bytes"
	"context"
	"sync"
)

// Journal is the durable record of every state change. *wal.Log satisfies it.
//
// Append contract: when Append returns nil, the record is durable. When it
// returns an error wrapping context.Canceled or context.DeadlineExceeded,
// nothing was written. Any other error leaves durability unknown, and the
// engine stops accepting writes (fail-stop) rather than risk its in-memory
// state diverging from what a later replay would produce.
type Journal interface {
	Append(ctx context.Context, payload []byte) error
	Replay(ctx context.Context, fn func(payload []byte) error) error
}

// MemoryJournal is an in-process Journal for tests and ephemeral servers.
type MemoryJournal struct {
	mu      sync.Mutex
	records [][]byte
}

// NewMemoryJournal returns an empty in-memory journal.
func NewMemoryJournal() *MemoryJournal { return &MemoryJournal{} }

// Append stores a copy of payload.
func (j *MemoryJournal) Append(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.records = append(j.records, bytes.Clone(payload))
	return nil
}

// Replay calls fn for each stored record in order.
func (j *MemoryJournal) Replay(ctx context.Context, fn func(payload []byte) error) error {
	j.mu.Lock()
	recs := j.records[:len(j.records):len(j.records)]
	j.mu.Unlock()
	for _, r := range recs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

// Len returns the number of stored records.
func (j *MemoryJournal) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.records)
}
