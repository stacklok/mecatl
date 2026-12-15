# Mecatl and Atrium

In the [Mecatl design](../../agent-identity/agent-definitions.md#registering-instances), one `mecak8s` workload hosts several children. Acme wants to recognize child A as an instance of its payments reviewer.

## Registration and identity flow

Standalone Mecatl loads a local definition. Atrium loads definitions from SEP Directory or an agent registry. In either case, Acme must separately decide which harness and definition revisions may represent the reviewer. Publishing a definition does not grant that right.

```mermaid
sequenceDiagram
    participant H as mecak8s
    participant B as Broker
    participant A as Agent Authority
    participant D as Definition source
    H->>H: Persist child A's session incarnation
    H->>B: Authenticate workload and register A with parent and definition revision
    B->>B: Check session ownership and registered parent
    B->>A: Check harness assignment and admit definition revision
    A->>D: Resolve snapshot and provenance
    D-->>A: Snapshot and provenance
    A->>A: Verify approval, pin revision and compute registered maximum
    A-->>B: Return instance ID ag_123 and registered maximum
    B-->>H: Confirm A's registration
```

After registration, the broker pins the intersection of A's registered maximum and its parent's effective ceiling for this incarnation. The parent must be registered, unrevoked and in the same session. Renewal cannot widen that intersection. If the parent allows only `read`, the broker rejects `comment` before exchange even if A's definition allows it.

## Reading PR 42 for Alice

Registration alone does not delegate Alice's access. In the proposed Atrium flow:

1. The harness reports A as the acting child. The broker checks the live session, run owner, Alice's grant and the exact GitHub server and `read` tool against A's effective ceiling and current restrictions.
2. The central authorization server checks the live actor and grant owner with the broker and resolves A's current assignment and limits through the [Agent Authority service](../service.md). If the session closed during registration, the exchange fails even if `ag_123` remains active.
3. The broker redeems the resulting ID-JAG for a [single-call gateway token](../../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch) identifying Alice and `ag_123`. It gives the MCP client that token, not Alice's refresh grant.
4. The gateway checks Alice's connection and matches the instance, server, tool, argument hash and operation ID before dispatch. It rejects replay and a substitution of PR 43 for PR 42.

## Who holds the actor credential?

In the isolated-broker target design, a protected broker can sign locally or obtain a JWT-SVID through the proposed [SPIFFE Broker API](https://github.com/spiffe/spiffe/pull/340). The broker derives the workload reference from the verified registration rather than accepting a caller-selected SPIFFE ID. SPIRE needs a resolver for that reference. The broker verifies the returned subject and audience, keeps the credential out of the harness and presents it only to the central authorization server (or configured actor verifier). *(Today's in-process `internal/identitybroker/agents.go` still returns `Registration.Credential` to `mecak8s`; keeping the actor credential out of the harness requires process isolation.)*

The issuer rechecks eligibility on renewal. For key-bound credentials, require proof of possession and verify continuity and possession of a replacement key on rotation. Replacing the workload requires [new registration](../registration-and-lifecycle.md#when-is-a-new-instance-required), not key rotation.

## Pressure test

If the harness can represent both A and B, it can report A while B runs. The broker can record “the harness reported A and the registration matched.” It cannot independently verify [which child ran](../../agent-identity/threat-model.md#what-mecak8s-reports).

## Standalone Mecatl vs. Atrium

In standalone Mecatl, the Agent Authority runs embedded inside the broker with local assignments and an approved filesystem root, requiring neither SEP Directory nor a central authorization server. In Atrium, the Agent Authority sits alongside the central authorization server and reads principal bindings and suspension status from SEP Directory so Acme can govern representation across runtimes. Both deployments still rely on the harness for child attribution.
