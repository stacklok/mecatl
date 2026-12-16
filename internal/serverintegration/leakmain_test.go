package serverintegration

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain installs the same goroutine-leak gate as the server's own tests,
// with no ignore list: anything that lingers after these tests is a finding.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
