# AGENTS.md: isolated kernel

This is the isolated kernel experiment, not `agent.Engine`. Keep existing
production entry points unchanged unless Joe explicitly approves integration.

## Boundaries

- `history` owns public history values and persistence vocabulary, not execution
  or a storage backend. It keys histories by generic `engine/id.ID` values;
  `session/id` owns typed Session identities and depends on the shared `engine/id`
  utility and identity-free `codec` runtime. Resource and content identity
  owners may import `codec`, never the reverse.
- Do not wrap, embed, alias, or import the legacy `session.Session` aggregate.
- Review new public contracts in coherent, useful slices before adding consumers.
- Keep provider SDKs, host, learning, and delegation machinery out of `engine/kernel/`.
  The model seam is the provisional provider-neutral `modelexec.Invoker`; the
  provisional OpenAI Responses adapter lives downstream in `provider/openai/kernel`
  (part of `go.work`, so breaking `engine/kernel/*` changes must update it in the
  same PR, and a breaking kernel change blocks `provider/openai` standalone
  qualification and publication until `engine` is released).
- **Pre-production greenfield:** the kernel is nascent and has no production users
  or persisted session data to preserve until Joe says otherwise. Evolve APIs,
  schemas, and persisted formats directly when fixing bugs or removing friction —
  make breaking changes cleanly in place (updating in-repo callers such as
  `provider/openai/kernel` and regenerating `engine/api/*.txt` snapshots), and
  omit migrations, backward-compatibility shims, historical-format notes, and
  changelog bookkeeping.

## Code organization

These conventions apply to `engine/kernel/` and kernel-specific changes in its
supporting adapters and tools, including `dtogen`. Apply them to new and changed
contracts and compare neighboring kernel types for coherence. Record established
patterns here as they emerge; keep unrelated legacy cleanup out of scope.

- Put persistence DTOs, versioned schemas, generated codecs and payload-local
  validation in the owning layer's `format` subpackage, as in `history/format`
  and `session/format`. Keep these packages independent of aggregates and their
  operational policy. Check identity scope at the aggregate boundary rather than
  silently discarding conflicting authoring context.
- Reuse format DTOs for authoring payloads, exposing aliases where useful. Pass
  scoped occurrence identities as aggregate-operation arguments and expose them
  through scoped views. A separate authoring struct requires a concrete semantic
  need beyond substituting scoped IDs for relative components or changing
  optionality.
- Organize implementation files by owning type: `commit.go`, `record.go`, etc.
  Keep the declaration, methods, and type-specific helpers together, including
  validation, cloning, equality, and encoding/decoding. Avoid capability-wide
  files such as `dto.go` or `validate.go` that scatter each type's implementation.
- Order each owning-type file from outside in: exported API first, then the
  package-internal caller surface (unexported declarations intended for sibling
  files), then file-private state and helpers. Mark those boundaries with
  concise `// --- ... ---` section comments whenever a file has unexported
  internals (as in `modelresilience/breaker.go`). Sibling files depend only on
  a file's exported API and package-internal caller surface; if a sibling needs
  a file-private helper, explicitly promote and document it into the
  package-internal surface rather than calling into the file-private section
  directly.
- Keep a record DTO's exclusively owned sub-structs in the record's file, with
  their methods and helpers. Put types shared across records in clearly named
  files; generated codec references alone do not constitute sharing. Separate
  genuinely shared primitives or policy types by responsibility, not one file per
  method. Do not introduce generic frameworks just to share a few lines.
- Organize tests by owning type too. Focused codec, malformed-input, or fuzz suites
  may be separate when that makes the cases easier to read.

## Documentation

- Put the package overview in `doc.go` (not an arbitrary implementation file) to
  orient callers: why the package exists, its core entry points, and its
  boundaries. Keep symbol-level contracts on the owning types and methods
  instead of repeating them in `doc.go`.
- Write Godoc so callers can use a symbol without reading its body:
  purpose, preconditions, ownership/aliasing, concurrency, zero-value
  behavior, and errors callers branch on. Omit internal choreography
  (locks, goroutines, validation order) and link to contracts owned by
  other symbols or packages rather than restating them. On edits, revise
  rather than append.
- Keep unexported-symbol comments light (a short orienting line, or concise
  contracts on package-internal seams), never full Godoc-style specs. Capture
  non-obvious "why" — design rationale, lock ordering, happens-before
  guarantees, and subtle invariants — beside the unexported fields or code
  that depend on them rather than in exported Godoc or narrating "what" the
  code does.
- Persistence DTOs document wire meaning, identity scope, required/optional,
  and zero/empty behavior where not self-evident. Keep `Provisional:` notes
  to what is provisional and when to revisit. `docs/drafts/` is historical
  rationale, not a spec.

## Contract and implementation discipline

- Public occurrence IDs are distinct, scoped identities for equality and
  correlation. Reconstruction proves neither allocation, membership, nor
  authority. Keep numeric allocation and successor arithmetic internal, without
  an ordering contract. Use consistent identity naming across public values and
  persistence DTOs; document omitted enclosing scope.
- Persisted categorical labels use string constants, grouped by the field/type they
  describe. In-memory discriminators may use integer-backed closed enums regardless
  of public Go visibility. Document and validate closed vocabularies; preserve
  provider-owned open values without inventing a closed enum. Bound labels used in
  resource reservations and cover the largest supported encoded shape.
- Make mutable-storage ownership, aliasing, zero values, and failure outputs
  explicit where relevant. Prefer concrete type methods over speculative shared
  marker, cloning, or freezing interfaces.
- Use concrete immutable DTO-backed views for nested inspection. Scalar/presence
  reads must not clone sibling payloads; byte reads borrow through `views.Bytes`
  and explicit `Copy` detaches only the selected leaf. Use `views.SliceView` for
  collections without intermediate `[]View` materialization. Preserve enclosing
  identity scope when adapting children. Make zero views safe, return
  `(View, bool)` for optional children and `(value, bool)` for optional scalars,
  and preserve present-empty values. Document retained backing, lifetime, and
  navigation complexity. Test complete traversal and leaf-only copying through
  Submit and storage-backed Load with nonempty siblings; measure captured-adapter
  construction separately from traversal.
- Before changing generation declarations, DTO view tags, or generated accessors,
  read the [generator guide](../../internal/dtogen/README.md) for selection, field
  policy, and regeneration requirements.
- Keep data-contract validation distinct from operational resource policy.
  Validate lengths and counts before the allocations or conversions they govern;
  use overflow-safe arithmetic. Do not rely on mutable dependency-global limits.
- Preserve opaque payloads without interpreting schemas owned elsewhere.
- Keep generated persistence codecs bounded to their supported schemas. Preserve
  canonical bytes and trust-boundary checks when changing generator or runtime
  behavior.
- Prefer the simplest bounded implementation. An inexpensive sizing pass can be
  clearer than buffer-growth machinery; optimize demonstrated costs, not the
  number of loops in isolation.
- Keep append-side bookkeeping amortized O(1) per record, excluding work for a
  newly supplied payload, and total O(n) where practical; justify O(n log n)
  alternatives. Builders, preflight, and replay must not repeatedly scan or copy
  whole history. Read-side scans are allowed when documented. Existing active-tool
  call-slice copying is a documented exception; its optimization is separate work.

See [README.md](README.md) for the implemented scope and focused checks.
