// Package toolexec executes one commit-gated tool call against a Session
// hosted behind a sessiongate.Gate.
//
// A Call runs its lifecycle phases in order, each at most once:
//
//  1. Prerequisite check and Prepare: verifies that the RequestedCallID belongs
//     to the active run's latest accepted ModelResponse and is still unsettled,
//     then calls Executor.Prepare to produce either effective ToolInvocation
//     intent or a pre-invocation NotInvoked disposition.
//  2. Invocation commit: commits the effective ToolInvocation (plus any
//     caller-supplied Prerequisite call IDs) to the Session through the gate.
//     A valid invocation that exceeds payload limits before external execution
//     settles as ToolNotInvokedPreparationFailed so the caller's loop can
//     continue.
//  3. Final admission and execution: only after ToolInvocation is accepted
//     without reload does the Call acquire a sessiongate.Admission and invoke
//     Executor.Execute at most once under the admission's context. The admission
//     is released as soon as Execute returns, before any disposition commit.
//  4. Disposition capture: commits the resulting ToolDisposition (Returned,
//     NotInvoked, or Indeterminate) with strictly released output and optional
//     scrubbed Diagnostic.
//
// Call never retries storage automatically, never re-runs Prepare or Execute
// after a paused commit, never settles other sibling calls, and never ends the
// run. A commit whose acceptance is unknown pauses the Call until an explicit
// RetryCommit resubmits the gate's frozen batch. Unreleased raw tool output must
// remain memory-only inside the Executor and never cross this package or enter
// durable history.
//
// Call is synchronous and caller-serialized: it starts no goroutines and owns
// no subscribers, and storage attempts are bounded by the gate's ownership
// context and commit timeout rather than a caller wait context.
//
// Provisional: this package is the single-call tool execution slice for #2892.
// Revisit the Executor contract, Stage vocabulary, and spill/progress seams
// when concurrent tool scheduling (#2893), hooks/asks, or live tool progress
// are designed.
package toolexec
