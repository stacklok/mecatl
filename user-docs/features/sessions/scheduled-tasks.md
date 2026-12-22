---
slug: /features/scheduled-tasks
sidebar_position: 150
title: Scheduled tasks
description:
  Schedule recurring and one-shot Mecatl runs with durable delivery and
  recovery.
---

# Scheduled tasks

Schedule a saved prompt to run on a cron cadence or once at a future time. Each
fire starts a fresh headless session with its configured workspace, model,
permissions, limits, and mutation setting.

## Availability

Scheduling requires a backend that implements `ScheduleStore`:

- local JSONL storage from `mecated --store-dir`;
- Redis storage from `mecak8s --redis-url`;
- a remote schedule-store driver selected with `--schedule-store-url`; or
- an engine embedding that supplies the port.

Without a schedule-capable backend, the Schedule tool and schedule APIs report
that scheduling is unavailable. The plain in-memory store does not provide
durable schedules.

## Storage and delivery

The schedule store is authoritative. Each schedule contains an immutable prompt,
trigger, model selection, workspace, permission mode, limits, mutation setting,
and timezone, plus mutable fire state.

Mecatl claims and advances a due slot before starting its run. This prevents two
replicas from firing the same slot. A leader lease limits polling to one
replica, while the atomic claim remains the duplicate-execution safeguard.

A crash after a claim can skip that slot. Once the prior fire is reconciled,
recurring schedules continue at the next slot. By default a one-shot schedule can be lost. Opt-in retry can repeat
the work, so tasks using it must tolerate duplicate effects; use an external job
system when you need stronger delivery guarantees. Each successful claim creates
a fresh session whose record preserves the conversation, tool calls, usage,
terminal state, and fire result.

Embeddings can provide `port.ScheduleStore`. Implementations must make claims
atomic and can use the shared `engine/adapter/scheduleconformance` suite.

## Create and manage a schedule

Use the in-chat `Schedule` and `ScheduleQuery` tools, gRPC, REST API, or
`mecatui` `/schedule` overlay to create and manage a schedule. `Schedule`
creates, pauses, resumes, deletes, or immediately fires a schedule;
`ScheduleQuery` lists and inspects schedules. Mecatl has no separate schedules
CLI.

A schedule uses exactly one trigger: a cron expression or a one-shot timestamp.
A cron schedule evaluates its expression in the stored IANA timezone; an empty
timezone means UTC. A one-shot runs at its absolute timestamp; the server does
not reinterpret it in the stored timezone. Schedules default to read-leaning
behavior. A schedule that may use `Edit`, `Write`, or `Shell` must explicitly
set `mutating: true`; this is not an implicit allow-all mode.

A read-leaning schedule must set `mode` to plan, so its built-in tools are
read-only. A gateway tool that is not read-only still asks for approval; see
[Set up a schedule to act for you](#set-up-a-schedule-to-act-for-you). Where
nobody can approve a plan, as on a headless server without plan auto-approval,
the fire is not offered `PresentPlan`. It does the read-only work, including
delegating to read-only subagents, and ends with its findings. Its subagents
also run in plan mode, and a `read-write` subagent call is refused.

For a mutating schedule, the fire's permission mode depends on how you created
it:

- The in-chat `Schedule` tool records the mode its creating session had.
- A gRPC or REST request uses its `mode` field. When `mode` is unspecified, as
  in the `mecatui` overlay, each fire uses the server's default session mode.

Every fire checks its mode against the server ceiling again. If the server has
since restarted with a lower ceiling, the fire fails without running.

For an independently created schedule, the server selects placement from its
configured default. The create request has no workspace field. Use the HTTP
listener for this REST workflow:

```sh
curl -X POST http://127.0.0.1:8081/v1/schedules \
  -H 'content-type: application/json' \
  -d '{"name":"nightly-report",
       "prompt":"summarize commits from today",
       "mode":"PERMISSION_MODE_PLAN",
       "trigger":{"cron":"0 9 * * *"}}'

curl -X POST http://127.0.0.1:8081/v1/schedules/nightly-report/fire
curl http://127.0.0.1:8081/v1/schedules/nightly-report/fires/<FIRE_ID>
```

The REST routes are under `/v1/schedules`; the gRPC service is
`mecatl.v1.ScheduleService`. See the
[gRPC API reference](/reference/grpc-api.md) and the
[schedule proto](https://github.com/stacklok/mecatl/blob/main/contracts/proto/mecatl/v1/schedule.proto)
for exact request and response fields.

To edit a schedule, send its whole spec with `PUT /v1/schedules/<NAME>` or
`UpdateSchedule`. Every schedule read returns a `version`, an opaque string
that clients must not parse. Send it back as `expected_version`, a query
parameter over HTTP, to save the edit only if the schedule is still the version
you read. If someone else changed it in the meantime, such as an agent through
the `Schedule` tool, the edit is refused with `412` (`FAILED_PRECONDITION`) and
the code `schedule_changed`, and nothing is written; read the schedule again
and edit the current version. A schedule deleted in the meantime is `404`
(`NOT_FOUND`). Without `expected_version`, the edit replaces whatever is
stored. Clients can check for the `schedule_update_precondition` feature before
relying on the check; an older server ignores `expected_version`.

```sh
VERSION=$(curl -s http://127.0.0.1:8081/v1/schedules/nightly-report | jq -r '.schedule.version')

curl -X PUT "http://127.0.0.1:8081/v1/schedules/nightly-report?expected_version=$VERSION" \
  -H 'content-type: application/json' \
  -d '{"prompt":"summarize commits and open pull requests from today",
       "mode":"PERMISSION_MODE_PLAN",
       "trigger":{"cron":"0 9 * * *"}}'
```

The `mecatui` overlay is available when the connected server advertises a
reachable schedule store.

## Set up a schedule to act for you

On a `mecak8s` deployment with the
[identity broker](/operating/mecak8s/identity-and-client-access.md), a schedule
needs its owner's grant before its runs can act for them at the MCP gateway.
Setting up a schedule obtains that grant while you are present, separately from
creating it.

When an agent creates a schedule with the `Schedule` tool in your conversation,
the tool asks you there to set the schedule up and waits for your answer. The
ask is a permission ask on the `Schedule` call whose `schedule_setup` field
names the schedule and the `digest` of the version the agent created. To
approve, your client sets the schedule up with that digest as
`expected_digest`, as described below, and then answers the ask with allow
once. To decline, answer deny. The answer alone sets nothing up: the tool reads
the schedule's setup status again after your answer and tells the agent
whether the schedule is set up. A schedule you declined stays `not_set_up`
until you set it up from your client.

Only a run started from your message in a client that can present
authorization asks, the same runs that can ask you to sign in at the gateway.
Other runs create the schedule without asking, and it stays `not_set_up` until
you set it up from your client: scheduled runs, delegated agents, the run that
continues after you approve a plan, and the run started from a message you
sent while an earlier run was still working.

A client must understand this ask to recover a session that is waiting on it.
`mecatui` releases older than the server's schedule-setup ask refuse to
recover pending asks in such a session, so upgrade `mecatui` together with the
server.

In `mecatui`, `/schedule` opens a schedule's setup review right after you
create it, and sets up, renews, and revokes existing schedules; see
[Set up a schedule](/mecatui/using-the-tui.md#set-up-a-schedule). Through the
API, set up an existing schedule with `POST /v1/schedules/<NAME>/setup` or
`SetUpSchedule`, authenticated with a freshly refreshed access token. Setup
converts that token into the grant, so the token is spent whether or not setup
succeeds; a token presented again gets `401` with `bearer_rejected`. If setup
fails, refresh your token and set the schedule up again; you don't need to
create it again. If setup returns a server error, read the schedule's status
and run setup again.

Setup also names the version of the schedule its owner reviewed. Reading a
schedule returns `setup.digest`, an opaque string that clients must not parse.
Send it back as `expected_digest`, which is required; a missing one is a `400`
(`INVALID_ARGUMENT`). If the schedule changed since it was read, setup is
refused with `412` (`FAILED_PRECONDITION`) before the access token is used, so
the token is not spent. Read the schedule again, show its owner the new
version, and set it up again. The digest guards against the schedule changing
between the read and the setup. It is not a credential.

```sh
DIGEST=$(curl -s https://<MECAK8S_HOST>/v1/schedules/nightly-report \
  -H "authorization: Bearer <ACCESS_TOKEN>" | jq -r '.schedule.setup.digest')

curl -X POST https://<MECAK8S_HOST>/v1/schedules/nightly-report/setup \
  -H "authorization: Bearer <FRESH_ACCESS_TOKEN>" \
  -H "content-type: application/json" \
  -d "{\"expected_digest\": \"$DIGEST\"}"
```

The response reports the schedule as `set_up`, the grant's `horizon`, and
`left_out`: the gateway servers that listed no tools, or only their sign-in
tool, while you were present, usually because you had not connected your
account with that provider. Connect those accounts at the gateway, then set
the schedule up again to bring them in. Setup also records the tools each
server listed, and the schedule's runs can use only those: set the schedule up
again to bring in a tool a server adds later. Setting up a schedule that is
already set up renews its grant; the response marks it as a `renewal`.

Every setup status also carries `ceiling`: the most the schedule's runs may
use, which is the gateway servers the agent definition they run allows, each
with the tools on it the definition allows. A server with an empty `tools` list
allows every tool except those in `except_tools`. Show the ceiling to the owner
before setup. It is present where the server advertises the
`schedule_setup_ceiling` feature; there, an empty ceiling means the definition
allows no gateway server.

Every schedule read carries a `setup` status:

|State|Meaning|
|-|-|
|`not_set_up`|The schedule was never set up. Set it up.|
|`changed_since_setup`|The schedule was set up, then changed in its prompt, content, mode, mutation setting, carried context, model, limits, profile, or placement. Changing only its trigger keeps the setup. Review the schedule and set it up again.|
|`grant_lost`|The schedule was set up, but the identity broker no longer holds its grant, for example after `mecak8s` restarted. Set it up again.|
|`set_up`|Set up until `horizon`, with the servers in `left_out` excluded.|
|`expired`|The horizon has passed; set the schedule up again.|
|`revoked`|You revoked the grant.|
|`ended`|The identity broker ended the grant because the schedule was deleted.|

A client that does not recognise a state treats the schedule as not set up for
its owner: it offers setup and shows the state as it is, and never assumes the
schedule is set up.

Revoke a schedule's grant with `POST /v1/schedules/<NAME>/revoke` or
`RevokeScheduleGrant`; set it up again to restore it. Deleting a schedule, through
the API or the agent's `Schedule` tool, also ends its grant at the identity
broker where schedule setup is available. There, while the broker is unreachable,
the delete is refused with an error and can be retried safely. Elsewhere, delete
does not involve the broker.

The horizon is the identity broker's
[`schedule_grant_max_lifetime`](/operating/mecak8s/identity-and-client-access.md#lifetimes-clock-skew-and-timeouts):
the longest a schedule set up once can run unattended before you set it up
again. Setup always asks for that maximum. Without it, which is the default,
or without the identity broker, schedule reads carry no `setup` status and
setup fails with `schedule_setup_unavailable`. Clients can check for the
`schedule_setup` feature in the server's compatibility information before
offering setup; it is advertised only where setup can work.

Each run of a set-up schedule, whether its trigger or a manual fire started it,
acts on the grant at the MCP gateway as you, subagents included. When it starts,
the run lists the gateway servers setup took in and offers the agent only the
tools setup recorded for them. A tool a server adds later is offered once you
set the schedule up again. A recorded tool that a server no longer lists
doesn't stop the run: it goes on with the rest, and the fire record's
`missing_tools` names each such tool as `<server>.<tool>`, even if the fire
later fails.

Nobody is present to sign in during a run, so it never offers a sign-in tool
or a connect link. When a connection setup relied on has lapsed, the run ends
as `needs_owner_action`: a server lists none of its tools, or the gateway asks
you to sign in, connect, or consent again, at the run's start or on a call
during it, including a subagent's call. A lapse at the start keeps the run
from starting. A lapse on a call cancels the run before the agent sees the
result. If the gateway fails to list a server for any other reason, such as
being unavailable, the fire fails and the schedule stays set up.

In plan mode, a gateway tool that is not read-only asks for approval. You can
answer the ask while the fire runs; if nobody does, the fire times out at its
deadline. A schedule that calls such tools unattended must be mutating, with a
mode that allows them. Each fire record's `authority` says what the run acted
on, or why it did not start. It doesn't change once the run starts:

|Authority|Meaning|
|-|-|
|`schedule_grant`|The run acted on the schedule's grant.|
|`no_grant`|The schedule is `not_set_up`. The run ran with no MCP gateway tools.|
|`needs_owner_action`|The run did not start because the schedule needs setup again: the schedule is `changed_since_setup`, `grant_lost`, `expired`, or `revoked` (revoking your sign-in revokes its grant too), or a connection lapsed when the run listed its servers. `err` says which; a manual fire's error has code `schedule_needs_owner_action`.|
|`schedule_ended`|The run did not start because the schedule was deleted.|
|`open_not_recorded`|The run did not start because the identity broker could not write the audit record of its start. Only the operator can fix this; the schedule needs nothing from you.|

A run that does not start fails its fire. A manual fire of it returns `412` for
`needs_owner_action`, `404` for `schedule_ended`, and `503` for
`open_not_recorded`. A fire that fails as `open_not_recorded` isn't delivered
to the conversation that created the schedule. When the scheduler's own fire
fails that way and the schedule uses the default misfire policy, the scheduler
tries the same run once more after about 30 seconds, as a new fire with its
own session whose `retry_of` names the first. If you pause or delete the
schedule before then, it is not retried. A schedule with misfire policy
`skip`, and a manual fire, are not retried. A run that a lapse ends
partway also fails its fire, with stop `error`; its `authority` stays
`schedule_grant` and its `ending` is `needs_owner_action`, which means you
must set the schedule up again. `ending` is empty for any other fire. A manual
fire of such a run returns the fire as any other run's. An earlier grant never
authorizes a changed schedule's run.

Where schedule setup is unavailable, runs don't use schedule grants: each one
opens at the identity broker like any other session, and its fire record has no
`authority`.

## Manage schedules in Studio

[Studio](/operating/studio.md) lists every schedule you can see, with a detail
page whose **Run log** lists past runs. **View transcript** on a run opens that
run's saved transcript, read-only, without leaving the page. When you can't
view that session's transcript, the dialog shows the reason instead.

- **Filter and search.** Press `/` to search by name, prompt, or cadence.
  **Scheduled** lists schedules that are running, claimed, or waiting for their
  next run, and **Paused** lists paused ones. A finished schedule appears only
  under **All**.
- **Create and edit.** The dialog sets the prompt, a cron or one-time trigger,
  whether the task may make changes, and the tool profile. A new cron schedule
  uses your browser's time zone. Studio has no control for the time zone, run
  limit, or one-shot retry; use the API or the `Schedule` tool to set them.
- **What you can't change.** After creation, the name, trigger, and tool
  profile are fixed. To change when a task runs, create a new schedule and
  delete the old one. A one-time schedule whose time has passed can't be
  edited.
- **Finished schedules.** A one-time schedule that has run, or a cron schedule
  that reached its run limit, can be deleted but not run, paused, or resumed.

## Placement and deletion

Mecatl resolves placement when it creates the schedule. Every fire reattaches
that exact durable placement. An in-chat schedule borrows its originating
session's worktree; an independent schedule owns a separately provisioned
placement when the deployment provider supports that lifecycle (including
`microvm-local`). Updates cannot change either relationship.

On `mecak8s` with remote execution, workspace-backed schedules are limited to
in-chat schedules that borrow the origin's Kubernetes workspace. Each fire
receives its own session binding to that workspace, including across server
and execution-provider restarts. Independent remote workspace allocation is
unsupported and fails before allocating an environment; independent no-FS
schedules remain available. A fire fails while another run holds the borrowed
workspace, and a claimed slot is not retried unless its trigger's retry policy
allows it.

The original session must remain stored with the same workspace binding for
future fires. Deleting it, including through session retention, makes future
fires fail even if retained fire sessions keep the workspace alive. Updates
cannot retarget the schedule to another session. Create a new in-chat schedule
from a surviving session eligible to use that workspace instead.

Each retained fire session consumes one of the environment's 64 reference
slots, shared with the origin and other sessions. Configure fire-session
retention or delete unneeded fire sessions before that limit blocks further
fires. Deleting only the schedule does not release those references. Existing
sessions keep their persisted tool authority; start a new session if the
`Schedule` tool is absent from an older session's authority.

Deleting a borrowed schedule leaves its origin untouched. Deleting an
independently placed schedule first persists an atomic, restart-safe deletion
marker; claimed/running fires must settle before that transition, and
inspect/list report deletion pending until conditional completion succeeds.

Before the first claim, deletion cleans the owned placement while preserving
dirty state. The first atomic claim hands placement lifetime to the fire-session
lineage; after it, deleting the schedule removes only its record and retains the
clean or dirty worktree for historical and resumable fire sessions. Deletion
never destroys a shared repository VM, rootfs, or sibling worktree. Legacy
records with ambiguous ownership keep the prior direct-delete behavior and are
never guessed to be owned.

## Automatic firing

The automatic tick loop runs by default when the configured store supports
`ScheduleStore`. Use `--no-scheduler` to disable firing while keeping create,
list, inspect, pause, resume, and delete operations available. Manual fires
also stop and report `scheduler_not_running`.

Important operator settings include:

|Flag|Default|Purpose|
|-|-|-|
|`--no-scheduler`|`false`|Disable firing; schedule management remains available.|
|`--scheduler-tick-interval`|`30s`|Poll interval for due schedules.|
|`--scheduler-min-interval`|`1m`|Minimum recurring cadence; `0` disables the floor.|
|`--scheduler-max-concurrent-fires`|`4`|Maximum admitted fires, including manual fires and teardown.|
|`--schedule-fire-retention`|`7d` when unset|Retention for persisted fire sessions.|
|`--schedule-store-url`|empty|Remote schedule-store driver, independent of the session store.|

## Results and recovery

Each fire creates a top-level session. A durable store preserves its
conversation, tool calls, usage, and terminal state. Inspect the result with
`GetFire`, `ListFires`, the REST routes, or the `mecatui` overlay.

Scheduled fires are headless: a tool call that asks for approval waits for the
schedule's owner to answer it, and the fire times out at its deadline if nobody
does. Use a read-leaning mode or explicitly configure the permissions and
mutation posture the task requires.

### Missed slots and overlap

The default misfire policy fires once immediately for a missed recurring slot,
then resumes the cadence. It does not replay every missed occurrence. Choose
`skip` when a stale run would be misleading.

The scheduler holds a same-schedule execution fence until the fire and its
cleanup finish. Manual firing rejects an overlapping admitted fire. Across
replicas, an in-flight predecessor must be reconciled before another fire can
start; a lease lookup failure keeps that predecessor fenced.

### One-shot retry

`one_shot_retry` is off by default. Enable it for a one-shot task that can
safely run more than once: the scheduler can re-arm a fire lost in a crash or
ending in an error. `one_shot_max_retries` defaults to three when retry is
enabled and no budget is supplied. The durable retry counter limits re-arming
across restarts. Recurring schedules reject this setting and use their misfire
policy instead.

A re-armed one-shot starts with fresh context, even when carried context is
enabled. Retry is at least once within its configured budget, not an
exactly-once guarantee. Mecatl leaves a one-shot disabled when it cannot verify
that its current terminal outcome is an error.

### Carried context

`carry_context` is off by default. When enabled, Mecatl loads the prior fire's
conversation and includes it as fenced untrusted data in the new prompt. It is
background information, not replayed conversation or fresh authority. If the
prior session cannot be loaded, the fire continues with fresh context and a
diagnostic. Persist durable task state in memory or files when later runs must
reload it.

### Deadlines and orphaned fires

The supplied deployment uses a 30-minute fire deadline unless the schedule
supplies its own nonzero `fire_timeout`. The deadline requests cancellation.
A cooperative run finishes with a recoverable timeout result. An uncooperative
run remains in-flight with its saved deadline and last-progress time; inspection
shows **overdue/degraded; termination unconfirmed**. Diagnostics report this
state before attempting cancellation, including when cancellation blocks or fails.

Polling continues while a fire is stuck. Unrelated schedules can start within
remaining capacity. The stuck fire retains its execution ownership and capacity
slot until the run and cancellation worker finish; when all slots are occupied,
diagnostics report exhausted capacity and due work remains unclaimed. A healthy
leadership lease alone does not establish fire progress. Completion notes reach
the originating conversation only after the fire actually finishes.

After a crash, the scheduler reconciles its latest orphaned in-flight fire when
its session lease is free, recording an error and a recoverable cancelled
session. Failed reconciliation is retried on later ticks. A claim that has no
session record has no session lease to check: with a lease backend,
it stays quarantined and emits an ownership-unknown diagnostic. Investigate and
confirm that its former execution has stopped before arranging replacement work.
Without a lease backend, single-replica affinity permits reconciliation of that
claim after the stale window.
This cleanup is separate from opt-in one-shot retry. Older orphaned sessions
beyond the latest schedule state are not covered by the sweep.

### Delivery to the originating conversation

Schedules created in a conversation can deliver start and completion notes back
to that origin when the deployment supplies a delivery queue and the origin
remains authorized. A busy origin drains queued notes at a turn boundary; an
origin waiting for approval drains them when its approval pause resumes. An idle
or terminal origin can start a delivery turn. Delivery failure does not fail the
recorded fire: its result remains available for inspection.

Notes treat scheduled output as untrusted data and preserve the origin's
permission policy. Missing, unauthorized, or short-lived child origins fall back
to inspecting the fire record. There is no external webhook callback guarantee.

## Limitations

- Every fire starts a separate session; optional carried context supplies only
  fenced background data.
- Fire records remain the inspection source even when origin-conversation
  delivery is enabled.
- A shareable multi-replica store needs a suitable lease and its own durability,
  authentication, and TLS configuration.
- Retained fire sessions and event logs may contain sensitive plaintext; protect
  the backing store accordingly.

## Next steps

- [Session continuity](/features/sessions/session-continuity.md)
- [Mecatl deployment choices](/operating/index.md)
- [Scheduled task API reference](/reference/grpc-api.md)
