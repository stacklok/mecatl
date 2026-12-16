package toolexec

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Outcome is a terminal tool disposition returned by Executor.Execute. It must
// carry exactly one of Returned, NotInvoked, or Indeterminate, and its
// authoring RunID, RequestID, and CallID must be zero; the driver (Call or
// Batch) supplies the scoped RequestedCallID.
type Outcome = session.ToolDisposition

// Executor prepares and executes one requested tool call. A Call invokes
// Prepare at most once and Execute at most once, never concurrently. A Batch
// runs Classifier.Classify (when implemented) and Prepare sequentially on the
// caller's coordinator goroutine, may overlap Prepare of a later read in a wave
// with Execute of an already-launched earlier read, and may run Execute
// concurrently across worker goroutines for ConcurrencyParallelRead calls in
// the same wave. Both Call and Batch read returned values only while authoring
// the following commit, during which the Session copies them into owned
// canonical bytes. Shared Executor state is implementation-owned and must
// support concurrent Execute calls as well as concurrent Prepare and Execute
// calls across a read wave.
//
// Provisional: hooks, interactive asks, live tool progress, and post-cancel
// release holds are deferred. Unreleased raw tool output must stay
// memory-only inside the Executor and never appear in an Outcome, a
// Preparation, a Diagnostic, or a returned error (errors propagate to callers
// and runtime subscribers).
type Executor interface {
	// Prepare turns the accepted requested call into either effective
	// invocation intent, committed as ToolInvocation, or a known
	// pre-invocation NotInvoked disposition. It must not perform external
	// tool side effects or mutate input backing. ctx is the Call or Batch
	// operation context. An error with a live ctx settles the call as
	// ToolNotInvokedInfrastructureFailed; an error after ctx ends commits
	// nothing.
	//
	// Because Classifier.Classify is the sole scheduling seam and Preparation
	// carries no concurrency class, Prepare must not rewrite a
	// ConcurrencyParallelRead call into an effective mutation or serial barrier;
	// implementations must reject any classification-escalating rewrite as
	// NotInvoked.
	Prepare(ctx context.Context, in PrepareInput) (Preparation, error)

	// Execute runs the accepted effective invocation at most once after final
	// execution admission succeeds. ctx is the gate Admission context, ended
	// on operation cancellation, gate Shutdown, or lease loss, and released as
	// soon as Execute returns. Returned output must be strictly released
	// output bounded against in.Limits; implementations own truncation
	// (ToolCaptureTruncated) or omission. Diagnostic, if set, is retained in
	// durable session history and must already be scrubbed and approved for
	// retention by the producer; retention grants no model disclosure
	// permission. Implementations must detach mutable returned backing from
	// reusable buffers and must not fabricate Returned solely from ctx
	// cancellation or lease loss. With err != nil the Outcome is ignored and
	// the call settles as Indeterminate with omitted output.
	Execute(ctx context.Context, in ExecuteInput) (Outcome, error)
}

// PrepareInput is the immutable input to Executor.Prepare.
type PrepareInput struct {
	// Call is the accepted requested call, including the model's original
	// argument bytes.
	Call session.RequestedCallView
	// Snapshot is the accepted state the call was checked against, for
	// example to read the ToolCatalog.
	Snapshot session.Snapshot
	// Limits is a copy of the Call or Batch's payload limits.
	Limits codec.Limits
}

// ExecuteInput is the immutable input to Executor.Execute.
type ExecuteInput struct {
	// Invocation is the accepted effective ToolInvocation read back from the
	// gate's snapshot, never the requested bytes or the Preparation backing.
	Invocation session.ToolInvocationView
	// Limits is a copy of the Call or Batch's payload limits, against which
	// released output should be bounded.
	Limits codec.Limits
}

// Preparation is Executor.Prepare's result: exactly one of Invocation or
// NotInvoked must be non-nil. Any other shape fails with ErrCaptureFailed.
type Preparation struct {
	// Invocation is effective intent to commit. Its authoring RunID,
	// RequestID, and CallID must be zero, and Prerequisites must be empty:
	// StepInput.Prerequisites (for Call) or Batch scheduling owns prerequisites.
	Invocation *session.ToolInvocation
	// NotInvoked is a known pre-invocation disposition. Its authoring RunID,
	// RequestID, and CallID must be zero, and only its NotInvoked branch may
	// be set. An optional Diagnostic obeys Outcome's retention contract.
	NotInvoked *session.ToolDisposition
}

// valid reports whether p has exactly one branch obeying its authoring
// contract. Payload validity is left to Session authoring.
func (p Preparation) valid() bool {
	switch {
	case p.Invocation != nil && p.NotInvoked == nil:
		inv := p.Invocation
		return inv.RunID == 0 && inv.RequestID == 0 && inv.CallID == 0 && len(inv.Prerequisites) == 0
	case p.NotInvoked != nil && p.Invocation == nil:
		d := p.NotInvoked
		return zeroAuthoringIDs(*d) && d.NotInvoked != nil && d.Returned == nil && d.Indeterminate == nil
	}
	return false
}

// validOutcome reports whether out has zero authoring identities and exactly
// one branch. Payload validity is left to Session authoring.
func validOutcome(out Outcome) bool {
	return zeroAuthoringIDs(out) && dispositionKind(out) != DispositionNone
}

// zeroAuthoringIDs reports whether d leaves its destination for the driver.
func zeroAuthoringIDs(d session.ToolDisposition) bool {
	return d.RunID == 0 && d.RequestID == 0 && d.CallID == 0
}
