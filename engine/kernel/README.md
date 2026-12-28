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
`Resource` instances through generic `Load` and `Create`, bounds teardown, and
handles involuntary lease loss.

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
`resourcegroup`: `Create`, `Load`, non-blocking `Snapshot`, idle-only
out-of-band `Commit`/`WaitCommit`/`RetryCommit`, optional `Config.CommitRetry`
automatic retry of uncertain commits (single-attempt `Create` and manual
`RetryCommit`), non-blocking `StartRun` driving
multi-turn `model → tool → model` runs (executing response tool phases via
`toolexec.Batch` with optional `ToolExecutor` and `MaxModelSteps`, `ActiveRun`,
and scoped `*Run` handles: `Status`, `Wait`, `RetryCommit`, `Cancel`), unified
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
| `Route` | Logical provider/route name interpreted against harness config (`ModelBinding.Route`, `ConstructionResult.Route()`). Excluded from `RequestV1` and its CID. | Concrete URL, vendor name, or observed upstream endpoint. |
| `APIFlavor` | Declared wire-protocol dialect (`ModelBinding.APIFlavor`, `RequestV1.APIFlavor`, e.g. `"openai-responses"`), matching operator config `api_flavor`. | Concrete HTTP endpoint or replay-compatibility proof. |
| `Model` | Declared target model label (`ModelBinding.Model`, `RequestV1.Model`). | Observed upstream model snapshot returned after a call. |
| `ModelBinding` | Session context record combining `Route`, `APIFlavor`, `Model`, and explicit prepared `ModelSettings` (including adapter-owned `Options`). | Live client handle or inherited default config. |
| `Adapter` | Local software component that minted an `OpaqueProviderData` payload (`OpaqueProviderData.Adapter`, `PrivateReplaySelector.Adapter`). | Upstream `Route`, `APIFlavor`, or model vendor. |
| `Kind` / `Version` | Adapter-owned payload discriminator and positive revision on `OpaqueProviderData` / `PrivateReplaySelector`; meaningful only for a specific `Adapter`. | Session record `Kind`/`KindVersion` or wire encoding format. |
| `Selected*` vs. `Observed*` | Declared preparation choices (e.g. `UsageBucket.SelectedRoute`/`SelectedModel` from `ModelBinding`) vs. runtime adapter/transport observations (e.g. `ObservedEvidence`). | Treating declared binding labels as verified upstream facts. |
| `ModelRequest` | Accepted session commitment referencing a source head and `ConstructionRecipe` that reconstructs a logical `modelrequest.Request` (`RequestV1`). | SDK wire bytes, an HTTP attempt, or a tool call. |
| `RequestedCall` | One tool-call request emitted inside a `ModelResponse` (`ProviderCallID`, `Name`, raw `Arguments`). | Local execution intent (`ToolInvocation`) or a model request. |
| `ToolInvocation` | Committed local execution intent prepared for a `RequestedCall` before running it, with optional `Prerequisites`. | The model's `RequestedCall` or the execution outcome. |
| `ToolDisposition` | Final settlement of a `RequestedCall`: `Returned`, `NotInvoked`, or `Indeterminate`. | Transient tool progress or `InvocationFailure` (model call failure). |
| `Run` | One persisted execution lifecycle (`RunStarted` → `RunEnded`) containing one or more model/tool steps; at most one active run per session. | A single model call or HTTP retry attempt. |
| `Step` (model step) | One `ModelRequest` → `ModelResponse` (plus any resulting tool batch) iteration within a `Run` (bounded by `RunInput.MaxModelSteps`). | Colloquial "turn" (ambiguous between `Run` and model `Step`; prefer `Run` or `Step`). |
| `DTO` | Mutable persistence struct in `*/format` with generated CBOR codecs and payload-local `Validate()`; assignment shares nested storage until `Clone()`. | Immutable `View` handles or lifecycle-validated acceptance. |
| `View` | Zero-safe immutable handle (`*View`, `*List`, `views.Bytes`) borrowing accepted/finalized backing in O(1); `MutableClone()` / `Copy()` detaches owned data. | Mutable `DTO` or proof of storage acceptance (proposed `CommitView` records are unaccepted). |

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
cd engine && go test -race ./id ./kernel/... ./arch ./adapter/history/...
```

## Provisional provider adapter and live smoke test

[`provider/openai/kernel`](../../provider/openai/kernel/doc.go) is a provisional
downstream `modelexec.Invoker` over the OpenAI Responses streaming SSE wire
protocol. Its offline fixture, loopback HTTP, and `sessionruntime` composition +
cold-reconstruction tests run under `task test` and `task test:provider-standalone`
with zero network access or credentials.

An explicitly opt-in bounded live smoke test (`smoke_live_test.go`, double-gated
by `-tags kernel_live` and `MECATL_KERNEL_LIVE=1`) exercises the same
`sessionruntime` + harmless mock-tool composition against OpenRouter or OpenAI.
Implementing or running offline tests never authorizes or triggers paid live API
calls; run the live smoke test only when explicitly authorized and funded:

```sh
task test:kernel:smoke
```

Follow the scoped [implementation guidance](AGENTS.md) when changing this directory.
