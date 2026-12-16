---
slug: /building/extension-points/session-lease
sidebar_position: 4
title: SessionLease
description:
  Prevent concurrent session writers with a cross-process SessionLease.
---

# SessionLease

`port.SessionLease` gives one process temporary ownership of a session. Add it
when requests for the same session can reach more than one process.

The server acquires this lease in addition to its per-session in-process lock. A
competing process receives `ErrSessionLeasedElsewhere` instead of driving a
divergent copy of the session.

## The interface

```go
type SessionLease interface {
    Acquire(
        ctx context.Context,
        id session.SessionID,
        owner string,
    ) (Lease, error)

    Renew(ctx context.Context, lease Lease) (Lease, error)
    Release(ctx context.Context, lease Lease) error
}
```

`Lease` is an immutable value:

|Field|Meaning|
|-|-|
|`SessionID`|Session protected by the lease|
|`Owner`|Identity of the holding process|
|`Token`|Monotonic fencing epoch for the session|
|`Expiry`|Time at which the lease can lapse|

`Acquire` succeeds when the lease is free, expired, or already held by the same
owner. A takeover must return a token greater than every previous token for that
session. A same-owner reacquisition can retain the token.

`Renew` returns a new value with the same token and a later expiry. Store the
returned value. Return `port.ErrLeaseHeld` when the caller has lost ownership;
the server treats this as a signal to cancel the run. A backend may reclaim an
expired lease with the same owner and token only when it can prove that no
competitor raced the renewal. Otherwise, treat expiry as ownership loss.

`Release` removes only the caller's own hold. It is idempotent when the lease is
unknown, expired, or owned under another token.

Return `port.ErrLeaseUnsupported` only when the backend cannot provide leases at
all. This is different from a transient infrastructure error. Mecatl stops
consulting a backend that reports this sentinel.

Implementations must support concurrent operations for different session IDs.

## Keep tokens increasing after a delete

Deleting a session does not remove its lease record. The server never deletes
one, and `Release` may keep a tombstone for the ID. Whatever a backend keeps, a
later `Acquire` for the same ID, by any owner including the one that released,
returns a token greater than every earlier grant. A session ID can be reused
after a delete, because the caller of the server can choose the ID, and a store
that compares tokens would be fooled by a counter that restarted. The cost is
one small record per session that ever ran.

## Lease lifecycle

The server owns acquisition, renewal, and release. The agent loop does not
depend on `SessionLease`.

```mermaid
sequenceDiagram
    participant Client
    participant Service
    participant Lease
    participant Engine

    Client->>Service: Start or resume a run
    Service->>Lease: Acquire
    alt Held by another owner
        Lease-->>Service: ErrLeaseHeld
        Service-->>Client: Conflict
    else Acquired
        Service->>Engine: Run
        loop Before expiry
            Service->>Lease: Renew
        end
        Engine-->>Service: Run ends
        alt LeaseReleaseWhenIdle set
            Service->>Lease: Release
        else Default
            Note over Service,Lease: Held while the session stays loaded
        end
    end
```

The server acquires the lease after its in-process lock and holds both for the
run. It renews at approximately one-third of the configured TTL. Release uses a
context detached from client cancellation.

By default the server keeps the lease after a run ends, for as long as the
session stays loaded in the process, so the next turn must reach the same
process or wait until that process releases the session or the lease expires.
Set `server.Config.LeaseReleaseWhenIdle` to release the lease once a run has
settled and its final state is saved; the next turn can then run in any process
that shares the store, event log, and lease backend. A run waiting on an
external authorization or a plan approval keeps the lease until its continuation
settles.

If renewal reports `ErrLeaseHeld`, the server cancels the active run and does
not release the stale lease value. Shutdown releases leases that the process
still holds.

## Choose a supplied backend

|Backend|Package|Use|
|-|-|-|
|In-memory|`engine/adapter/memlease`|Tests and explicit single-process lifecycle testing|
|File lock|`internal/adapter/flocklease`|Several processes on one host|
|Kubernetes Lease|`internal/adapter/k8slease`|Multi-replica Kubernetes deployments|
|gRPC driver|`adapters/grpcdriver`|Remote or multi-host lease service|

For connection construction and ownership, see
[remote driver integration](session-store.md#connect-a-remote-driver).

`memlease` does not coordinate separate processes. It accepts an injected
`port.Clock`, which lets tests advance time without sleeping.

`flocklease` stores advisory lock files in a directory shared by all competing
processes. It is limited to one host.

`k8slease` uses `coordination.k8s.io` Lease objects. The service account needs
`get`, `create`, `update`, and `delete` access to leases in the configured
namespace.

## Configure the shipped service

`mecated` accepts these explicit lease backends:

|Option|Backend|
|-|-|
|`--session-lease-dir <PATH>`|Single-host file locks|
|`--session-lease-k8s-namespace <NAMESPACE>`|Kubernetes Lease objects|
|`--session-lease-url <HOST:PORT>`|gRPC lease driver|

A local JSONL `--store-dir` automatically uses file locks under
`<STORE_DIR>/.session-leases`. A store can also provide `SessionLease` directly.
Otherwise, the deployment remains unleased and destructive maintenance is
unavailable unless the deployment proves single-process ownership.

`mecak8s` configures the Kubernetes lease backend with Redis session storage.

## Implement a backend

Implement `SessionLease` when your infrastructure already provides a distributed
locking primitive, such as etcd or a database conditional write. Preserve these
properties:

1. A live lease has at most one owner.
1. Takeovers increase the token, and a released ID keeps its counter.
1. Successful renewals retain the token.
1. Ownership loss wraps `ErrLeaseHeld`.
1. Release never removes another owner's hold.

Validate the implementation with `engine/adapter/leaseconformance`:

```go
func TestLease(t *testing.T) {
    leaseconformance.Run(t, func(
        t *testing.T,
    ) (port.SessionLease, func(time.Duration)) {
        clock := newFakeClock()
        lease := newLease(clock, leaseconformance.TTL)
        return lease, clock.Advance
    })
}
```

The suite covers acquisition, renewal, release, expiry, takeover, monotonic
tokens, a released ID's counter, idempotency, and session isolation.

## Next steps

- [Implement session storage](session-store.md).
- [Deploy Mecatl on Kubernetes](/operating/mecak8s.md).
- [Choose a deployment](/operating/index.md).
