package sessionruntime

// Observer receives non-droppable host-level notifications from a
// SessionRuntime. The zero value is a no-op, and nil callbacks are skipped.
//
// Callbacks fire even with zero subscribers, are never invoked under
// SessionRuntime locks, and may run concurrently on different goroutines.
// Panics are not recovered. Callbacks must be fast and non-blocking, and must
// not call blocking SessionRuntime methods such as Shutdown or Run.Wait.
type Observer struct {
	// OnWorkAbandoned is called once when the runtime stops waiting for canceled
	// external work (see Config.SettlementTimeout). It runs synchronously before
	// the call's sessiongate.Admission is released, so it must not wait for
	// OnAbandonedWorkExited. It also fires when abandonment is triggered by a
	// Shutdown drain (including involuntary lease loss, where resourcegroup
	// passes an already-canceled drainCtx so even cooperative calls still
	// unwinding at lease loss may emit AbandonShutdownDrain followed by
	// OnAbandonedWorkExited), after subscriptions close, or after Shutdown has
	// returned sessiongate.ErrUnresolvedWork. Elapsed is the post-cancellation
	// wait until abandonment. For one AbandonedWork, OnWorkAbandoned happens
	// before OnAbandonedWorkExited.
	OnWorkAbandoned func(AbandonedWork)
	// OnAbandonedWorkExited is called when an abandoned call finally returns,
	// strictly after OnWorkAbandoned for the same AbandonedWork. It may fire on
	// a late-exiting goroutine after subscriptions close or after Shutdown has
	// returned sessiongate.ErrUnresolvedWork. Elapsed is the total
	// post-cancellation duration until that return.
	OnAbandonedWorkExited func(AbandonedWork)
}
