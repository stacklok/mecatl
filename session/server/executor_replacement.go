package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

// runWaitDeadline covers executor termination grace, scheduling, volume
// reattachment, and a first image pull.
const (
	runWaitDeadline   = 3 * time.Minute
	reentryBackoffMin = 100 * time.Millisecond
	reentryBackoffMax = 2 * time.Second
)

// reenterAfterExecutorReplacement runs entry, which takes and releases the
// session's run-entry lock. While entry fails with ErrExecutorReplacing, it
// waits for the executor holding no session lock, then runs entry again.
func reenterAfterExecutorReplacement[T any](
	ctx context.Context,
	s *Service,
	id session.SessionID,
	entry func() (T, error),
) (T, error) {
	out, err := entry()
	awaiter, ok := s.cfg.ExecutionAccess.(ExecutorAwaiter)
	if !ok || !errors.Is(err, ErrExecutorReplacing) {
		return out, err
	}
	wait := s.executorWait
	if wait <= 0 {
		wait = runWaitDeadline
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if s.drainCtx != nil {
		defer context.AfterFunc(s.drainCtx, cancel)()
	}
	for delay := reentryBackoffMin; errors.Is(err, ErrExecutorReplacing); {
		if waitErr := s.awaitExecutor(waitCtx, id, awaiter, delay); waitErr != nil {
			var zero T
			switch {
			case s.draining.Load():
				return zero, fmt.Errorf("%w: %q", ErrUnavailable, id)
			case waitCtx.Err() != nil:
				return zero, err
			default:
				return zero, waitErr
			}
		}
		delay = min(2*delay, reentryBackoffMax)
		out, err = entry()
	}
	return out, err
}

// awaitExecutor pauses for delay, so a provider that keeps refusing the run
// is not re-entered in a tight loop, then waits for the session's executor.
func (s *Service) awaitExecutor(
	ctx context.Context,
	id session.SessionID,
	awaiter ExecutorAwaiter,
	delay time.Duration,
) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return err
	}
	return awaiter.AwaitExecutor(ctx, ExecutorAwaitRequest{
		Ref:       sess.EnvironmentRef,
		Principal: sess.Owner,
		BindingID: sess.ID,
	})
}
