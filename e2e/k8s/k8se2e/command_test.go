//go:build kind_e2e

package k8se2e

import "testing"

func TestBoundedDrainWriterKeepsDrainingAfterCaptureLimit(t *testing.T) {
	t.Parallel()
	writer := &BoundedDrainWriter{Limit: 8}
	for _, chunk := range []string{"abcd", "efgh", "secret-tail"} {
		n, err := writer.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", chunk, n, err, len(chunk))
		}
	}
	if got := writer.String(); got != "abcdefgh" {
		t.Fatalf("captured output = %q (len %d), want exact 8-byte prefix", got, len(got))
	}
}
