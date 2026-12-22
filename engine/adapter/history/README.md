# Kernel history adapters

These packages support the [isolated kernel history and group storage
subsystems](../../kernel/README.md). Existing production entry points do not
use this subsystem.

[`history.History`](../../kernel/history/history.go) owns DTO validation,
canonical encoding and decoding, content identity checks, ordering, retry
classification, and read policy. Storage adapters implement the unified
[`groupstorage.Store`](../../kernel/groupstorage/backend.go) authority:
single-writer group leases with backend-minted monotonic `Generation` fencing,
idempotent `Claim` reconciliation via `AcquisitionID`, permanent member
pagination, atomic root-commit `LookupGroup` indexing, and generation-fenced
[`history.Backend`](../../kernel/history/backend.go) views via `Bind`
(atomic expected-head appends, coherent indexed observations, and reads bounded
before allocating or reconstructing commit bytes). Keep the shared history
protocol in `History` so each adapter only implements its storage and lease
guarantees.

[`mem`](mem/store.go) provides a process-local in-memory `groupstorage.Store`
(`New`) guarding leases, membership, `LookupGroup` indexing, and commit logs
under one lock, with no durability across process loss. It also exposes a
standalone unfenced `history.Backend` (`NewUnfenced`) for unit tests and
examples that do not exercise groups or leases.
[`conformance`](conformance/conformance.go) provides a portable `Store`
contract suite (`Run`) covering lease lifecycle, fencing, indexing, pagination,
the byte-level `history.Backend` contract, and the real `History` protocol
through `Bind`, plus a standalone `history.Backend` entry point (`RunBackend`).
Its optional allocation checks (`RunAllocationChecks` and
`RunBackendAllocationChecks`) require a quiescent in-process fixture.
