package anthropic

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain installs a goroutine-leak gate over the provisional Anthropic kernel
// adapter. Every streaming test must unwind its SSE reader and HTTP client
// cleanly on completion, error, or cancellation.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
