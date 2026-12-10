# Kernel groupstorage adapters

These packages support the [isolated kernel groupstorage subsystem](../../kernel/README.md).
Existing production entry points do not use this subsystem.

[`groupstorage.Store`](../../kernel/groupstorage/backend.go) and
[`groupstorage.Backend`](../../kernel/groupstorage/backend.go) define the
storage authority for resource groups: single-writer leases with backend-minted
monotonic `Generation` fencing, idempotent `Claim` reconciliation via
`AcquisitionID`, permanent member pagination, atomic root-commit `LookupGroup`
indexing, and generation-fenced `history.Backend` views via `Bind`.

[`mem`](mem/store.go) is a process-local in-memory `Store` composing
[`history/mem`](../history/mem/backend.go) under one lock so lease checks,
membership, `LookupGroup` indexing, and expected-head history appends remain
atomic; it provides no durability across process loss.
[`conformance`](conformance/conformance.go) provides a portable contract suite
(`Run`) covering lease lifecycle, fencing, indexing, pagination, and the
`history.Backend` byte contract through `Bind`.
