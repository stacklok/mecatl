# Agent Authority service

In the proposed SEP deployment, the broker registers the Payments reviewer once. The authorization server can then verify the same instance during token exchange, even when a different service replica handles the lookup. Standalone Mecatl embeds the same [Go module](broker-extraction.md#extraction-plan) without a network dependency.

## Who owns each decision?

Directory owns the tenant's principal mappings and suspension status. The service owns durable instance registrations and their [maximum tool permissions](agent-definitions.md). The broker retains user grants and verifies the live session and parent. The authorization server decides whether to issue a grant. The gateway checks the actual operation before dispatch.

```mermaid
sequenceDiagram
    participant B as Mecatl broker
    participant A as Agent Authority service
    participant D as Directory
    participant S as Authorization server
    B->>A: Register Payments reviewer for workload uid_7
    A->>D: Resolve tenant principal and check suspension
    A->>A: Verify assignment and pin approved revision and limits
    A-->>B: Instance ag_123 and registered limits
    B->>S: Request delegated access for ag_123
    S->>B: Check live session, authenticated workload and grant owner
    B-->>S: Confirm live session and workload uid_7
    S->>A: Resolve ag_123 against verified workload uid_7
    A-->>S: Verified representation, registered limits and freshness
```

If the session closes during registration, the service can still record `ag_123`. That record alone cannot make the child usable. The authorization server must refuse exchange if the broker cannot confirm the live binding. A direct gateway lookup cannot replace a required broker check.

## Service contract

Authenticate the API caller and authorize each operation for the requested tenant before looking up an instance. A gateway trusted to [report workload evidence](credentials.md) cannot register or retire instances on that basis. Check the target workload independently of the caller. Scope records, caches and audit events to the tenant. Reject unauthorized requests without revealing another tenant's registrations.

| Operation | Required behavior |
|---|---|
| Register | An approved runtime can register its own workload. An authorized control plane can assign a workload within its scope. Apply the [registration checks](registration-and-lifecycle.md#registering-an-instance) before committing a fresh instance ID. |
| Resolve | Match the exact tenant, workload and required authentication path—by explicit instance ID or unambiguous lookup to a single active registration. Return verified representation, status, registered limits and evidence freshness. Refuse ambiguous evidence. An instance ID alone proves nothing. |
| Retire | An authorized lifecycle manager ends the exact assignment permanently. Repeating the operation is safe. A replacement needs a new registration. |

For registration, commit the request ID and result together, scoped to tenant and authenticated caller. Retrying the same request ID on another replica returns the same instance ID and its current status (preserving retirement across restarts); reject reuse of the request ID with different inputs, including a different workload or definition.

## One withdrawal deadline

If Directory suspends Payments, a replica cannot extend the [withdrawal window](architecture.md#when-does-the-as-need-a-live-check) by re-signing a cached approval with a new timestamp. Preserve the authoritative source's signed verification time for each required fact. The earliest applicable deadline governs. Deny on known withdrawal or when evidence becomes stale, even during an outage. Do not switch to a local registration.

Stopping issuance does not invalidate outstanding tokens. Bound their lifetime to the remaining window or require fresh status at use. The [service acceptance cases](deployments/acceptance.md#service-isolation-and-recovery) exercise both paths across replicas.
