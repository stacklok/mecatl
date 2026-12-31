package toolexec

import (
	"context"
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Concurrency is the closed in-memory scheduling class of one requested tool
// call. The zero value is ConcurrencySerial so omitted or default
// classification is always safe.
type Concurrency int

const (
	// ConcurrencySerial marks a call that must run as a serial barrier: it
	// cannot prepare or execute until all earlier calls in the response have
	// settled, and no later call in the response may prepare or execute until it
	// settles. Use this for mutating tools, argument-dependent parent-mutating
	// calls, or any call requiring exclusive execution.
	ConcurrencySerial Concurrency = iota
	// ConcurrencyParallelRead marks a read-only call eligible to overlap with
	// adjacent ConcurrencyParallelRead calls in the same wave and commit its
	// ToolDisposition independently as soon as it finishes.
	ConcurrencyParallelRead
)

// String returns a stable lowercase label, or Concurrency(n) for unknown
// values.
func (c Concurrency) String() string {
	switch c {
	case ConcurrencySerial:
		return "serial"
	case ConcurrencyParallelRead:
		return "parallel-read"
	}
	return "Concurrency(" + strconv.Itoa(int(c)) + ")"
}

// Valid reports whether c is a defined Concurrency value.
func (c Concurrency) Valid() bool {
	return c == ConcurrencySerial || c == ConcurrencyParallelRead
}

// Outcome is a terminal tool disposition returned by Executor.Execute. It must
// carry exactly one of Returned, NotInvoked, or Indeterminate, and its
// authoring RunID, RequestID, and CallID must be zero; the driver (Call or
// Batch) supplies the scoped RequestedCallID.
type Outcome = session.ToolDisposition

// Executor classifies, prepares, and executes requested tool calls. Call never
// calls Classify and runs Prepare and Execute sequentially, each at most once.
// Batch runs Classify sequentially for all calls of a response before any
// Prepare or commit, runs Prepare sequentially, and may run Execute
// concurrently for ConcurrencyParallelRead calls in the same wave — including
// concurrently with Prepare of a later read in that wave. Shared Executor
// state is implementation-owned and must be safe for those concurrent calls.
//
// Both drivers read returned values only while authoring the following commit,
// during which the Session copies them into owned canonical bytes. Unreleased
// raw tool output must stay memory-only inside the Executor and never appear
// in an Outcome, Preparation, Diagnostic, or returned error (errors propagate
// to callers and runtime subscribers).
//
// Provisional: hooks, interactive asks, live tool progress, and post-cancel
// release holds are deferred.
type Executor interface {
	// Classify inspects in.Call and returns its scheduling class. It must be
	// pure and side-effect-free and must not mutate input backing.
	//
	// Classify is the sole scheduling classification seam for Batch. Returning
	// any value outside the closed Concurrency vocabulary fails closed with
	// ErrCaptureFailed before any commit is appended. Implementations that want
	// serial-only execution should return ConcurrencySerial.
	//
	// Provisional: the two-value Concurrency vocabulary and argument-only
	// ClassifyInput (without Snapshot) cover read-parallel / mutate-serial
	// scheduling; revisit if future tool-catalog or hook subsystems (#2670,
	// #3293) demonstrate a need for richer scheduling classes.
	Classify(in ClassifyInput) Concurrency

	// Prepare turns the accepted requested call into either effective
	// invocation intent, committed as ToolInvocation, or a known
	// pre-invocation NotInvoked disposition. It must not perform external
	// tool side effects or mutate input backing. ctx is the Call or Batch wave
	// operation context: use ctx.Err() for standard cancellation checks, and
	// context.Cause(ctx) (via errors.Is) when distinguishing the caller's
	// domain cause (such as ErrCancelled) from host interruption or a sibling
	// failure. An error with a live ctx settles the call as
	// ToolNotInvokedInfrastructureFailed; an error after ctx ends commits
	// nothing.
	//
	// Prepare receives the scheduled class in PrepareInput.Concurrency and
	// cannot change it: implementations must reject, as NotInvoked, any rewrite
	// that escalates a ConcurrencyParallelRead call into an effective mutation
	// or serial barrier.
	Prepare(ctx context.Context, in PrepareInput) (Preparation, error)

	// Execute runs the accepted effective invocation at most once after final
	// execution admission succeeds. ctx is the gate Admission context, ended
	// on operation cancellation, gate Shutdown, or lease loss, and released as
	// soon as Execute returns. Pass ctx to standard I/O and SDK calls
	// (ctx.Err() reports context.Canceled or context.DeadlineExceeded), and
	// inspect context.Cause(ctx) with errors.Is when teardown differs by
	// reason: ErrCancelled marks explicit user cancellation, whereas any other
	// cause (such as host shutdown, lease loss, or a sibling failure) is not
	// user cancellation. Returned output must be strictly released
	// output bounded against in.Limits; implementations own truncation
	// (ToolCaptureTruncated) or omission. Diagnostic, if set, is retained in
	// durable session history and must already be scrubbed and approved for
	// retention by the producer; retention grants no model disclosure
	// permission. Implementations must detach mutable returned backing from
	// reusable buffers and must not fabricate Returned solely from ctx
	// cancellation or lease loss. With err != nil the Outcome is ignored and
	// the call settles as Indeterminate with omitted output, except that Batch
	// leaves ErrWorkAbandoned unsettled for the caller (see ErrWorkAbandoned).
	Execute(ctx context.Context, in ExecuteInput) (Outcome, error)
}

// ClassifyInput is the immutable input to Executor.Classify. It intentionally
// carries only the requested call (no Snapshot, context, or error) so
// scheduling classification stays a pure, side-effect-free inspection of the
// call's tool name, raw argument bytes, and scoped identity.
type ClassifyInput struct {
	// Call is the accepted requested call to classify.
	Call session.RequestedCallView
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
	// Concurrency is the class the call is scheduled under: Batch passes the
	// value Classify returned; Call never classifies and passes
	// ConcurrencySerial.
	Concurrency Concurrency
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

// --- Package-internal caller surface ---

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

// --- File-private helpers ---

// zeroAuthoringIDs reports whether d leaves its destination for the driver.
func zeroAuthoringIDs(d session.ToolDisposition) bool {
	return d.RunID == 0 && d.RequestID == 0 && d.CallID == 0
}
