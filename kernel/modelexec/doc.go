// Package modelexec executes one commit-gated model interaction against a
// Session hosted behind a sessiongate.Gate.
//
// An Interaction runs three phases in order, each at most once:
//
//  1. Request commit: atomically authors optional preparation records, builds
//     the logical request through modelrequest.Construct (or, with a
//     ModelPolicy, ConstructWithPolicy), and commits the ModelRequest.
//  2. Admission and invocation: after clean acceptance without reload, wins
//     final gate admission and calls the Invoker once as a single logical
//     invocation.
//  3. Outcome capture: commits the Invoker's Outcome (ModelResponse or
//     InvocationFailure, plus best-effort UsageReport) and surfaces transient
//     FailureMetadata alongside Result without persisting it.
//
// While invoked, an Invoker may stream display-only Progress (content/call
// deltas, usage snapshots, and transient InvocationStatus) through its emit
// callback; Progress is never persisted and is superseded by the committed
// outcome. See Interaction, Invoker, ModelPolicy, PolicyOf, Outcome, Progress,
// InvocationStatus, and FailureMetadata for per-symbol contracts.
//
// Boundaries: Interaction is synchronous and caller-serialized; it starts no
// goroutines and owns no subscribers. It never retries storage (pausing for
// RetryCommit when acceptance is unknown), re-invokes the model, truncates or
// fabricates an outcome, settles requested tool calls, or ends the run. An
// uncapturable outcome returns ErrCaptureFailed with bounded, payload-free
// evidence for the caller's RunEndedCaptureFailed closeout.
//
// Provisional: revisit the Invoker contract, strict capture rejection, Stage
// vocabulary, and usage fallback when partial-output capture on abort (#2664)
// is designed, and FailureMetadata/InvocationStatus surfacing when host retry
// UX (#2668) consumes them.
package modelexec
