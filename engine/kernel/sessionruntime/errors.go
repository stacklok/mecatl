package sessionruntime

import "errors"

var (
	// ErrNoInvoker reports Run on a runtime whose Config.Invoker is nil. Nothing
	// is authored or started.
	ErrNoInvoker = errors.New("session runtime has no invoker")
	// ErrNoActiveRun reports WaitRun, RetryRun, or Cancel when this runtime
	// drives no run and holds no unobserved run outcome. A run left active in
	// accepted history by another process, or by a run that stopped needing a
	// reload, is not driven by this runtime; recovering it is deferred (#2665).
	ErrNoActiveRun = errors.New("session runtime has no active run")
	// ErrToolsNotImplemented is the provisional primary error of a run whose
	// accepted model response requested tool calls and that was not canceled:
	// each call is settled as not invoked (unavailable) and the run ends with
	// session.RunEndedError. Real tool execution replaces this stub (#2892).
	ErrToolsNotImplemented = errors.New("session runtime tool execution not implemented")
)
