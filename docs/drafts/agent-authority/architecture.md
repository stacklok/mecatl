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

### Platform deployment (SEP with Platform Authorization Server)

In SEP, Directory ([SEP PR #8088](https://github.com/stacklok/stacklok-enterprise-platform/pull/8088)) owns `AgentPrincipal`s, connector/model grants, budgets and suspension, while the Platform Authorization Server (PAS, [SEP PR #8118](https://github.com/stacklok/stacklok-enterprise-platform/pull/8118)) is Mecatl's only authorization server and issues single-call gateway tokens (`V`) directly via one RFC 8693 exchange (never issuing an ID-JAG to itself; `id-jag` stays for external gateways behind another AS, per [mecatl#3273](https://github.com/stacklok/mecatl/issues/3273)). The Agent Authority supplies `AgentDef` admission, pinned ceilings and runtime `AgentInstance` registrations—embedded in Mecatl's extracted broker in Milestone 1, and runnable later either as a module inside Enterprise Manager alongside Directory or as a [dedicated service](service.md) (see [hosting options](broker-extraction.md#hosting-options)).

```mermaid
flowchart TD
    H[Atrium mecak8s harness] -->|Register instance and request a call| B[Mecatl broker]
    subgraph Platform[Platform authorization]
        U[Platform Authorization Server]
        I[Agent Authority]
    end
    B -->|Register instance and get signed status| I
    B -->|Exchange session handle + Authority-signed status| U
    U -->|Single-use per-call gateway token V| B
    B -->|Dispatch call with V| CG[SEP Connector Gateway]
    S[Independent workload] -->|Present platform credential| G[Trusted gateway]
    G -->|Get current assignment and registered limits| I
    P[Hosted agent platform] -->|Signed workload authorization grant| A[Receiving authorization server]
    A -.->|Resolve AgentPrincipal| E[SEP Directory]
    I -.->|Read AgentPrincipal and status| E
    I -.->|Load approved AgentDef| D[Definition source adapter]
    I -->|Resolve canonical tools| C[Tool catalog and admin policy]
```

In this deployment, the broker checks local session, parent, run and registered-maximum limits before exchange, then calls PAS with its client-bound session handle, the requested call and a short-lived **Authority-signed status assertion**. PAS verifies the broker's client credential, the unrevoked session handle and the Authority's signed status offline via JWKS—**zero synchronous callbacks from PAS to the broker or Authority on the hot exchange path**. PAS verifies the requested `(server, tool)` against the assertion's registered limits, clamps `V`'s expiry to the earliest authoritative deadline, and issues `V` carrying both the logical `AgentPrincipal` and the verified `instance_id` (parsed in `toolhive-core`, preserved by `sep-auth`). The gateway enforces `access(User) ∩ DirectConnectorGrant(AgentPrincipal) ∩ V`'s single-call binding before forwarding.

Because PAS verifies the Authority-signed status offline and clamps `V`'s expiry to the earliest deadline of the evidence used at exchange, the gateway enforces `V` locally without calling the Authority again. A short token lifetime alone does not account for time already spent in caches. For tokens that can outlive that deadline or direct workloads without an AS-minted binding, require sufficiently fresh assignment and revocation evidence at use or deny.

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

In [Mecatl](deployments/mecatl.md), the broker checks the session and parent when registering a child. For each protected call it combines the registered maximum supplied by the Authority with the session, parent and run restrictions, and records the authorization decision. In SEP, PAS holds upstream SaaS credentials and the user's delegated grant approval; the broker holds only its session-scoped opaque delegated refresh grant (never exposed to `mecak8s`) and revokes that handle at PAS when the session closes.

For [delegated OAuth access](../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch) in SEP's single-AS issuance mode, the authenticated broker itself calls PAS per call, so PAS needs no live callback to the broker: revoking the session-scoped handle on session close causes PAS to refuse further issuance even if the Authority assignment stays active. Live broker callbacks apply only to an external AS-1 / `id-jag` flow where another caller presents an actor credential.

### Independently authenticated workloads

A gateway can verify an [independent workload](deployments/substrate.md) through the Authority without a Mecatl session. It checks the platform credential, any required proof of key possession and the workload's current assignment. A sandbox credential alone cannot identify a process inside the sandbox.

### Hosted agents and workload authorization grants

Hosted agents are a boundary case, not a required consumer of the Agent Authority. The receiving OAuth authorization server verifies the [hosted platform's Workload Authorization Grant (WAG)](deployments/claude.md), resolves the verified `(issuer, subject)` against the organizational directory or local enrollment, and decides resource access. The workload acts on its own behalf without a Mecatl session or a separate Authority lookup unless policy explicitly requires one.

## Authorization and enforcement

Suppose a token covers both `github.read` and `github.merge`, but the agent may only use `github.read`. The gateway must check the actual server and tool against the agent's limits before dispatch. It rejects `github.merge` even if the token permits it. The Authority supplies the registered limits. Argument- and resource-level authorization (such as PR 42 vs. PR 43) and the resource's own access checks remain at the gateway or backend where full request parameters exist.

For instance-specific decisions, verified token claims or an authenticated lookup must bind the decision to the verified tenant, logical `AgentPrincipal`, `instance_id` and operation through exchange and dispatch. In SEP and ToolHive, `act` carries the logical principal for Directory grants, budgets and metering alongside an optional verified companion `instance_id` parsed by `toolhive-core` and preserved by `sep-auth` for session binding, sibling isolation and instance retirement. Reject a missing, inactive or mismatched instance even when the principal matches. For [Mecatl calls](../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch), match the server, tool, argument hash and operation ID and atomically admit the token at most once across gateway replicas. This verifies the registered actor, not which child actually ran.

If the workload can use the same token directly at a backend that ignores those limits, the gateway cannot enforce them. Restrict the token to the gateway or enforce the same limits at the backend. A check inside an untrusted runtime alone is insufficient.

## Which checks does a request require?

Trusted configuration selects the authentication path and required evidence for each assignment, and credentials must enforce that path cryptographically through distinct issuer, audience or `auth_mode` claims rather than relying on gateway routing configuration alone. A caller cannot switch from broker-mediated access to direct verification when a session check fails, even if both assignments name the same agent principal. Likewise, a missing required definition cannot trigger a fallback to a hosted-agent policy.

Keep the initiating agent, executor and user distinct. When a credential proves only part of the request, accept additional evidence only from an authority trusted for the missing fact. Reject stale, ambiguous or conflicting records.

- **Remote execution:** A shared executor's JWT identifies only the executor, not which job sent a call. If two jobs share an executor, matching a caller-supplied job ID against a dispatch record is insufficient because an untrusted job can present a sibling's job reference under the same executor JWT. Attributing a call to an initiating agent requires executor-side job isolation plus an unguessable per-job proof token bound to the dispatch record, executor incarnation and operation (see [kagent with a remote executor](deployments/acceptance.md#6-kagent-with-a-remote-executor)); otherwise treat multi-initiator shared-executor attribution as out of scope and refuse calls requiring initiator identity.
- **External OAuth:** A gateway can use verified token claims or authenticated introspection. A client ID identifies an agent only if enrollment binds it exclusively to that agent and the issuer verifies its use. A shared client ID and a user identity cannot establish which agent acted.

## When does the AS need a live check?

Each verifier must know how old its evidence may be and verify an origin-signed `verified_at` timestamp from the authoritative source. Refresh stale evidence or refuse the request. When assignment status is attached by the authenticated broker to its token exchange, the Authority signs a status assertion binding the verified tenant, `AgentPrincipal`, `instance_id`, workload, authentication path, authorized presenter, registered limits, `verified_at` and audience (PAS). In SEP, where Directory owns principal suspension, `verified_at` must carry Directory's authoritative observation timestamp (never a refreshed local clock on a cached Directory read) so multi-hop caches cannot compound the withdrawal window and an in-process harness cannot forge freshness.

**Directory outage separation in SEP:** PAS's rule to keep serving last-loaded connector catalog and overrides during a Directory outage ([SEP PR #8118](https://github.com/stacklok/stacklok-enterprise-platform/pull/8118)) applies to human-user connector config only. All agent status lookups—both `Agent Authority -> Directory` and `PAS -> Directory` (for hosted agents such as Claude)—must use isolated, freshness-bounded caches that fail closed once `verified_at` passes the withdrawal window, even while human traffic continues.

[Retiring an instance](deployments/acceptance.md#5-migrate-from-atrium-to-substrate) illustrates three separate checks:

1. **Assignment:** Retire `ag_123` and approve `ag_789` for the same agent principal. After the withdrawal window, reject `ag_123` even if its credential has not expired.
2. **New grants:** Stop renewal for `ag_123`. Reject any attempt to use its session grant with `ag_789`. Sharing a principal does not transfer delegation.
3. **Outstanding access tokens:** Refusing new grants does not invalidate existing tokens. If tokens can outlive the withdrawal window, the gateway or resource server needs sufficiently fresh status checks or another invalidation mechanism that meets that deadline.

## Deployment alternatives

The Authority can run embedded inside the broker (standalone Mecatl OSS and Atrium Milestone 1), as a module inside Enterprise Manager alongside Directory in SEP, or as a standalone verification service; actor credential-signing keys belong to the broker or an external workload issuer, not the Authority. Moving code into a separate process protects broker credential-signing keys, Authority status-signing keys and trusted assignments only if the harness cannot access those keys or modify assignments. Protecting session-scoped delegated handles also requires isolating the broker that holds them (while PAS isolates upstream SaaS credentials).

An existing organizational directory can supply agent bindings without duplicating them in the Authority. An existing authorization server can take the PAS / user AS role only if it supports the [broker's exchange and freshness requirements](broker-extraction.md#what-can-sep-share). Neither integration requires a new issuer.
