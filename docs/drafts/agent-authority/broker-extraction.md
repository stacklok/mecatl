# Extracting the Agent Authority from Mecatl

Standalone Mecatl and Milestone 1 Atrium embed the Agent Authority Go module inside Mecatl's extracted broker. When SEP needs shared cross-runtime state, the same Go module can run inside Enterprise Manager alongside Directory or as a standalone service. None of these options requires moving the Mecatl broker into the Authority or creating a new credential issuer.

## Target boundary

The diagram shows the embedded Milestone 1 broker boundary. Separate the Authority from session state inside the broker first. Verifying workload evidence need not depend on Mecatl sessions. Registering a Mecatl child still requires a live session, the correct workload and a valid parent. In SEP, the Platform Authorization Server (PAS) issues per-call gateway tokens (`V`) directly via one RFC 8693 exchange ([mecatl#3273](https://github.com/stacklok/mecatl/issues/3273)); `id-jag` stays only for external gateways behind a separate authorization server.

```mermaid
flowchart LR
    H[Harness] -->|Workload evidence and registration| M
    D[Definition source adapter] -->|Snapshot and provenance| I
    P[Tool catalog and admin policy] --> C
    subgraph B[Extracted broker]
        M[Session, parent, delegation and exact operation checks]
        subgraph AA[Embedded Agent Authority]
            I[Register and admit definition]
            C[Resolve assignment and registered limits]
            I -->|Instance and pinned revision| C
        end
        M -->|Register instance| I
        M -->|Resolve limits and signed status| C
        C -->|Active instance, limits and signed status| M
    end
    H -->|Request under a session| M
    M -->|Exchange session handle + signed status| AS[Platform Authorization Server]
    AS -->|Single-call gateway token V| M
    M -.->|Optional ID-JAG for external gateway AS| T[External gateway AS]
    M -->|Gateway token V, use-before deadline and attempt ID| X[MCP client]
    X -->|Dispatch| G[Gateway]
    X -->|Report outcome| M
```

In SEP, PAS holds upstream SaaS credentials and user grant approvals; the broker retains its session-scoped delegated handles (revoked at PAS on session close), live session/parent checks and decision records. Keeping registration, resolution and retirement behind a clean Authority boundary inside the extracted broker lets Milestone 1 preserve the current behavior while preparing the exact module that can run [standalone](architecture.md#standalone-and-oss-deployment) or under SEP's [platform deployment](architecture.md#platform-deployment-sep-with-platform-authorization-server). Neither a valid actor credential nor a successful exchange replaces the broker's per-call checks.

## Deployment checks

| Case | Expected decision | What it tells us |
|---|---|---|
| [Atrium](deployments/mecatl.md) | Refuse a comment from a read-only child even if its sibling can comment. | The shared principal cannot replace instance and delegation checks. |
| [Substrate](deployments/substrate.md) | Refuse both the retired UID and its unassigned replacement. | A current assignment check may be reusable. A local verifier may already suffice. |
| [Hosted Claude](deployments/claude.md) | Recognize the enrolled subject without attributing an inline execution. | The receiving authorization server needs neither a Mecatl session nor a second issuer. |

These walkthroughs support extracting the broker. They do not establish a second consumer for a new issuer.

## First milestone: preserve behavior

Run the [broker conformance suite](../../../internal/identitybroker/sessions_test.go) against both the embedded and extracted broker. Keep the [authorization integration tests](../../../internal/identitybroker/authorize_integration_test.go) at the host boundary, including refusal, replay and credential handling. Preserve these distinctions:

- Alice owns sessions A and B. The authorization server can verify that A's actor credential belongs to Alice. The broker must still refuse it for a call in B. Closing and reopening A must not revive the old credential. See [owner credential cases](../../../internal/identitybroker/conformance/ownercredentials.go).
- Closing a session must synchronously revoke its session-scoped delegated handle at PAS (RFC 7009) even while the workload assignment remains active and the instance credential is unexpired. Both the broker and PAS must refuse issuance on the closed session even if the Authority still verifies the assignment. (Live `AS -> Broker` actor callbacks apply only to external AS-1 / `id-jag` flows where another caller initiates exchange.)
- Keep fixture success and production refusal distinct, and close the current embedded-broker shortcuts before production extraction:
  - Replace unverified workload authentication, ephemeral keys and in-memory state ([boundary.go](../../../internal/identitybroker/boundary.go), [identitybroker.go](../../../internal/app/identitybroker.go)).
  - Replace the process-wide actor identity with per-instance subjects and enforce immutable definition pinning across re-registrations ([agents.go](../../../internal/identitybroker/agents.go)).
  - Wire definition loading, full call-authorization checks (run, owner, tool route and registered limits) and operation-bound gateway tokens ([authorize.go](../../../internal/identitybroker/authorize.go)), and decouple instance registrations from the session store ([sessions.go](../../../internal/identitybroker/sessions.go)) while ensuring a session closing mid-registration still prevents child use.

## Second milestone: demonstrate runtime independence

The Mecatl broker consumes the [Agent Authority](architecture.md), not the reverse. The Authority matches authenticated workloads to approved assignments, verifies definitions and supplies registered tool limits. The broker checks each tool against those limits, enforces Mecatl session ownership, parent and run restrictions, and holds its session-scoped delegated handles. Passing the broker conformance suite proves neither that another runtime can use the Authority nor that it needs a new issuer.

Demonstrate the boundary with a non-Mecatl consumer such as [Pi on Substrate](deployments/substrate.md). Without opening a Mecatl session or inventing a parent, run or user grant:

1. Verify the platform credential and match the workload UID to the approved Payments assignment. Admit the pinned registry definition without reissuing an already sufficient credential.
2. Verify that the agent ceiling permits the registered read tool and denies merge. The enforcement point must still apply its other access checks.
3. Retire the assignment. Reject the old UID within the withdrawal bound and a same-name replacement until separately approved.

As a cross-check, try the same direct path with an Atrium assignment that requires broker verification. Verify cryptographic path separation: if the broker check is missing or a broker-mediated credential is presented directly, deny even when both assignments name the same agent principal.

## Extraction plan

1. **Separate responsibilities inside Mecatl.** Keep session and parent checks in the broker. Make registration, resolution and retirement independent of Mecatl session state. A child registration is unusable until the broker confirms its live session and parent binding.
2. **Publish an embeddable Go module.** Standalone Mecatl and Milestone 1 Atrium import the module without SEP service dependencies. Run the same lifecycle and tenant isolation tests against the embedded module and any multi-replica deployment. Sharing code does not share registration state.
3. **Adopt shared multi-replica hosting when triggered.** Promote the same Go module to shared SEP hosting when a second runtime needs pinned `AgentDef`s, multiple verifiers need shared workload-UID retirement (such as Substrate), or cross-runtime migration requires shared instance state outside the broker.

## Hosting options

All three hosting options run the same OSS Go module and enforce the same [service contract](service.md) across replicas where shared:

| Option | Where the Authority runs | Best fit | Trade-offs |
|---|---|---|---|
| **Embedded in extracted Mecatl broker** | In-process inside Atrium's extracted broker and standalone Mecatl OSS | Milestone 1 / Atrium v1 and standalone Mecatl (zero new SEP service) | Multi-replica Atrium broker persists durable instance state; non-Mecatl runtimes cannot share definition pinning or UID retirement without calling a shared host |
| **Module inside Enterprise Manager (alongside Directory)** | Inside SEP's existing Enterprise Manager process and Postgres DB | Shared SEP cross-runtime state with zero new Deployment, DB or Helm chart; reads Directory status and instance records in one transaction and clock | Keep ephemeral intra-session child churn in the Mecatl broker so high-rate runtime writes do not clash with Directory's low-churn admin/SCIM workload |
| **Dedicated standalone service** | Separate multi-replica Deployment (`service.md`) | Non-SEP multi-gateway OSS installs, or SEP scale-out if registration write load warrants isolating from Enterprise Manager | Extra stateful HA service, store and operational surface on the critical path |

## What can SEP share?

In SEP, Directory ([SEP PR #8088](https://github.com/stacklok/stacklok-enterprise-platform/pull/8088)) owns `AgentPrincipal`s, `AgentPrincipalSource`s, logical `AgentBinding`s, `DirectConnectorGrant`s, `ModelSetGrant`s, `AgentPrincipalBudget`s and suspension. A template or `AgentDef` can map 1:1 to an `AgentPrincipal` only when an Admin chooses shared grants, budget and suspension; multiple principals may share the same `AgentDef` revision. Placing a template version in a project does not identify a running instance, and enforcing sibling isolation requires a verified `instance_id` alongside `AgentPrincipal`—parsed in `toolhive-core` and preserved by `sep-auth`—not an audit-only string.

The Platform Authorization Server ([SEP PR #8118](https://github.com/stacklok/stacklok-enterprise-platform/pull/8118)) handles sign-in, user binding, upstream SaaS credentials and **direct single-AS issuance** of per-call gateway tokens (`V`) for Atrium ([mecatl#3273](https://github.com/stacklok/mecatl/issues/3273))—never issuing an ID-JAG to itself (`id-jag` stays only for external gateways behind another AS). Before integrating PAS with Atrium's broker, verify that:

- PAS authenticates the isolated broker as an exchange client (RFC 7523), accepts its session-scoped delegated handle as `subject_token` (revoked on session close), and validates the broker-attached Authority-signed status assertion offline via `trusted_issuers` JWKS (checking audience, authorized presenter, `auth_mode`, `verified_at` freshness and requested `(server, tool)` against registered limits)—with zero synchronous `PAS -> Broker` or `PAS -> Authority` callbacks.
- PAS clamps `V`'s expiry to the earliest authoritative evidence deadline and emits both `AgentPrincipal` and verified companion `instance_id` in `act`, plus single-call `authorization_details`.
- PAS's Directory outage fallback (serving last-loaded human connector config) is strictly isolated from all agent status lookups, which remain bounded by Directory's `verified_at` and fail closed once stale.

Require the [sibling dispatch case](deployments/acceptance.md#instance-isolation) to pass before claiming gateway isolation. The [broker's verified actor](../../../internal/identitybroker/agents.go) currently derives `ActorID` from the broker-wide agent ID, not the credential's instance subject. A shared actor value alone cannot distinguish the siblings.

Share issuer metadata, not blanket trust. Accepting an issuer for exchange-client authentication must not authorize it to name agents or issue incoming workload grants. Hosted Claude tests this boundary: the receiving server can validate Anthropic's grant against Directory without creating a Mecatl session, calling Agent Authority or issuing a second grant.
