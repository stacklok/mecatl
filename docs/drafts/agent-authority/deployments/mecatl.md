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

1. The harness reports A as the acting child. The broker checks the live session, run owner, its session-scoped delegated handle and the exact GitHub server and `read` tool against A's effective ceiling, and obtains or refreshes a short-lived Authority-signed status assertion.
2. The authenticated broker sends its client-bound session handle, the Authority-signed status assertion and the exact call to the Platform Authorization Server (PAS). PAS verifies the broker, the unrevoked session handle, the Authority's signature, `auth_mode`, `verified_at` freshness and registered limits offline via JWKS—with zero `PAS -> Broker` or `PAS -> Authority` callbacks. If the session closed (including mid-registration), the broker refuses exchange and revokes the session handle at PAS so exchange fails even while `ag_123` remains active in the Authority.
3. PAS issues the [single-call gateway token](../../agent-identity/mcp-authorization.md#authorization-credentials-and-dispatch) (`V`) directly—clamped to the earliest authoritative deadline and carrying Alice, `ap_456` and verified `ag_123` (`id-jag` redemption stays only for external gateways behind another authorization server). The broker gives the MCP client `V`, never its session-scoped handle; Alice's upstream SaaS credentials never leave PAS.
4. The gateway verifies `V` (`toolhive-core` / `sep-auth`), checks `access(Alice) ∩ DirectConnectorGrant(ap_456)` and matches the verified instance (`ag_123`), server, tool, argument hash and operation ID before dispatch. It rejects replay and a substitution of PR 43 for PR 42.

## Who holds the actor credential?

In the isolated-broker target design, a protected broker can sign locally or obtain a JWT-SVID through the proposed [SPIFFE Broker API](https://github.com/spiffe/spiffe/pull/340). The broker derives the workload reference from the verified registration rather than accepting a caller-selected SPIFFE ID. SPIRE needs a resolver for that reference. The broker verifies the returned subject and audience, keeps the credential out of the harness and presents it only to the central authorization server (or configured actor verifier). *(Today's in-process `identitybroker/agents.go` still returns `Registration.Credential` to `mecak8s`; keeping the actor credential out of the harness requires process isolation.)*

The issuer rechecks eligibility on renewal. For key-bound credentials, require proof of possession and verify continuity and possession of a replacement key on rotation. Replacing the workload requires [new registration](../registration-and-lifecycle.md#when-is-a-new-instance-required), not key rotation.

## Pressure test

If the harness can represent both A and B, it can report A while B runs. The broker can record “the harness reported A and the registration matched.” It cannot independently verify [which child ran](../../agent-identity/threat-model.md#what-mecak8s-reports).

## Standalone Mecatl vs. Atrium

In standalone Mecatl (and Milestone 1 Atrium), the Agent Authority runs embedded inside the broker with local assignments and an approved filesystem root (or Directory/registry definitions in Atrium), requiring no extra service. When SEP needs shared cross-runtime state, the same Go module runs either inside Enterprise Manager alongside Directory or as a standalone service (see [hosting options](../broker-extraction.md#hosting-options)), enforcing fail-closed agent status past the withdrawal window even while PAS keeps serving human connector config during a Directory outage. Both deployments still rely on the harness for child attribution.
