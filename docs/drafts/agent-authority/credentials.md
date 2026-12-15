# Workload authentication and agent representation

Acme's gateway authenticates workload `uid_7`. The workload says it represents the Payments reviewer `ag_123`. The [Agent Authority](architecture.md) checks whether that assignment is current. The gateway decides whether to allow the requested operation. None of these steps requires the Authority to issue a credential.

## Who authenticated the workload?

The Authority can verify a workload credential directly or rely on a configured verifier such as a gateway or OAuth authorization server. The verifier checks the trusted issuer, credential type, signature, intended audience, validity period and any required proof of key possession and replay protection.

```mermaid
sequenceDiagram
    participant W as Workload
    participant G as Acme gateway
    participant A as Agent Authority
    W->>G: Present platform credential and claim ag_123
    G->>G: Verify credential for this gateway and identify uid_7
    G->>A: Resolve uid_7 and claimed ag_123 in Acme's tenant
    A->>A: Authenticate gateway and check its trust scope
    A->>A: Check assignment and active registration
    A-->>G: Confirm representation and return registered limits
    G->>G: Apply access policy to the requested operation
```

The gateway keeps the original credential. The Authority accepts verified facts only from a verifier trusted for that tenant, identity source and authentication path. Bind those facts to the lookup over an authenticated, integrity-protected channel. Keep the claimed instance separate from the verified workload identity. A caller-supplied header establishes neither.

## Which agent may the workload represent?

The Authority matches the authenticated workload to the [current assignment](registration-and-lifecycle.md) for the tenant. For instance-specific access, require a signed instance ID or an authenticated lookup tied to exactly one active registration. Check the enrolled principal and required definition approval where applicable. Reject ambiguous, conflicting or [stale evidence](architecture.md#when-does-the-as-need-a-live-check).

If `ag_789` replaces `ag_123`, a credential bound to `ag_123` cannot select `ag_789` through their shared principal. If registration requires broker-mediated verification (`broker_mediated`), enforce that path through verified issuer, audience or signed authentication-mode claims. Neither verifier may fall back to `direct_workload` access when broker checks fail.

## What can downstream systems safely conclude?

**Resolving an identity cannot strengthen the original authentication evidence.** If a [shared harness](deployments/mecatl.md) can represent two children, the Authority can confirm that the harness may speak for `ag_123`. It cannot confirm which child ran. Signing the result also cannot turn a bearer credential into proof that the workload held a private key.

The Authority supplies the verified identity, how it authenticated, and any applicable [registered limits](agent-definitions.md). To read a private repository for Alice in SEP's single-AS flow, the authenticated broker checks the live session, parent and run limits locally and sends its client-bound session handle alongside an **Authority-signed status assertion** (binding tenant, `AgentPrincipal`, `instance_id`, workload, `auth_mode`, authorized presenter, registered limits, `verified_at` and PAS audience) to PAS. PAS validates the assertion offline via JWKS—without calling back into the broker or Authority—checks Alice's delegated grant and unrevoked session handle (revoked at PAS on session close), clamps `V`'s expiry to the earliest deadline, and emits `V` carrying both the logical `AgentPrincipal` and the verified companion `instance_id` (parsed by `toolhive-core`, preserved by `sep-auth`). A denied exchange cannot fall back to workload access. A [hosted agent's workload grant](deployments/claude.md) can establish the agent's own authority without establishing Alice's consent or identifying a particular execution.
