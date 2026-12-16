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
// Classify, Prepare, Snapshot, Commit, Retry, and Admit calls as well as
// storage submission and unresolved pause state, while worker goroutines run
// only Executor.Execute for multi-call read waves. While a storage append is
// blocked or paused on ErrAcceptanceUnknown, already-admitted workers still
// receive caller cancellation immediately, complete Execute, release their
// Admissions, and buffer detached outcomes in the wave channel without waiting
// on storage; a failing worker also cancels the wave context immediately after
// releasing its Admission so siblings observe cancellation during blocked
// appends and newly accepted invocations are refused before Execute. Buffered
// outcome collection is transient in-memory state: it never implies storage
// acceptance, advances Snapshot, starts a second unresolved append, or
// authorizes dependent waves. Storage attempts remain bounded by the gate's
// ownership context, Config.CommitTimeout, and expired Shutdown drain rather
// than a caller wait context.
//
// Provisional: Executor.Prepare remains sequential on Batch's coordinator
// goroutine (revisit when hooks/asks #2670 add richer approval flows); live
// tool progress, spill seams, and parkable long-running tools (#3292) remain
// deferred. Revisit the Executor contract and Stage vocabulary when those
// slices are designed.
package toolexec
