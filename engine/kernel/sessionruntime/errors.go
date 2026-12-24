package sessionruntime

import "errors"

var (
	// ErrNoInvoker reports StartRun on a runtime whose Config.Invoker is nil.
	// Nothing is authored or started.
	ErrNoInvoker = errors.New("session runtime has no invoker")
	// ErrRunEnded reports Run.Cancel or Run.RetryCommit on a run that has reached
	// RunStateDone. It never refers to, or affects, any later run.
	ErrRunEnded = errors.New("session runtime run has ended")
	// ErrSubscriptionClosed reports Subscription.Next after Close.
	ErrSubscriptionClosed = errors.New("session runtime subscription closed")
	// ErrSubscriberLagged reports Subscription.Next on a subscription that
	// could not queue a structural event within SubscribeOptions.Buffer. The
	// subscription has been dropped; resubscribe to resynchronize.
	ErrSubscriberLagged = errors.New("session runtime subscriber lagged")
	// ErrSettlementTimeout is joined onto Run.Wait's error and
	// RunEndedEvent.Err when Config.SettlementTimeout expires while the runtime
	// waits for an already-admitted Invoker.Invoke or ToolExecutor.Execute call
	// to return after cancellation, so the call was abandoned. It is not joined
	// when Shutdown's drain context expires first (AbandonShutdownDrain), which
	// instead surfaces as sessiongate.ErrUnresolvedWork from Shutdown.
	ErrSettlementTimeout = errors.New("session runtime settlement timeout")
)
