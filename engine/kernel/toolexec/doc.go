// Package toolexec executes commit-gated tool calls against a Session hosted
// behind a sessiongate.Gate.
//
// Callers supply an Executor and drive tool execution through either:
//
//   - Call, which executes one requested tool call synchronously without
//     starting goroutines; or
//   - Batch, which schedules a response's requested calls in read-parallel /
//     mutate-serial waves using Executor.Classify and commits ready read
//     dispositions independently.
//
// Both drivers enforce the same commit-gated lifecycle: prepare invocation
// intent, commit the ToolInvocation, acquire final sessiongate.Admission and
// run Executor.Execute at most once, and commit the resulting ToolDisposition
// (Outcome).
//
// Boundaries: neither driver retries storage automatically, re-runs Prepare or
// Execute after a paused commit, or ends the run. Storage attempts are bounded
// by the gate's ownership context and commit timeout rather than a caller wait
// context. Unreleased raw tool output must remain memory-only inside the
// Executor and never cross this package or enter durable history.
//
// Provisional: hooks/asks, live tool progress, spill seams, and parkable
// long-running tools remain deferred; revisit Executor and Stage when those
// slices are designed.
package toolexec
