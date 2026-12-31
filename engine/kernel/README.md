# Isolated execution kernel

This directory contains the isolated kernel experiment alongside the production
runtime. It is not integrated into production execution.

## Structure

[`history`](history/doc.go) owns append-only history acceptance and bounded reads.
It treats record payloads as opaque; the [`Backend`](history/backend.go) contract
supplies atomic conditional storage. The [history adapters](../adapter/history/README.md)
provide a memory backend and reusable conformance checks.

[`session`](session/doc.go) interprets accepted history as lifecycle state and
retained context. The [session example](session/example_test.go) shows submission,
snapshot access, and reconstruction; the
[usage example](modelrequest/usage_example_test.go) shows accounting corrections,
withdrawal/restoration, and a coverage-aware subtotal rebuilt from storage.

[`modelrequest`](modelrequest/doc.go) constructs immutable provider-neutral logical
requests from a pinned session source and reconstructs accepted commitments from
their retained recipes. Construction does not invoke a model. A request commitment
must be accepted by `session` before an execution boundary can use it. The
[model-request example](modelrequest/example_test.go) shows the complete authoring
and reconstruction flow.

[`groupstorage`](groupstorage/doc.go) declares the compatible lease and history
storage authority (`Store` and `Backend`), with monotonic `Generation` fencing,
idempotent `Claim` retry via `AcquisitionID`, member pagination, and atomic
root-commit indexing (`LookupGroup`). The
[history adapters](../adapter/history/README.md) implement this storage
authority (`mem.New`) alongside its reusable conformance suite.

[`resourcegroup`](resourcegroup/doc.go) implements generic local residency:
`Manager` opens and renews group leases using an injected `Clock`, coalesces
concurrent `Load` calls, and coordinates shutdown; `Group` hosts resident
`Resource` instances through generic `Load`, `Create`, and non-loading `Get`,
bounds teardown, and handles involuntary lease loss.

[`sessiongate`](sessiongate/doc.go) serializes a hosted Session's authoring,
synchronous commit attempts with ordered `OnCommit` notification, explicit
`Retry`/`Reload`, and final execution admission, with bounded `Shutdown`.

[`modelexec`](modelexec/doc.go) defines the provider-neutral streaming
`Invoker` (`Progress` deltas, per-invocation usage snapshots, and transient
retry/upstream trouble status behind an in-flight `emit` barrier) and
`Observer`, and drives one synchronous model interaction through a gate: atomic
request commitment, final admission, at-most-once invocation, and outcome
capture with best-effort usage.

[`modelresilience`](modelresilience/doc.go) decorates a `modelexec.Invoker`
with clock-driven pre-emission retry (`MaxAttempts`, `RecoveryBudget`, jittered
backoff that never shrinks `RetryAfter`), establishment and stream-idle
timeouts, slow-upstream status, and a concurrency-safe `Breaker` shared across
sessions. Failed attempts emit only transient, redacted `InvocationStatus`
updates and concatenate their usage buckets into the final outcome; retry stops
at the first content or call delta. Its `Clock` matches `resourcegroup.Clock`,
so one clock drives both the decorator and `sessionruntime`.

[`toolexec`](toolexec/doc.go) defines the `Executor` contract (`Classify`,
`Prepare`, and `Execute`), the closed `Concurrency` scheduling vocabulary
(`ConcurrencySerial` and `ConcurrencyParallelRead`), and `Observer`, and provides two commit-gated
drivers over a gate: synchronous single-call `Call`, and response-level `Batch`
for read-parallel / mutate-serial wave scheduling with immediate-barrier
`ToolInvocation.Prerequisites` and independent ready-read disposition commits.
Each requested call runs active-response membership check, preparation of
effective `ToolInvocation` intent or pre-invocation `NotInvoked`, invocation
commitment, final admission, at-most-once execution with strictly released
bounded output and optional scrubbed `Diagnostic`, and disposition capture.

[`sessionruntime`](sessionruntime/doc.go) is the live Session owner on
`resourcegroup`: `Create` and cold `Load` building per-session dependencies
through a `ConfigFunc`, non-loading `Get`, non-blocking `Snapshot`, idle-only
out-of-band `Commit`/`WaitCommit`/`RetryCommit`, optional `Config.CommitRetry`
automatic retry of uncertain commits (single-attempt `Create` and manual
`RetryCommit`), non-blocking `StartRun` driving
multi-turn `model → tool → model` runs (executing response tool phases via
`toolexec.Batch` with optional `ToolExecutor` and `MaxTurns`, optional
`Config.PrepareTurn` pre-turn authoring, `ActiveRun`, and scoped `*Run`
handles: `Status`, `Wait`, `RetryCommit`, `Cancel`), unified
`Subscribe` event streams with atomic snapshot and bounded in-RAM
`ProvisionalInvocation` handoff plus unread progress coalescing and lag handling,
ephemeral `EventCommitStatus` retry status, bounded post-cancellation settlement
(`Config.SettlementTimeout`, `EventWorkAbandoned`, `Config.Observer`), explicit
`Reload`, explicit `CloseInterruptedRun` closeout of foreign active runs present
in accepted history (preserving passive `Load`/`Reload`), and ordered `Shutdown`
that drains an interrupted run's closeout and admitted workers before closing
subscriptions and the gate, then waits for abandoned calls to exit.
The [two-kind example](sessionruntime/example_test.go) demonstrates coexisting
resource kinds in one Group without registration.

[`toolcatalog`](toolcatalog/doc.go) provides `Catalog`, one session's tool
inventory bound 1:1 to its `SessionID`. It manages pluggable local tool
`Adapter` bundles (`Register`, `Update`, `Unregister`), projects filtered
`session.ToolCatalog` replacements for `sessionruntime.Config.PrepareTurn` under
a closed `SyncPolicy` plus explicit `RequestSync`, and implements
`toolexec.Executor` with accepted-catalog gating, per-call adapter pinning, and
composable `PrepareInterceptor` and `ExecuteInterceptor` chains.

[`sessiondebug`](sessiondebug/doc.go) renders records, snapshots, and
`sessionruntime` events as opt-in, payload-bearing transcripts for tests and
operator-authorized inspection; the metadata-only `Summary` methods remain the
default diagnostic text.

Each layer's `format` package owns mutable persistence DTOs, generated codecs,
and payload-local validation. Aggregates own cross-record legality; valid encoding
alone proves neither lifecycle legality nor storage acceptance.

[`views`](views/doc.go) supplies stdlib-only, read-only borrowed containers
independent of identity, codecs, storage, and sessions; its package contract
describes backing ownership and lifetime.

[`codec`](codec/doc.go) provides bounded canonical encoding and decoding;
[`contentid`](contentid/cid.go) identifies exact encoded bytes. Resource policy is
explicit and separate from schema validity. The owning Go declarations document
limits, ownership, retry, and concurrency contracts.

Diagnostic history metadata is documented in the
[session contract](session/doc.go) and the
[history envelope format](history/format/doc.go).

## Terminology

| Term | Meaning in `engine/kernel` | Not to be confused with |
| --- | --- | --- |
| `Adapter` | Pluggable local software component implementing a kernel port—e.g. a storage adapter (`history.Backend`/`groupstorage.Store`), provider adapter (`modelexec.Invoker`), or tool executor (`toolexec.Executor`). On `OpaqueProviderData.Adapter` / `PrivateReplaySelector.Adapter`, specifically names the provider adapter that owns `Data`. | External `Provider`, configured `Route`, or `APIFlavor`. |
| `Provider` | External model service on the far side of the wire that generates `ProviderCallID`, `ProviderStopReason`, `MediaSourceProvider` references, and wire-level replay artifacts. | Configured `Route` (multiple routes can target one provider; a gateway route can front multiple providers), wire `APIFlavor`, or local provider `Adapter`. |
| `Route` | Logical harness-configured path to a provider (`ModelBinding.Route`, `ConstructionResult.Route()`, `UsageBucket.SelectedRoute`), corresponding to a host registry/config identity (endpoint, credentials, billing/gateway lane). Excluded from `RequestV1` and its CID. | External `Provider` / vendor, concrete URL, or observed upstream endpoint. |
| `APIFlavor` | Declared wire-protocol dialect (`ModelBinding.APIFlavor`, `RequestV1.APIFlavor`, e.g. `"openai-responses"`), matching operator config `api_flavor`. | Concrete HTTP endpoint or replay-compatibility proof. |
| `Run` | One persisted execution lifecycle (`RunStarted` → `RunEnded`) containing one or more model/tool turns; at most one active run per session. | A single model call or HTTP retry attempt. |
| `Turn` | One `ModelRequest` → `ModelResponse` (plus any resulting tool batch) cycle within a `Run` (bounded by `RunInput.MaxTurns` and counted by `RunResult.Turns`). | An entire multi-turn `Run` or a single HTTP retry attempt. |

## DTO generation

`dtogen` generates codecs, whole-value operations, and view accessors. See the
[generator guide](../../internal/dtogen/README.md) for declarations, supported
schemas, and field policies. Regenerate and check from the repository root:

```sh
task generate:data
task generate:data:check
```

## Focused checks

Run the accounting/construction examples and regressions, the model resilience
and `sessionruntime` composition checks, or the broader kernel checks, from the
repository root:

```sh
go -C engine test ./kernel/session ./kernel/modelrequest -run 'Usage|Example'
go -C engine test -race ./kernel/modelresilience ./kernel/sessionruntime
cd engine && go test -race ./id ./kernel/... ./arch ./adapter/history/... ./adapter/kernel/...
```

## Provisional provider adapters and live smoke tests

[`provider/openai/kernel`](../../provider/openai/kernel/doc.go) (OpenAI Responses)
and [`provider/anthropic/kernel`](../../provider/anthropic/kernel/doc.go)
(Anthropic Messages) are provisional downstream `modelexec.Invoker` adapters over
streaming SSE wire protocols. Their offline fixture, loopback HTTP, and
`sessionruntime` composition + cold-reconstruction tests run under `task test`
with zero network access or credentials.

Explicitly opt-in bounded live smoke tests (`smoke_live_test.go`, double-gated
by `-tags kernel_live` and `MECATL_KERNEL_LIVE=1`) exercise the same
`sessionruntime` + harmless mock-tool composition against OpenRouter, OpenAI, or
Anthropic. Implementing or running offline tests never authorizes or triggers
paid live API calls; run a live smoke test only when explicitly authorized and
funded:

```sh
task test:kernel:smoke
task test:kernel:smoke:anthropic
```

Follow the scoped [implementation guidance](AGENTS.md) when changing this directory.
