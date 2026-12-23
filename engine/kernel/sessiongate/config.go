package sessiongate

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Config fixes a Gate's dependencies; there are no defaults. New copies it.
type Config struct {
	// Clock supplies the deterministic time domain for CommitTimeout. Required.
	Clock resourcegroup.Clock
	// CommitTimeout bounds each storage SubmitCommit attempt. Required (> 0).
	CommitTimeout time.Duration
	// Reload optionally reconstructs a fresh *session.Session on explicit
	// Gate.Reload. It must return a Session for the gate's SessionID whose
	// ownership transfers to the gate. Nil disables Reload.
	Reload func(context.Context) (*session.Session, error)
	// OnCommit optionally observes every locally applied accepted commit. Nil
	// disables notification.
	//
	// It is called synchronously on the Commit or Retry caller's goroutine,
	// exactly once per attempt that returns Accepted with a nil error,
	// including accepted-with-newer-head (res.ReloadRequired). It is not called
	// for author failures, rejections, unknown acceptance, or
	// session.ErrAcceptedApply, whose acceptance did not apply locally. prev is
	// the gate's previous cached snapshot and next the newly cached one, so
	// successive calls chain prev to the prior next until an explicit Reload
	// installs a new snapshot without notification.
	//
	// While it runs, Snapshot reads proceed and already return next, competing
	// Commit, Retry, and Reload calls fail with ErrBusy, and Shutdown waits for
	// it, so notifications are strictly ordered with acceptance. It must not
	// call Commit, Retry, Reload, or Shutdown on the same gate. A panic
	// propagates to the Commit or Retry caller after the slot is released and
	// does not mark the gate reload-required.
	OnCommit func(prev, next session.Snapshot, res session.CommitResult)
}

// Validate checks required dependencies without calling them. It returns
// ErrInvalid for a nil Clock or a non-positive CommitTimeout.
func (c Config) Validate() error {
	if c.Clock == nil || c.CommitTimeout <= 0 {
		return ErrInvalid
	}
	return nil
}

// --- Package-internal caller surface ---

// withClockTimeout derives a context from parent canceled once clock reaches
// clock.Now()+d. One helper goroutine waits on the clock; stop cancels the
// context and joins that goroutine before returning, so no goroutine outlives
// stop. Callers must call stop exactly once. It mirrors resourcegroup's private
// helper so commit attempts never use wall-clock timers.
func withClockTimeout(parent context.Context, clock resourcegroup.Clock, d time.Duration) (context.Context, func()) {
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

// timeoutCtx reports context.DeadlineExceeded when the clock fired before any
// other cancellation. It deliberately does not override Deadline() with the
// injected Clock's time domain, because callers and storage clients interpret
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
