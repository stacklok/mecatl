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
//     Invoker exactly once under the admission's context.
//  3. Outcome capture: one batch records the Invoker's ModelResponse or
//     InvocationFailure, plus a best-effort UsageReport.
//
// The Interaction never retries storage, re-invokes the model, truncates or
// fabricates an outcome, settles requested tool calls, or ends the run. A
// commit whose acceptance is unknown pauses the Interaction until an explicit
// Retry resubmits the gate's frozen batch. An outcome that cannot be captured
// returns ErrCaptureFailed with bounded, payload-free evidence for the caller's
// RunEndedCaptureFailed closeout.
//
// Interaction is synchronous and caller-serialized: it starts no goroutines,
// and storage attempts are bounded by the gate's ownership context and commit
// timeout rather than a caller wait context.
//
// Provisional: this package is the non-streaming single-step slice for #2891.
// Revisit the Invoker contract, Stage vocabulary, and usage fallback when the
// #2664 streaming slice defines progress events and partial-output handling.
package modelexec
