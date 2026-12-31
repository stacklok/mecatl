package sessionruntime

// Observer receives non-droppable host-level notifications from a
// SessionRuntime. The zero value is a no-op, and nil callbacks are skipped.
//
// Callbacks fire even with zero subscribers, are never invoked under
// SessionRuntime locks, and may run concurrently on different goroutines.
// Panics are not recovered. Callbacks must be fast and non-blocking, and must
// not call blocking SessionRuntime methods such as Shutdown or Run.Wait.
type Observer struct {
	// OnWorkAbandoned is called once when canceled work is abandoned (see
	// AbandonedWork and AbandonReason), synchronously before its
	// sessiongate.Admission is released (so it must not wait for
	// OnAbandonedWorkExited). It may fire after subscriptions close or after
	// Shutdown returns sessiongate.ErrUnresolvedWork, and happens before
	// OnAbandonedWorkExited for the same work.
	OnWorkAbandoned func(AbandonedWork)
	// OnAbandonedWorkExited is called when an abandoned call finally returns,
	// even after subscriptions close or Shutdown returns
	// sessiongate.ErrUnresolvedWork.
	OnAbandonedWorkExited func(AbandonedWork)
}
