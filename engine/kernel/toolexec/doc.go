// Package toolexec executes commit-gated tool calls against a Session hosted
// behind a sessiongate.Gate.
//
// It provides two drivers over the same Executor contract and per-call
// lifecycle rules:
//
//   - Call executes one requested tool call synchronously on the caller's
//     goroutine without starting goroutines.
//   - Batch executes a response's requested tool calls in read-parallel /
//     mutate-serial waves using Executor.Classify, recording
//     immediate-barrier ToolInvocation.Prerequisites and committing ready read
//     dispositions independently while sibling reads remain in flight.
//
// Each requested call runs its lifecycle phases in order, each at most once:
//
//  1. Membership check and Prepare: verifies that the RequestedCallID belongs
//     to the active run's latest accepted ModelResponse and is still unsettled,
//     then calls Executor.Prepare to produce either effective ToolInvocation
//     intent or a pre-invocation NotInvoked disposition.
//  2. Invocation commit: commits the effective ToolInvocation (plus any
//     Prerequisite call IDs) to the Session through the gate. A valid
//     invocation that exceeds payload limits before external execution settles
//     as ToolNotInvokedPreparationFailed so the caller's loop can continue.
//  3. Final admission and execution: only after ToolInvocation is accepted
//     without reload does the driver acquire a sessiongate.Admission and invoke
//     Executor.Execute at most once under the admission's context. The admission
//     is released as soon as Execute returns, before any disposition commit.
//  4. Disposition capture: commits the resulting ToolDisposition (Returned,
//     NotInvoked, or Indeterminate) with strictly released output and optional
//     scrubbed Diagnostic.
//
// Neither Call nor Batch retries storage automatically, re-runs Prepare or
// Execute after a paused commit, or ends the run. A commit whose acceptance is
// unknown pauses the driver until an explicit RetryCommit resubmits the gate's
// frozen batch; in Batch, already-admitted sibling read workers continue
// running while paused, release their Admissions on return, and buffer their
// outcomes for RetryCommit. Unreleased raw tool output must remain memory-only
// inside the Executor and never cross this package or enter durable history.
//
// In Batch, a single coordinator goroutine (the caller's goroutine) owns all
// Classify, Prepare, Snapshot, Commit, Retry, and Admit calls while worker
// goroutines run only Executor.Execute for multi-call read waves. Blocked or
// paused storage appends do not block cancellation signaling or collection of
// already-admitted worker outcomes, though collected outcomes remain transient
// until their ToolDisposition commits are accepted and never authorize
// dependent waves. Storage attempts are bounded by the gate's ownership context
// and commit timeout rather than a caller wait context.
//
// Provisional: Executor.Prepare remains sequential on Batch's coordinator
// goroutine; hooks/asks, live tool progress, spill seams, and parkable
// long-running tools remain deferred. Revisit the Executor contract and Stage
// vocabulary when those slices are designed.
package toolexec
