# Extracting the Agent Authority from Mecatl

Standalone Mecatl embeds the Agent Authority. SEP consumes it as a separate service. Both use the same Go module and the same registration, resolution and retirement rules. Neither requires moving the Mecatl broker into the service or creating a new credential issuer.

## Target boundary

The diagram shows standalone Mecatl. Separate the Authority from session state inside the broker first. Verifying workload evidence need not depend on Mecatl sessions. Registering a Mecatl child still requires a live session, the correct workload and a valid parent. The authorization server's actor check must match the registration to the grant owner.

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
        M -->|Resolve limits| C
        C -->|Active instance and registered maximum| M
    end
    H -->|Request under a session| M
    AS[Central authorization server] -->|Verify live session, actor and signed status| M
    M -->|Request ID-JAG after checks| AS
    M -->|Redeem ID-JAG| T[Gateway authorization server]
    M -->|Gateway token, use-before deadline and attempt ID| X[MCP client]
    X -->|Dispatch| G[Gateway]
    X -->|Report outcome| M
```

The broker retains grant custody, revocation and decision records. The authorization server binds the user and issues delegated grants. Keeping registration, resolution and retirement behind a clean Authority boundary inside the extracted broker lets Milestone 1 preserve the current behavior while preparing the exact module that can run [standalone](architecture.md#standalone-and-oss-deployment) or as a [SEP service](service.md) alongside the central authorization server. Neither a valid actor credential nor a successful exchange replaces the broker's per-call checks.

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
- Replacing the authorization server must preserve access to the broker's live actor check. Close the session while the workload assignment remains active and the instance credential is still signed and unexpired. The broker must reject that credential for the closed session. The authorization server must refuse issuance even if the Authority still verifies the assignment.
- Keep fixture success and production refusal distinct, and close the current embedded-broker shortcuts before production extraction:
  - Replace unverified workload authentication, ephemeral keys and in-memory state ([boundary.go](../../../internal/identitybroker/boundary.go), [identitybroker.go](../../../internal/app/identitybroker.go)).
  - Replace the process-wide actor identity with per-instance subjects and enforce immutable definition pinning across re-registrations ([agents.go](../../../internal/identitybroker/agents.go)).
  - Wire definition loading, full call-authorization checks (run, owner, tool route and registered limits) and operation-bound gateway tokens ([authorize.go](../../../internal/identitybroker/authorize.go)), and decouple instance registrations from the session store ([sessions.go](../../../internal/identitybroker/sessions.go)) while ensuring a session closing mid-registration still prevents child use.

## Second milestone: demonstrate runtime independence

The Mecatl broker consumes the [Agent Authority](architecture.md), not the reverse. The Authority matches authenticated workloads to approved assignments, verifies definitions and supplies registered tool limits. The broker checks each tool against those limits and checks Mecatl session ownership, parent and run restrictions and retains user grants. Passing the broker conformance suite proves neither that another runtime can use the Authority nor that it needs a new issuer.

Demonstrate the boundary with a non-Mecatl consumer such as [Pi on Substrate](deployments/substrate.md). Without opening a Mecatl session or inventing a parent, run or user grant:

1. Verify the platform credential and match the workload UID to the approved Payments assignment. Admit the pinned registry definition without reissuing an already sufficient credential.
2. Verify that the agent ceiling permits the registered read tool and denies merge. The enforcement point must still apply its other access checks.
3. Retire the assignment. Reject the old UID within the withdrawal bound and a same-name replacement until separately approved.

As a cross-check, try the same direct path with an Atrium assignment that requires broker verification. Verify cryptographic path separation: if the broker check is missing or a broker-mediated credential is presented directly, deny even when both assignments name the same agent principal.

## Extraction plan

1. **Separate responsibilities inside Mecatl.** Keep session and parent checks in the broker. Make registration, resolution and retirement independent of Mecatl session state. A child registration is unusable until the broker confirms its live session and parent binding.
2. **Publish an embeddable Go module.** Standalone Mecatl imports the module without SEP dependencies. Run the same lifecycle and tenant isolation tests against the embedded module and the service. Sharing code does not share registration state.
3. **Deploy a separate service for SEP.** Expose the module's operations through a versioned API. The service owns durable instance registrations across replicas. Directory remains authoritative for principal mappings and suspension. The broker retains user grants and live session checks.

The [Agent Authority service](service.md) defines caller permissions, retry behavior and the withdrawal deadline across replicas.

## What can SEP share?

In the SEP deployment, Directory owns tenant agent sources and principal bindings. A template can map to one principal only when all uses share grants and suspension. Placing a template version in a project does not identify a running instance. Enforcing different permissions for siblings requires verified instance evidence at dispatch, not just a SPIFFE ID in an audit record.

The Platform Authorization Server could handle sign-in, user binding and ID-JAG issuance for Atrium. The broker still checks the instance, session and authority for each call. Before substituting the Platform Authorization Server, verify that it accepts the broker's refresh token as the subject token and the instance JWT as the actor token, distinguishes the target authorization server audience from the gateway resource, and preserves the operation binding. It must authenticate to the tenant's live broker verifier and refuse issuance if verification is unavailable.

Require the [sibling dispatch case](deployments/acceptance.md#instance-isolation) to pass before claiming gateway isolation. The [broker's verified actor](../../../internal/identitybroker/agents.go) currently derives `ActorID` from the broker-wide agent ID, not the credential's instance subject. A shared actor value alone cannot distinguish the siblings.

Share issuer metadata, not blanket trust. Accepting an issuer for exchange-client authentication must not authorize it to name agents or issue incoming workload grants. Hosted Claude tests this boundary: the receiving server can validate Anthropic's grant without creating a Mecatl session or issuing a second grant.
