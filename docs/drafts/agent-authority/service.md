# Agent Authority service

This contract defines the multi-replica Agent Authority API when shared across verifiers—runnable in SEP either as a module inside **Enterprise Manager** alongside Directory or as a **standalone service** (see [hosting options](broker-extraction.md#hosting-options)). Standalone Mecatl and Milestone 1 Atrium embed the same [Go module](broker-extraction.md#extraction-plan) inside the broker without a network dependency.

## Who owns each decision?

Directory ([SEP PR #8088](https://github.com/stacklok/stacklok-enterprise-platform/pull/8088)) owns `AgentPrincipal` mappings, connector/model grants, budgets and suspension. The Authority owns durable instance registrations, pinned `AgentDef` revisions and their [registered MCP limits](agent-definitions.md). The Platform Authorization Server ([SEP PR #8118](https://github.com/stacklok/stacklok-enterprise-platform/pull/8118)) holds upstream SaaS credentials and user approvals and issues single-call gateway tokens (`V`) directly in SEP. The broker holds only its session-scoped delegated handle (revoked at PAS on session close) and verifies live session and parent limits. The gateway enforces the actual operation before dispatch.

```mermaid
sequenceDiagram
    participant B as Mecatl broker
    participant A as Agent Authority
    participant D as Directory
    participant S as Platform Authorization Server
    B->>A: Register Payments reviewer for workload uid_7
    A->>D: Resolve AgentPrincipal and check suspension
    A->>A: Verify assignment and pin approved AgentDef and limits
    A-->>B: Instance ag_123, registered limits and signed status
    B->>S: Exchange session handle + signed status for single-call V
    S->>S: Verify broker, unrevoked handle, Authority signature, limits and freshness
    S-->>B: Single-call gateway token V (clamped to remaining deadline)
```

If the session closes during registration, the Authority can still record `ag_123`. That record alone cannot make the child usable: the broker refuses to exchange on a closed session and revokes its session-scoped handle at PAS, so PAS refuses issuance even while `ag_123` remains active in the Authority. No reverse `PAS -> Broker` callback is needed in SEP's single-AS flow. A direct workload lookup cannot replace a required broker-mediated path.

## Service contract

Authenticate the API caller and authorize each operation for the requested tenant before looking up an instance. A gateway trusted to [report workload evidence](credentials.md) cannot register or retire instances on that basis. Check the target workload independently of the caller. Scope records, caches and audit events to the tenant. Reject unauthorized requests without revealing another tenant's registrations.

| Operation | Required behavior |
|---|---|
| Register | An approved runtime can register its own workload. An authorized control plane can assign a workload within its scope. Apply the [registration checks](registration-and-lifecycle.md#registering-an-instance) before committing a fresh instance ID. |
| Resolve | Match the exact tenant, workload and required authentication path—by explicit instance ID or unambiguous lookup to a single active registration. Return (and sign for broker-to-PAS relay) verified representation, status, registered limits and evidence freshness. Refuse ambiguous evidence. An instance ID alone proves nothing. |
| Retire | An authorized lifecycle manager ends the exact assignment permanently. Repeating the operation is safe. A replacement needs a new registration. |

For registration, commit the request ID and result together, scoped to tenant and authenticated caller. Retrying the same request ID on another replica returns the same instance ID and its current status (preserving retirement across restarts); reject reuse of the request ID with different inputs, including a different workload or definition.

## One withdrawal deadline

If Directory suspends Payments, a replica cannot extend the [withdrawal window](architecture.md#when-does-the-as-need-a-live-check) by re-signing a cached approval with a new timestamp. Preserve the authoritative source's observation timestamp (`verified_at`) for each required fact. The earliest applicable deadline governs. Deny on known withdrawal or when agent evidence becomes stale, even during a Directory outage while PAS keeps serving human connector config. Do not switch to a local registration.

Stopping issuance does not invalidate outstanding tokens. Bound their lifetime to the remaining window or require fresh status at use. The [service acceptance cases](deployments/acceptance.md#service-isolation-and-recovery) exercise both paths across replicas.
