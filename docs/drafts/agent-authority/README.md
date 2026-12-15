# Extracting the Agent Authority from Mecatl's identity broker

## Current implementation

Mecatl's embedded [identity broker](../../../internal/identitybroker/boundary.go) combines three responsibilities:

| Responsibility | What the broker does today |
|---|---|
| [Agent registration and credentials](../../../internal/identitybroker/agents.go) | Registers an agent instance in an open session, checks its root or parent registration, and issues a signed credential. |
| Session and grant management | Binds the session to a workload and owner, holds the user's OAuth grant, and stops accepting the session's agent credentials when the session closes. |
| [MCP call authorization](../../../internal/identitybroker/authorize.go) | Checks the session, agent credential and gateway route, obtains a gateway access token through OAuth exchange, records the decision and returns the token to the MCP client. |

The broker ties agent identity to Mecatl's execution model. `RegisterAgent` requires an open session, and `VerifyCredential` checks the credential against that session. This prevents an agent from using its credential in another session, but it also requires other runtimes to adopt Mecatl's session model just to register agents and verify their credentials.

## Proposed architecture

Separate agent representation, definition verification and registration of tool limits from the broker's session model into an **Agent Authority** sitting next to the platform's central OAuth authorization server. The goal is to make agent representation and tool limits independent of three deployment choices: which runtime executes the agent, where its definition is stored and which system issues its workload credentials.

```mermaid
flowchart TD
    M[Mecatl harness] --> B[Mecatl broker]
    subgraph Platform[Platform authorization]
        O[Central OAuth authorization server]
        I[Agent Authority]
        O -->|Check representation and tool limits at exchange| I
    end
    B -->|Register agent instance| I
    B -->|Exchange user grant and agent credential| O
    S[Independent sandbox] -->|Present a platform credential| G[Trusted gateway]
    G -->|Get current assignment and registered limits| I
    H[Hosted agent platform] -->|Signed Workload Authorization Grant - WAG| A[Receiving OAuth authorization server]
    A -.->|Resolve enrolled principal| E[Organizational directory]
    A -->|Access token for the workload| H
    I -.->|Read org bindings and status| E
    I -.->|Load a definition when required| D[Definition source adapter: filesystem, directory or registry]
```

Milestone 1 separates these checks behind Go interfaces embedded inside the Mecatl broker first. SEP later consumes the same Go module as a [separate service](service.md) alongside the central authorization server. The Authority matches authenticated workloads to approved assignments and records maximum MCP tool permissions at registration. The authorization server uses those facts when deciding whether to issue a grant, while standalone Mecatl embeds the Authority in the broker. The Authority is not a general-purpose IdP or OAuth issuer and does not replace an organizational directory.

- **Mecatl:** The broker obtains verified assignments and registered limits from the Authority (embedded in standalone deployments), while retaining session and parent checks, run restrictions, user grants, per-call authorization, revocation and audit.
- **Independent sandbox:** A trusted gateway verifies the platform credential and checks the workload's current assignment and tool ceiling through the Authority. This path requires no Mecatl session and cannot substitute for a required broker check.
- **Hosted agent (boundary case):** The receiving OAuth server verifies the grant and resolves `(issuer, subject)` against the organizational directory or local enrollment. No Agent Authority lookup or Mecatl session is required unless a policy demands definition admission or workload representation.

## Benefits

**SEP:**
- Keeps definition parsing, provenance checks and workload-assignment state out of the central authorization server while Directory stays the source of truth for organizational principals and suspension.
- Fills the per-instance gap Directory does not own: durable registrations, pinned definition revisions, registered MCP tool ceilings and cross-replica retirement across Atrium and non-Mecatl runtimes without imposing Mecatl sessions.

**External issuers (SPIRE, Substrate, Anthropic WAG, AgentCore):**
- Reuses existing workload credentials (such as SPIRE JWT-SVIDs and Substrate actor JWTs) directly or through a trusted verifier without forwarding credentials or introducing another issuer, adding shared retirement and registered MCP ceilings.
- Stays off the path where an OAuth server and directory already suffice (such as Anthropic WAG), and never strengthens weak evidence: it cannot supply execution attribution, proof of key possession or missing agent claims (as with inline Claude agents or shared-client AgentCore tokens).

**Mecatl (standalone OSS and Atrium):**
- Separates workload representation, definition admission and registered MCP tool ceilings from session, parent and user-grant state, keeping the broker smaller as it is extracted from `mecak8s`.
- Embeds in standalone Mecatl with local assignments and an approved filesystem root (no SEP dependency or extra service), while Atrium uses the same Go module with Directory or registry definitions without changing broker logic.

**Standalone service (without SEP):**
- Lets multiple runtimes or MCP gateways share workload assignments, retirement and definition-derived MCP ceilings over one lightweight service without deploying SEP Directory or a central authorization server.
- Pays off when sharing assignments across verifiers or isolating Authority state from a runtime process; a single standalone Mecatl install should embed the module, and a single gateway can track assignments locally.

## Agent Authority capabilities

| Capability | Responsibility | Architectural benefit |
|---|---|---|
| [Instance registration](registration-and-lifecycle.md) | Record which workload may represent each instance and which authentication path it requires. | Support agents hosted by a shared runtime as well as independently authenticated agents. |
| [Agent identity resolution and lifecycle](identity-model.md) | Resolve the tenant's exact trusted source and subject to a persistent agent principal via a configured directory or local binding. | Manage suspension and audit independently of individual executions without duplicating the directory. |
| [Agent definitions and registered limits](agent-definitions.md) | Verify approved definitions and record maximum tool permissions at registration. | Enforce consistent agent restrictions across runtimes and definition sources. |
| [Workload authentication and agent representation](credentials.md) | Verify credentials directly or accept evidence from a trusted verifier. Check the workload's current assignment. | Reuse existing authentication without forwarding credentials or introducing a new issuer. |

## Design guide

- **[Architecture](architecture.md), [service contract](service.md) and [broker extraction](broker-extraction.md).** The Authority verifies agent representation and tool ceilings. The broker decides whether a specific call can use a session's grant. These components can share a process, but separating their code alone does not isolate signing keys or refresh tokens.
- **[Identity model](identity-model.md) and [registration lifecycle](registration-and-lifecycle.md).** An agent principal can have several running instances. Retiring one instance ends its workload assignment without deleting the principal. Suspending the principal affects all its instances.
- **[Agent definitions](agent-definitions.md).** When a definition is required, registration pins its approved revision to the instance. Publishing a new revision cannot expand a running instance's permissions. Administrative policy can narrow them.
- **[Workload authentication and agent representation](credentials.md).** The Authority can rely on a trusted gateway without receiving the original credential. Confirming representation does not prove which child acted or whether a user delegated access.
- **[Deployment cases](deployments/acceptance.md).** Compare how a [shared harness](deployments/mecatl.md), an [independent sandbox](deployments/substrate.md) and a [hosted platform](deployments/claude.md) identify agents. The cases specify which requests must fail when an assignment changes or the available evidence cannot identify an execution.
