package modelresilience

import (
	"context"
	"time"
)

// Clock supplies the explicit time domain for breaker cooldowns, backoff, and
// timeouts. Implementations support concurrent Now and Wait calls. There is no
// wall-clock default.
//
// Clock has the same method set as resourcegroup.Clock, so one clock value can
// serve both SessionRuntime and this package without importing residency.
type Clock interface {
	// Now returns the current time in this clock's domain.
	Now() time.Time
	// Wait returns nil once until is reached (immediately if it already has), or
	// ctx.Err() if ctx is canceled first. It retains no ctx afterward.
	Wait(ctx context.Context, until time.Time) error
}
