package resourcegroup

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Clock supplies the explicit, deterministic time domain for lease validity,
// retries, and timeouts. Implementations support concurrent Now and Wait calls.
// There is no wall-clock default.
type Clock interface {
	// Now returns the current time in this clock's domain.
	Now() time.Time
	// Wait returns nil once until is reached (immediately if it already has), or
	// ctx.Err() if ctx is canceled first. It retains no ctx afterward.
	Wait(ctx context.Context, until time.Time) error
}

// ManagerConfig fixes Manager dependencies and lifecycle bounds; there are no
// defaults. NewManager copies it. Validate never calls dependencies.
type ManagerConfig struct {
	// ResolveStorage is required. It returns the backend for an existing group
	// without claiming it; the Manager verifies the returned GroupID. Errors fail
	// the open without retry.
	ResolveStorage func(context.Context, groupid.GroupID) (groupstorage.Backend, error)
	// Clock is required and supplies time and cancellation-aware waits.
	Clock Clock
	// LeaseDuration is the positive TTL requested by every Claim and Renew.
	LeaseDuration time.Duration
	// RenewInterval is the positive delay between renewals and must be less than
	// LeaseDuration.
	RenewInterval time.Duration
	// AttemptTimeout is the positive bound on each storage call. Renewals are
	// further bounded by the remaining local lease validity.
	AttemptTimeout time.Duration
	// RetryInterval is the positive delay after a transient Claim or Renew error.
	RetryInterval time.Duration
	// ShutdownTimeout is the positive bound on waiting for resources during
	// involuntary lease-loss teardown, including loss during a graceful drain.
	ShutdownTimeout time.Duration
}

// Validate returns ErrInvalidConfig unless the dependencies are set, all
// durations are positive, and RenewInterval is less than LeaseDuration.
func (c ManagerConfig) Validate() error {
	if c.ResolveStorage == nil || c.Clock == nil ||
		c.LeaseDuration <= 0 || c.RenewInterval <= 0 || c.AttemptTimeout <= 0 ||
		c.RetryInterval <= 0 || c.ShutdownTimeout <= 0 ||
		c.RenewInterval >= c.LeaseDuration {
		return ErrInvalidConfig
	}
	return nil
}

// --- Package-internal caller surface ---

// withClockTimeout derives a context from parent canceled once clock reaches
// clock.Now()+d. One helper goroutine waits on the clock; stop cancels the
// context and joins that goroutine before returning, so no goroutine outlives
// stop. Callers must call stop exactly once.
func withClockTimeout(parent context.Context, clock Clock, d time.Duration) (context.Context, func()) {
	deadline := clock.Now().Add(d)
	inner, cancel := context.WithCancelCause(parent)
	expired := new(atomic.Bool)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if clock.Wait(inner, deadline) == nil && inner.Err() == nil {
			// Publish expiry before cancellation so Err never observes a
			// cancellation without its cause.
			expired.Store(true)
			cancel(context.DeadlineExceeded)
		}
	}()
	return &timeoutCtx{Context: inner, expired: expired}, func() {
		cancel(context.Canceled)
		<-done
	}
}

// --- File-private state and helpers ---

// timeoutCtx is a context canceled when its Clock reaches its target time. Err
// reports context.DeadlineExceeded when the clock fired before any other
// cancellation. It deliberately does not override Deadline() with the injected
// Clock's time domain, because callers and storage clients interpret
// context.Deadline() as wall-clock time.
type timeoutCtx struct {
	context.Context
	expired *atomic.Bool
}

// Err reports DeadlineExceeded after clock expiry, otherwise the parent's error.
func (c *timeoutCtx) Err() error {
	err := c.Context.Err()
	if err != nil && c.expired.Load() {
		return context.DeadlineExceeded
	}
	return err
}
