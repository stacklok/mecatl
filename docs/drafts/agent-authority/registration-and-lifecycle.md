# Registration and lifecycle

## Enrollment and registration

**Enrollment** maps a trusted source and exact subject within a tenant to a persistent [agent principal](identity-model.md). An administrator controls this mapping. In SEP, Directory owns it. **Registration** records which workload can represent a particular instance. Retiring the instance leaves the enrollment intact.

Standalone Mecatl can register an instance using local rules without organizational enrollment. Conversely, an organization can enroll a [hosted reviewer](deployments/claude.md) even when the issuer cannot distinguish its executions. Enrollment alone cannot authorize an instance-specific request.

## Registering an instance

The Agent Authority [authenticates the caller directly or relies on a trusted verifier](credentials.md#who-authenticated-the-workload). It applies deployment policy to the same registration operation in both cases:

- A runtime can request an instance for its own workload only if operator configuration or platform policy already permits that workload to represent the agent.
- A trusted control plane can assign a workload within the tenants and agents it manages. The Authority verifies the target workload's exact immutable identity (such as its cluster actor UID or SPIFFE ID) against the configured platform API or workload registry rather than trusting a caller-supplied string alone.

For example, a broker or trusted runtime registers an instance for the Payments reviewer (in Mecatl, the broker checks the live session and registered parent before calling the Authority):

```mermaid
sequenceDiagram
    participant R as Payments runtime
    participant A as Agent Authority
    participant D as Definition source
    R->>A: Request the Payments reviewer with code-reviewer@v3
    A->>A: Authenticate uid_7 and check its assignment to active principal ap_456
    A->>D: Resolve code-reviewer@v3
    D-->>A: Snapshot and provenance
    A->>A: Verify approval and calculate maximum tool permissions
    A->>A: Register ag_123 for uid_7 and ap_456
    A-->>R: Return instance ID ag_123
```

Before activation, the Authority records the required authentication path and maximum permissions under a fresh instance ID. Where policy requires a [definition](agent-definitions.md#resolution-and-admission), it verifies and pins the approved revision. Registration alone grants no permission to call a tool.

For a [Mecatl child](deployments/mecatl.md), the broker verifies the open session and the registered parent using trusted runtime state. Omitting a parent ID cannot turn a child into a root. The broker enforces the parent's restrictions on each protected call.

## Renewal, suspension and retirement

| Event | Effect |
|---|---|
| Renew credentials | Require an active instance and assignment, an active principal where enrolled and current definition approval where required. Keep the instance ID, revision and maximum unchanged. |
| Suspend a principal | Block access and renewal across all its instances. Reject new registrations under the suspended principal. The workloads can keep running. |
| Retire an instance | End its workload assignment and stop renewal. Never reuse its ID. Lifting a suspension cannot restore a retired instance. |

Suspension and retirement must take effect within the [withdrawal window](architecture.md#when-does-the-as-need-a-live-check). Stopping renewal alone leaves outstanding access tokens usable. The gateway or resource server must reject them by the deadline even if they have not expired.

## When is a new instance required?

Register a new instance to change the pinned revision, raise the [registered maximum](agent-definitions.md#definition-and-authority-policy) or replace the workload. Approve a replacement workload separately, even if its name stays the same. Lifting a temporary restriction within the maximum keeps the existing instance.

For example, Payments registers `ag_789` for v4 under `ap_456` and explicitly retires `ag_123` when replacing v3. Credentials and delegations for `ag_123` never apply to `ag_789`, even if it is the only active instance.
