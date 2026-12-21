# API surface

> Part of the [Mecatl architecture guide](../architecture.md).

Clients reach the agent loop through wire surfaces that all drive one surface-agnostic
`server.Service` (`serverkit/server`). This chapter covers how they share it, how
contracts are generated and versioned, what the event streams promise, and the session
commands, scheduler, and clients built on top. For RPCs and routes, see the
[gRPC](../../user-docs/reference/grpc-api.md) and
[HTTP/SSE](../../user-docs/reference/http-sse-api.md) references.

## One service, several wires

| Surface | Transport | Adapter |
| --- | --- | --- |
| gRPC `HarnessService`, `ScheduleService` | HTTP/2, TCP or Unix socket | `grpc.go`, `grpc_schedule.go` |
| HTTP/SSE | JSON request/response plus `text/event-stream` | `http.go` |
| ACP (Agent Client Protocol) | JSON-RPC 2.0 over stdio, started by `mecated acp` | `internal/adapter/acp` |

`Service` owns everything that must not drift between wires: ownership checks, placement
binding, the registry of in-flight `*agent.Run` values, durable event recording, and the
mapping from domain errors to wire codes (`errorcodes.go`). Adapters only decode
requests, call `Service`, and encode results. A rule added in one adapter but not the
others is a bug; the transport-parity tests in the package exist to catch it.

The HTTP surface is a hand-written mirror, not a generated gateway, because the
bidirectional `Converse` stream has no direct REST shape. A prompt opens one SSE response
for the run, and controls (resolve an ask, cancel, steer) are separate unary requests
that name the exact run id they target. A control aimed at a run that has already ended
fails as stale instead of landing on its successor.

ACP lets an editor such as Zed spawn Mecatl as a subprocess. The adapter speaks its own
JSON, never `contracts/gen`, and is both a JSON-RPC server (`session/new`,
`session/prompt`, and so on) and a client: it asks the editor to resolve permission asks
with `session/request_permission`. When the editor advertises file capabilities, reads
and writes go through the editor's buffers. The editor spawning Mecatl over stdio does
not conflict with the no-stdio MCP rule, which is about Mecatl spawning processes.

## Contracts and generation

The public wire contracts live in `contracts/proto/mecatl/v1/` (`harness.proto`,
`schedule.proto`, and `local_session_context.proto`, a privileged service registered only
on local-client-trusted listeners). Three sibling trees serve operators rather than
clients: `driver/v1` is the protocol remote stores implement, `execution/v1` is the
execution-provider protocol, and `executor/v1` is the file and command protocol that the
execution provider and executors both implement.

`task generate` runs `buf generate` twice: once into `contracts/gen/go` for the server
and drivers, once into `sdk/typescript/src/gen` for the TypeScript SDK. CI regenerates
and fails on any diff, so a proto change and its generated code always land together.
Required-field annotations (`buf.validate`) document intent; the Go server enforces them.

The generated Go code is not part of the root module. `contracts/go.mod` declares
`github.com/stacklok/mecatl/contracts`, which holds `v1`, `execution/v1`, `executor/v1`,
the `sessionaffinity` package and the `.proto` sources; `driver` is a nested module of
its own. Import paths are unchanged. [`contracts/COMPATIBILITY.md`](../../contracts/COMPATIBILITY.md)
says which of these packages the compatibility promise covers.

### Wire API compatibility

The gRPC and HTTP/SSE contracts use an API major plus feature identifiers, with
no negotiated minor version. `GetCompatibilityInfo` and `GET /v1/compatibility`
report the major, features supported by the build and permitted on the listener,
and capabilities available in the configured deployment. The TypeScript SDK
checks the major before its first requested operation; `mecatui` checks it before
session access. Software release versions are independent of this contract.

**Increment the major when an existing conforming client would need changes to
remain correct.** Examples include removing a supported RPC or route, adding a
mandatory request field, or incompatibly changing a field's meaning, identifier
guarantees, event ordering, control behavior, or authorization semantics. Assess
what clients observe, including changes originating in engine code or server
mappers. Unchanged protobuf declarations do not establish compatibility.

Backward-compatible additions stay within the major. Use stable feature
identifiers when clients need to discover support; clients ignore unknown
identifiers. Event types, stop reasons, and watch phases also remain open strings.
A client may require a feature and refuse servers that lack it
without a major bump if existing clients still work. Guarantees already supplied
by the major's baseline do not need duplicate feature identifiers. Deployment
capabilities answer whether functionality is available here; disabling a
capability is not version skew, and advertisement does not replace authorization.

`session_agent_definitions` advertises optional root binding on both gRPC
`CreateSession.agent_definition_name` and HTTP `POST /v1/sessions`. Both echo
`resolved_agent_definition_name` and the effective `resolved_model`. It is a build
fact even with no configured definitions. Clients must require the feature and
verify the binding echo before relying on it: an older gRPC server can silently
ignore the request field. These optional fields need no major bump, and ordinary
creation unchanged; required-authority restore checks enforce the bound-session
contract rather than adding requirements to ordinary legacy records.

For a breaking change, explain the old and proposed contracts, affected clients,
and client/server upgrade implications to the operator. Obtain explicit approval
before implementing the incompatible behavior or bumping the major. Coordinate
`server.APIMajor` (`serverkit/server/features.go`), supported client majors,
and gRPC/HTTP endpoint changes. Specify how compatibility discovery stays
reachable across the transition so old clients receive an actionable refusal.
Add mismatch and transport-parity tests, and describe the upgrade in release notes.
Changing only the version constant is insufficient.

Every PR affecting the wire contract must include an **API compatibility** statement:
the assessment and rationale, major or feature changes, operator approval for any
break, and upgrade implications. Record the same decision in a plan when one is
used; a plan is not a prerequisite. Assess Go source and stored-data compatibility
separately; a Go rename alone does not require a wire-major bump, and a wire bump
does not authorize loss of persisted state. The Go API of the `serverkit` module,
which serves this contract, has its own [policy](../../serverkit/COMPATIBILITY.md).

## Runs and the live stream

A run's domain `session.Event` values become one proto `Event` through the pure `toProto`
mapper (`mapper.go`), on gRPC and HTTP alike. The live relays (`Converse` and the prompt
SSE stream) skip five log-only kinds: `approval`, `compaction_archive`, and
`user_prompt`, because the client already holds its own verdicts and prompts, plus the
internal `network_attempt` and `request_manifest`. All five are still recorded to the
durable log.

The relay, not the engine, appends every event to the durable event log, whether or not
the client is still connected, so the log records a run's tail after its client
disappears ([observability](observability.md) covers the log).

When a client disconnects, the relay cancels the run but keeps draining and discarding
its events, and `Run.Cancel` arms a short grace after which every guarded send in the
loop gives up. A busy run therefore never blocks behind a dead consumer, while a slow one
still receives the terminal result. Cancel leaves a run durably parked on an
authorization handoff untouched, so its resume point survives.

## Durable watch

- `StreamSessionEvents` replays the whole durable log once and stops.
- `StreamSessionLive` is a live, process-local subscription. Slow subscribers lose
  events, and another replica sees nothing.
- `WatchSessionEvents` is the durable replay-then-follow stream that reconnecting and
  multi-replica clients use (`watch.go`).

A watch replays the log from an opaque cursor (empty means the start), sends one
phase-only `live` frame at the replay-to-live boundary, then follows new appends. The
boundary frame lets a client switch to a live view on an idle session without waiting
for an event that may never come. A cursor from a recreated log or one that does not
decode is rejected, never coerced to a nearby position, because resuming from almost the
right place silently loses data.

A `gap` frame marks a position where a durable append is known to have failed. It is a
delivery fact, not a run event, so it never enters `session.Event`, and it is delivered
even when the watch is filtered to one run.

A watch never applies backpressure to a run. A consumer that overflows its bounded buffer
past a short grace is terminated with `watch_lagging` rather than losing events, and
resumes losslessly from its last cursor. A server whose log cannot position by cursor
refuses the watch instead of degrading to a full replay.

## Session commands and successors

Discovery is scoped to a source session. `ListCommands` and `ListWorktrees` first
authorize the owner and exactly reattach that session's placement
(`placement_discovery.go`), so results reflect where the session actually runs. A no-FS
session has no worktrees.

A worktree entry carries display metadata and an opaque selector: an HMAC over caller,
source session, and choice under one random per-process key (`worktree_selector.go`).
Nothing is stored; matching recomputes selectors over the current inventory in constant
time. A selector is useless to another caller or session, and a restart invalidates it.

`ClearSession` and `ForkSession` (`placement_successor.go`) create a new session and keep
the source as a stored conversation. Clear starts with empty history; Fork copies it,
stripping provider-specific replay state when the fork changes provider. Both inherit the
source's exact placement unless given a fresh selector, and each successor gets its own
MCP broker attachment. Creation holds the source's mutation lease, and a failure leaves
the source untouched, with one exception: clearing a running source cancels it first, so
a later failure publishes no successor but the source stays cancelled.

`SetModel` changes an idle session's model or reasoning effort in place, on the session's
own provider, so a same-provider switch no longer needs a successor. Like `SetMode` it
holds run-entry and the mutation lease. It builds the engine for the new selector before
saving, so a refusal or a failed build saves nothing, and it registers that engine before
the save. Run entry rebuilds any engine whose built selector differs from the stored one,
which covers a restart, a lease takeover, and a save that failed after the swap. A provider
change, an agent-bound session, and a model absent from the provider's listed inventory are
refused; a provider change still uses `ForkSession`. Empty `model_id` (`""`, requiring both `session_model_switch` and `session_model_reset`)
clears the explicit provider/model override back to the server default on the same
provider (returning `model_reset_requires_fork` when resetting would change providers), and `ForkSession` accepts `reset_model` and `reset_reasoning_effort` for
cross-provider or fork-based resets (`session_model_reset`). Under `session_model_reset`, `ResolvedModel` also echoes the session's stored explicit overrides (`override_provider_id`, `override_model_id`, `override_reasoning_effort`) separately from effective/requested values so clients never confuse inherited alias or slot effort with explicit overrides. The `session_model_switch`
feature tells clients to use `SetModel` in place and to fork otherwise.

`SetMode` is rejected mid-turn, because changing posture would race permission checks
already in flight; clients defer it to the next prompt. The exception is a stored session
awaiting an approval in a mode the server no longer admits: a switch to an admitted, lower
mode cancels the pending turn without running it, then applies the mode
(`refused_mode_recovery`). `CompactSession` likewise runs
only at an idle or terminal boundary.

## Scheduled tasks

A schedule is a saved prompt that runs on a cron expression or once, unattended and at
most once per due slot across replicas. It lives in the composition layer and reuses normal run
entry; `engine/agent` knows nothing about it.

- `port.ScheduleStore` (`engine/port/schedule.go`) is the ground truth. `Claim` and
  `ClaimNow` atomically reject unresolved predecessors (pending admission or a
  started, nonterminal fire), including claims for different slots. Terminal
  settlement must precede the next claim. The cadence advance additionally fences
  the due slot. Late terminal records enter history but cannot clear a successor's
  ownership: schedule settlement compares the recorded claim instant atomically.
  Store adapters (`memschedulestore`, `adapters/jsonlstore`, `adapters/redisstore`,
  and a remote gRPC driver) share the `scheduleconformance` suite.
- The tick loop (`internal/adapter/scheduler`) runs only on the replica holding the
  `__scheduler__` leader lease; standby replicas take over when it lapses. Each tick
  finds due schedules and admits background workers without waiting for the batch.
  Lifetime capacity includes manual fires, cancellation, delivery, reconciliation,
  and one-shot retry probes/actions;
  busy names and full capacity leave slots unclaimed for a later poll. Admission is
  closed before shutdown joins workers and survives leadership epoch changes.
  Leadership is hygiene; the atomic store guards, not local prechecks, fence claims.
  Due work is admitted before retry/reconciliation; candidate reloads and probes
  run behind the bounded name guard. Uncooperative root `Due`/`List` calls can
  still block polling.
  An intentionally skipped misfire is settled as `cancelled`, with a policy
  explanation and no session id: no execution was admitted. It does not leave
  an uncertain pending owner blocking the next fresh slot.
- Each fire creates a fresh `sched--` session owned by the schedule's captured owner,
  with bounded limits. A schedule not marked mutating runs in plan mode. A mutating
  schedule runs in its recorded mode, or the server's default session mode when the
  mode is unset (UNSPECIFIED on the wire); the fire's session creation admits that
  mode against the current ceiling. The fire
  reattaches the exact placement persisted at creation, and fails before creating a
  session if that placement has drifted (`internal/app/scheduler_fire.go`).

A fire's name gate covers reload, claim, execution, and teardown. Re-arm and
reconciliation skip locally admitted work and reload under the same gate.
`ReArmOneShot` also atomically validates the current store state: a disabled
one-shot with retry enabled, remaining budget, no pending/started owner, and
matching settled failure history. Missing history is not proof of failure.
Concurrent rearms have one winner; a delayed replica cannot re-enable a live or
successful successor. A newer settled failure may consume its current remaining
budget, without admitting duplicate active execution. Drivers must enforce this
contract too; caller prechecks and leadership cancellation are not the fence. The
fire publishes its real session id only after admission holds its session lease.
A lease-backed pending claim is ambiguous and stays quarantined; age alone is
not evidence that its owner stopped. Lease probe failures likewise fail closed.
After a process restart without a lease backend, affinity plus the stale window
permits reconciliation of the prior process's abandoned work.

The deadline context covers the whole fire from its claim: placement, session
creation and run admission as well as execution. A watchdog logs
`overdue/degraded; termination unconfirmed` before calling `Service.Cancel` and
logs cancellation errors. Once run admission succeeds, empty `Stop` plus the
saved elapsed `Deadline` and `ProgressAt` remain the truthful degraded
representation. If `StartScheduledRunContent` is blocked before acquiring the
lease, there is no durable fire deadline or published execution session. Inspect
instead reports the schedule's pending claim and `LastFireAt`, explicitly marking
ownership/termination unconfirmed even when prior terminal fires exist. A configured
`FireTimeout` gives a conditional elapsed-since-claim warning, not proof that
admission began or terminated; a default timeout is not recoverable from this
pending state. Investigate uncertain ownership before replacing a pending claim.
The admission context and watchdog still cover this phase; when admission finally
returns, its actual failure is recorded and resources/capacity can be released.
The fire drains events
to closure and joins its single watchdog worker before settling the snapshot,
calling `FinishRun`, and closing the session. Uncooperative work retains its
ownership and capacity, rather than permitting replacement mutations. Polling
and leadership health are therefore separate from execution progress. Terminal
recording and delivery use a cancel-detached context.

A crash between `Claim` and `RecordFire` can lose a slot. After reconciliation,
a recurring schedule resumes its cadence; opt-in one-shot retry starts fresh.
Context carried from a previous fire enters the prompt as a fenced, untrusted
preamble, never as history, because that fire may have been prompt-injected.

The in-chat `Schedule` tool, `ScheduleService`, and the REST routes all go through
`port.ScheduleManager`, so they share one registry and one validating create path.
`schedule.*` events go to the fire session's durable log. A schedule created in chat
records its origin session from the run context, never from model input; after each
fire, a fenced result note is queued for that origin (`port.DeliveryQueue`) and drained
as a new run or at its next turn boundary. Without a store directory the queue is
in-memory, so notes can be lost on restart. Setup and revocation of a schedule's
grant go through the identity broker. Details are in
[scheduled tasks](../../user-docs/features/sessions/scheduled-tasks.md).

## Clients

### TypeScript SDK

`@stacklok-oss/mecatl-sdk` (`sdk/typescript/`) is an ESM package with its own pnpm
lockfile, CI, and `sdk/typescript/v*` release tags; a maintainer approves each staged npm
artifact before it becomes public. Its entry points split by runtime: `.` holds the
transport-neutral core and browser HTTP/SSE client, `./node` and `./deno` add gRPC and
local daemon ownership, and `./gen` exposes the generated types. Every transport feeds
one `Client`/`Session`/`Run` layer: compatibility is checked before ordinary calls, a
`Run` is consumed once, and controls carry the exact run id.

Durable views (`Session.attach`, `Session.activity`) sit on `WatchSessionEvents`. Their
checkpoints wrap the server cursor with the view's run binding and filter, so a run-bound
checkpoint cannot widen to the whole session. On transport failure or lag they reconnect
from the checkpoint with backoff; a gap or an expired cursor surfaces as a typed error,
and the SDK never silently restarts from the beginning. Control acknowledgements are
delivery facts, not idempotency proofs, so an application reconciles ambiguous outcomes
from session state.

`spawn()` starts a private `mecated` (Unix socket on Node and Bun, loopback TCP on Deno)
and returns a client only after the daemon's ready document and a first compatibility
call succeed; a lifetime pipe makes the daemon exit if its parent dies. Spawned Node and
Bun clients can register callback tools, served from a loopback streaming-HTTP MCP host
the session mounts as an ordinary MCP server. Usage is in the
[TypeScript SDK guide](../../user-docs/building/typescript-sdk/index.md).

### Mecatl Studio

Mecatl Studio is the browser UI, a pnpm workspace in `apps/` with three
packages: `web` (a Vite and React single-page app), `server` (a Hono backend for
frontend, or BFF), and `contracts` (Zod schemas, OpenAPI, and the generated client,
committed and drift-gated).

The browser calls only the BFF's `/api/v1` product API and imports neither the SDK nor
daemon types. The BFF holds the user's credential, serves app and API from one origin,
and is the only part that talks to Mecatl. It builds the SDK from the same checkout
through a `file:` dependency, never a registry release, so Studio, the SDK, and the
daemon contract it targets are built from one commit and a change spanning all three
needs no intermediate SDK release. It still imports the SDK only by package name,
through the same exports as any other consumer.

The BFF resolves exactly one runtime mode at startup: `external` (an existing gRPC
listener), `spawn` (a local `mecated`), or `mock`. Login uses the issuer named in the
target's protected-resource document, and session state lives in sealed cookies, so
replicas scale horizontally on one shared secret. The container image refuses `spawn`
and `mock` and requires an opt-in to run unauthenticated. Feature routes are gated on
the daemon's advertised capabilities. Studio is early access; see
[`apps/README.md`](../../apps/README.md) and the
[Studio deployment guide](../../user-docs/operating/studio.md).

## Engine as a library

A Go program can embed the `engine/` module instead of calling a server. Its stable
surface is the exported identifiers of the core packages listed in `arch.CorePackages`
(`engine/arch/surface.go`), snapshotted in `engine/api/*.txt` and checked by
`task api:check`. The rules are in [`engine/COMPATIBILITY.md`](../../engine/COMPATIBILITY.md)
and [API stability](../../user-docs/building/go/api-stability.md).

## Related

- [The agent loop](agent-loop.md)
- [Observability](observability.md)
- [Deployment and hardening](deployment-and-hardening.md)
- [Governance](governance.md)
- [Drive Mecatl over gRPC or HTTP](../../user-docs/building/grpc-http.md)
