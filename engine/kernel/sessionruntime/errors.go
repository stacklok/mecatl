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
	// ErrToolsNotImplemented is the provisional primary error of a run whose
	// accepted model response requested tool calls and that was not canceled:
	// each call is settled as not invoked (unavailable) and the run ends with
	// session.RunEndedError. Real tool execution replaces this stub (#2892).
	ErrToolsNotImplemented = errors.New("session runtime tool execution not implemented")
)
