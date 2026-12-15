# Deployment acceptance cases

Acme's Payments Reviewer may read PR 42 with the appropriate authorization but must not merge it, even when Alice can. These eight cases test the [Agent Authority design](../architecture.md). They are not results from live deployments.

## First-release foundation

Cases 1–3 exercise the same [represented-agent path](mecatl.md). The first release generalizes that path without requiring all three storage adapters. The broker authenticates the harness and verifies the session and parent; the Agent Authority (embedded in standalone Mecatl, alongside the central AS in Atrium) verifies representation and admits the definition. The verifier still relies on the harness to identify which child acted.

| Case | What establishes the binding? | What must fail? |
|---|---|---|
| 1. Standalone Mecatl | Without SEP, the operator approves a filesystem root and workload assignment. The embedded Authority pins the verified snapshot and tool limits to the instance. The broker permits `read` with Alice's delegation and denies `merge` without calling Directory. | Identical content under an unapproved root, a symlink/path escape, an unassigned workload under an approved root, or an in-place file edit (including preserving `mtime`) must not establish admission or widen a running instance's ceiling. |
| 2. Atrium with Directory | A trusted reviewer record identifies the principal (`ap_456`). The Authority separately admits the definition stored in or referenced by the Directory record and applies team policy (`read` for Payments, `read` and `comment` for Infrastructure). | Payments must be denied `comment` while Infrastructure can comment. Missing, tampered or unapproved definitions, unauthorized workloads and unreachable/stale Directory status must fail closed (even while PAS keeps serving human connector config during a Directory outage). Suspending Payments must fail within the withdrawal window while Infrastructure keeps working. |
| 3. Atrium with a registry | The reviewer assignment identifies the principal. The registry supplies the pinned `code-reviewer@v3` revision and provenance. | A lookup supplying only the shared template ID or display name must fail as ambiguous. Tampered digests, substituted registries or untrusted publishers must fail admission. Publishing v4 cannot upgrade a running v3 instance (including across renewal) and registering a new v4 instance must fail until approved for Payments. |

### Instance isolation

- **Suspension:** Run two active instances under `ap_456` (`ag_123`, `ag_789`) and one under `ap_987`. Suspend `ap_456`. After the withdrawal deadline, reject fresh registrations, renewals, unexpired actor credentials or stale Authority-signed status assertions at the broker or PAS, and previously issued gateway access tokens for both `ap_456` instances. Fail closed if Authority status is unavailable or stale past the freshness bound. Keep `ap_987` working (call, renewal and registration) as a control, and verify unsuspending `ap_456` cannot revive a previously retired instance.
- **Parent restrictions:** Register a `comment`-capable child under a read-only parent and verify the broker permits `read` and refuses `comment`. Then have that child omit its parent, present a non-root-eligible definition as root, or swap to a broader parent from another session (including on replacement-session re-registration); each attempt must fail.
- **Revision change:** While v3 (read-only) and v4 (`read` and `comment`) coexist under `ap_456`, verify re-registering or renewing the v3 instance with v4 fails in place and v3 remains read-only. Then retire v3 (leaving only v4 active): the unexpired v3 credential must fail all operations (including `read` and renewal, never resolving to v4), and v3's user delegation must not apply to v4.
- **Sibling dispatch:** Give two siblings the same principal and definition while restricting one sibling via a read-only parent or run limit. Verify the broker refuses the restricted sibling's `comment`. In a separate gateway test with identical tool and arguments, require `V`'s `act` claim to carry both `ap_456` and the distinct verified `instance_id` (parsed by `toolhive-core`, preserved by `sep-auth`—never `ap_456` alone or a shared broker `ActorID`), pair one sibling's authenticated identity with the other's authorization decision, and reject instance, tool or argument-hash mismatches before dispatch. A fresh matching request must succeed once and fail on replay across gateway replicas.

## Runtime-independence validation

### 4. Pi inside Substrate

Run [Pi in a dedicated actor](substrate.md) without a Mecatl broker process, storage, keys or callbacks. Verify the gateway-injected bearer actor JWT's signature, issuer, audience, times and actor class (rejecting worker-for-actor tokens signed by the same cluster keys). Match its subject and UID to the current assignment. Use the admitted definition and administrative limits to permit `read` and deny `merge`. The JWT identifies the actor, not a particular process inside it.

Retire the actor. After the withdrawal window, reject its still-unexpired JWT. Reject a same-name replacement until its new UID is approved, and verify that *after* the new UID is approved, a cached gateway JWT still carrying the retired old UID for that same `sub` is still rejected. Fail closed if the Authority is unavailable or origin-signed `verified_at` is stale. Verify cryptographic path separation: an Atrium credential for broker-mediated access must fail verification on this direct path even if misconfigured routing forwards it.

### 5. Migrate from Atrium to Substrate

Keep Payments principal `ap_456` and `code-reviewer@v3`. Change the assignment, instance ID and credentials. Before enabling `ag_789`, verify against canonical server IDs and the operator- or gateway-owned tool catalog that Substrate's mappings preserve the read-only ceiling (a mis-mapped or runtime-supplied tool widening `read` must block activation/dispatch).

```mermaid
sequenceDiagram
    participant A as Atrium ag_123
    participant AA as Authority / Central AS
    participant G as Gateway
    participant O as Acme operator
    participant S as Substrate ag_789
    A->>AA: Exchange for PR 42 read (Alice delegation)
    AA-->>A: Gateway token T1 (used) and T2 (TTL > withdrawal window, held unused)
    A->>G: Read PR 42 with T1
    G-->>A: Allow
    O->>AA: Retire ag_123 and stop renewal
    Note over A,G: Wait for the agreed withdrawal window
    A->>AA: Present unexpired ag_123 credential or re-register
    AA-->>A: Deny retired assignment (even if broker session is open)
    A->>G: Present unused unexpired token T2
    G-->>A: Deny retired instance (revocation/status check)
    O->>AA: Verify canonical tool mappings and activate ag_789 for ap_456
    S->>AA: Present Alice's old Atrium session-scoped handle
    AA-->>S: Deny handle bound to Atrium broker and ag_123
    S->>G: Read PR 42 with fresh non-Mecatl delegation for ag_789
    G-->>S: Allow
    A->>G: Re-present ag_123 while ag_789 cache entry is hot
    G-->>A: Deny (tenant + instance ID cache key)
    S->>G: Request merge
    G-->>S: Deny
```

Issue `T2` against cached approval with one second left before the earliest authoritative evidence deadline. Fail over to another replica. Even a five-second token would extend the window: require expiry by the original deadline or a gateway status or revocation check that rejects `T2` by then. Verify origin-signed `verified_at` timestamps (carrying Directory's observation timestamp in SEP) so multi-hop caches cannot compound past the withdrawal window, and verify cross-path rejection in both directions (`ag_123`'s broker credential on the direct path and `ag_789`'s actor JWT on the broker path). Audit records for both allowed and denied calls must connect both instances to `ap_456` while preserving which instance ID and authentication path acted.

## Service isolation and recovery

These cases test the multi-replica [Agent Authority service](../service.md) contract:

- **Tenant isolation:** Use overlapping workload names in two tenants. Warm the first tenant's cache, then check the second tenant's assignment. Refuse cross-tenant reads and changes without disclosing records. Verify that a gateway allowed to resolve cannot register or retire instances.
- **Lost responses:** Retry a registration on another replica. Expect one instance, reject a changed workload or revision under the same request ID, then retire twice. Restart and retry the original request. The instance must stay retired.
- **Session closure:** Close the session during child registration. Even if registration succeeds in the Authority, the broker must refuse exchange and synchronously revoke the session-scoped handle at PAS so replaying the closed session's handle with an Authority-signed status assertion fails at PAS (with no `PAS -> Broker` callback), and direct workload verification must also fail for that child.
- **Withdrawal:** Retire through one replica while another serves cached status. Disconnect the service. By the deadline, refuse new grants and check both enforcement paths: short-lived tokens have expired and a longer-lived token fails the gateway's status check.

## Authentication boundaries

- **Trusted verifier:** Confirm the same assignment through direct verification and a gateway authorized for that tenant and source, using credentials intended for each verifier. Reject caller-supplied identity headers and reports outside the gateway's trust scope. Neither path may skip a required broker check or claim proof of key possession from a bearer credential.
- **SPIRE issuance:** With the [Mecatl broker adapter](mecatl.md#who-holds-the-actor-credential), request two registered identities of the same reference type through the Payments broker. SPIRE must issue the Payments credential and independently refuse the other tenant's credential. If the broker can change those entitlements, the test demonstrates separate key custody only.

## External boundary cases

These cases test where external issuers, remote executors or organizational directories define the outer boundary of what the Agent Authority can verify.

### 6. kagent with a remote executor

Unlike Pi inside the actor, [kagent delegates work to the actor](substrate.md). The actor JWT identifies only the shared executor. Send two jobs (A and B) from different initiators through the same executor. Matching a caller-supplied job reference against a dispatch record is not enough because an untrusted job can present a sibling's job reference under the same executor JWT.

Require a trusted dispatcher to record the dispatch and mint an unguessable per-job proof token bound to the tenant, initiator, intended executor incarnation, permitted operation or ceiling, and short expiry/single-use—with executor-side job isolation preventing Job B from reading Job A's token. Verify: (a) Job A with matching executor JWT, proof token and operation succeeds; (b) Job B swapping Job A's reference fails; (c) Job A calling an unbound operation (such as `merge`) fails; (d) replaying the proof token after expiry/use or under a replaced executor UID fails. If the executor cannot isolate jobs and bind per-job proof, treat multi-initiator attribution as out of scope, refuse any decision requiring initiator identity and record only the executor in audit logs.

### 7. Hosted Claude Managed Agents (Directory boundary case)

Each receiving OAuth authorization server (AS) verifies [Anthropic's incoming workload authorization grant](claude.md) for its own audience and resolves the enrolled issuer and subject in Directory. Reject unenrolled issuers, replay and wrong-audience grants, as well as any request requiring user delegation or execution-/inline-agent-specific permissions. The grant distinguishes neither an inline agent from its session agent nor separate executions, and supplies no user delegation.

For the [shared Directory lookup trial](claude.md#trial-suspend-one-claude-agent-across-two-authorization-servers), suspend one binding once. Both servers must refuse fresh grants within the withdrawal window while another reviewer retains access (checking already-issued access tokens separately if they can outlive the window), and during a Directory outage PAS must fail closed for Claude bindings once stale past that window rather than reusing the human connector outage cache. Compare with two independent local edits. If Directory and the servers already enforce that decision, this case needs no additional issuer or Agent Authority.

### 8. AgentCore with SEP

AWS documents an opaque [workload access token](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/get-workload-access-token.html) for AgentCore services. [`GetResourceOauth2Token`](https://docs.aws.amazon.com/bedrock-agentcore/latest/APIReference/API_GetResourceOauth2Token.html) in `USER_FEDERATION` (3LO) mode returns a different OAuth token. The proposed flow below tests what SEP can verify from that second token.

```mermaid
sequenceDiagram
    participant A as AgentCore runtime
    participant I as AgentCore Identity
    participant S as SEP authorization server
    participant G as SEP gateway
    A->>I: Request resource token using workload access token
    I->>S: Obtain delegated access with Alice's authorization
    S-->>I: Resource access token
    I-->>A: Resource access token
    A->>G: Request PR read with resource token
    G->>G: Verify user and look for distinct agent evidence
```

Use two AgentCore workload identities (`A` and `B`) with the same user (`Alice`), shared OAuth client, scopes and resource. Compare verified claims or introspection results across multiple sessions for each identity. Different token strings or per-grant claims (such as `jti`) do not establish different agents, and a local directory mapping cannot supply agent evidence missing from the exchange. Without an issuer-verified claim stable across sessions that distinguishes `A` from `B` (expected with a shared OAuth client; see [external OAuth checks](../architecture.md#which-checks-does-a-request-require)), SEP must refuse requests requiring agent attribution rather than falling back to Alice-only access. If a separate configuration supplies a distinct, issuer-verified agent binding (such as per-agent OAuth clients with exclusive SEP enrollment and AWS isolation preventing `A` from using `B`'s credential provider), verify cross-session stability, refuse `merge` under the reviewer's ceiling, suspend `A`, and verify that `A` fails within the withdrawal window while `B` retains `read` access.
