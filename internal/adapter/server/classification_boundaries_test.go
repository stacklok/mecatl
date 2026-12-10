package server

import (
	"reflect"

	"github.com/stacklok/mecatl/internal/adapter/memory"
	"github.com/stacklok/mecatl/internal/syscaller"
)

// This file holds the classification guards for the two surfaces that live
// outside package server (memory.CallerStore and syscaller.Root). They are
// test-only on purpose: the guards reflect over types of other internal
// packages, and keeping them in the non-test build would make the server
// package import those packages for the sake of a test. The Service surface
// guard (ClassifyServiceBoundaries) and the shared comparison helpers stay in
// classification.go.

// callerStoreAccessTable classifies memory.CallerStore's exported methods —
// the "cache/index" boundary (the local backing
// store operations for caller-partitioned user-model and project memory. Every
// method derives its namespace from the context-carried verified principal
// (session.PrincipalFromContext), so all are caller-owned by construction: a
// request with no verified principal is rejected (memory: verified caller is
// required), never silently namespaced to a shared/default bucket.
// callerStoreScopedRationale is shared by every CallerStore method.
// It is factored out so the repeated literal doesn't trip goconst.
const callerStoreScopedRationale = "scoped() derives the namespace from the context principal on every call"

var callerStoreAccessTable = map[string]ClassificationEntry{
	"Remember": {KindCallerOwned, callerStoreScopedRationale},
	"Inspect":  {KindCallerOwned, callerStoreScopedRationale},
	"Recall":   {KindCallerOwned, callerStoreScopedRationale},
	"List":     {KindCallerOwned, callerStoreScopedRationale},
	"Index":    {KindCallerOwned, callerStoreScopedRationale},
	"Search":   {KindCallerOwned, callerStoreScopedRationale},
	"Forget":   {KindCallerOwned, callerStoreScopedRationale},
	"Undo":     {KindCallerOwned, callerStoreScopedRationale},
}

// systemAccessTable classifies each internal/syscaller.Root's explicit
// shared-infrastructure scope: the NARROW operation set
// that root's system principal may perform. A system principal is NEVER a
// universal ownership bypass — every other caller-owned boundary (GetSession,
// GetSchedule, …) denies it exactly like any other non-matching identity
// (TestCallerSeparation_Scenario4_SystemPrincipalIsNotUniversalBypass).
//
// Adding a new internal/syscaller.Root requires an entry here or
// TestInvariant_owned_access_is_classified fails, naming the root.
var systemAccessTable = map[syscaller.Root]ClassificationEntry{
	syscaller.RootChildGC: {
		KindSharedInfrastructure,
		"session retention sweep: deletes only aged, already-terminal snapshots by age/freshness, never reads or exposes a caller's live content",
	},
	syscaller.RootMemoryConsolidation: {
		KindSharedInfrastructure,
		"project-memory dream consolidation: never starts when ownership is enforced; otherwise operates on the raw single-tenant store, so one namespace exists and no cross-caller boundary can be crossed",
	},
	syscaller.RootUserModelConsolidation: {
		KindSharedInfrastructure,
		"user-model dream consolidation: never starts when ownership is enforced; otherwise operates on the raw single-tenant store's user/ namespace, so no cross-caller boundary exists",
	},
	syscaller.RootScheduler: {
		KindSharedInfrastructure,
		"tick/fire/delivery/reconcile loop: keeps scheduler context for claims, bookkeeping, diagnostics, and event attribution; only run-entry calls for an already-captured schedule owner receive that owner context, so no general system bypass or impersonation path exists",
	},
	syscaller.RootJWKSRefresh: {
		KindSharedInfrastructure,
		"background JWKS key refresh for the token validator; touches no session/schedule/team/memory record at all",
	},
	syscaller.RootModelCatalogRefresh: {
		KindSharedInfrastructure,
		"one-shot startup live-model-catalog fetch and swap; reads provider APIs and publishes a process-wide model registry snapshot, identical for every caller, touching no session/schedule/team/memory record at all",
	},
	syscaller.RootStaleSessionReconcile: {
		KindSharedInfrastructure,
		"stale-session repair: may enumerate metadata and settle only owned, running, non-scheduled crash orphans through the root-authorized narrow server seam, AND (issue #1334) clear this process's own lease-loss tombstones for awaiting/cancelled sessions via a bounded trial-Acquire; cannot read transcripts or use caller memory",
	},
}

// ClassifyCallerStoreBoundaries walks every exported memory.CallerStore
// method (the cache/index boundary for caller-partitioned memory).
func ClassifyCallerStoreBoundaries() []error {
	t := reflect.TypeOf(&memory.CallerStore{})
	names := exportedMethodNames(t)
	errs := classifyNames("memory.CallerStore", callerStoreAccessTable, names).Errors()
	errs = append(errs, requireCallerOwnedContext("memory.CallerStore", t, callerStoreAccessTable)...)
	return errs
}

// ClassifySystemBoundaries walks every registered internal/syscaller.Root
// (the explicit shared-infrastructure system-principal scopes).
func ClassifySystemBoundaries() []error {
	table := make(map[string]ClassificationEntry, len(systemAccessTable))
	for root, entry := range systemAccessTable {
		table[string(root)] = entry
	}
	names := make([]string, 0, len(syscaller.Roots))
	for _, root := range syscaller.Roots {
		names = append(names, string(root))
	}
	return classifyNames("syscaller.Root", table, names).Errors()
}

// ClassifyAllBoundaries runs every server-owned classified surface's guard and returns the
// concatenated findings — the single entry point
// TestInvariant_owned_access_is_classified drives (AC5.1).
func ClassifyAllBoundaries() []error {
	var errs []error
	errs = append(errs, ClassifyServiceBoundaries()...)
	errs = append(errs, ClassifyCallerStoreBoundaries()...)
	errs = append(errs, ClassifySystemBoundaries()...)
	return errs
}
