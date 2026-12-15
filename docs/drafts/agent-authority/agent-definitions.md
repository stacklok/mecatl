# Agent definitions

In SEP, an `AgentDef` (or Atrium template version) is an immutable configuration artifact—never an `AgentPrincipal`. The Agent Authority establishes an instance's maximum canonical MCP tool permissions at registration. It supplies verified facts about the instance, not a per-call allow or deny decision. For example, knowing that a reviewer can use `comment` does not tell the gateway whether Alice authorized it to comment on PR 42.

## Resolution and admission

A registry can distribute `code-reviewer@v3` without deciding whether Payments may use it. Operator configuration or trusted enrollment selects the source, name and revision. A trusted adapter reads the snapshot and extracts structured tool settings. For a mutable file under an operator-approved root, it can use the snapshot digest as the revision.

The Authority verifies provenance against the configured trust policy, checks the content digest and confirms approval for this agent and assignment. A distributor's digest alone cannot authenticate the publisher. Reject substituted sources and conflicting content for a pinned revision. Pin the verified snapshot, reference and digest to the instance. This records which definition limits it, not which instructions it ran.

## Definition and authority policy

At registration, the Authority intersects the definition's tools with the administrative limits for the assignment (in SEP, the `AgentPrincipal`'s Directory `DirectConnectorGrant`; `ModelSetGrant` and `AgentPrincipalBudget` remain owned by Directory and AI Gateway). For example, two teams run `code-reviewer@v3` under separate principals on Acme's GitHub server:

| Team | Definition allows | Administrative limits | Registered maximum |
|---|---|---|---|
| Payments | `read`, `comment` | `read` | `read` |
| Infrastructure | `read`, `comment` | `read`, `comment`, `merge` | `read`, `comment` |

Resolve tool settings against canonical MCP server IDs (stable catalog identifiers owned by the operator or gateway, never runtime aliases) and an operator- or gateway-owned catalog. Never derive permissions from prompt text or a runtime-supplied tool list. V1 ceilings cover MCP `(server, tool)` pairs; extending ceilings to other action models is out of v1 scope. Retain the resolution inputs and policy revisions. An empty allowlist permits nothing. Missing settings require an explicit administrative default. Reject malformed, ambiguous or unsupported settings.

Trusted enrollment can specify local limits for a [hosted agent](deployments/claude.md) whose definition is unavailable by design. A failed lookup for a required definition must never select that path.

## Enforcing the maximum

Effective tool access in SEP is a monotonic intersection—`access(User) ∩ DirectConnectorGrant(AgentPrincipal) ∩ registered_maximum(AgentInstance) ∩ runtime_limits`—applied at distinct points rather than duplicating one PDP: the broker checks local session, parent, run and registered-maximum limits before exchange; PAS checks the requested `(server, tool)` against the broker-attached Authority-signed status assertion and binds the verified `AgentPrincipal`, `instance_id` and single call directly into `V` in SEP (or into an ID-JAG for an external gateway behind another AS); and the gateway enforces the actual dispatched canonical `(server, tool)`, argument hash, arguments and target resource before forwarding. Deny on missing or stale evidence or any [policy evaluation error](../agent-identity/mcp-authorization.md#definition-derived-ceiling).

Approval must be current at registration, renewal and use. During a Directory outage, an existing instance can rely on its pinned snapshot only while approval and principal-status evidence meet the [freshness requirement](architecture.md#when-does-the-as-need-a-live-check) (even while PAS keeps serving human connector config). A known withdrawal takes effect immediately. Restoring `comment` can restore Infrastructure's access, but Payments would need [a new instance](registration-and-lifecycle.md#when-is-a-new-instance-required).

A tool name alone cannot guarantee that `read` stays read-only. If a route or tool changes and the gateway cannot establish that the original limits still hold, block the affected calls pending review. Any expansion requires a new registration.
