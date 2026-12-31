// Package toolcatalog manages one session's pluggable local tool Adapters,
// projects deterministic session.ToolCatalog replacements for SessionRuntime
// pre-turn authoring, and routes toolexec.Executor dispatch through composable
// PrepareInterceptor and ExecuteInterceptor middleware.
//
// Core entry points:
//
//   - Catalog, bound 1:1 to a session by New, owns push-registered tool
//     Adapters (Register, Update, Unregister, RequestSync), projects filtered
//     catalogs (Project), publishes catalog updates via
//     sessionruntime.TurnPreparer (PrepareTurn), and implements
//     toolexec.Executor (Classify, Prepare, Execute).
//   - SyncPolicy (SyncExplicitOnly, SyncOnRunStart, SyncOnChange) controls
//     when projected catalog changes are authored into session history.
//   - CatalogFilter controls advertisement visibility; PrepareInterceptor and
//     ExecuteInterceptor wrap adapter preparation and execution for runtime
//     policy, rewriting, scrubbing, and bounding.
//
// Boundaries: this package does not implement concrete tool adapters, legacy
// engine/tool.Catalog bridges, durable approval parking, or host policy
// engines. Host-side Catalog reachability after construction and shutdown
// cleanup belong to host wiring. Raw tool output stays memory-only; see
// ExecuteInterceptor.
//
// Provisional: push-registered adapters, name-keyed dispatch, and the closed
// three-value SyncPolicy cover initial kernel composition; revisit when host
// wiring or advisory catalog record kinds land.
package toolcatalog
