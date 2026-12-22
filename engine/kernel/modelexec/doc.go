// Package modelexec executes one commit-gated model interaction against a
// Session hosted behind a sessiongate.Gate.
//
// An Interaction runs three phases in order, each at most once:
//
//  1. Request commit: one atomic batch authors optional preparation records,
//     constructs the logical request from that exact batch view through
//     modelrequest.Construct, and adds its ModelRequest commitment.
//  2. Admission and invocation: only after that commitment is accepted without
//     reload does the Interaction win final execution admission and call the
//     Invoker exactly once under the admission's context, stamped with the
//     request identity as a non-authoritative correlation hint
//     (RequestIDFromContext). That call is one logical invocation: a
//     resilience decorator may make several provider attempts within it, but
//     only before any content or call delta is emitted.
//  3. Outcome capture: one batch records the Invoker's ModelResponse or
//     InvocationFailure, plus a best-effort UsageReport. On a Failure outcome,
//     optional transient FailureMetadata is strictly validated before commit
//     (invalid or misplaced metadata fails closed with ErrCaptureFailed without
//     appending an outcome) and, once accepted, surfaced detached alongside
//     Result.FailureClass without being persisted to Session history.
//
// The Interaction never retries storage, re-invokes the model, truncates or
// fabricates an outcome, settles requested tool calls, or ends the run. A
// commit whose acceptance is unknown pauses the Interaction until an explicit
// RetryCommit resubmits the gate's frozen batch. An outcome that cannot be captured
// returns ErrCaptureFailed with bounded, payload-free evidence for the caller's
// RunEndedCaptureFailed closeout.
//
// While invoked, the Invoker may stream display-only Progress (content
// deltas, requested-call deltas, per-invocation usage snapshots, and
// transient retry/upstream trouble status) through the emit callback. Each
// update is validated against StepInput.Limits, detached, and passed to
// StepInput.Observer.OnProgress; invalid updates are dropped without failing
// the invocation. emit is an in-flight barrier: callbacks are serialized and
// none runs after Invoke returns, so Progress never interleaves with the
// outcome commit. After the first accepted content or call delta, emit drops
// retry and breaker statuses, since provisional output cannot be rewound for
// another attempt. Progress is never persisted, grants no tool authority, and
// is superseded by the committed outcome. Observer.OnStage reports each stage
// entry.
//
// Interaction is synchronous and caller-serialized: it starts no goroutines
// and owns no subscribers, and storage attempts are bounded by the gate's
// ownership context and commit timeout rather than a caller wait context.
//
// Provisional: this package is the single-step slice for #2891, #3262, #3289,
// #3374, and #3386. Revisit the Invoker contract, strict capture rejection,
// Stage vocabulary, and usage fallback when partial-output capture on abort
// (#2664) is designed, and FailureMetadata surfacing and the InvocationStatus
// vocabulary when host retry UX (#2668) consumes them.
package modelexec
