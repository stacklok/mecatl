// Package sessiongate serializes live access to one passive *session.Session
// hosted in a resource group.
//
// Core entry points:
//   - Gate (constructed via New with Config): takes exclusive ownership of a
//     *session.Session, exposes one fail-fast serialized slot for authoring,
//     storage submission, and explicit reload, serves non-blocking cached
//     Snapshot reads, and implements resourcegroup.Resource.
//   - Access: the live operational surface of a gated Session (excluding
//     Reload and Shutdown), implemented directly by *Gate and wrappable by
//     higher layers for retry or execution policy.
//   - Admission: a live execution-authority handle for one bounded external
//     call; held admissions pin the Session against Reload and Shutdown drain
//     without occupying the commit slot.
//
// Boundaries: Gate is synchronous and policy-free. It never queues, retries,
// reloads, or re-authors automatically; callers needing detached waiting,
// automatic retry, or exclusive execution coordinate above the gate.
//
// Provisional: queueing, steering, and commit-slot admission fairness are
// absent; revisit when queued input or steering is designed.
package sessiongate
