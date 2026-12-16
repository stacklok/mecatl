// Package sessiongate serializes all live access to one passive Session hosted
// in a resource group.
//
// A Gate takes exclusive ownership of a *session.Session and exposes one
// serialized slot for authoring, storage submission, and explicit reload. At
// most one of these is in progress at a time; a conflicting operation fails
// fast with ErrBusy or ErrPendingCommit rather than queueing. Snapshot never
// waits for the slot: it returns the cached snapshot of the latest locally
// applied acceptance.
//
// Commit and Retry run synchronously on the caller's goroutine, with each
// storage submission bounded by the hosting group's ownership context and
// Config.CommitTimeout on the injected Clock (and canceled if Shutdown's drain
// context expires). Callers that need detached waiting own their own goroutine
// above the gate. An attempt whose acceptance is unknown retains its exact
// frozen batch, which only an explicit Retry resubmits. The gate never retries,
// reloads, or re-authors automatically.
//
// Admission is the final authority check and live execution handle for one
// bounded external call. It is distinct from accepted commitment: Admit proves
// only that, at that instant, the gate was open, owned, idle, and not awaiting
// reload. The caller holds the Admission across that call under its Context
// (which ends on caller cancellation, lease loss, or Shutdown) and releases it
// as soon as the call returns, before committing the outcome; detached
// background work that outlives a call or turn should not hold an Admission.
// Held admissions do not occupy the commit slot (callers needing exclusive
// execution serialize above the gate); they pin the Session against Reload
// (ErrBusy) and hold up Shutdown's drain until released.
//
// Gate keeps its internal control lock short and never holds it across
// authoring, Reload, storage I/O, OnCommit, or admitted execution. While a
// storage append is in flight, Snapshot, Admission.Release, caller opCtx
// cancellation propagation to Admission.Context, and Shutdown's immediate
// admission cancellation all proceed without waiting on storage, while
// competing Commit, Retry, and Admit fail fast with ErrBusy. Once paused on
// ErrAcceptanceUnknown, competing Commit and Admit return ErrPendingCommit
// until Retry resolves the retained frozen batch (enforcing at most one
// unresolved append batch per history). Reload likewise refuses while an append
// is unresolved, reporting ErrNotReloadRequired whenever no reload is required.
//
// Provisional: queueing, steering, and commit-slot admission fairness remain
// absent; revisit them when queued input or steering is designed. Multiple
// concurrent Admissions are used by toolexec.Batch for overlapping read-only
// tool waves while serializing commits above the gate.
package sessiongate
