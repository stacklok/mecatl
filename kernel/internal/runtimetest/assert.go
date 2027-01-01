package runtimetest

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stacklok/mecatl/kernel/session"
)

// LastRunEnded returns the last RunEnded record in snap, failing t if there is
// none.
func LastRunEnded(t testing.TB, snap session.Snapshot) session.RunEndedView {
	t.Helper()
	for i := snap.RecordCount() - 1; i >= 0; i-- {
		if end, ok := snap.RecordAt(i).RunEnded(); ok {
			return end
		}
	}
	t.Fatal("no RunEnded record found in snapshot")
	return session.RunEndedView{}
}

// AssertNoSecrets fails t if any blob contains a non-empty needle. It also
// fails on a vacuous scan: no blobs, no non-empty needles, a needle the scanner
// misses in a planted control, or a non-empty mustContain absent from every
// blob. Failures report indexes, never needle text, so live smoke tests cannot
// disclose credentials.
func AssertNoSecrets(t testing.TB, label string, blobs [][]byte, mustContain string, needles ...string) {
	t.Helper()
	if err := checkNoSecrets(label, blobs, mustContain, needles...); err != nil {
		t.Fatal(err)
	}
}

// ContainsSecret reports whether data contains any non-empty needle. Empty
// needles are ignored, so no needles reports false.
func ContainsSecret(data []byte, needles ...string) bool {
	_, _, ok := findSecret([][]byte{data}, needles...)
	return ok
}

// --- Package-internal helpers ---

// findSecret returns the first blob index and needle index where a non-empty
// needle occurs.
func findSecret(blobs [][]byte, needles ...string) (blob, needle int, ok bool) {
	for bi, b := range blobs {
		for ni, n := range needles {
			if n != "" && bytes.Contains(b, []byte(n)) {
				return bi, ni, true
			}
		}
	}
	return 0, 0, false
}

// --- File-private helpers ---

// checkNoSecrets is AssertNoSecrets without the testing dependency.
func checkNoSecrets(label string, blobs [][]byte, mustContain string, needles ...string) error {
	if len(blobs) == 0 {
		return fmt.Errorf("%s: no bytes captured to scan", label)
	}
	sawNeedle := false
	for _, n := range needles {
		if n == "" {
			continue
		}
		sawNeedle = true
		planted := [][]byte{[]byte("prefix\x00" + n + "\x00suffix")}
		if _, _, ok := findSecret(planted, n); !ok {
			return fmt.Errorf("%s: scanner failed to detect a planted secret needle (positive control)", label)
		}
	}
	if !sawNeedle {
		return fmt.Errorf("%s: no non-empty secret needles provided", label)
	}
	if mustContain != "" {
		if _, _, ok := findSecret(blobs, mustContain); !ok {
			return fmt.Errorf("%s: expected marker %q not found in %d blobs", label, mustContain, len(blobs))
		}
	}
	if bi, ni, ok := findSecret(blobs, needles...); ok {
		return fmt.Errorf("%s: blob %d leaked secret needle #%d (%d bytes)", label, bi, ni, len(needles[ni]))
	}
	return nil
}
