package modelexec

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Invoker executes one immutable logical model request.
//
// Provisional: non-streaming single-outcome contract for #2891 (including the
// err != nil wins / ignores partial Outcome rule); revisit when the #2664
// streaming slice defines progress events, bounded assembly, and partial-output
// cancellation.
type Invoker interface {
	// Invoke executes req once and returns either a canonical Outcome
	// (with err == nil, carrying exactly one of Response or Failure) or an
	// unobserved abort/cancellation error (with zero Outcome; if err != nil,
	// any returned Outcome is ignored). Implementations must not mutate req,
	// must detach returned Response/Failure/Usage backing from reusable buffers,
	// and must not fabricate InvocationFailure solely from ctx cancellation or
	// lease loss.
	Invoke(ctx context.Context, req modelrequest.Request) (Outcome, error)
}

// Outcome carries one canonical terminal model observation (exactly one of
// Response or Failure non-nil) plus optional best-effort Usage.
//
// Payload RunID and RequestID fields must be zero; the Interaction supplies the
// request identity. The Interaction reads the pointed-to values only while
// authoring the outcome commit, during which the Session copies them into owned
// canonical bytes, so later mutation by the Invoker cannot alter history.
type Outcome struct {
	// Response is a complete model response, or nil.
	Response *session.ModelResponse
	// Failure is a normalized observed invocation failure, or nil.
	Failure *session.InvocationFailure
	// Usage is an optional active usage report correlated to the request. Nil
	// records no usage.
	Usage *session.UsageReport
}
