// Package conformance exercises groupstorage.Store implementations and
// history.History over bound or standalone backends: lease claim, renewal,
// release, and takeover; generation fencing; permanent membership and the
// resource index; member pagination; DTO ownership, retry semantics, bounded
// pages, and transport faults. Run is portable to networked stores: it advances
// time only through the harness and never sleeps. RunBackend exercises a
// standalone history.Backend without group leases or membership indexing.
// RunAllocationChecks and RunBackendAllocationChecks are opt-in for quiescent
// in-process adapters.
package conformance
