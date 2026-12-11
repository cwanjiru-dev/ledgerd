// Package wal implements a single-file, append-only write-ahead log.
//
// File layout:
//
//	+----------------+
//	| magic (8B)     |  "LDGWAL01"
//	+----------------+
//	| frame ...      |
//	+----------------+
//
// Each frame is a 4-byte big-endian payload length, a 4-byte big-endian
// CRC-32C of the payload, and the payload bytes.
//
// Recovery rules (applied by Open):
//
//   - An incomplete final frame (crash during write) is a torn tail and is
//     truncated away. The log remains usable.
//   - A complete final frame whose checksum fails is also treated as a torn
//     tail: some filesystems extend the file size before data reaches disk.
//   - A checksum failure on any frame that is followed by further data, or
//     a length larger than MaxPayload, is real corruption. Open refuses to
//     continue and returns an error wrapping ErrCorrupt. Silently dropping
//     acknowledged records from the middle of a ledger is never acceptable.
package wal

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	magic       = "LDGWAL01"
	headerSize  = int64(len(magic))
	frameHeader = 8

	// MaxPayload bounds a single record. Larger length fields are treated as
	// corruption rather than an allocation request.
	MaxPayload = 16 << 20
)

var (
	// ErrCorrupt reports unrecoverable damage to the log file.
	ErrCorrupt = errors.New("wal: log corrupt")
	// ErrClosed is returned by operations on a closed log.
	ErrClosed = errors.New("wal: log closed")
	// ErrTooLarge is returned when appending a payload above MaxPayload.
	ErrTooLarge = errors.New("wal: payload too large")
	// ErrFailed is returned by every Append after a write or sync failure.
	// fsync errors are not safely retryable on Linux (the kernel may have
	// already dropped the dirty pages), so the log becomes read-only until
	// it is reopened and recovered.
	ErrFailed = errors.New("wal: log failed")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// SyncPolicy controls when appended data is flushed to stable storage.
type SyncPolicy int

const (
	// SyncEveryAppend fsyncs after every Append. Append returning nil means
	// the record survives power loss. This is the default.
	SyncEveryAppend SyncPolicy = iota
	// SyncNever leaves flushing to the OS. Only suitable for tests and
	// throwaway environments.
	SyncNever
)

// Options configures Open.
type Options struct {
	Sync SyncPolicy
}

// RecoveryInfo describes what Open found on disk.
type RecoveryInfo struct {
	Records        int   // valid records present after recovery
	TruncatedBytes int64 // bytes of torn tail removed
}

// Log is an append-only record log. It is safe for concurrent use.
type Log struct {
	mu       sync.Mutex
	f        *os.File
	size     int64 // offset of the end of the last valid frame
	records  int
	policy   SyncPolicy
	closed   bool
	failed   error // sticky; set on write/sync failure
	recovery RecoveryInfo
}

// Open opens or creates the log at path and recovers from any torn tail.
func Open(path string, opts Options) (*Log, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("wal: open %s: %w", path, err)
	}
	l := &Log{f: f, policy: opts.Sync}
	if err := l.recover(path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return l, nil
}

func (l *Log) recover(path string) error {
	st, err := l.f.Stat()
	if err != nil {
		return fmt.Errorf("wal: stat: %w", err)
	}
	if st.Size() == 0 {
		if _, err := l.f.WriteAt([]byte(magic), 0); err != nil {
			return fmt.Errorf("wal: write header: %w", err)
		}
		if err := l.f.Sync(); err != nil {
			return fmt.Errorf("wal: sync header: %w", err)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
		l.size = headerSize
		return nil
	}

	hdr := make([]byte, headerSize)
	if _, err := l.f.ReadAt(hdr, 0); err != nil {
		return fmt.Errorf("%w: reading header: %v", ErrCorrupt, err)
	}
	if string(hdr) != magic {
		return fmt.Errorf("%w: bad magic %q", ErrCorrupt, hdr)
	}

	end, n, err := scan(context.Background(), l.f, st.Size(), nil)
	if err != nil {
		return err
	}
	l.size, l.records = end, n
	l.recovery.Records = n
	if end < st.Size() {
		l.recovery.TruncatedBytes = st.Size() - end
		if err := l.f.Truncate(end); err != nil {
			return fmt.Errorf("wal: truncate torn tail: %w", err)
		}
		if err := l.f.Sync(); err != nil {
			return fmt.Errorf("wal: sync after truncate: %w", err)
		}
	}
	return nil
}

// scan walks frames in [headerSize, fileSize), calling fn for each valid
// payload. It returns the offset just past the last valid frame and the
// number of valid frames. A torn tail is not an error; mid-log corruption is.
func scan(ctx context.Context, r io.ReaderAt, fileSize int64, fn func([]byte) error) (int64, int, error) {
	br := bufio.NewReaderSize(io.NewSectionReader(r, headerSize, fileSize-headerSize), 64<<10)
	off := headerSize
	count := 0
	var hdr [frameHeader]byte
	for {
		if err := ctx.Err(); err != nil {
			return off, count, err
		}
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return off, count, nil // clean end, or torn frame header
			}
			return off, count, fmt.Errorf("wal: read at %d: %w", off, err)
		}
		n := binary.BigEndian.Uint32(hdr[0:4])
		sum := binary.BigEndian.Uint32(hdr[4:8])
		if n > MaxPayload {
			return off, count, fmt.Errorf("%w: frame at offset %d declares %d bytes", ErrCorrupt, off, n)
		}
		frameEnd := off + frameHeader + int64(n)
		if frameEnd > fileSize {
			return off, count, nil // torn payload
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return off, count, fmt.Errorf("wal: read payload at %d: %w", off, err)
		}
		if crc32.Checksum(payload, castagnoli) != sum {
			if frameEnd == fileSize {
				return off, count, nil // unflushed final frame
			}
			return off, count, fmt.Errorf("%w: checksum mismatch in frame at offset %d", ErrCorrupt, off)
		}
		if fn != nil {
			if err := fn(payload); err != nil {
				return off, count, fmt.Errorf("wal: record %d at offset %d: %w", count, off, err)
			}
		}
		off = frameEnd
		count++
	}
}

// Recovery reports what Open found on disk.
func (l *Log) Recovery() RecoveryInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recovery
}

// Len returns the number of records in the log.
func (l *Log) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.records
}

// Replay calls fn with every record in append order. fn must not retain
// the slice beyond the call. Replay holds the log lock, so it must not be
// called from fn and appends block until it returns.
func (l *Log) Replay(ctx context.Context, fn func(payload []byte) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	_, _, err := scan(ctx, l.f, l.size, fn)
	return err
}

// Append writes payload as a single frame.
//
// Contract relied on by callers: if Append returns an error wrapping
// context.Canceled or context.DeadlineExceeded, nothing was written. Any
// other error means the record's durability is unknown.
func (l *Log) Append(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(payload) > MaxPayload {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, len(payload))
	}
	buf := make([]byte, frameHeader+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(buf[4:8], crc32.Checksum(payload, castagnoli))
	copy(buf[frameHeader:], payload)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if l.failed != nil {
		return fmt.Errorf("%w: %w", ErrFailed, l.failed)
	}
	// Checked again under the lock: waiting for the lock may have taken a while.
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := l.f.WriteAt(buf, l.size); err != nil {
		// Best effort: drop any partial frame so later appends start clean.
		_ = l.f.Truncate(l.size)
		l.failed = err
		return fmt.Errorf("wal: write: %w", err)
	}
	if l.policy == SyncEveryAppend {
		if err := l.f.Sync(); err != nil {
			l.failed = err
			return fmt.Errorf("wal: sync: %w", err)
		}
	}
	l.size += int64(len(buf))
	l.records++
	return nil
}

// Close flushes and closes the log. It is idempotent.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	syncErr := l.f.Sync()
	closeErr := l.f.Close()
	if syncErr != nil {
		return fmt.Errorf("wal: sync on close: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("wal: close: %w", closeErr)
	}
	return nil
}

// syncDir fsyncs a directory so a newly created file's entry is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("wal: open dir: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("wal: sync dir: %w", err)
	}
	return nil
}
