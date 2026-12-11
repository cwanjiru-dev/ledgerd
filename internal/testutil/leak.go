// Package testutil holds helpers shared by tests.
package testutil

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// CheckGoroutineLeaks records the goroutine count now and, when the test
// finishes, fails it if the count has not returned to that baseline within
// a grace period. Tests that use it must not call t.Parallel, because
// goroutines from sibling tests would be counted.
//
// This is a dependency-free stand-in for go.uber.org/goleak; it detects
// leaks by count rather than by stack identity, which is sufficient for
// tests that own every goroutine they start.
func CheckGoroutineLeaks(t testing.TB) {
	t.Helper()
	baseline := runtime.NumGoroutine()
	t.Cleanup(func() {
		deadline := time.Now().Add(3 * time.Second)
		for {
			n := runtime.NumGoroutine()
			if n <= baseline {
				return
			}
			if time.Now().After(deadline) {
				buf := make([]byte, 1<<20)
				buf = buf[:runtime.Stack(buf, true)]
				t.Errorf("goroutine leak: %d running, baseline %d\n%s", n, baseline, trim(string(buf)))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func trim(s string) string {
	const maxLen = 8 << 10
	if len(s) > maxLen {
		return s[:maxLen] + "\n... (truncated)"
	}
	return strings.TrimSpace(s)
}
