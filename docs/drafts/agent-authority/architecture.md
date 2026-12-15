# Agent Authority architecture and trust boundaries

The proposed Agent Authority establishes which agent a workload may represent and which canonical MCP tools that agent may use at most (v1 ceilings model MCP `(server, tool)` pairs; non-MCP action models are out of v1 scope). The broker or gateway uses those results to decide whether to forward a particular request. **Passing the agent's tool check does not grant access to a resource.**

## Architecture overview

The Agent Authority can stand on its own—embedded in Mecatl OSS or run as an independent verification component—or sit alongside a platform's central authorization server such as SEP.

### Standalone and OSS deployment

On its own, the Authority requires no organizational directory or platform authorization server. Enforcement points (a runtime broker such as standalone Mecatl, or a trusted MCP gateway serving an independent sandbox) embed the Authority as a Go module or call it as a lightweight service. Workload credentials still come from the platform or broker; user OAuth and resource access remain with the broker, gateway or existing OAuth server.

```mermaid
flowchart TD
    M[Mecatl harness] -->|Register instance and request a call| B[Mecatl broker]
    S[Independent workload] -->|Present platform credential| G[Trusted MCP gateway]
    B -->|Embed or call| I[Agent Authority]
    G -->|Get current assignment and registered limits| I
    I -->|Read approved assignments| A[Local assignment store]
    I -.->|Load approved revision| D[Definition source: filesystem or registry]
    I -->|Resolve canonical tools| C[Tool catalog and admin policy]
```

For a single standalone Mecatl installation, embedding the Authority inside the broker avoids operating an extra network service. Running it as a standalone service pays off when multiple runtimes or gateways share assignments and definition ceilings without adopting a full enterprise platform.

### Platform deployment (SEP with central AS)

In SEP, the broker, central authorization server and trusted gateways consume the Agent Authority as a separate service. The service runs the same Go module that standalone Mecatl embeds. It owns instance registrations and reads principal bindings and suspension status from Directory. See the [extraction plan](broker-extraction.md#extraction-plan) and [service contract](service.md).

```mermaid
flowchart TD
    H[Atrium mecak8s harness] -->|Register instance and request a call| B[Mecatl broker]
    subgraph Platform[Platform authorization]
        U[Central authorization server]
        I[Agent Authority]
        U -->|Verify representation and ceiling at exchange| I
    end
    B -->|Register agent instance| I
    B -->|Exchange user grant and agent credential| U
    U -->|Verify live session and actor| B
    B -->|Redeem identity assertion| R[Gateway authorization server]
    S[Independent workload] -->|Present platform credential| G[Trusted gateway]
    G -->|Get current assignment and registered limits| I
    P[Hosted agent platform] -->|Signed workload authorization grant| A[Receiving authorization server]
    A -.->|Resolve enrolled principal| E[SEP Directory]
    I -.->|Read org bindings and status| E
    I -.->|Load approved revision| D[Definition source adapter]
    I -->|Resolve canonical tools| C[Tool catalog and admin policy]
```

In this deployment, the broker checks local session, parent, run and registered-maximum limits before exchange. At exchange, the central authorization server verifies the live session with the broker and checks the instance's assignment and registered maximum against the Authority (directly or via an Authority-signed status within the freshness bound), then binds the issued assertion to the verified instance and effective operation. The gateway enforces the actual dispatched `(server, tool)`, argument hash and resource access before forwarding. These are separate decisions, not necessarily separate network calls.

Mecatl exchanges credentials for each protected call, so a synchronous Authority lookup at exchange still affects every call. The gateway can enforce the signed operation binding locally only if the token expires by the earliest deadline of the evidence used at exchange. A short token lifetime alone does not account for time already spent in caches. For tokens that outlive that deadline or direct workloads without a signed operation binding, require sufficiently fresh assignment and revocation evidence at use or deny.

## Agent Authority capabilities

### Workload authentication and agent representation

At [registration](registration-and-lifecycle.md#registering-an-instance), the Authority verifies the caller's right to request the assignment and records which workload can represent the new instance. When the workload acts, the Authority checks the authenticated workload against the current assignment. A harness authorized to represent `ag_123` and `ag_124` still reports which child acted. Its credential does not independently authenticate either child.

### Agent identity resolution and lifecycle

An administrator can bind `(organization, trusted identity source, agent ID)` to an [agent principal](identity-model.md) that persists across executions. The Authority resolves that binding and checks its status. The organization can keep the binding in an existing identity directory.

Instance registration and organizational enrollment are independent. Standalone runtimes can register instances without an organizational directory. Conversely, an external issuer may identify an agent principal without identifying any particular execution. In that case the verifier can apply policy for the principal, but must reject requests that require instance-specific permissions.

### Agent definition admission and authority evaluation

When policy requires an [agent definition](agent-definitions.md), the Authority loads it from the approved source, verifies its provenance, digest and approval for this assignment, and pins the revision to the instance. This establishes which definition limits the instance, not which instructions the runtime executed.

The Authority supplies the [registered maximum](agent-definitions.md#definition-and-authority-policy) and current assignment status. It does not act as a per-call policy decision point (PDP). The broker, authorization server or gateway checks the requested canonical `(server, tool)` pair against that maximum and current restrictions. Each required policy must permit the operation without errors.

### Trusting an external verifier

The Authority can verify credentials directly or accept [authenticated workload evidence](credentials.md) from a verifier trusted for that tenant, source and authentication path. It checks representation in either case. The broker or a workload issuer supplies any required actor credential. OAuth authorization servers issue grants.

## Integration patterns

### Broker-mediated agents

In [Mecatl](deployments/mecatl.md), the broker checks the session and parent when registering a child. For each protected call it combines the registered maximum supplied by the Authority with the session, parent and run restrictions. The broker retains the user's grant and records the authorization decision.

For [delegated OAuth access](../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch), the user authorization server checks with the tenant's broker that the acting instance belongs to an open session owned by the grant subject. The Authority cannot establish that relationship.

### Independently authenticated workloads

A gateway can verify an [independent workload](deployments/substrate.md) through the Authority without a Mecatl session. It checks the platform credential, any required proof of key possession and the workload's current assignment. A sandbox credential alone cannot identify a process inside the sandbox.

### Hosted agents and workload authorization grants

Hosted agents are a boundary case, not a required consumer of the Agent Authority. The receiving OAuth authorization server verifies the [hosted platform's Workload Authorization Grant (WAG)](deployments/claude.md), resolves the verified `(issuer, subject)` against the organizational directory or local enrollment, and decides resource access. The workload acts on its own behalf without a Mecatl session or a separate Authority lookup unless policy explicitly requires one.

## Authorization and enforcement

Suppose a token covers both `github.read` and `github.merge`, but the agent may only use `github.read`. The gateway must check the actual server and tool against the agent's limits before dispatch. It rejects `github.merge` even if the token permits it. The Authority supplies the registered limits. Argument- and resource-level authorization (such as PR 42 vs. PR 43) and the resource's own access checks remain at the gateway or backend where full request parameters exist.

For instance-specific decisions, verified token claims or an authenticated lookup must bind the decision to the verified tenant, instance ID and operation through exchange and dispatch. Reject a missing, inactive or mismatched instance even when the principal matches. For [Mecatl calls](../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch), match the server, tool, argument hash and operation ID and atomically admit the token at most once across gateway replicas. This verifies the registered actor, not which child actually ran.

If the workload can use the same token directly at a backend that ignores those limits, the gateway cannot enforce them. Restrict the token to the gateway or enforce the same limits at the backend. A check inside an untrusted runtime alone is insufficient.

## Which checks does a request require?

Trusted configuration selects the authentication path and required evidence for each assignment, and credentials must enforce that path cryptographically through distinct issuer, audience or `auth_mode` claims rather than relying on gateway routing configuration alone. A caller cannot switch from broker-mediated access to direct verification when a session check fails, even if both assignments name the same agent principal. Likewise, a missing required definition cannot trigger a fallback to a hosted-agent policy.

Keep the initiating agent, executor and user distinct. When a credential proves only part of the request, accept additional evidence only from an authority trusted for the missing fact. Reject stale, ambiguous or conflicting records.

- **Remote execution:** A shared executor's JWT identifies only the executor, not which job sent a call. If two jobs share an executor, matching a caller-supplied job ID against a dispatch record is insufficient because an untrusted job can present a sibling's job reference under the same executor JWT. Attributing a call to an initiating agent requires executor-side job isolation plus an unguessable per-job proof token bound to the dispatch record, executor incarnation and operation (see [kagent with a remote executor](deployments/acceptance.md#6-kagent-with-a-remote-executor)); otherwise treat multi-initiator shared-executor attribution as out of scope and refuse calls requiring initiator identity.
- **External OAuth:** A gateway can use verified token claims or authenticated introspection. A client ID identifies an agent only if enrollment binds it exclusively to that agent and the issuer verifies its use. A shared client ID and a user identity cannot establish which agent acted.

## When does the AS need a live check?

Each verifier must know how old its evidence may be and verify an origin-signed `verified_at` timestamp from the authoritative source. Refresh stale evidence or refuse the request. When assignment status is relayed (for example, from the broker alongside its live session check), the Authority signs a status assertion binding the verified tenant, instance, workload, authentication path, registered limits and `verified_at` timestamp. In SEP, where Directory owns principal suspension, `verified_at` must carry Directory's authoritative observation timestamp (never a refreshed local clock on a cached Directory read) so multi-hop caches cannot compound the withdrawal window and an in-process harness cannot forge freshness.

[Retiring an instance](deployments/acceptance.md#5-migrate-from-atrium-to-substrate) illustrates three separate checks:

1. **Assignment:** Retire `ag_123` and approve `ag_789` for the same agent principal. After the withdrawal window, reject `ag_123` even if its credential has not expired.
2. **New grants:** Stop renewal for `ag_123`. Reject any attempt to use its session grant with `ag_789`. Sharing a principal does not transfer delegation.
3. **Outstanding access tokens:** Refusing new grants does not invalidate existing tokens. If tokens can outlive the withdrawal window, the gateway or resource server needs sufficiently fresh status checks or another invalidation mechanism that meets that deadline.

## Deployment alternatives

The Authority can run inside the broker with operator-configured assignments and filesystem definitions; actor credential-signing keys belong to the broker or an external workload issuer, not the Authority. Other consumers can share a module or call a separate service. Moving code into a separate process protects broker credential-signing keys, Authority status-signing keys and trusted assignments only if the harness cannot access those keys or modify assignments. Protecting refresh grants also requires isolating the broker that holds them.

An existing organizational directory can supply agent bindings without duplicating them in the Authority. An existing authorization server can take the user AS role only if it supports the [broker's exchange and live verification requirements](broker-extraction.md#what-can-sep-share). Neither integration requires a new issuer.
