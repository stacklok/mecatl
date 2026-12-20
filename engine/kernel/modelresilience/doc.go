// Package modelresilience decorates a provider-neutral modelexec.Invoker with
// resilience policy for one provider route.
//
// The decorator retries failed attempts with backoff only before any output
// has been emitted, so a partially streamed response is never replayed. It
// admits every attempt through a Breaker that may be shared by every wrapped
// Invoker targeting the same provider or route, bounds attempt establishment
// and stream idleness with timeouts, reports slow or stalled upstreams as
// transient status, and aggregates usage from each attempt as disjoint
// buckets.
//
// All time comes from an explicit Clock; the package never reads the wall
// clock or starts timers of its own. It writes no durable history: retries and
// status are invisible to persistence except through the final attempt's
// outcome and its aggregated usage.
//
// Provisional: this package is the resilience slice for #3386. Revisit the
// pre-emission no-replay boundary when partial-output capture on abort (#2664)
// or provisional response rewind is designed, revisit disjoint bucket
// concatenation and usage-loss boundaries if consumers need per-attempt
// discarded-usage attribution, and revisit status/breaker defaults once host
// retry UX (#2668) and live provider workloads exercise them.
package modelresilience
