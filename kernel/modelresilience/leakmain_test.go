package modelresilience

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package if any goroutine outlives the tests. Invoke joins
// its breaker waiters and attempt timers before returning, and every test
// joins the invocations and inner goroutines it starts, so there is no ignore
// list.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
