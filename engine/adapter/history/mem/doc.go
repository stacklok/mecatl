// Package mem provides a process-local in-memory history storage authority.
//
// Store (constructed with New) implements groupstorage.Store with a single lock
// guarding group leases, generation fencing, permanent membership, the global
// resource-to-group index, and append-only commit logs. Backend (constructed
// with NewUnfenced) provides a standalone unfenced history.Backend convenience
// for unit tests and examples that do not exercise groups or leases.
//
// All accepted bytes are retained unchanged in memory with no durability across
// process loss and no codec, retry window, or consumer resource policy.
package mem
