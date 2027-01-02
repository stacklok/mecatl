# AGENTS.md: isolated kernel

This is the isolated kernel experiment, not `agent.Engine`. Keep existing
production entry points unchanged unless Joe explicitly approves integration.

## Boundaries

- `history` owns history values and persistence vocabulary, not execution or a
  storage backend, keyed by generic `id.ID`. Typed resource/content
  identity packages (e.g. `session/id`) may import `codec`, never the reverse.
- Do not wrap, embed, alias, or import the legacy `session.Session` aggregate.
- Keep the module self-contained: it requires no other `mecatl` module and imports
  no module-internal package outside `kernel/`. `kernel/arch` and
  `internal/apicheck/kernel_module_contract_test.go` enforce this.
- Keep provider SDKs out of kernel core packages, and keep host, learning, and
  delegation out of `kernel/`.
  The model seam is `modelexec.Invoker`; the provisional OpenAI Responses and
  Anthropic Messages adapters live in `kernel/adapter/provider/openai` and
  `kernel/adapter/provider/anthropic`, so a breaking `kernel/*` change must update
  them in the same PR.
  Shared HTTP client guards, base-URL validation, response-body caps, and
  sanitized failure-classification helpers live in
  `kernel/adapter/provider/providerhttp` (and `kernel/adapter/provider/{openai,anthropic}.New`
  share `(*Invoker, error)` constructor parity), and shared `sessionruntime`
  composition test helpers live in `kernel/internal/runtimetest`. Before adding
  a 3rd kernel provider adapter or wiring `#2667` into production hosts,
  finish the remaining `#3471` item 8 (cross-provider tool-call replay and
  removing the canonical `ProviderCallID`). Options parity, pre-commit settings
  validation, and adapter-owned `PrivateReplay` selection landed via
  `modelexec.ModelPolicy`.
- **Pre-production greenfield:** no production users or persisted session data
  exist yet. Evolve APIs, schemas, and persisted formats directly in place
  (updating in-repo callers such as `kernel/adapter/provider/openai` and
  `kernel/adapter/provider/anthropic`), omitting migrations, backward-compatibility
  shims, historical-format notes, and changelog bookkeeping. The kernel has no
  `api/*.txt` snapshots yet, so there is nothing to regenerate.

## Code organization

These conventions apply to all of `kernel/` (including `kernel/internal/dtogen/`).

- Put persistence DTOs, versioned schemas, generated codecs, and payload-local
  validation in the owning layer's `format` subpackage (`history/format`,
  `session/format`), independent of aggregates and operational policy. Check
  identity scope at the aggregate boundary. Reuse format DTOs for authoring
  payloads (exposing aliases where useful) unless a concrete semantic need
  justifies a separate struct.
- Organize implementation files and tests by owning type (`commit.go`,
  `record.go`, etc.) with each type's methods, validation, cloning, and
  exclusively owned sub-structs together — avoid capability-wide files like
  `dto.go` or `validate.go`. Put genuinely shared primitives in clearly named
  files; focused codec, malformed-input, or fuzz test files may be separate.
- Order each owning-type file from outside in: exported API first, then the
  package-internal caller surface (unexported declarations intended for sibling
  files), then file-private state and helpers. Mark those boundaries with
  standardized `// --- Package-internal ... ---` and
  `// --- File-private ... ---` section comments (separated from the following
  declaration by a blank line) whenever a file has multiple tiers (as in
  `modelresilience/breaker.go`). Sibling files depend only on a file's exported
  API and package-internal caller surface; if a sibling needs a file-private
  helper, explicitly promote and document it into the package-internal surface
  rather than calling into the file-private section directly. Package-level
  layout, banners, and file-private boundaries are enforced by
  `internal/apicheck/kernel_layout_test.go` (method-level boundaries are
  reviewed by hand).

## Documentation

- Put the package overview in `doc.go` (not an arbitrary implementation file) to
  orient callers: why the package exists, its core entry points, and its
  boundaries. Keep symbol-level contracts on the owning types and methods
  instead of repeating them in `doc.go`.
- Write Godoc so callers can use a symbol without reading its body:
  purpose, preconditions, ownership/aliasing, concurrency, zero-value
  behavior, and errors callers branch on. Omit internal choreography
  (locks, goroutines, validation order) and link to contracts owned by
  other symbols or packages rather than restating them. Match the density of
  unchanged neighboring symbols — keep each subtle contract on its single
  owning symbol so shared enum blocks, `README.md`, and generic overviews stay
  balanced across features. On edits, revise rather than append.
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
- Use the canonical terms in [README.md#terminology](README.md#terminology)
  across identifiers, Godoc, and tests.

## Contract and implementation discipline

- **Identities and enums:** Public occurrence IDs are scoped correlation values
  (reconstruction proves neither membership nor authority; keep numeric
  allocation and ordering internal). Persisted categorical labels use string
  constants (validate closed vocabularies; keep provider-owned values open;
  bound labels used in resource reservations and cover the largest supported
  encoded shape); in-memory discriminators may use integer enums.
- **Views and codegen:** Use concrete immutable DTO-backed views
  (`views.Bytes`, `views.SliceView`, zero-safe, no sibling cloning,
  `(View, bool)` / `(value, bool)` for optionals preserving present-empty
  values; prefer concrete methods over speculative marker/clone interfaces).
  Before changing DTO codec/view tags or generated accessors, read the
  [generator guide](internal/dtogen/README.md) and preserve canonical
  bytes and trust-boundary checks.
- **Validation and bounds:** Keep data-contract validation distinct from
  operational resource policy. Validate lengths and counts before allocations
  or conversions with overflow-safe arithmetic; never rely on mutable global
  limits. Preserve opaque payloads without interpreting foreign schemas.
- **Complexity:** Keep append-side bookkeeping amortized O(1) per record
  (builders, preflight, and replay must not repeatedly scan or copy whole
  history); read-side scans are allowed when documented.

See [README.md](README.md) for the implemented scope and focused checks.
