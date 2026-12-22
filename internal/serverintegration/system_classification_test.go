package serverintegration

import (
	"fmt"

	"github.com/stacklok/mecatl/internal/syscaller"
	"github.com/stacklok/mecatl/serverkit/server"
)

// systemAccessTable classifies each syscaller.Root's explicit
// shared-infrastructure scope: the NARROW operation set
// that root's system principal may perform. A system principal is NEVER a
// universal ownership bypass — every other caller-owned boundary (GetSession,
// GetSchedule, …) denies it exactly like any other non-matching identity
// (TestCallerSeparation_Scenario4_SystemPrincipalIsNotUniversalBypass in
// serverkit/server).
//
// syscaller is a root-module package, so this half of the server's
// classification guard lives here; server.ValidateClassifiedNames validates
// each entry. Adding a new syscaller.Root requires an entry here or
// TestInvariant_owned_access_is_classified fails, naming the root.
var systemAccessTable = map[string]server.ClassificationEntry{
	string(syscaller.RootChildGC): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "session retention sweep: deletes only aged, already-terminal snapshots by age/freshness, never reads or exposes a caller's live content",
	},
	string(syscaller.RootMemoryConsolidation): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "project-memory dream consolidation: never starts when ownership is enforced; otherwise operates on the raw single-tenant store, so one namespace exists and no cross-caller boundary can be crossed",
	},
	string(syscaller.RootUserModelConsolidation): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "user-model dream consolidation: never starts when ownership is enforced; otherwise operates on the raw single-tenant store's user/ namespace, so no cross-caller boundary exists",
	},
	string(syscaller.RootScheduler): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "tick/fire/delivery/reconcile loop: keeps scheduler context for claims, bookkeeping, diagnostics, and event attribution; only run-entry calls for an already-captured schedule owner receive that owner context, so no general system bypass or impersonation path exists",
	},
	string(syscaller.RootJWKSRefresh): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "background JWKS key refresh for the token validator; touches no session/schedule/team/memory record at all",
	},
	string(syscaller.RootModelCatalogRefresh): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "one-shot startup live-model-catalog fetch and swap; reads provider APIs and publishes a process-wide model registry snapshot, identical for every caller, touching no session/schedule/team/memory record at all",
	},
	string(syscaller.RootStaleSessionReconcile): {
		Kind:      server.KindSharedInfrastructure,
		Rationale: "stale-session repair: may enumerate metadata and settle only owned, running, non-scheduled crash orphans through the root-authorized narrow server seam, AND (issue #1334) clear this process's own lease-loss tombstones for awaiting/cancelled sessions via a bounded trial-Acquire; cannot read transcripts or use caller memory",
	},
}

// ClassifySystemBoundaries walks every registered syscaller.Root (the explicit
// shared-infrastructure system-principal scopes). No root may be classified
// caller-owned: that would make its system principal a universal bypass.
func ClassifySystemBoundaries() []error {
	names := make([]string, 0, len(syscaller.Roots))
	for _, root := range syscaller.Roots {
		names = append(names, string(root))
	}
	errs := server.ValidateClassifiedNames("syscaller.Root", systemAccessTable, names)
	for root, entry := range systemAccessTable {
		if entry.Kind == server.KindCallerOwned {
			errs = append(errs, fmt.Errorf("%s: a system-principal root must never be classified caller-owned (no universal bypass)", root))
		}
	}
	return errs
}
