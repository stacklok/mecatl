# Credentials and lifecycle

*This chapter describes the intended architecture, not current implementation status.*

An agent instance can participate in multiple runs. Its agent-instance SVID identifies it to the broker; presenting that SVID does not by itself authorize an MCP tool call. The harness manages run execution. On every call the broker checks the workload, the session, the acting instance, the run and its owner, and the route. Once the [authority work](implementation.md#order-of-work) is in place, it also checks the acting instance's effective server/tool ceiling, its definition ceiling narrowed by its parent's, with Cedar. User, resource, argument, and dynamic delegation policies are deferred. Renewing the agent-instance SVID does not itself extend or widen permission to call tools.

The human enters the flow once, when Alice signs in through AS-1. AS-1 runs that sign-in itself, so every later statement about the human traces back to a login AS-1 witnessed, not to a report from the harness.

## What the user sees

- **Sign in** once per login session, through AS-1 to the company IdP; usually silent with single sign-on.
- **Connect a provider** once, through the existing `mcp_authorization_pending` path. In external mode, the same path first shows the gateway's "Allow Mecatl" step. In embedded mode, a user who has never signed in at the gateway first opens its [connect link](#pauses-and-restart). *Not yet enforced: until #2592, a gateway call ends instead with the `connection_required` tool error carrying the connect link, and the user retries after connecting.*
- **Everyday use** needs nothing more until the broker refresh token's hard expiry or a revocation. Scheduled runs draw on their own [authority](#scheduled-runs).
- **Sign out** ends one client's tokens; **sign out everywhere** stops every agent and schedule acting for the user. See [sign-out and revocation](#sign-out-and-revocation).

## Credential roles

| Credential | What it establishes | Issuer → holder → verifier | Custody |
| --- | --- | --- | --- |
| **AS-1 access token** | Alice's identity for requests to the Mecatl API. | AS-1 → Alice's client (TUI or Studio) → mecak8s. Passed to the broker once, at session open. | Not stored by the server side. |
| **Client refresh token** | The client's ability to renew its own AS-1 access token. | AS-1 → client only. | TUI keyring or Studio sealed cookie; never leaves the client. |
| **Workload credential** | Which Mecatl service contacts the broker and agent-instance issuer. | Platform → mecak8s → broker and agent-instance issuer. It identifies neither Alice nor an agent instance. | Projected ServiceAccount token or a configured SPIRE identity. |
| **Agent-instance JWT-SVID** (the agent-instance SVID) | Which registered agent instance is acting. It can span multiple runs. | Agent-instance issuer → harness → broker, which forwards it to AS-1 as `actor_token`. | Harness, outside model context. Renewal keeps the registered identity and widens nothing. |
| **Broker refresh token** | Alice's delegated authority for one broker session, usable without her present. | AS-1 → broker → AS-1. Bound to client `mecatl` and the user. Accepted only as the subject of an ID-JAG exchange. | Broker, in shared session storage with the session's owner and the grant's expiry. Does not rotate. |
| **Schedule grant** | Alice's delegated authority for one schedule, until its horizon. | AS-1 → broker → AS-1. Bound to client `mecatl` and the user. Accepted only to open a scheduled run's session. | Broker, in shared storage under the schedule. |
| **Broker client credential** | That the caller at AS-1 and AS-2 is the broker, OAuth client `mecatl`. | Broker's private key; each request carries a short-lived `private_key_jwt` assertion verified by AS-1 and AS-2. | KMS or HSM where available; public key registered at each server as a configured key set (not `jwks_uri`), again on rotation. |
| **ID-JAG** | Alice, the acting agent, and the one call the ID-JAG authorizes (its `authorization_details` entry), for redemption at AS-2. | AS-1 → broker → AS-2. Short-lived; the broker uses each once. | Broker, from issuance to redemption. |
| **AS-2 access token (`V`)** | AS-2's native Alice, the acting agent, and client `mecatl`, for the vMCP resource. | AS-2 → broker → mecak8s's MCP client → vMCP. Bound to one call: the entry AS-1 signed into the ID-JAG, which AS-2 copied. Accepted for that call only. Single use: the vMCP records the token's `jti` and refuses a second `tools/call` with it. | Not cached. mecak8s holds each `V` only while it sends the one call it is bound to. |
| **Provider credential** | Access to Alice's GitHub account. | GitHub → gateway credential store → GitHub. | Gateway credential store, keyed by (gateway, user, provider); never leaves the gateway. |
| **Signing keys** | Authority to issue credentials. | AS-1, AS-2, and the agent-instance issuer each keep their own key. | Separate keys are not process isolation when components share a process. |

Two pieces of state matter as much as the credentials: broker session `A42`, whose reference grants nothing on its own, and, in external mode, the consent link at AS-2, which the gateway UI or Mecatl can revoke. The custody column does not select a persistence implementation or a process-isolation boundary. Keep credential values out of model context, tool arguments, results, transcripts, logs, environment variables, audit records, diagnostics, and errors. Hiding a credential from the model does not protect it from a compromised process that holds it. This protected MCP path does not relocate other harness credentials, such as those used to call an LLM provider.

### Example nomenclature

| Kind | Name | Meaning |
| --- | --- | --- |
| Identity | Company Alice `(https://login.example.com, alice-204)` | Alice at the company IdP. AS-1 represents her as subject `u-alice-91`; AS-2 as native user `usr-alice-7c1d`. |
| Identity | `mecatl` | The broker's OAuth client at AS-1 and AS-2. Not a user or an agent. |
| State | `hostS42`, `A42` | Host session ID, and prose alias for the broker session's opaque reference. Neither is a credential. |
| State | `main`, `reviewer`, `R41`, `R42`, `D42` | Registered agent instances, their runs, and the delegation from main to reviewer. |
| Reference | `op-list-prs-001`, `op-pr42-001` | Correlation IDs for two tool operations. They identify operations, not people, and authorize nothing. |
| Credential | `mainSVID`, `reviewerSVID` | Registered agent-instance credentials. |
| Credential | `RT-A42` | The broker refresh token for session `A42`. |
| State | Grant | AS-1's record of authority Alice delegated. The broker holds an opaque token for each: a broker refresh token or a schedule grant. AS-1 records the client, the user, which token type the grant can be exchanged for, its expiry, its parent if it has one, and whether it is revoked. It records no session, schedule, or owner; the broker does. |
| Credential | `J-main`, `J-reviewer` | ID-JAGs naming Alice and each acting agent. |
| Credential | `V-main`, `V-reviewer` | AS-2 access tokens naming native Alice and each acting agent. |

## Interactive execution

Alice owns harness session `hostS42`. She asks Mecatl to list pull requests in `acme/payments` and review PR 42. Main run `R41` calls `pull_request_list`. After the list returns, main delegates the review through `D42` to reviewer run `R42`, which calls `pull_request_read`. Tool names and arguments are illustrative. The reviewer uses definition `global/code-reviewer`; main both creates it and delegates the task to it, but creation and delegation remain separate facts. In the diagram, `main` and `reviewer` abbreviate the SPIFFE subjects in [example instance identities](#example-instance-identities).

The gateway in this example is external, at `https://gateway.example.com`. Embedded mode follows the same steps with AS-2 and vMCP inside the Mecatl deployment.

```mermaid
sequenceDiagram
    actor U as Alice (TUI / Studio)
    participant H as mecak8s
    box Broker
        participant L as Definition loader
        participant I as Agent-instance issuer
        participant B as Broker core
        participant A1 as AS-1
    end
    participant IdP as Company IdP
    box Gateway
        participant A2 as AS-2
        participant V as vMCP
    end
    participant G as GitHub

    Note over L,B: (0) Broker startup
    L->>L: Load global definitions from configured sources
    L->>B: Definition records, sources, revisions, root eligibility<br/>(ceilings with the authority work)

    Note over U,IdP: (1) Sign-in, once per login session
    U->>A1: Authorization code + PKCE<br/>(issuer from mecak8s protected-resource metadata)
    A1->>IdP: Redirect to company sign-in<br/>(AS-1 is an ordinary OIDC client there)
    IdP-->>A1: Alice authenticated
    A1-->>U: AS-1 access token (aud = Mecatl API) + client refresh token

    Note over U,A1: (2)(3) Session open, on the session's first request
    U->>H: PR review request + AS-1 access token
    H->>H: Validate token, check ownership of hostS42
    H->>B: OpenSession: workload credential + AS-1 access token<br/>+ owner of hostS42 (once)
    B->>B: sub_id = reported owner, A42 never closed, unowned or owned by the same user
    B->>A1: RFC 8693: subject_token = AS-1 access token<br/>requested_token_type = refresh_token<br/>authorization_details: exchange grant, issues id-jag<br/>(5) client mecatl, private_key_jwt
    A1->>A1: Sign-in token issued by AS-1 for the Mecatl API, active, jti not converted before
    A1-->>B: RT-A42 (bound to mecatl, Alice, hard expiry, no rotation)
    B->>B: Store RT-A42 and the owner under A42
    B-->>H: SessionSnapshot (BrokerSessionRef A42)

    rect rgb(245, 245, 245)
        Note over H,I: (4) Main bootstrap, before R41
        H->>I: registerInstance(main, definition reference, A42), workload credential
        I->>I: Definition loaded, no parent, so it must be root-eligible
        I-->>H: mainRef + canonical main subject
        H->>I: requestSVID(mainRef), workload credential
        I-->>H: mainSVID
    end

    Note over H,G: (6) Main call: pull_request_list
    H->>B: AuthorizeCall: workload credential, A42, run R41, run owner Alice,<br/>op-list-prs-001, server, tool, argument hash, agentJwtSvid = mainSVID
    B->>B: Check session, workload, actor, run owner = grant owner, a gateway routes the server<br/>(ceiling with the authority work)
    B->>A1: (7) RFC 8693: subject_token = RT-A42<br/>actor_token = mainSVID<br/>requested_token_type = id-jag, audience = AS-2<br/>(5) client mecatl, private_key_jwt<br/>authorization_details: this call (server, tool, argument hash, op-list-prs-001)
    A1->>A1: RT-A42 bound to mecatl, issues id-jag, not revoked or expired<br/>upstream IdP re-checked if due<br/>main's session owned by RT-A42's user, build act (iss = AS-1)<br/>call entry checked for shape, signed into id-jag
    A1-->>B: J-main
    B->>A2: (8) RFC 7523: assertion = J-main, client mecatl<br/>no authorization_details parameter
    A2->>A2: Map AS-1 subject to native user<br/>External mode: require consent link
    A2-->>B: V-main (sub usr-alice-7c1d, act main, aud vMCP, bound to this call)
    B->>B: (8a) V-main carries the entry sent in (7)
    B-->>H: V-main (decision recorded)
    H->>V: (9) tools/call pull_request_list + Bearer V-main
    V->>V: Validate V-main, call matches its binding, jti not used<br/>Load credential (gateway, usr-alice-7c1d, github)
    V->>G: List PRs with Alice's GitHub token
    G-->>V: Result
    V-->>H: Result
    H->>B: Report dispatch and outcome of op-list-prs-001

    rect rgb(245, 245, 245)
        Note over H,I: Reviewer bootstrap, after the list succeeds
        H->>H: Delegate review: D42 / R42
        H->>I: registerInstance(reviewer, definition reference global/code-reviewer,<br/>parentRef = mainRef, parent host session hostS42, A42), workload credential
        I-->>H: reviewerRef
        H->>B: ReportDelegation D42: A42, R41 to R42, run owner Alice
        Note over H,B: Delegation report
        B->>B: R41 in A42 and bound to main, reviewer registered to A42<br/>child run owner = parent run owner
        H->>I: requestSVID(reviewerRef), workload credential
        I-->>H: reviewerSVID
    end

    H->>B: AuthorizeCall: workload credential, A42, run R42 via D42, run owner Alice,<br/>op-pr42-001, server, tool, argument hash, agentJwtSvid = reviewerSVID
    Note over H,G: Same checks and exchanges with actor_token = reviewerSVID<br/>J-reviewer and V-reviewer: act = reviewer, V bound to op-pr42-001<br/>mecak8s sends the call with V-reviewer and reports the outcome
    H-->>U: Review outcome
```

The diagram follows the successful path. Other outcomes:

- **No provider credential.** vMCP finds no stored GitHub credential for Alice and answers with an MCP URL-mode elicitation carrying its connect link. mecak8s's MCP client returns it as the existing `mcp_authorization_pending` outcome; the TUI or Studio opens the link and rechecks, and the parked run resumes. The MCP client accepts that link only from AS-2's origin, so a backend cannot plant a connect link through its own elicitation response. A link from another origin is dropped, and the call ends as pending without the link. A listing for an unconnected server returns the sign-in tool instead, as the tool discovery paragraph in [MCP authorization](mcp-authorization.md) describes. A call of the sign-in tool answers with the tool outcome `sign_in_required`, carrying the provider's connect link, or `already_connected` once the gateway no longer offers that sign-in. When the gateway's link is not on AS-2's origin, Mecatl's own [connect link](#pauses-and-restart) stands in for it. This `sign_in_required` differs from the HTTP API error of the same name, which asks the client to sign in at AS-1 again.
- **A tool whose provider lapsed, after the list froze.** A call to a tool name that is no longer in the session's listing is refused by the vMCP with `tool_not_found` before dispatch, on either protocol version, when the call carries a call-bound token. A call without one gets the ordinary unknown-tool error. The refusal does not spend the call's token, and mecak8s records it as `tool_not_found`, not as sent. The vMCP does not answer such a call with a connect prompt. The call's result tells the model that refreshing the session's MCP tools shows what the gateway offers now. A refresh enrolls the session again and replaces its whole catalogue. A server whose provider Alice had not connected when the catalogue froze is enrolled as its sign-in tool from the start. Calling it gets the needs-authorization answer, carrying AS-2's connect link for that server's provider alone. After connecting, Alice refreshes the session's tools, and the server's real tools replace the sign-in tool. The same refusal covers a tool that disappears for any other reason, such as a configuration change.
  *Not yet enforced: Mecatl does not list a server again by itself; the user refreshes, until #3101. Where Mecatl shows a connect link, until #2592 it arrives as the `connection_required` tool error.*
- **No consent link (external mode).** AS-2 refuses to redeem the ID-JAG. The broker refuses the authorization with the same pending outcome, and the URL first leads through AS-2's "Allow Mecatl" step.
- **Denial or failure.** Any denial before dispatch prevents the provider call. Retrying requires authorization again.
- **Unknown outcome.** If dispatch may have happened but no completion was observed, the outcome is unknown and is not replayed automatically.

The broker decides and issues tokens; it never sends a tool call. mecak8s's MCP client sends each call and holds `V` only for that call. Every later tool call repeats the broker checks and gets its own `V`. The [failure matrix](#failure-matrix) lists the failures each step returns, and [lifetimes and renewal](#lifetimes-and-renewal) when each credential is replaced.

Each step below follows the same shape: what arrives, the checks in the order they run, what is issued, how each failure is reported and whether a retry can succeed, why the step exists, what it does not prove, and what is recorded. The tests for every step are in the [implementation companion](implementation.md#credential-verification), and what a compromised component can still do is in the [threat model](threat-model.md). Checks run in the listed order and stop at the first failure. Error responses never echo a token, an assertion, or a claim value from one. Token-endpoint errors follow RFC 6749 §5.2, RFC 8693 §2.2.2, RFC 7523 §3.1, and RFC 9396 §8; broker calls are gRPC and use gRPC status codes. Where one error code covers several causes, a reason code tells them apart; see [error reasons](#error-reasons).

### (0) Broker startup

This step runs once when the broker starts, before any request; it is a prerequisite, not part of a call.

**Input.** The operator's configuration names the definition sources for global definitions.

**Checks, at the definition loader:**

1. Each source is configured and reachable.
2. Each definition parses and passes the [definition checks](agent-definitions.md#definition-provenance).

**Output.** A record per definition, with its source, revision, and whether it may be a session's root; with the authority work, also its ceiling. Repository definitions are not loaded; mecak8s names them by reference at registration.

**Failures.** A definition that fails is not loaded and cannot be registered. The broker serves the definitions that loaded.

**Why.** An agent name is only a claim. Loading definitions inside the broker means a definition name in an audit record refers to a known source and revision, and mecak8s cannot supply fake content for a global definition.

**Does not prove.** Anything about repository definitions, which the broker accepts only as mecak8s reports.

**Evidence.** The loader records each load with source and revision ([audit](audit.md#auditevent-profile)).

### (1) AS-1 access token

AS-1 is Mecatl's login authorization server. mecak8s's protected-resource metadata names AS-1, and the TUI and Studio discover their issuer there. The metadata also carries `com.stacklok.mecatl.identity_broker_sign_in: true`. A client that sees it sends the Mecatl API audience as the RFC 8707 `resource` when it authorizes, exchanges the code, and refreshes, and it refreshes its access token before each session open ([step (3)](#3-session-open-and-the-broker-refresh-token)). A client that does not see it sends no `resource`, because some IdPs refuse it. AS-1 does not hold passwords: it redirects Alice to the company IdP as an ordinary OIDC client. The company IdP administrator registers one web application, AS-1, with AS-1's callback as redirect URI. The company IdP therefore sees only AS-1 as the application, and per-application IdP policies can no longer distinguish the TUI from Studio.

AS-1 asks the company IdP for a refresh token at sign-in, because the [upstream re-check](#upstream-re-check) needs one. How depends on the IdP: the `offline_access` scope, which OIDC Core §11 requires to be sent with `prompt=consent`; `access_type=offline` at Google; or IdP configuration that issues refresh tokens to the AS-1 application.

The client receives an access token for the Mecatl API and keeps its own refresh token: the TUI in the OS keyring, Studio in sealed server-side cookies.

**Input.** Each Mecatl API request carries `Authorization: Bearer <AS-1 access token>`. A fictional decoded access token:

```json
{"typ": "at+jwt", "alg": "ES256", "kid": "as1-key-1"}
{
  "iss": "https://broker.example.com/as",
  "sub": "u-alice-91",
  "sub_id": {"format": "iss_sub", "iss": "https://login.example.com", "sub": "alice-204"},
  "https://toolhive.dev/upstream_subject": {"iss": "https://login.example.com", "claim": "sub", "value": "alice-204"},
  "aud": "https://mecatl.example.com/api",
  "client_id": "mecatui",
  "iat": 1799999900,
  "exp": 1800000800,
  "jti": "at-alice-7731"
}
```

**Checks, at mecak8s** (RFC 9068 §4):

1. The header `typ` is `at+jwt` or `application/at+jwt`, and `alg` is on a fixed allowlist of asymmetric algorithms (RS, PS, and ES families) enforced by the token validator (toolhive-core `authn`), which excludes `none` and every symmetric algorithm.
2. `kid` selects a key from AS-1's configured JWKS, and the signature verifies. A token never chooses where keys come from.
3. `iss` is exactly AS-1's issuer.
4. `exp` has not passed and `iat` is not in the future, each allowing the configured clock skew.
5. `aud` contains the Mecatl API identifier.
6. `client_id` is the TUI's or Studio's.
7. `sub_id` is present with format `iss_sub`.
8. The company identity in `sub_id` owns `hostS42`.

**Output.** An authenticated request from owner `(https://login.example.com, alice-204)`.

**Failures.** Checks 1–7 return HTTP 401 with `WWW-Authenticate: Bearer error="invalid_token"` (RFC 6750 §3.1). The client refreshes its access token and retries once; a second failure is shown to the user. Check 8 returns 404 with the Mecatl API's `session_not_found` error body, the same response as for a session that does not exist, and is not retryable. A 403 would confirm that another user's session exists, so an ownership failure is deliberately indistinguishable from absence; for the same reason, deleting another user's session succeeds and deletes nothing.

**Why.** An `id_token` is not accepted here: its audience is the client, not the API. Session ownership is keyed by the company identity in `sub_id`, not by AS-1's own `(iss, sub)`, so existing owners keep matching without migration and the owner stays Alice's stable human identity. That holds only when the IdP gives the same issuer and subject across application registrations: an IdP with pairwise subjects per application (for example Microsoft Entra ID) gives AS-1 a different `sub`, so owners must be remapped.

**Does not prove.** That the caller is the TUI: both clients are public, so `client_id` names the client the token was issued to, not the one presenting it.

**Evidence.** mecak8s accepted request `req-pr42-001` from owner `(https://login.example.com, alice-204)`, authenticated by AS-1 as `u-alice-91`, for `hostS42`. This records API authentication and ownership only.

### (2) Workload credential

**Input.** Every call from mecak8s to the broker and the agent-instance issuer carries the workload credential, a projected ServiceAccount token, over TLS and outside model context:

```json
{
  "iss": "https://kubernetes.example.com",
  "sub": "system:serviceaccount:mecatl:mecak8s",
  "aud": ["https://broker.example.com"],
  "iat": 1799999900,
  "nbf": 1799999900,
  "exp": 1800003500,
  "kubernetes.io": {
    "namespace": "mecatl",
    "serviceaccount": {"name": "mecak8s", "uid": "sa-example-42"},
    "pod": {"name": "mecak8s-worker-7", "uid": "pod-example-7"}
  }
}
```

**Checks, at the broker and the agent-instance issuer,** offline against the cluster's keys:

1. The token carries the `kubernetes.io` `pod` claim, which only a projected, pod-bound token has. A legacy Secret-based token is rejected.
2. `alg` is on the allowlist, and the signature verifies against the cluster's JWKS. The JWKS is pinned in configuration or fetched by OIDC discovery from the configured issuer, never from a URL in the token.
3. `iss` is exactly the configured cluster issuer.
4. `aud` contains the broker's audience. A token with the Kubernetes API server's audience is rejected.
5. `nbf`, `iat`, and `exp` are current within the clock skew, and `exp - iat` does not exceed the configured maximum lifetime. Kubernetes accepts `expirationSeconds` down to 600.
6. `sub` is on the configured allowlist of ServiceAccounts that may contact the broker.

The `kubernetes.io` claims are recorded for audit and never decide anything.

**Output.** The authenticated workload `system:serviceaccount:mecatl:mecak8s`.

**Failures.** Checks 1–5 return `UNAUTHENTICATED`; check 6 returns `PERMISSION_DENIED`. Only an expired token is retryable: the kubelet rewrites the projected token before it expires, and mecak8s retries with the new file contents. Every other failure is a configuration fault.

**Why.** It identifies the mecak8s service, so the broker serves sessions only to the workload they are bound to. [SPIRE alternatives](#workload-authentication) replace this credential without changing its role.

**Does not prove.** That the presenter is that pod: it is a bearer token. Offline validation also does not notice a deleted pod before `exp`; short lifetimes bound that. Kubernetes TokenReview, called on each request, would notice it; it is not selected. The credential identifies neither Alice nor an agent instance.

**Evidence.** The broker and the agent-instance issuer record the authenticated ServiceAccount and pod with each decision they make.

### (3) Session open and the broker refresh token

At `OpenSession`, mecak8s passes Alice's current AS-1 access token to the broker once, with its workload credential and the owner it holds for `hostS42`. This replaces the harness reporting `human {issuer, subject}` as plain data: the broker now holds a token AS-1 signed for Alice's client, not mecak8s's statement about her. Clients refresh their access token before each new session open, so the token is fresh and not yet used to open a session. mecak8s passes a token only while `A42` holds no live refresh token, so later requests on an open session do not spend theirs. A gRPC stream's token is passed only before the stream's first response; a later open in that stream passes none. A request presents its access token at most once: its first open takes the token, whether or not it presents it, and mecak8s makes that open before the request changes anything. A create, fork, or clear opens the broker session before saving the new session, and closes that broker session by its broker session ID if the new session is not saved. A registration that fails after the save is retried when the run starts. If the broker session closes after an open converted the request's token, the broker revokes the refresh token it got and refuses the open with `session_closed`, which mecak8s answers as the client mapping below says: 503 while it still has the session, so the client refreshes its token before retrying, and 404 once the session is gone. A create, fork, or clear, whose session is not saved yet, fails as for a refused token instead. A close after an open that presented the request's token returned, before the root's registration, is answered the same way: the registration fails with `session_closed`, and mecak8s opens no new broker session with the spent token. A create, fork, or clear registers after the save, with an open that presents no token, as its earlier open took it; after such a close, it opens the broker session again without a token. An open without a token pairs `A42` with the owner mecak8s reports and gets no refresh token, so the session's gateway calls fail closed until a request with a token opens it again. The broker runs at most one `OpenSession` per broker session at a time. It keeps at most one open broker session for each root host session, and mecak8s finds it by that host session. An open that repeats the host session, incarnation, and owner returns `A42`. An open with another owner fails with `session_owned`, and one with another incarnation fails with `ALREADY_EXISTS`. For a session bound to another workload, a lookup by host session finds none and a call naming the broker session gets the same `PERMISSION_DENIED` as an unknown session ID, so a workload cannot learn that another workload's session exists. An open by host session is refused with `PERMISSION_DENIED`; it cannot hide that the host session has a broker session. A scheduled run opens its session from the schedule grant instead; see [scheduled runs](#scheduled-runs).

AS-1 does not know Mecatl's sessions or their owners. It issues a refresh token bound to the client and the user, and the broker records which session holds it. The broker checks the session's owner itself, before it calls AS-1.

**Checks, at the broker, before calling AS-1:**

1. The company identity in the access token's `sub_id` equals the owner mecak8s holds for `hostS42`.
2. Session `A42` has never been closed, and has no verified owner yet or its verified owner is that same identity. Session IDs are never reused.
3. If the latest broker session for `hostS42` closed with `signed_out`, `upstream_revoked`, or `owner_action_required`, the open carries an access token issued after that revocation. This check also applies to an open without a token, which fails with the recorded reason, as does an open with an older token.
4. `hostS42`, with this incarnation, was not deleted in the last 5 minutes. A delete marks the host session and its incarnation closed, and so does the end of a scheduled run. mecak8s never opens a deleted host session itself, so the mark stops only opens that were already under way, and 5 minutes is longer than any open holds its host session. The broker keeps the mark in each replica's memory, best effort: an open on a replica that did not serve the delete, after a restart, or more than 5 minutes after the delete is not stopped. That open gets a broker session for the deleted host session, and, if it converted a token, a live refresh token, which nothing closes before its hard expiry, or before sign out everywhere revokes it; no request reaches it, because mecak8s never opens a deleted host session. The first release accepts this. A create with a new incarnation is not affected: the mark and the delete's close apply only to the deleted incarnation.

The broker runs these checks in order, after the workload, owner, and incarnation checks on the host session's open broker session, if any, and before it pairs a new one. The first check that fails decides the refusal, so a deleted host session's open that also fails an earlier check gets that check's reason, and an open refused by one of these checks pairs no broker session.

The broker reads `sub_id` from the token without verifying it; AS-1 verifies the same token next. The broker records the verified owner of `A42` only after AS-1 accepts the token; until then `A42` has only the owner mecak8s reported.

**Input.** The broker exchanges the token at AS-1 with RFC 8693, authenticating as client `mecatl` ([step (5)](#5-broker-client-authentication)). It asks for a refresh token that can be exchanged only for ID-JAGs. RFC 8693 has no parameter for that, so the request carries it in an RFC 9396 `authorization_details` entry of ToolHive's exchange-grant type. RFC 9396 §3 allows `authorization_details` wherever `scope` is used, and token exchange takes `scope`. The entry names no session and no owner. `expires_at` is optional. While `A42` has no stored expiry the broker leaves it out, and AS-1 applies its configured maximum for grants that issue ID-JAGs. Once `A42` has one, the broker sets `expires_at` to the session's remaining hard expiry, so a new refresh token never extends the session. Form encoding is shown decoded:

```text
POST https://broker.example.com/as/oauth/token
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
subject_token=<Alice's AS-1 access token>
subject_token_type=urn:ietf:params:oauth:token-type:access_token
requested_token_type=urn:ietf:params:oauth:token-type:refresh_token
authorization_details=[{"type": "https://toolhive.dev/exchange_grant",
  "issuable_token_types": ["urn:ietf:params:oauth:token-type:id-jag"]}]
client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer
client_assertion=<private_key_jwt for mecatl>
```

**Checks, at AS-1:**

1. Client authentication as `mecatl` ([step (5)](#5-broker-client-authentication)).
2. The client may use the token-exchange grant.
3. The request is well formed: the two token types above, no `actor_token`, no `scope`, `resource`, or `audience`, and exactly one exchange-grant entry listing only `id-jag`, an output configured for `mecatl`.
4. The subject token is an AS-1 access token from a sign-in, not from a token exchange: signature, `iss`, `exp`, not revoked at AS-1, no `act`, `aud` is the Mecatl API, and `client_id` is the TUI or Studio. It was issued with the `offline_access` scope, which the TUI requests at sign-in ([work list](implementation.md#toolhive-work-list)). It was issued after the user's last user-wide revocation, if any; see [the revocation time](#sign-out-and-revocation). Accepting a Mecatl-API token from `mecatl` is a narrow policy for this one client, not a general audience bypass.
5. The token's `jti` has not been converted before. A reuse is refused with `token_used`, and when the reusing client is the one that holds the grant the `jti` created, AS-1 also revokes that grant; any child grants stop working, because their parent is revoked. A reuse by another client revokes nothing.

**Output.** In one transaction, AS-1 records the converted `jti` and writes the grant: client `mecatl`, Alice as `u-alice-91`, her `sub_id`, the source `jti`, `id-jag` as its only output, and its expiry. RFC 8693 returns the issued token in `access_token` even when it is not an access token (§2.2.1). AS-1 echoes the entry with the expiry it granted, which the exchange-grant type allows (RFC 9396 §7.1):

```json
{
  "access_token": "<RT-A42>",
  "issued_token_type": "urn:ietf:params:oauth:token-type:refresh_token",
  "token_type": "N_A",
  "expires_in": 43200,
  "authorization_details": [{"type": "https://toolhive.dev/exchange_grant",
    "issuable_token_types": ["urn:ietf:params:oauth:token-type:id-jag"],
    "expires_at": 1800043200}]
}
```

`expires_in` is illustrative; the hard expiry is AS-1's configured maximum for grants that issue ID-JAGs (see [Configuration](#configuration)). `RT-A42` is opaque to the broker. Its meaning lives in an AS-1 record, a [grant](#example-nomenclature), that binds it to client `mecatl` and to Alice as `u-alice-91`, with a hard expiry. Every ID-JAG issued from it names that subject.

The broker checks that the echoed entry has the type and `issuable_token_types` it sent, and an `expires_at` no later than the one it requested, if any; an echo without `expires_at` does not match. It then stores `RT-A42` under `A42` with the verified owner and the echoed expiry, in its shared session storage, so any replica can use it and run the [run-owner check](#6-per-operation-authorization) without asking AS-1. If the echo does not match, or the response cannot be decoded, the broker revokes `RT-A42` (RFC 7009, or in process while AS-1 is a broker module), which closes `A42`, and fails the open. The existing broker session record under `A42` keeps the workload and host-session binding; the human authority lives in `RT-A42`, not in a broker-local human record. The echo comparison is exact: both values are absolute times from the broker's own request, and AS-1 echoes the smaller of the requested time and its cap. The broker takes no allowance that would let it present a grant AS-1 may already have expired: it treats `RT-A42`'s hard expiry as reached one clock skew early ([step (6)](#6-per-operation-authorization), check 2), so skew fails closed.

`A42` keeps one live refresh token. mecak8s does not send a token while it holds one, but if an open by the same owner still converts one, the broker stores the new token, then revokes the old one, retrying until AS-1 confirms. An ID-JAG exchange still holding the old token gets `revoked`. The broker rereads the stored token and, if it has changed, retries once with the new one.

**Failures.** The reasons are listed under [error reasons](#error-reasons).

| Check | Response | Retry |
| --- | --- | --- |
| Broker 1 | `owner_mismatch`, recorded; AS-1 is not called; `subject_invalid` for a token with no `iss_sub` `sub_id` | `owner_mismatch`: no; mecak8s paired the token with the wrong session. `subject_invalid`: after the client refreshes its access token. |
| Broker 2 | `session_owned`, recorded; AS-1 is not called | No; the session belongs to someone else or is closed. |
| Broker 4 | `session_closed`, recorded; AS-1 is not called, so the request's token is not spent | A 404, for a deleted session: no. A 503, for a session mecak8s keeps, such as one whose scheduled run ended: each retry gets 503 again until the mark lapses after 5 minutes. |
| AS-1 1 | 401 `invalid_client` | No; a configuration or key fault. |
| AS-1 2 | 400 `unauthorized_client` | No. |
| AS-1 3 | 400 `invalid_request`, `invalid_scope` for a `scope` parameter, `invalid_target` for `resource` or `audience`, or `invalid_authorization_details` for a malformed entry | No; a broker bug. |
| AS-1 4 | 400 `invalid_request` (RFC 8693 §2.2.2) with `subject_token_invalid` when a fresh access token can pass, `subject_token_audience` or `subject_token_source_client` when the token's audience or client is not allowed, `subject_token_offline_access` when it was issued without `offline_access`, or the user-wide revocation's reason for a token issued before it | `subject_token_invalid`: after the client refreshes its access token. `subject_token_audience`, `subject_token_source_client`, `subject_token_offline_access`: no; a configuration fault. A revocation reason: after Alice signs in again. |
| AS-1 5 | 400 `invalid_request` with `token_used` | After the client refreshes its access token. |
| Broker, open record not accepted | `record_not_accepted` ([write order](audit.md#delivery-protection-and-reconciliation)); the refresh token the open got is discarded and revoked | After the client refreshes its access token, when the open converted it, including after the 503 a repeated failure gets, as described below; otherwise as a retryable infrastructure error. |
| Lost response, or 502 or 504 | None received, or a proxy's, which AS-1 may have processed | Once: resend the same request with a new client assertion. If AS-1 never processed it, the resend succeeds. If it did, check 5 refuses the resend with `token_used` and revokes the grant the first request created (replay-revoke); the client then refreshes its access token and opens again. |

The broker reports AS-1's `subject_token_invalid` at session open as `subject_invalid`. It builds every other part of the request, so an `invalid_request` with no reason is a broker bug or a configuration fault, not a subject problem. mecak8s reports any of these to the client as a failed session open. It answers `subject_invalid`, `token_used`, and `record_not_accepted` for an open that converted the token with 401 `invalid_token`, so the client refreshes its access token and tries once more; the error code is `bearer_rejected`. A user-wide revocation reason gets 401 with code `sign_in_required`, so the client signs in again. Any other `UNAVAILABLE` open gets 503 with code `identity_broker_unavailable`, which the client can retry. So does a converted open that fails with `record_not_accepted` when the same caller's previous converted open failed the same way within the last minute, whichever host session each opened, since a create, fork, or clear opens a new host session on every attempt. Schedule setup and renewal count the same way. The caller is the owner mecak8s verified for the request. A sink outage then shows as the broker being unavailable, not as a token the client must replace. The open still converted the token, and a retry with the spent token fails with `token_used` and 401. Only a successful open, schedule setup, or renewal by the same caller ends the minute early; any other failure keeps it. A client cannot tell this 503 from any other, so after a 503 on an open that presented a token, it refreshes the token before retrying. mecak8s keeps this in each replica's memory, best effort, which the first release accepts: a retry that reaches another replica, or follows a restart, gets 401 again. An open that the broker refuses with `session_closed`, whether or not it presented a token, gets 404 `session_not_found` if mecak8s no longer has the session, as after a delete, and 503 `identity_broker_unavailable` otherwise, as for a scheduled run whose session is kept for its results, or a broker session another request closed meanwhile. A create, fork, or clear, whose session is not saved yet, gets 401 as for a refused token instead.

If the broker loses the response after AS-1 issued `RT-A42`, the resend above revokes it. If the broker crashes before it can resend, nothing holds that refresh token. It stays valid at AS-1 until its hard expiry, usable only with the broker's key, and sign out everywhere ends it. mecak8s opens the session again with a fresh access token when the broker returns.

**Why.** One conversion per `jti` stops a leaked access token from opening a second session. AS-1 stores only a hash of each refresh token and cannot return it again, so a lost response cannot be answered with the same token; once the resend has cleaned up, a retry needs a fresh access token. The broker resends at most once, only after a lost response, and never presents a spent access token for a second session: a second request with the same access token would revoke the grant the first created, and neither session would have a usable grant. The broker remembers every access-token `jti` AS-1 may have converted, across all its sessions and including after a lost response, until the token's `exp` plus the clock skew. An open with such a token returns the session if it holds a live refresh token, and otherwise fails with `token_used` without calling AS-1. Writing the converted `jti` and the grant in one transaction means a crash cannot leave a converted `jti` with no grant, or a grant whose conversion was not recorded. Keeping one live refresh token per session is the broker's job.

**Known gap.** Until the replay revocation is implemented, a resend after a lost response gets `token_used` and revokes nothing. The first grant then stays live until its hard expiry, usable only with the broker's key. In the same state, two opens with one source `jti` for two sessions yield one session, not none. The gap closes with [revoking the grant a reused subject token created](https://github.com/stacklok/toolhive/issues/6973), which is open, and is tracked in the [ToolHive work list](implementation.md#toolhive-work-list).

`RT-A42` is accepted only as the subject token of an ID-JAG exchange; presented at the refresh-token grant, it returns `invalid_grant`, so the broker cannot mint Mecatl API tokens as Alice. `RT-A42` does not rotate, because [client authentication](#5-broker-client-authentication) already binds it to the broker, and rotation would make concurrent exchanges from several broker replicas look like token reuse.

Broker checks 1 and 2 exist because only mecak8s checks that Alice owns `hostS42`, so a mecak8s bug could pair her token with another user's session. The broker records the verified owner when AS-1 first accepts a token for `A42` and refuses any later open of `A42` for a different user. Both checks compare facts inside Mecatl, so they catch mistakes, not a compromised mecak8s, which could report a consistent lie. Check 3 keeps a session whose user signed out or was revoked stopped until she signs in again: without it, an open without a token would pair a new session for `hostS42` and let its agents register again, and the client would not learn that she must sign in.

**Does not prove.** That mecak8s paired Alice's token with her own session, only that its reports agree with each other. That Alice is present after the open: the refresh token outlives her access token.

**Evidence.** AS-1 records the conversion: client `mecatl`, user `u-alice-91`, `sub_id`, source token `jti`, the output type, and the hard expiry. The broker records the open: session `A42`, the owner, the source token `jti`, and any refresh token the open replaced. It names a replaced refresh token by the `AuditID` of the open record that stored it and that open's source token `jti`, never by its value: a refresh token is opaque to the broker, which cannot read a `jti` from it. The source `jti` joins the two records. Each records a refused open with its reason.

**Session end.** `RT-A42` is not tied to Alice's AS-1 login session, so signing out of one client does not end it. Deleting `hostS42` closes `A42` by the root host session and its incarnation, together with a new broker session an open of that incarnation is still creating; that open then fails with `session_closed`, records a refusal that supersedes its record, and keeps no refresh token. After the delete, [broker check 4](#3-session-open-and-the-broker-refresh-token) refuses a new broker session for `hostS42` with that incarnation for 5 minutes. A broker session of another incarnation, as when `hostS42` is created again under its ID, stays open and keeps its delegation history. The end of a scheduled run closes its session the same way. Releasing `hostS42`, a client disconnecting, or a replica losing its lease leaves `A42` open, because agents keep working after Alice closes her client. Deleting the session, signing out everywhere, and the upstream re-check revoke it, and it stops working at its hard expiry. Losing `RT-A42` for any of these reasons closes `A42`. On Alice's next request, mecak8s opens a new broker session for `hostS42` with a fresh access token, registers its live instances into it again, parents first, with their existing incarnations ([step (4)](#4-agent-instance-jwt-svid)), and reports the open delegations again, parents first ([delegation report](#delegation-report)): each live helper's current delegation, the one its calls name, after the delegations its delegating run descends from. A helper that cannot be registered again then is registered, and its delegations reported, on its next call. A closed session leaves a record, its ID, owner, closing time, and closing reason, which mecak8s can find by its root host session, so broker check 2 can refuse to reopen it and broker check 3 can refuse a new session after a sign-out or revocation. AS-1 keeps its record of the converted `jti` until the source token's `exp` plus the clock skew.

### (4) Agent-instance JWT-SVID

**Input.** For the diagram's main registration, mecak8s supplies session `A42`, the persisted main agent-instance incarnation, and the selected definition reference, with no parent. For the reviewer, it supplies `A42`, the child's persisted incarnation, the definition reference `global/code-reviewer`, the registered main-instance reference, not the main's token, and the main's host session, `hostS42`, as the parent host session. Both calls also report the instance's host session and owner, and carry the workload credential. A member of a team created over the API has no creating agent: mecak8s registers it with the root's main instance as parent and marks that parent as standing in for the API request.

**Registration checks, at the agent-instance issuer:**

1. The workload is authenticated ([step (2)](#2-workload-credential)).
2. Session `A42` is open, bound to that workload, and owned by the reported owner: one session tree has one owner.
3. The definition reference names a definition the loader recorded, or, for a definition the broker did not load, is accepted as a mecak8s report and marked as such; see [definition provenance](agent-definitions.md#definition-provenance). For an incarnation registered before, check 7 applies instead: the instance keeps the definition revision it registered with, whatever the loader records now.
4. With no parent, including after a fork or clear, the definition is root-eligible, the host session is `A42`'s root host session, and the incarnation is the one `A42` was opened with. With a parent, the parent is registered to `A42`, and the reported parent host session is the parent's recorded host session. A parent marked as a stand-in is `A42`'s root instance.
5. The definition category and name match `[A-Za-z0-9._-]+` and are neither `.` nor `..`; another name is rejected, not rewritten. The incarnation is exactly `inc_` and 26 lowercase base32 characters, or `legacy_` and 64 hex characters.
6. The name and the nesting depth stay within the caps. Proposed: the definition category and name each up to 63 bytes, and up to 8 child levels below the root.
7. If the incarnation was registered before, in any session, that registration had the same host session, owner, definition reference and revision, parent, and stand-in mark; only the broker session may differ.

Registration records identity, not permission to spawn, run, or call tools. The agent-instance issuer keys each instance by its incarnation; see the [registration checks](agent-definitions.md#registering-instances). In the same transaction it gives the instance its **`ag_` identifier**: a random, opaque value such as `ag_7hq2x9`, created only if the instance has none yet and reused otherwise. One instance has one `ag_` identifier, and an identifier is never reassigned. The instance's SPIFFE ID is `spiffe://<trust domain>/agent/<ag_ identifier>`. It carries no definition name and no creation ancestry; the registry keeps both. Registering the same instance into a new session therefore keeps its `ag_` identifier and SPIFFE ID. AS-1 later writes that SPIFFE ID into `act`.

**Output.** The instance reference, its SPIFFE ID, and, on `requestSVID`, a JWT-SVID signed by the agent-instance issuer. The reviewer's, deliberately using only the claims JWT-SVID requires:

```json
{"alg": "ES256", "kid": "agents-2026-10"}
{
  "sub": "spiffe://agents.example.com/agent/ag_7hq2x9",
  "aud": ["https://broker.example.com"],
  "exp": 1800000600
}
```

mecak8s checks that the returned subject is the registered instance. The harness holds the SVID outside model history and presents it to the broker for invocation; the broker forwards it to AS-1 as `actor_token`. AS-2 receives only the actor claim in the ID-JAG.

**SVID checks, at the broker and, for AS-1, in Mecatl's actor-token validator.** See [step (7)](#7-id-jag-from-as-1).

1. `sub` parses as a SPIFFE ID in the agent trust domain `agents.example.com`.
2. The verifier selects that trust domain's bundle and, in it, the keys whose `use` is `jwt-svid`. The header must carry `kid`, which selects one of them; JWT-SVID §2.2 makes `kid` optional, so requiring it is Mecatl policy. An unknown `kid` triggers one rate-limited bundle refresh, then rejection. A platform SVID with the same audience fails here, because it belongs to another trust domain and bundle.
3. `alg` is on the allowlist JWT-SVID §2.1 permits: RS, ES, or PS with SHA-256 or longer, never `none` or HMAC.
4. The signature verifies.
5. `aud` is exactly the broker's audience, as its only value. JWT-SVID §3.2 only requires the verifier's own value to be present; the single value is Mecatl policy.
6. `exp` has not passed, allowing the clock skew, and is no further in the future than the configured maximum SVID lifetime.
7. `sub` matches the SPIFFE ID of a registered instance byte for byte.
8. At the broker, the instance is registered to the session in use, `A42` from the request. At AS-1, which does not know sessions, the instance's session is open and owned by the user of the grant in use: its owner equals the `sub_id` from `RT-A42`'s record. The SVID was issued while the instance was registered to that session, so an SVID issued before a session closed does not verify in the session that replaces it.

**Failures.**

| Check | Response | Retry |
| --- | --- | --- |
| Registration 1 | Step (2)'s codes | Only an expired workload credential. |
| Registration 2 | The session's closing reason with its status from [error reasons](#error-reasons), or `PERMISSION_DENIED` for a session bound to another workload, the same as for an unknown session ID, or for an owner that is not the session's owner | After a new session opens. |
| Registration 3, 4 | `PERMISSION_DENIED` | No. |
| Registration 7 | `ALREADY_EXISTS` | No. |
| Registration 5, 6 | `INVALID_ARGUMENT` | No. |
| Registration repeated | The same instance reference for the same session and content; `ALREADY_EXISTS` for the same SPIFFE ID with different content | A lost response is retried safely. |
| Registration record not accepted | `UNAVAILABLE` with `record_not_accepted` ([write order](audit.md#delivery-protection-and-reconciliation)) | A new helper's or team member's first registration: no, it does not run. The root's registration: when the run starts. A re-registration after a reopen: on the instance's next call. |
| SVID 6, expired | `UNAUTHENTICATED` with `svid_expired` at the broker; 400 `invalid_request` with `actor_token_expired` at AS-1, which the broker reports as `svid_expired` | mecak8s renews the SVID, one renewal per instance at a time, and retries once. |
| Any other SVID check | `PERMISSION_DENIED` at the broker; 400 `invalid_request` with `denied` at AS-1 (RFC 8693 §2.2.2) | No. |

**Why.** The SVID gives agent identity its own SPIFFE trust domain and signing key, so verifiers can tell it apart from the OAuth issuers, and leaves a path to attestation and to policy shaped by RFC 9396 `authorization_details`.

**Signing keys.** The agent-instance issuer and the broker client `mecatl` each use their own key ([one key per role](implementation.md#modulith-constraints)). Where SPIFFE client authentication is enabled, no client's registered SPIFFE ID may fall in `agents.example.com`, or an SVID could pass as a client assertion.

The SVID carries a single audience, the broker's, as JWT-SVID §7.2 recommends. AS-1 does not validate the SVID itself. Mecatl's actor-token validator, a broker component, runs the checks and accepts the broker's audience. An AS-1 outside the broker needs SVIDs with its own audience. It also needs a way to run check 8 without the broker's registry: a remote registry call, or a claim in the SVID ([later work](#later-work)).

JWT-SVID requires `sub`, `aud`, and `exp`, but not `iss` or `jti`. The agent-instance issuer and its trust domain are distinct from OAuth AS-1 and AS-2.

**Does not prove.** This is an assertion, not attestation: the agent-instance issuer signs on mecak8s's workload-authenticated registration, and no evidence about the agent itself is produced or appraised. While the broker runs inside mecak8s, the agent-instance issuer shares a process, and therefore its security controls, with AS-1 and the broker. AS-1's owner comparison catches a broker-core bug that pairs one user's grant with another user's agent. It does not catch a compromised broker or mecak8s, which write the registry, or a pairing between two sessions of the same user, which carries no more authority than either session and which the [ID-JAG evidence](#7-id-jag-from-as-1) shows afterwards. Two strengthenings and per-agent attestation are [later work](#later-work).

**Evidence.** The agent-instance issuer records each registration as a [lineage event](audit.md#lineage), marked as reported by mecak8s, with the instance's `ag_` identifier and whether its parent stands in for the API request, and each SVID issuance with the instance and expiry.

See [lifetimes and renewal](#lifetimes-and-renewal) for renewal across runs.

### (5) Broker client authentication

The subject tokens the broker presents are bearer tokens: they prove whose authority is used, not who presents them. The broker therefore authenticates as OAuth client `mecatl` on every token-endpoint request, at AS-1 and at AS-2, with `private_key_jwt` (OIDC Core §9, RFC 7523 client assertion).

**Input.** Each request carries `client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer` and a fresh assertion. The `typ` follows draft-ietf-oauth-rfc7523bis, which says client-authentication JWTs should be explicitly typed; servers do not reject an untyped one:

```json
{"typ": "client-authentication+jwt", "alg": "ES256", "kid": "broker-2026-10"}
{
  "iss": "mecatl", "sub": "mecatl",
  "aud": "https://broker.example.com/as",
  "jti": "ca-7f3a", "iat": 1800000000, "exp": 1800000060
}
```

**Checks, at AS-1 and AS-2:**

1. `alg` is on the allowlist, and `kid` selects a key in the configured key set registered for `mecatl`.
2. The signature verifies.
3. `iss` and `sub` are both `mecatl`.
4. `aud` is the authorization server's issuer identifier as its only value, not its token-endpoint URL, as [draft-ietf-oauth-rfc7523bis](https://datatracker.ietf.org/doc/draft-ietf-oauth-rfc7523bis/) requires.
5. `exp` has not passed, allowing the clock skew, and is no further ahead of the server's clock than its maximum. The broker signs each assertion to expire 60 seconds after `iat`. ToolHive fixes its bound at 5 minutes plus a 60-second skew and does not cap `exp - iat`; since only the holder of the broker client key can sign an assertion, and check 6 makes each one single use, a tighter server bound would add little.
6. `jti` has not been seen. The server keeps it until `exp` plus the clock skew, in storage shared by all its replicas.

**Output.** An authenticated client `mecatl`.

**Failures.** Any failed check returns 401 `invalid_client`. Only a lost response is retryable, with a new assertion and `jti`.

**Why.** It makes "accept only from the broker" enforceable. A leaked `RT-A42` is useless without the key: a refresh token issued to an authenticated confidential client is already sender-constrained (RFC 9449 §5) and usable only by that client (RFC 9700 §4.14.2).

The private key never leaves the broker and can live in a KMS or HSM. In mecak8s the key is held in a Kubernetes Secret, later a KMS. In external mode the gateway administrator registers the broker's public key as a configured key set, and registers it again when the key rotates; ToolHive does not fetch a `jwks_uri`. A `client_secret` is rejected: it is shared, replayable once leaked, and rotated by hand. mTLS client authentication (RFC 8705) is an equivalent alternative.

One client ID, `mecatl`, is used at both servers, because the ID-JAG's `client_id` must match the client that redeems it at AS-2.

This makes `RT-A42`, the schedule grant, and the ID-JAG usable only with the broker's key. The agent-instance SVID is a bearer token; at AS-1 it is usable only alongside `mecatl`'s client authentication. At the broker, the SVID's holder is limited only by workload authentication and the presenter checks. `V` stays a bearer token at the vMCP: its signature protects its claims but does not prove who holds it.

**Does not prove.** Which agent asked: `mecatl` is the broker's registration, not an actor. Nor does it stop a thief with a stolen AS-1 access token from presenting it to the Mecatl API, where mecak8s converts it at session open, once per token.

**Evidence.** AS-1 and AS-2 record the authenticated client and the assertion's `kid` with each token-endpoint decision.

### Delegation report

**Input.** When main delegates the review, mecak8s calls `ReportDelegation` with the workload credential, session `A42`, delegation `D42`, the delegating run `R41` and instance `mainRef`, the receiving run `R42` and instance `reviewerRef`, and the receiving run's owner. A member of a team created over the API is delegated from the run of the root's main instance that mecak8s starts for each `RunTeam` call; that report marks the delegating run as standing in for the API request, since the main agent did not delegate.

**Checks, at the broker:**

1. The workload is authenticated ([step (2)](#2-workload-credential)).
2. `A42` is open and bound to that workload.
3. `R41` belongs to `A42` and is bound to `mainRef`. If `R41` has no run record yet, the broker records it as a root run of `mainRef` with the reported owner, which needs `mainRef` to be a root instance, as [step (6)](#6-per-operation-authorization) check 4 would, and the reported owner to be `A42`'s owner, as check 5 would. If `R41` was itself delegated, its delegation was reported in `A42` with `R41` as the receiving run. A delegating run marked as a stand-in is a root run of `A42`'s root instance, not a delegated one.
4. `reviewerRef` is registered to `A42`.
5. The reported owner of `R42` equals the owner of `R41`.
6. `D42` has not been reported in `A42`, or was reported in it with exactly the same content, the stand-in mark included. Delegation records are kept per session. A new delegation needs `R42` to have no run record yet, so one run is never bound to two delegations.

**Output.** A recorded delegation and a run record for `R42`, bound to `reviewerRef` and its owner, which lets `R42` pass [check 4](#6-per-operation-authorization) of every later call.

**Failures.**

| Check | Response | Retry |
| --- | --- | --- |
| 1 | Step (2)'s codes | Only an expired workload credential. |
| 2 | The session's closing reason with its status from [error reasons](#error-reasons), or `PERMISSION_DENIED` | After a new session opens, mecak8s reports the delegation again. |
| 3–5 | `PERMISSION_DENIED` | No. Until a consistent report arrives, `R42` cannot call tools. |
| 6, different content | `ALREADY_EXISTS` | No. |
| 6, same content | Success | A lost response is retried safely. |
| 6, `R42` already recorded | `PERMISSION_DENIED` | No. |
| Delegation record not accepted | `UNAVAILABLE` with `record_not_accepted` ([write order](audit.md#delivery-protection-and-reconciliation)) | A new helper's or team member's first report: no, it does not run. A delegation reported again after a reopen: on the helper's next call. |

**Why.** The broker sees delegations only through these reports. Checking each one when it arrives keeps a later call from naming a run the broker never heard of, or a run whose owner changed on the way down.

**Does not prove.** That main actually delegated to the reviewer: it is a mecak8s report, checked for consistency.

**Evidence.** The broker records each accepted or refused report as a [delegation lineage event](audit.md#lineage), marked as reported by mecak8s, with the stand-in mark the report carried.

### (6) Per-operation authorization

Local permissions and hooks run before each call.

**Input.** mecak8s's MCP client sends `AuthorizeCall` with the workload credential, `A42`, `call.id=op-pr42-001`, run `R42` with its delegation `D42` and its [run owner](run-owner.md) Alice, the server, the tool, a hash of the arguments, and `agentJwtSvid=reviewerSVID`. A root run names no delegation. The model supplies only the tool content:

```json
{
  "tool": "pull_request_read",
  "arguments": {"repository": "acme/payments", "number": 42}
}
```

The request names the tool as the gateway routes it, exactly as the MCP client sends it in `params.name` (`github.pull_request_read`, where the embedded vMCP prefixes each backend's tools), and the server as the gateway's name for the backend that route resolves to (`github`). The tool must be the server's name, a dot, and the tool's name on that server, so the ceiling check sees exactly one server and tool; a gateway that names tools another way maps them to this form before it asks. It also names the method: `tools/call`, or a list method such as `tools/list`, which names the server but no tool or argument hash. The request carries the agent's SVID and no separate acting-session field.

**Checks, at the broker,** before any exchange or dispatch:

1. The workload is authenticated ([step (2)](#2-workload-credential)).
2. Session `A42` is open, bound to that workload, and holds a refresh token, and `RT-A42`'s hard expiry, stored at open, is more than the clock skew away, so the broker never presents a token AS-1 considers expired.
3. The SVID passes the [SVID checks](#4-agent-instance-jwt-svid).
4. The run belongs to `A42` and is bound to the SVID's instance. The broker keeps a run record of session, run, instance, owner, and delegation, created the first time the run appears and compared on every later call; two replicas racing to create it keep one and compare against it. A new run naming no delegation is a root run and needs a root instance, one with no parent. A run naming a delegation needs that delegation already [reported](#delegation-report) in `A42`, with this run and the SVID's instance as its receiving run and instance.
5. The reported run owner equals the run record's owner and the grant's recorded owner, the company identity `(https://login.example.com, alice-204)` the broker stored with `RT-A42`, not AS-1's subject `u-alice-91`. The run owner never selects the grant.
6. A configured gateway routes the server. The gateway owns the routing from tool to server, which the vMCP checks against `V` ([step (9)](#9-vmcp-decision-and-provider-credential), check 3); per-tool limits are check 7.
7. Once the authority work is in place, the instance's stored effective ceiling allows this server and tool, or for a list method this server, with no Cedar evaluation errors.

The broker takes `RT-A42` from `A42`'s record only after checks 3 to 5 have passed, and obtains a `V` for this call through steps (7) and (8).

**Output.** An allowed operation and its `V`, which the broker returns to the MCP client after recording its decision. The MCP client dispatches it in [step (9)](#9-vmcp-decision-and-provider-credential).

**Failures.**

| Check | Response | Retry |
| --- | --- | --- |
| Request, a `tools/call` tool not named `<server>.<tool>` | `INVALID_ARGUMENT` | No; a gateway naming fault. |
| 1 | Step (2)'s codes | Only an expired workload credential. |
| 2, session closed | The closing reason the broker recorded, with that reason's status from [error reasons](#error-reasons) | mecak8s acts on the reason; see [error reasons](#error-reasons). |
| 2, no refresh token | `FAILED_PRECONDITION` with `no_grant` | No. The session gets a refresh token when a request carrying the user's access token opens it again ([step (3)](#3-session-open-and-the-broker-refresh-token)). |
| 2, other workload | `PERMISSION_DENIED` | No. |
| 3, expired | `UNAUTHENTICATED` with `svid_expired` | mecak8s renews and retries once. |
| 3 otherwise, 4–7 | `PERMISSION_DENIED`, recorded; nothing is dispatched | No; retrying requires authorization again. |

**Why.** User, run, and delegation are not inputs to the ceiling check; the reviewer ceiling gives the same result for PR 43. See [two requests, two authorization decisions](mcp-authorization.md#two-requests-two-authorization-decisions). The broker does not check provider connections. It authorizes the session, workload, actor, run, run owner, the server's gateway, and, with the authority work, the ceiling. AS-2 authorizes the user: the mapping, and in external mode the consent link. vMCP authorizes the connection and dispatches. The provider enforces its own permissions on the request.

**Does not prove.** That mecak8s reported the right run or run owner: both are mecak8s reports, checked for consistency with the grant and the reported delegations. That AS-2 can resolve Alice or that a provider connection exists: later steps check those. Neither dispatch nor success.

**Evidence.** `op-pr42-001` passed the session, workload, actor, run, and run-owner checks, and, once the authority work is in place, the effective-ceiling check. The [audit chapter](audit.md#auditevent-profile) owns the full evidence shape.

### (7) ID-JAG from AS-1

For each call, the broker asks AS-1 for an ID-JAG ([draft-ietf-oauth-identity-assertion-authz-grant-06](https://datatracker.ietf.org/doc/draft-ietf-oauth-identity-assertion-authz-grant/)).

**Input.** An RFC 8693 token exchange with `RT-A42` as subject token, `reviewerSVID` as actor token, AS-2 as audience, and the vMCP as `resource`. The call entry is an RFC 9396 `authorization_details` entry of type `https://toolhive.dev/mcp_tool_call`. It names the server, the tool, the argument hash, and the operation ID. A tool listing sends the list form, which names the server and the method. The broker sends one entry on every gateway call, tool calls and tool listings alike. The operation ID is carried only in the entry, so no other Mecatl parameter is sent to AS-1:

```text
POST https://broker.example.com/as/oauth/token
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
subject_token=<RT-A42>
subject_token_type=urn:ietf:params:oauth:token-type:refresh_token
actor_token=<reviewerSVID>
actor_token_type=urn:ietf:params:oauth:token-type:jwt
requested_token_type=urn:ietf:params:oauth:token-type:id-jag
audience=https://gateway.example.com
resource=https://gateway.example.com/mcp
authorization_details=[{"type": "https://toolhive.dev/mcp_tool_call",
  "server": "github", "tool": "github.pull_request_read",
  "arguments_sha256": "<hash>", "operation_id": "op-pr42-001"}]
client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer
client_assertion=<private_key_jwt for mecatl>
```

ID-JAG makes a refresh token as subject token optional (§4.3: an IdP "MAY additionally accept" them); AS-1 must support it.

**Standards position.** The entry on the ID-JAG request is permitted by the draft (§4.3). The claim itself is defined by §3.1, and AS-1 signing the granted entries into it is required by §4.3.3. AS-2 processing the signed claim is required by §4.4.1. These parts are ours: the shape check in check 2 below, the rule that AS-1 does not refuse an ID-JAG that carries no entry (the broker's output check covers that case), and the field checks, which belong to each type's own hook. Refusing the whole request on an unknown type follows RFC 9396 §5, which we apply here.

**Checks, at AS-1:**

1. Client authentication as `mecatl`.
2. The request is well formed: the three token types above, an `audience`, and a `resource`. If it carries `authorization_details`, that is a JSON array of objects, each with a string `type` registered for token exchange. An empty array asks for no details: if AS-1 grants none, it refuses with `invalid_authorization_details`, which is our policy, modelled on RFC 9396 section 6. The broker omits the parameter when it has no entry, so an empty array is never sent. AS-1 reads no other member of an entry. The type's own hook, run by ToolHive's registry, checks the fields. A request with no entry is not refused here.
3. `audience` is one of the AS-2 issuers configured for `mecatl`, and `resource` is a vMCP configured for that AS-2.
4. `RT-A42` resolves to a grant for client `mecatl` that lists `id-jag` as its output, is not revoked, and has not expired. If the grant has a parent, the parent exists and is not revoked. A schedule grant, which lists `refresh_token`, is refused here.
5. Alice's upstream refresh token exists and its recorded expiry has not passed. If the re-check interval has passed, AS-1 refreshes it first ([upstream re-check](#upstream-re-check)).
6. The SVID passes the [SVID checks](#4-agent-instance-jwt-svid).
7. AS-1 authorizes the combination of client, subject, actor, and target.

**Configured AS-2 issuers.** No AS-2 issuer configured for `mecatl` is the same issuer as AS-1's, comparing scheme and host case-insensitively, a default port as equal to none, and the path ignoring a trailing slash. `mecatl` authenticates to both servers with the same key, so a shared issuer would let a client assertion or an ID-JAG meant for one server be accepted by the other. Two issuers on one host with different paths are distinct: each server accepts only an `aud` that names its own issuer. Mecatl refuses a shared issuer at startup.

**How AS-1 runs check 6.** AS-1 does not know Mecatl's instance registry. For client `mecatl`, AS-1 calls its pluggable actor-token validator ([stacklok/toolhive#6899](https://github.com/stacklok/toolhive/issues/6899)). AS-1 passes the SVID, the client, and the grant's user: `sub` and `sub_id` from `RT-A42`'s record. Mecatl's validator runs in the broker. It runs the SVID checks, and check 8 checks that the instance's session is open and compares its owner with that `sub_id`. It returns the instance's SPIFFE ID, `spiffe://<trust domain>/agent/<ag_ identifier>`, as the agent ID, and the SVID's `exp`. AS-1 puts the agent ID in `act.sub`, sets `act.iss` to the issuer registered with the validator, the agent trust domain `spiffe://<trust domain>`, and caps the ID-JAG's `exp` at the SVID's `exp`. AS-1 never falls back to its built-in actor-token handling.

**Output.**

```json
{
  "access_token": "<J-reviewer>",
  "issued_token_type": "urn:ietf:params:oauth:token-type:id-jag",
  "token_type": "N_A",
  "expires_in": 120
}
```

`J-reviewer`, decoded:

```json
{"typ": "oauth-id-jag+jwt", "alg": "ES256", "kid": "as1-key-1"}
{
  "iss": "https://broker.example.com/as",
  "sub": "u-alice-91",
  "aud": "https://gateway.example.com",
  "resource": "https://gateway.example.com/mcp",
  "client_id": "mecatl",
  "act": {"iss": "spiffe://agents.example.com", "sub": "spiffe://agents.example.com/agent/ag_7hq2x9"},
  "authorization_details": [{"type": "https://toolhive.dev/mcp_tool_call",
    "server": "github", "tool": "github.pull_request_read",
    "arguments_sha256": "<hash>", "operation_id": "op-pr42-001"}],
  "jti": "jag-pr42-001",
  "iat": 1800000001,
  "exp": 1800000121
}
```

- `sub` comes from `RT-A42`'s grant, never from the request.
- `act.iss` is the agent trust domain, the namespace in which agent IDs are unique. ToolHive refuses its own issuer as `act.iss`, and AS-2 and the vMCP key agents on (`act.iss`, `act.sub`), so changing it renames every agent. AS-2 lists the trust domain among the actor issuers it accepts from AS-1.
- `act.sub` is the instance's SPIFFE ID, the SVID's `sub`, which names the instance only by its `ag_` identifier: no definition name and no creation ancestry. It stays the same across SVID renewals, so the vMCP can bind a session to the instance and audit can correlate its calls. The SVID itself stops at AS-1.
- `act` has one level and names the current actor only (RFC 8693 §4.1). RFC 8693 treats prior actors in a nested `act` as informational, so leaving them out removes nothing the gateway enforces. That main delegated `D42` to the reviewer is recorded in Mecatl's harness and broker records, not in the token. A nested `act` naming main comes later, from a [chained exchange](mcp-authorization.md#chained-exchange) at delegation time.
- `resource` is signed by AS-1, so AS-2 checks the redemption's `resource` against a claim, not only against a broker parameter.
- `authorization_details` is the call entry the broker sent on this request, copied unchanged after AS-1's shape check. AS-1 signs the granted entry, as the same JSON value, so the call that `V` may make is fixed in a token AS-1 issued. For `mcp_tool_call`, AS-2 grants the entry unchanged or refuses it, so the redeemer cannot widen it or change it. The field checks belong to the type's hook, not to AS-1.
- `aud_sub` and `email`, recommended by the draft, are deliberately omitted: AS-1 does not know AS-2's subject, and an email address is not an identity link.
- The ID-JAG also carries the user's company IdP identity as `upstream_subject`, which AS-2 uses to find the local user in both modes ([identifying claim](#identifying-claim); [#6898](https://github.com/stacklok/toolhive/issues/6898)).

**Failures.**

| Check | Response | Broker outcome and retry |
| --- | --- | --- |
| 1 | 401 `invalid_client` | Call fails; not retryable. |
| 2 | 400 `invalid_request` | Call fails; a broker bug. |
| 2, `authorization_details` not a JSON array of objects, an empty array that grants nothing, or an entry with no string `type` or a type not registered for token exchange | 400 `invalid_authorization_details` with `malformed_entry`, `empty_grant`, or `unknown_type` for a type not registered for token exchange (RFC 9396 sections 5 and 6) | Call fails; a broker bug or a configuration fault. Not retried. |
| 2, the call type's hook refuses an entry at minting | 400 `invalid_authorization_details` with `single_entry_required`, `invalid_arguments_hash`, `invalid_method`, or `malformed_entry` | Call fails; a broker bug or a configuration fault. Not retried. |
| 3 | 400 `invalid_target` | Call fails; a configuration fault. |
| 4, revoked | 400 `invalid_request` with `revoked` or `parent_revoked` | See [error reasons](#error-reasons). |
| 4, unknown, expired, or another client's | 400 `invalid_request` with `grant_invalid` | Call fails. The broker checks the stored expiry in step (6), so this is a broker bug or clock skew. |
| 4, a schedule grant | 400 `invalid_request` with `not_issuable` | Call fails; a broker bug. |
| 5, IdP refuses the refresh | 400 `invalid_request` with `upstream_revoked` or `owner_action_required` | AS-1 has ended all of Alice's grants; see [upstream re-check](#upstream-re-check). |
| 5, recorded expiry reached, or no upstream refresh token | 400 `invalid_request` with `owner_action_required` | AS-1 has ended all of Alice's grants; she must sign in again. |
| 5, IdP unreachable, 5xx, or refresh lease timed out | 503 with `Retry-After`, nothing revoked | Call fails closed as a retryable infrastructure error. A 503 is plain HTTP, not an OAuth error, and never means revocation. |
| Before 6, the target requires a subject claim the grant never recorded | 400 `invalid_request` with `upstream_subject_missing` or `sub_id_missing` | Call fails; a configuration fault, not retryable. AS-1 refuses it before it calls the actor validator, so the validator never sees such a grant. |
| Before 6, a DPoP header on the request | 400 `invalid_request` with `dpop_not_supported` | Call fails; a broker bug. AS-1 refuses it after checks 1 to 4 and before it calls the actor validator. |
| 6, expired | 400 `invalid_request` with `actor_token_expired` | The broker reports `svid_expired`. mecak8s renews the SVID and retries once. |
| 6, approval needed | 400 `invalid_request` with `approval_required` | Call denied; the broker reports `denied`, because Mecatl has no per-agent approval flow yet. |
| 6, otherwise | 400 `invalid_request` with `denied` | Call denied. |
| 6, validator failure | 500 `server_error`, also for an accepted answer whose expiry passed 60 s or more ago | A retryable infrastructure failure. Nothing is revoked. |
| 7 | 400 `invalid_request` with `denied` | Call denied. |
| After 6, the grant ended during the call | 400 `invalid_grant` with `bound_elapsed` | The grant expired, or reached the client's ID-JAG lifetime cap, while the actor validator ran. Handle as `grant_invalid`. |
| Lost response | None received | Request a new ID-JAG with a new client assertion. An unused ID-JAG expires harmlessly. |

AS-1 does not read the grant again after the actor validator returns. An ID-JAG exchange already in flight when the session closes can therefore still return an ID-JAG. Before it redeems or uses an ID-JAG, the broker checks that the session is still open, and it discards the ID-JAG otherwise. An unused ID-JAG expires harmlessly.

**Why.** ID-JAG leaves actor-token processing undefined and warns that a client could pair a valid subject token with an unrelated actor (§9.10), leaving it to the profile to say where the client, subject, and actor are bound together. Mecatl binds them in two places. The broker's [step (6)](#6-per-operation-authorization) checks pass before it picks the refresh token by session. Check 8 at AS-1 refuses an agent whose session belongs to a user other than the grant's. ID-JAG is a profile of [identity chaining across domains](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-chaining-17.html). It adds the `typ`, required `client_id` and `jti`, client-binding redemption checks, and security rules that a private chaining profile would otherwise have to define. Both are Internet-Drafts; identity chaining is in the RFC Editor queue, and ID-JAG is a working-group draft.

AS-1 never issues an access token for AS-2's audience, and the ID-JAG's issuer, audience, and `typ` keep the vMCP from accepting it as `V`.

AS-1 and AS-2 are separate issuers with separate keys, also in embedded mode. The draft's §9.4 scopes the profile to parties in different trust domains, in the OAuth sense of a security and administrative boundary (§2.2). This design calls those administrative domains, to keep "trust domain" for SPIFFE. External mode fits §9.4, and embedded mode reuses the format for one protocol path. See [embedded mode](mcp-gateway-modes.md#embedded-mode).

**Does not prove.** That the reviewer, rather than other code in the harness process, asked for the call: the SVID is asserted, not attested. Nor delegation or run context: those are mecak8s reports the broker checked in step (6). Nor that the agent belongs to the session independently of the broker: check 8 runs in Mecatl's validator against the broker's own registry.

**Evidence.** AS-1 records the ID-JAG issuance: user, the validated instance's SPIFFE ID and its `ag_` identifier, target, `(iss, jti)`, the call entry it signed (with the operation ID inside it). The broker records the ID-JAG's `(iss, jti)` with session `A42`, the run, the instance, and the operation. Joining the two on `(iss, jti)` shows which session's grant was paired with which agent.

### (8) AS-2 access token

**Input.** The broker redeems the ID-JAG at AS-2 with the [RFC 7523 JWT-bearer grant](https://www.rfc-editor.org/rfc/rfc7523.html#section-2.1), naming the vMCP with an RFC 8707 `resource`. The parameter comes from RFC 8707, not the ID-JAG profile; without it, AS-2 uses the ID-JAG's `resource` claim. The call is not named in this request. AS-2 takes the call entry from the `authorization_details` claim that AS-1 signed into the ID-JAG at step (7), and copies it into `V`. That restricts `V` to one call: the server, the tool, the argument hash, and the operation ID. Form encoding is shown decoded.

**The argument hash** is the lowercase hex SHA-256 of the RFC 8785 (JCS) serialization of the `tools/call` request's `params.arguments` object, or of `{}` when `arguments` is absent or `null`. The `tool` is the name the vMCP routes by, as sent in `params.name`. The MCP client computes the hash over exactly the `arguments` value it sends, and the vMCP over the value it received, before any routing or rewriting. JCS needs I-JSON (RFC 7493), so the MCP client refuses, before asking for authorization, arguments it cannot represent that way, such as integers beyond ±2^53 or invalid Unicode, rather than letting the two sides disagree. It also refuses an object whose member names are equal under Unicode simple case folding, such as `{"a":1,"A":2}`, which the vMCP's request parser refuses with `-32600` although both sides would agree on its hash. Both sides are tested against one shared set of test vectors covering number formatting, large and negative numbers, Unicode escapes, key order, and nesting.

```text
POST https://gateway.example.com/oauth/token
grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer
assertion=<J-reviewer>
resource=https://gateway.example.com/mcp
client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer
client_assertion=<private_key_jwt for mecatl, aud=https://gateway.example.com>
```

The redemption carries no `authorization_details` parameter. The entry comes only from the signed claim, so the redeemer cannot choose the call. A redemption that still carries an `authorization_details` parameter is refused with `invalid_authorization_details` and reason `parameter_not_allowed`; AS-2 does not ignore it or narrow by it.

**Standards position.** AS-2 processing the claim is required by §4.4.1, which also requires the claim to be parsed as a JSON array. Returning the granted entries in the token response is required by §4.4.1, whether or not the redemption asked for them: the resource authorization server MUST include the granted `authorization_details`. RFC 9396 §7 requires the same only when details were requested, so it does not cover this case. Any external authorization server used for tool calls must support this as a profile requirement, owned by the [narrowing issue](https://github.com/stacklok/toolhive/issues/7061). Refusing an empty grant is our policy, modelled on RFC 9396 §6. Refusing the whole request on an unknown type follows RFC 9396 §5, applied to the claim through §4.4.1. The choice of `invalid_grant` with `invalid_assertion` for a bad claim is ours: AS-1 signed the claim, so a bad one points to version skew or a fault at AS-1.

**Checks, at AS-2:**

1. Client authentication as `mecatl`.
2. The ID-JAG's header `typ` is `oauth-id-jag+jwt`; `iss` is a trusted AS-1; `alg` is on the allowlist and the signature verifies against that issuer's keys.
3. `aud` is AS-2's own issuer; `exp` and `iat` are current within the clock skew.
4. `client_id` matches the authenticated client (ID-JAG §4.4.1).
5. `jti` has not been redeemed before: the embedded AS-2 is configured for single use for AS-1's issuer and keeps used `jti`s until `exp` plus the clock skew, in storage shared by all its replicas. External gateways are recommended to do the same, which costs Mecatl nothing because the broker never re-submits; a gateway that allows re-submission until `exp` (§4.4.4) still re-checks the approval on every redemption.
6. The resource and the actor:
   - **6a.** The requested `resource` is the ID-JAG's `resource` claim.
   - **6b.** AS-2's policy lets this client reach that resource.
   - **6c.** The actor's issuer is one that AS-2 accepts from this AS-1, and AS-2's actor policy allows the actor. The actor is the top-level `act`, found as in check 9.
7. AS-2 maps the ID-JAG's `(iss, sub)` to a native user. It uses the subject mode configured for that issuer; see [how AS-2 resolves the user](mcp-gateway-modes.md#how-as-2-resolves-the-user). AS-2 never maps through `sub_id` alone, email, or display name.
8. The ID-JAG's `authorization_details` claim, if it carries one, is processed as §4.4.1 requires. It is a JSON array with no repeated member. Each entry has a type AS-2 knows, here the call type, and is well formed: one call entry (a tool call or a list call). Each entry goes to its type's hook, run by ToolHive's registry. AS-2 copies the granted entries into `V`. For `mcp_tool_call` it grants each entry unchanged or refuses it, since a narrower tool call does not exist. For other types it may narrow entries, but never adds to them or changes one. An empty grant is refused with `invalid_authorization_details` and reason `empty_grant`. If the ID-JAG carries no claim, AS-2 issues `V` without an entry. The broker's output check ([step (8a)](#8a-broker-output-check)) refuses that `V`, and for tokens from the clients an embedder lists for the check (Mecatl lists `mecatl`) the vMCP refuses it, because it names no call.
9. In external mode, an unrevoked approval exists for this gateway, that native user, client `mecatl`, a source issuer equal to the ID-JAG's `iss`, and an `actor_iss` equal to the current actor's issuer. The actor is the top-level `act` only (RFC 8693 §4.1). If that `act` has no `iss`, the actor's issuer is the token's `iss` (a Mecatl rule). If there is no `act`, there is no actor, and an approval that names an actor issuer does not match. Mecatl's approvals name AS-1's issuer as the source and the agent trust domain as `actor_iss`, because `act.sub` changes with every agent instance and means nothing to AS-2. Trust domain names are not unique, so `actor_iss` alone could match another Mecatl deployment's agents; the source issuer ties the approval to one AS-1. See [how AS-2 resolves the user](mcp-gateway-modes.md#how-as-2-resolves-the-user).

**Output.** A short-lived access token and no refresh token (§4.4.4):

```json
{"access_token": "<V-reviewer>", "token_type": "Bearer", "expires_in": 30,
 "authorization_details": [{"type": "https://toolhive.dev/mcp_tool_call",
   "server": "github", "tool": "github.pull_request_read",
   "arguments_sha256": "<hash>", "operation_id": "op-pr42-001"}]}
```

`V-reviewer`, decoded:

```json
{"typ": "at+jwt", "alg": "RS256", "kid": "gateway-example-key-1"}
{
  "iss": "https://gateway.example.com",
  "sub": "usr-alice-7c1d",
  "act": {"iss": "spiffe://agents.example.com", "sub": "spiffe://agents.example.com/agent/ag_7hq2x9"},
  "client_id": "mecatl",
  "aud": "https://gateway.example.com/mcp",
  "authorization_details": [{"type": "https://toolhive.dev/mcp_tool_call",
    "server": "github", "tool": "github.pull_request_read",
    "arguments_sha256": "<hash>", "operation_id": "op-pr42-001"}],
  "iat": 1800000005,
  "exp": 1800000035,
  "jti": "access-pr42-001"
}
```

`V` is bound to one call: the entry AS-1 signed into the ID-JAG, which AS-2 copied. The vMCP accepts it for exactly one `tools/call` whose server, tool, and argument hash match the entry. Single use: the vMCP records the token's `jti` and refuses a second `tools/call` with it. `V`'s expiry limits only when the call can start. The session handshake before it is accepted during `V`'s lifetime, and messages that belong to the call, such as cancellation, progress, or an elicitation reply, are accepted while the call is open, and after `V` expires for a configured grace, within a configured maximum call duration. A cancel can reach a long-running tool without a new `V`. Mecatl sets the grace to the maximum call duration (30 minutes), because the message it sends after `exp` is the call's cancellation, which can come at any point in the call; its gateway client receives no elicitation today (#2821). A `V` held by mecak8s can therefore make only the call the broker just approved, and only once. For why the binding lives in `V` rather than a second token, see [authorization, credentials, and dispatch](mcp-authorization.md#authorization-credentials-and-dispatch).

`V` also carries a **delegated-access marker**. AS-2 emits this claim only after an approved redemption, on this grant or on RFC 8693 token exchange. A wildcard delegate client or `may_act` never earns it. `V` is terminal. In token exchange, AS-2 refuses a token that carries the marker, as subject token or as actor token. So `V` cannot be exchanged for a native-subject token, and it cannot act as native Alice for someone else. The vMCP reads provider credentials only for a token that carries the marker.

`V`'s lifetime does not exceed the ID-JAG's. It also limits how stale an approval can be, because AS-2 checks the approval record only at redemption. Revoking an approval stops new `V`s at once. A `V` already issued keeps working until it expires. Keep `V` short. Disconnecting a provider takes effect at once, because the vMCP reads the credential on every call.

The approval-continuation profile is a convention that AS-2 advertises in its metadata. Under it, a refused redemption carries `access_denied` with `consent_required` and an `error_uri`. The `error_uri` names a pending approval that the user can open.

**Failures.**

| Check | Response | Broker outcome and retry |
| --- | --- | --- |
| 1 | 401 `invalid_client` | Call fails; not retryable. |
| 2–5 | 400 `invalid_grant` (RFC 7523 §3.1) with `invalid_assertion` | Call fails. Not retried, not even with a new ID-JAG. |
| 6a | 400 `invalid_target` | Call fails; a broker bug, because AS-1 copies the broker's `resource` into the claim. |
| 6b | 400 `access_denied` with `resource_denied` | Call fails; a configuration fault. Not retryable with a new ID-JAG. |
| 6c | 400 `access_denied` with `actor_denied` | Call denied. Not retryable with a new ID-JAG. |
| 8, claim not a JSON array, or a member repeated | 400 `invalid_grant` with `invalid_assertion` | Call fails. Not retried, not even with a new ID-JAG. |
| 8, unknown entry type | 400 `invalid_authorization_details` with `unknown_type` (RFC 9396 §5) | Call fails; a broker or configuration fault. Not retryable with a new ID-JAG. |
| 8, a second call entry (the same entry listed twice included) | 400 `invalid_authorization_details` with `single_entry_required` | Call fails; a broker bug. Not retried. |
| 8, no granted entry left (empty grant) | 400 `invalid_authorization_details` with `empty_grant` | Call fails. Not retried; the same details will be refused again. |
| 8, the redemption carries an `authorization_details` parameter | 400 `invalid_authorization_details` with `parameter_not_allowed` | Call fails; a broker bug. Not retried. |
| 8, the call type's hook refuses an entry | 400 `invalid_authorization_details` with `single_entry_required`, `invalid_arguments_hash`, `invalid_method`, or `malformed_entry` | Call fails; a broker bug or a configuration fault. Not retried. |
| 7, 9, external | 400 `access_denied` with `consent_required` and an `error_uri` for a pending approval, under the approval-continuation profile | The existing `mcp_authorization_pending` outcome, with that link. The broker shows the `error_uri` only if the gateway advertises the profile and the `error_uri` is `https` on AS-2's issuer origin. Otherwise the call ends as pending with Mecatl's own text and no link. |
| 7, embedded | 400 `access_denied` with `subject_unknown` | Alice has no account at the gateway: she has never signed in there. The broker returns `FAILED_PRECONDITION` with `subject_unknown`, and mecak8s returns the existing `mcp_authorization_pending` outcome with the embedded gateway's [connect link](#pauses-and-restart). After Alice signs in, the call runs again with a new authorization. Not retryable with a new ID-JAG. *Not yet enforced: until #2592, the call instead ends with the `connection_required` tool error, worded for a user who has never signed in at the gateway and carrying the connect link.* |
| Any `invalid_grant` with no reason code | — | Retry once with a new ID-JAG, for gateways that send no reason codes. If AS-2 refuses again, fail the call as a configuration or gateway error. Show no prompt. |
| Any `access_denied` with no reason code, or with an `error_uri` but no `consent_required` | — | Fail the call. No retry and no prompt. |
| Store unavailable | 503 or `server_error` | A retryable infrastructure failure, never a prompt. |
| Lost response | None received | Request a new ID-JAG from step (7). The broker never re-submits. |

Until Mecatl pins ToolHive v0.67.0 or later (reason codes for ID-JAG redemption refusals, [#7030](https://github.com/stacklok/toolhive/issues/7030)), AS-2 sends `invalid_grant` with no reason code for the `invalid_assertion` cases, so the broker's rule for an `invalid_grant` with no reason code applies: retry once with a new ID-JAG, then fail.

**Why.** AS-2 sends reason codes in `error_description`, as AS-1 does, so the broker can tell a missing approval from a bad assertion. The `error` code says whether a new ID-JAG can help (ID-JAG §4.4.3): `invalid_grant` means the ID-JAG failed a validation rule, and a new one may succeed; `access_denied` means the ID-JAG is valid but the user, client, or actor is not authorized at AS-2, and a new one will not help. The broker does not retry `invalid_assertion`: it mints a new ID-JAG for every call, so a refused one points to a broker bug, a configuration fault, clock skew, or a replayed ID-JAG, and retrying a replay would hide a stolen ID-JAG. The broker never re-submits an ID-JAG; it mints a new one. Single use costs nothing, and it turns a stolen ID-JAG redeemed first by a holder of the broker key into a visible failure of the broker's own redemption. RFC 6749 §5.2 defines `error_uri` as human-readable error information, so it means a pending approval only together with `consent_required`, from a gateway that advertises the approval-continuation profile; outages and bugs then never train users to approve. Mapping and approval are separate facts, and the approval stops a compromised AS-1 from using the gateway credentials of a user who never chose Mecatl; see [gateway modes](mcp-gateway-modes.md#how-as-2-resolves-the-user) and the [implementation companion](implementation.md#external-consent-link).

**Does not prove.** That the agent's ceiling allows the call: the broker checked that. The signed claim fixes which call `V` may make, and step (8a) checks that `V` carries it. Neither shows that the gateway enforces the entry.

**One `V` per call.** Neither the broker nor mecak8s caches `V`. Once step (8a) has passed, the broker returns it to mecak8s's MCP client, which sends the one call it is bound to and then discards it. On a 401 `invalid_token` from the vMCP, before the call ran, the MCP client reports the rejection to the broker, naming the rejected attempt. The broker allows one such retry per attempt it issued: it runs the step (6) checks again and repeats steps (7) and (8) once within the same call, with a new attempt ID. The retry's own attempt cannot be reported rejected again, and the allowance is used up when the retry starts, even if the retry then fails as a retryable error. The broker refuses a rejection report for an attempt it did not issue, has already retried, or issued for a retry, with `PERMISSION_DENIED` and `denied`. Authorizing the same operation again without a rejection report, as after an `svid_expired` renewal or a pause, is a new authorization, not this retry. A retry after the call may have run needs a new authorization and is not automatic; see [pauses and restart](#pauses-and-restart).

**Evidence.** AS-2 records the redemption or denial: ID-JAG `(iss, jti)`, client `mecatl`, native user, actor, resource, the granted entries, and decision.

### (8a) Broker output check

**Input.** The token response from step (8), including its `authorization_details` member, and the entry the broker sent in step (7) for the same attempt. The broker builds that entry from the request that step (6) checked, and dispatch uses that request ([authorization, credentials, and dispatch](mcp-authorization.md#authorization-credentials-and-dispatch)).

**Checks, at the broker,** before it returns `V`:

1. The token response has an `authorization_details` member.
2. The member equals the entry sent in step (7). The two are compared as decoded JSON values, so key order and whitespace do not matter. The broker treats `V` as opaque.

A gateway call with no entry never reaches AS-1: the broker sends one on every gateway call, tool calls and tool listings alike.

**Output.** `V`, returned to the MCP client. The check result, pass or fail with its reason, is recorded in the decision record first.

**Failures.**

| Check | Response | Broker outcome and retry |
| --- | --- | --- |
| 1, member absent | `INTERNAL` with `call_entry_missing` | `V` is discarded and the call fails before it reaches the gateway. A fault: not retried. |
| 2, member differs from the entry sent | `INTERNAL` with `call_entry_mismatch` | As for check 1. Not retried. |

**Why.** AS-1 signs the entry the broker sends, and AS-2 grants a tool-call entry unchanged or refuses it. So the broker can test what AS-2 returned against the call it approved in step (6). It is the only check in this design that compares AS-2's response with what the broker sent. A `V` that drops or changes the entry on the way is refused here, and the gateway never receives it.

**Does not prove.** That the gateway enforces the entry. The vMCP enforces that a `V` serves only the call its entry names, and only once; this check does not replace the vMCP's own check. Nor that the call is allowed: step (6) checked that. The check runs before the token is used, so it does not show what a token already sent to the gateway did.

**Evidence.** The decision record holds the check result (absent, differs, or equal), the ID-JAG `(iss, jti)`, and the `V` `jti`.

### (9) vMCP decision and provider credential

**Input.** From mecak8s's MCP client, `tools/call` with `Authorization: Bearer <V-reviewer>`, the vMCP session ID, and the operation and attempt IDs in the request's `_meta`, under the proposed keys `dev.mecatl/operation` and `dev.mecatl/attempt`. The same IDs go on every message of the call, including the session handshake, the cancellation, and replies to requests the vMCP sends; an error reply carries them in `error.data._meta`. The broker mints the attempt ID with each authorization and returns it with `V` ([audit](audit.md#delivery-protection-and-reconciliation)); the MCP client only passes it on. The run ID travels in trace headers.

**Checks, at the vMCP:**

1. `V`'s `typ` is `at+jwt` or `application/at+jwt`, `iss` is AS-2, the signature verifies, `aud` is this vMCP, and `exp` has not passed (RFC 9068 §4); a request that names a `resource` is checked against it (RFC 8707). A message that belongs to a call this `V` already started, such as a cancellation or an elicitation reply, is accepted after `exp` while the call is open, for the configured grace within the maximum call duration. *The `typ` check is not yet enforced; see the [ToolHive work list](implementation.md#toolhive-work-list).*
2. The session ID, if present, is bound to the same `iss`, `sub`, `client_id`, `act.iss`, and `act.sub`, and the delegated-access marker.
3. The request matches `V`'s `authorization_details` entry. For a `tools/call`: the tool, the server the tool's route at this gateway resolves to, because a `tools/call` request carries no server field, and the [argument hash](#8-as-2-access-token), which the vMCP computes from the request it received before any routing or rewriting. For a `V` issued to list tools: the server and the list method, so a listing `V` cannot start a `tools/call`; because a list request carries no server field either, the vMCP answers it with only that server's tools. `V`'s `jti` has not served a call before; the vMCP records it, with the call it started, until `exp` plus the clock skew or the end of that call, whichever is later, in the memory of the replica that serves the call. The target is one record shared by all replicas. The first release keeps it per replica, a named shortcut in the [ToolHive work list](implementation.md#toolhive-work-list), so a `V` replayed to another replica within its lifetime is accepted until the shared record lands. That record is what lets a later message for the open call be accepted after `V` expires.
4. Its own operation policy allows the tool.
5. `V` carries the delegated-access marker from [step (8)](#8-as-2-access-token). A token without it gets no delegated credential lookup.
6. A provider credential exists under **(gateway, native user, routed provider)**: here `(gateway.example.com, usr-alice-7c1d, github)`. The provider comes from the tool's route, never from the request. The stored row's owner must equal `V`'s native user.

**Output.** The GitHub call made with Alice's GitHub token, and its result. One credential record exists per user and provider, refreshed as a single row with compare-and-swap; the enterprise connector gateway already stores credentials this way. A delegated `V` comes from no interactive gateway login, so every gateway, including a standalone one, must find the credential from the user alone.

**Failures.**

| Check | Response | mecak8s outcome and retry |
| --- | --- | --- |
| 1 | 401 `invalid_token` | mecak8s reports the rejection; the broker issues a new `V`, and the call is retried once. A 401 naming `token_reused` (check 3) is not: the call `V` names may already have run with it, so its outcome is unknown. After `exp` the vMCP answers a spent `V` with `token_expired`, not `token_reused`, so the MCP client writes the `tools/call`, and every handshake request before it, a short margin before `V`'s use-before deadline or not at all; a call not written by then is not sent and not retried. |
| 2 | 404 for the session | mecak8s opens a new vMCP session and retries once with a new `V`. |
| 3 | 403, with `insufficient_scope` or, from ToolHive's vMCP, a JSON-RPC error of code 403 answering the call's request | A broker or MCP client bug: fail the call, do not retry. |
| 4 | Tool error | Returned as a denial; not retried. |
| 5 | Tool error | A broker or gateway bug: fail the call, do not retry. |
| 6, access token expired | — | The gateway refreshes it with the stored refresh token and continues. |
| 6, no row, or refresh no longer possible | An MCP URL-mode elicitation with the gateway's connect link | The existing `mcp_authorization_pending` outcome with that link, shown only if it is `https` on AS-2's issuer origin, so a backend cannot plant a link of its own through the same error; otherwise without the link. If the vMCP refused before running the call, the call was not sent; after Alice connects GitHub, it runs again with a new authorization and passes every check again. A row owned by another user is refused; until the gateway audit (#2570), the refusal is recorded only in ToolHive's log. *Not yet enforced: until #2592, the call ends with the `connection_required` tool error, carrying the link under the same origin check.* |
| 6, refresh or storage failure | 5xx | An unknown outcome: the MCP client cannot tell this 5xx from one returned after the call ran, so it is not retried automatically. A new tool call can be made. |

The answers to checks 1, 2, 3, and 6 (no row) refuse the call before the vMCP runs it, and come in reply to the call's own request: 401 `invalid_token`, 404 for the session, 403 with `insufficient_scope` or a JSON-RPC error of code 403 for that request, and the URL-mode elicitation as the MCP error -32042. Every gateway, embedded or external, answers these cases this way, so the MCP client treats the call as not sent. An elicitation *request* sent while the call is open is not one of these answers: the tool may already be running, so it does not make the call not sent. No answer after the request was written, such as a dropped connection, means the call may have run, and its outcome is unknown ([pauses and restart](#pauses-and-restart)).

A JSON-RPC error that rejects the request itself (-32700, -32600, -32601, or -32602) means the tool did not run, and the call fails. Any other JSON-RPC error, such as -32603, or any other HTTP error status after the request was written, including a 5xx, is also an unknown outcome: the MCP client sees only the status and cannot tell a 5xx the vMCP returned before running the call from one returned after it ran, for example by a proxy or after a crash.

**Why.** The vMCP is the only component that holds the provider credential, so it makes the last check before the provider call and looks the credential up from the validated user alone. The model cannot select another user's credential by supplying a URL, header, audience, or credential selector. If identity, link, connection, or authorization evidence is missing, stale, or revoked, the call fails closed; it never falls back to a service credential, another user, or a more privileged agent.

**Does not prove.** Provider-side effects: neither a successful MCP response nor an authorization record proves them. GitHub sees only Alice's GitHub token, not the ID-JAG, the SVID, or `V`, so the design claims no audit trail from the gateway to the provider.

**Evidence.** vMCP records its decision with the access-token reference `(iss, jti)`, user, actor, tool, outcome, and the reported operation and attempt.

**Correlation.** `V-reviewer` serves one call, so its `(iss, jti)` leads back through AS-2's redemption record and the ID-JAG `(iss, jti)` to AS-1's issuance record. The ID-JAG carries the call entry that AS-1 signed, and `V` copies it, so the operation ID in `V`'s entry is the one AS-1 signed. The operation ID in `_meta`, logged by vMCP as reported, unverified trace context, must match it. Because `act` names only the reviewer, it is also what lets an investigator reach delegation `D42` from a gateway log. Each recipient records only what it verifies or observes.

## Scheduled runs

A scheduled invocation runs without Alice present. Its recorded owner identifies on whose behalf the work was configured; audit records must distinguish scheduled execution from a fresh human request.

A schedule usually outlives the session that created it, and `RT-A42` is revoked when that session closes. A schedule therefore has its own grant from Alice, with an explicit horizon. The broker records the schedule's owner with the grant, and checks a scheduled run's owner against it. Deleting the schedule, signing out everywhere, and the upstream re-check end the grant.

### Schedule setup

**Input.** Setup is a step on a schedule that exists, taken from Alice's client, separate from creating it. Her client sets up a schedule she creates right after creating it; if setup fails, the schedule stays without a grant, and the client retries the setup, not the create. A schedule created any other way, such as by an agent through its schedule tool, carries no access token, so it has no grant until Alice sets it up from her client. Until then its runs open with no grant, as a session open without a token does, list nothing, and have no gateway tools, not even statically declared ones; each such run's fire record says that it ran without a grant. Before setup, the client shows Alice what she is authorizing: the prompt, the trigger, the mode, whether runs may change things, and the definition's ceiling as the most the runs may use. Setup names the version of the schedule Alice reviewed, by its digest; if the schedule changed since, setup is refused before her token is converted, and her client shows her the new version. After setup, it shows which gateway servers the runs can use and which were left out. When Alice sets up the schedule, her client refreshes its access token. The broker runs the [session-open](#3-session-open-and-the-broker-refresh-token) broker check 1 against the schedule's owner, and exchanges the token at AS-1 as at session open. The entry asks for a grant that can be exchanged only for refresh tokens, and sets `expires_at` to the horizon:

```text
authorization_details=[{"type": "https://toolhive.dev/exchange_grant",
  "issuable_token_types": ["urn:ietf:params:oauth:token-type:refresh_token"],
  "expires_at": 1802592000}]
```

**Checks, at AS-1:** session-open checks 1 to 5, with `refresh_token` as the listed output. AS-1 caps `expires_at` at its configured maximum for grants that issue refresh tokens, at most 30 days in ToolHive.

**Output.** A schedule grant bound to `mecatl` and Alice, with the echoed `expires_at` as its horizon. The broker holds it as pending, which no run can use, while setup checks the connections with it (below). Only when that listing has passed and the setup record is accepted does the broker store it under the schedule, with the owner, the reference (source, name, and revision) of the definition the schedule runs, the schedule's ceiling (that revision's ceiling narrowed to the servers that listed real tools), the schedule's tool list (for each of those servers, the tools it listed), and the schedule's digest. Consent is per tool: a ceiling can grant a server whole, so a tool a server adds after setup would otherwise reach unattended runs without Alice seeing it. For a definition that [names MCP tools](mcp-authorization.md#definition-derived-ceiling), a run's limit on a server is the named tools the server also listed at setup: the tool list narrows the definition's list further and never widens it. The tool list is separate from the ceiling: it applies to every instance in the schedule's runs, helpers included, so it needs no narrowing per instance, and the ceilings of other sessions keep their form. Records carry it as its own field, one entry per server, such as `github=create_issue,list_issues`. If the listing or the record fails, nothing is stored and the pending grant is revoked; Alice can retry the setup. The digest covers the schedule's fields that decide what a run does: its prompt and content, mode, whether runs may change things, whether a run carries the previous run's conversation, its model, limits, profile, and environment, but not when it runs. It covers the values the schedule stores, never values a fire fills in, such as the deployment's default model or default limits, so changing a default does not stop schedules. It carries a version, and a schedule is compared under the version it was set up with, so a release that adds a field or changes the encoding does not stop the schedules set up before it. mecak8s's schedule store records that the schedule is set up, with its horizon and digest. A horizon that AS-1 capped is shorter than the one Alice asked for, and Alice is notified to renew before it. Presented at the refresh-token grant, the schedule grant is refused, as `RT-A42` is: with `unauthorized_client` for the broker's client, which is not allowed that grant, and with `invalid_grant` for a client that is.

**Connections.** A run can use only connected connectors: in external mode, the gateway link; in every mode, the provider connection. Setup narrows the schedule to the connectors that are connected while Alice is present, rather than refusing the ones that are not. It lists as a run would, in a broker session of its own that belongs to the schedule's setup, not to a host session or a run. The broker exchanges the pending schedule grant for that session's refresh token, and a root instance of the schedule's definition registers to it. mecak8s, which sends every listing, lists each server in the definition's ceiling as [tool discovery](mcp-authorization.md#authorization-credentials-and-dispatch) describes and reports to the broker which servers listed real tools, and the names of the tools each listed. The broker then closes the session, which revokes that refresh token. The session's records name the schedule and mark it as setup's, so they do not read as a run. A server that lists no tools or only its sign-in tool, or whose listing AS-2 refuses with `subject_unknown` or `consent_required`, is left out of the schedule's ceiling, and Alice is shown which servers were left out; she can connect them and renew. A listing that fails for any other reason fails the setup, which Alice can retry.

**Failures.** As session open's. A schedule recorded for another owner fails at the broker with `session_owned`.

**Why.** Setup is the last moment Alice is present, so it is when Mecatl obtains her authority for runs she will not watch.

**Evidence.** AS-1 records the conversion, as at session open. The broker records the schedule ID, its owner, its definition reference, the schedule's ceiling, marked as reported by mecak8s because mecak8s ran the listing it was narrowed by, the tool list, also reported, the digest and its version, the granted horizon, and the source `jti`, in a setup record, or a renewal record for a renewal. A scheduled run's records reference the schedule's current setup or renewal record where a session's records reference its open record ([write order](audit.md#delivery-protection-and-reconciliation)).

### Scheduled-run session open

**Input.** When the schedule fires, mecak8s calls `OpenSession` with the schedule ID in place of an access token, and the broker allocates a session ID, `A57`, for the run. The broker checks that the owner mecak8s reports for the run equals the owner it recorded with the schedule, and that the digest mecak8s reports for the schedule as it stands equals the one recorded at setup. A schedule changed since setup, in any field the digest covers, needs setup again, and the broker refuses the run with `setup_required`. Because the run carries the digest, a fire that races an edit runs either the old schedule on its own grant or not at all. The run's root instance registers with the source and name recorded with the schedule, at the revision the loader records now, and the broker refuses a root registration that names another definition. The root's ceiling is that revision's ceiling intersected with the schedule's ceiling, so a run never gains a server or tool after setup: a server added to the gateway or connected later, or a tool a server adds, stays out until Alice renews, and a tool renamed since setup only narrows the run. The broker refuses a call to a tool outside the schedule's tool list, and mecak8s leaves such tools out of the run's catalogue. A built-in definition's revision is the Mecatl release, so upgrades never stop a schedule. It then exchanges the stored schedule grant for a child grant that issues ID-JAGs:

```text
POST https://broker.example.com/as/oauth/token
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
subject_token=<schedule grant for sch-nightly-7>
subject_token_type=urn:ietf:params:oauth:token-type:refresh_token
requested_token_type=urn:ietf:params:oauth:token-type:refresh_token
authorization_details=[{"type": "https://toolhive.dev/exchange_grant",
  "issuable_token_types": ["urn:ietf:params:oauth:token-type:id-jag"]}]
client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer
client_assertion=<private_key_jwt for mecatl>
```

**Checks, at AS-1:**

1. Client authentication as `mecatl`.
2. The request is well formed: the token types above and exactly one exchange-grant entry, listing one output other than `refresh_token`.
3. The subject token resolves to a grant for `mecatl` that lists `refresh_token`, is not revoked, and has not expired. A grant that is itself a child, such as a session's refresh token, is refused here.
4. Alice's upstream refresh token passes the [upstream re-check](#upstream-re-check), as in step (7) check 5.

**Output.** A broker refresh token for `A57`, with the same response shape as session open. It expires no later than the schedule grant, and it names the schedule grant as its parent. AS-1 checks the parent on every use, so revoking the schedule grant stops the run's refresh token too. The broker stores it under `A57`. From here the run is an ordinary session: instances register to `A57`, and steps (6) to (9) apply unchanged. When the run ends, mecak8s closes `A57`, which revokes its refresh token.

**Evidence.** The broker records the consent facts the run relies on: the schedule ID, the owner, the definition reference (source, name, and revision), the schedule's ceiling and tool list, the grant's horizon, and the `AuditID` of the schedule's current grant record. An investigator can read who authorized the run and until when from that one record, even after the grant record expires.

**Failures.**

| Check | Response | Retry |
| --- | --- | --- |
| Broker owner check | `owner_mismatch`; AS-1 is not called | No. |
| Broker digest check | `setup_required`; AS-1 is not called | No; the schedule changed since setup and needs setup again. |
| 1 | 401 `invalid_client` | No. |
| 2 | 400 `invalid_request` or `invalid_authorization_details` | No; a broker bug. |
| 3, revoked | 400 `invalid_request` with `revoked` | No; the run does not start. The broker reports `schedule_ended` if it revoked the grant because the schedule was deleted, and otherwise the reason it recorded. |
| 3, past the horizon | 400 `invalid_request` with `grant_invalid` | No. The broker checks the stored horizon first and reports `setup_required`; Alice is notified to renew. |
| 3, not a schedule grant | 400 `invalid_request` with `not_issuable` | No; a broker bug. |
| 4 | As step (7) check 5 | As step (7) check 5. |
| Lost response | None received | Yes: the same request with a new client assertion. The first child is an orphan, usable only with the broker's key, and ends with the schedule grant. |
| Open record not accepted | `UNAVAILABLE` with `record_not_accepted` ([write order](audit.md#delivery-protection-and-reconciliation)); the run's refresh token is discarded and revoked | Yes, as for a lost response. If the record is still not accepted, the run does not start. Its fire record names the reason, and the operator sees the failure in the broker's diagnostics. Alice is not notified, since only the operator can fix the audit sink. A schedule whose misfire policy fires a missed slot retries the fire once after a short delay, with a new fire session, and its fire record marks that attempt as a retry of the slot. A schedule whose policy skips missed slots waits for its next fire. |

At run time no one is expected to be present. A permission ask the run raises waits inside its fire: the owner can answer it while the fire runs, and if no one does, the fire times out at its deadline. A scheduled run has no workspace enrollment: when it starts, it lists the servers in its root's ceiling itself, as [tool discovery](mcp-authorization.md#authorization-credentials-and-dispatch) describes, keeps only the tools setup recorded, and the model never sees a sign-in tool or a connect link. Suppose something has lapsed since setup: a revoked link, a revoked provider credential, authority past its horizon, or a grant the broker no longer holds for a schedule mecak8s's store records as set up. The last is a lapse too, which mecak8s reports as `setup_required`, so such a run fails rather than running without its gateway tools. A listing that returns no tools or only a server's sign-in tool, a listing AS-2 refuses with `subject_unknown` or `consent_required`, a run's broker session closing during its listing, or a call, by the main agent or a helper, answered with `connection_required` or refused with `consent_required`, is such a lapse: a server that listed real tools at setup and lists none now almost always has a lapsed provider, in a deployment without sign-in tools too. Then the listing or call fails closed, the run ends with a "needs owner action" outcome, and Alice is notified. A lapse at the listing means the run does not start. A lapse on a call cancels the run before the model sees the result, which carries no link; the run acted on the grant, so its fire record keeps that authority and records the lapse as how the run ended. The notification links into Mecatl, which starts a fresh fix flow. It does not carry a connect URL, because those can be single-use and short-lived. A provider token that merely expired but can be refreshed is not a lapse: the gateway refreshes it. Nor is a listing that lacks a tool setup recorded, such as one renamed upstream: the run goes on with the tools that remain, its fire record names the missing ones, and Alice is told to renew. Nor is a listing that fails as a retryable infrastructure error, such as a 503 or a timeout, or with a refusal Alice cannot fix, such as a configuration fault: the fire fails as an infrastructure or configuration error, and the schedule's next fire runs as usual.

**Evidence.** mecak8s reports each lapse to the broker, with the server that lapsed and whether the run's listing or a call found it, and the tools setup recorded that the run's listing lacked. The broker checks that the report names a run opened from its schedule's grant, and a server or tools on the schedule's tool list, then records it, marked as reported by mecak8s, with the run's session, its open record, and the schedule's current grant record, as `mecatl_schedule_run_report` ([audit](audit.md#auditevent-profile)). A walk from that record reaches the run's owner and grant as one from the run's open does. The report changes nothing the broker holds, so its record is not waited for, and a run whose broker session has closed still takes one, since the session of a run that a call's lapse ended can close before the report arrives. The fire record and the operator's diagnostics carry the same facts.

Pre-authorization is renewable without recreating the schedule. Renewal is the setup step taken again: it sets up a new schedule grant with a fresh access token while Alice is present. The broker stores the new grant and stops using the old one, which runs out on its own; revoking it would stop runs already in progress. Renewal checks the connections again, so the new grant's ceiling takes in the servers Alice has connected since. Alice is notified before the horizon is reached. Deleting the schedule revokes every grant the broker holds for it.

A saved owner or an available provider connection does not authorize an MCP operation on its own. Each call still passes the broker checks, AS-2 redemption, and vMCP's credential lookup.

## Failure matrix

The failures each step can return: where each is detected, what the user sees, and what it revokes. "Fails closed" means no provider call is made. Configuration faults, such as `invalid_client`, `unauthorized_client`, `invalid_target` from AS-1, and `access_denied` with `resource_denied` from AS-2, fail every affected call until an operator fixes them, and are not listed again.

| Failure | Detected at | Response | User-visible outcome | Revokes |
| --- | --- | --- | --- | --- |
| Expired or invalid AS-1 access token | mecak8s | 401 `invalid_token` | Client refreshes silently once; signs in again if that fails | Nothing |
| Not the owner of `hostS42` | mecak8s | 404 `session_not_found` | Request refused as if the session did not exist | Nothing |
| Workload credential expired | Broker, agent-instance issuer | `UNAUTHENTICATED` | None: mecak8s rereads the rotated token | Nothing |
| Workload not allowed | Broker, agent-instance issuer | `PERMISSION_DENIED` | Every request fails; an operator fault | Nothing |
| Owner mismatch at open | Broker | `owner_mismatch`, recorded; AS-1 is not called | Session open fails | Nothing |
| Session owned by another user, or closed | Broker | `session_owned`, recorded; AS-1 is not called | Session open fails | Nothing |
| Access token already opened a session | AS-1 | `invalid_request` with `token_used` | Client refreshes and retries once | Nothing |
| Access token issued before a user-wide revocation | AS-1 | `invalid_request` with that revocation's reason | Alice signs in again | Nothing more |
| Echoed entry differs | Broker | Open fails | Session open fails | The new `RT-A42`, closing `A42` |
| Audit sink does not accept a record the event waits for | Broker | `record_not_accepted` ([write order](audit.md#delivery-protection-and-reconciliation)) | Session open: the client refreshes and retries once when the open converted its token, and can retry otherwise; see [step (3)](#3-session-open-and-the-broker-refresh-token) for a repeated failure. Schedule setup or renewal fails while Alice is present. A scheduled run does not start. A new helper or team member does not start. A tool call fails and can be retried | The refresh token or schedule grant the event got |
| Registration into a closed or foreign session | Agent-instance issuer | The closing reason's status, or `PERMISSION_DENIED` | Agent cannot start until a new session opens | Nothing |
| Re-registration with a different owner, host session, definition reference or revision, or parent | Agent-instance issuer | `ALREADY_EXISTS` | Agent cannot start | Nothing |
| Root registration of a non-root-eligible definition | Agent-instance issuer | `PERMISSION_DENIED` | Session cannot start with that definition | Nothing |
| Definition name or depth beyond the caps | Agent-instance issuer | `INVALID_ARGUMENT` | Child agent cannot start | Nothing |
| SVID expired | Broker, AS-1 | `UNAUTHENTICATED` with `svid_expired`; AS-1: `invalid_request` with `actor_token_expired`, reported as `svid_expired` | None: renewed and retried once | Nothing |
| SVID invalid, instance not registered to the session, or its session closed or owned by another user than the grant's | Broker, AS-1 | `PERMISSION_DENIED`, `invalid_request` with `denied` | Call denied | Nothing |
| The actor check needs an approval | AS-1 | `invalid_request` with `approval_required`, reported as `denied` | Call denied; Mecatl has no per-agent approval flow yet | Nothing |
| Run bound to another instance, a root run from a child instance, or delegation not reported | Broker | `PERMISSION_DENIED` | Call denied | Nothing |
| Run owner differs from the grant's recorded owner | Broker | `PERMISSION_DENIED`, recorded | Call denied | Nothing |
| No gateway routes the server, or ceiling denies the tool | Broker | `PERMISSION_DENIED` | Call denied | Nothing |
| Inconsistent delegation report | Broker | `PERMISSION_DENIED`, `ALREADY_EXISTS` | Delegated task cannot call tools | Nothing |
| Session closed or past its hard expiry | Broker | `session_closed`, with its status from error reasons | A new session opens on Alice's next request. An open refused with `session_closed` gets 404 if mecak8s no longer has the session, and 503 otherwise; a create, fork, or clear gets 401 | Already revoked |
| Grant revoked by sign out everywhere | Broker | `signed_out`, with its status from error reasons | Run stops; Alice is signed out | Already revoked |
| Schedule grant presented to an ID-JAG exchange, or a broker refresh token used to open a scheduled run | AS-1 | `invalid_request` with `not_issuable` | Call or run fails; a broker bug | Nothing |
| Company IdP refuses the refresh | AS-1 | `invalid_request` with `upstream_revoked` | Every agent and schedule for Alice stops; she is signed out | All of Alice's grants and client refresh tokens |
| Upstream refresh token past its recorded expiry, missing, or refused after an ambiguous refresh | AS-1 | `invalid_request` with `owner_action_required` | "Needs owner action": Alice signs in again | All of Alice's grants and client refresh tokens |
| Company IdP unreachable or 5xx, or the refresh lease timed out | AS-1 | 503 | This call fails as retryable; later calls retry | Nothing |
| AS-1 refuses the combination | AS-1 | `invalid_request` with `denied` | Call denied | Nothing |
| No consent link (external) | AS-2 | `access_denied` with `consent_required` | `mcp_authorization_pending` through "Allow Mecatl" | Nothing |
| User unknown at the gateway (embedded) | AS-2 | `access_denied` with `subject_unknown` | `mcp_authorization_pending` with the embedded gateway's connect link; until #2592, the `connection_required` tool error with that link | Nothing |
| Gateway refuses the acting agent | AS-2 | `access_denied` with `actor_denied` | Call denied | Nothing |
| ID-JAG reused where the issuer requires single use | AS-2 | `invalid_grant` with `invalid_assertion` | Call fails; a broker bug or a stolen ID-JAG | Nothing |
| `V` rejected by vMCP | vMCP | 401 `invalid_token` | None: mecak8s reports it, and the call is retried once with a new `V` | Nothing |
| `V` already used for a call | vMCP | 401 `invalid_token` naming `token_reused` | Call fails as an unknown outcome and is not retried: the call `V` names may have run with it; a stolen `V` | Nothing |
| Call does not match `V`'s binding | vMCP | 403, with `insufficient_scope` or a JSON-RPC error of code 403 | Call fails; a broker or MCP client bug, or a stolen `V` | Nothing |
| `V` lacks the entry the broker sent, or its entry differs ([step (8a)](#8a-broker-output-check)) | Broker | `INTERNAL` with `call_entry_missing` or `call_entry_mismatch` | Call fails before the gateway; a broker, AS-1, or AS-2 fault | Nothing |
| vMCP session rejected | vMCP | 404 | None: one retry with a new session | Stored session ID dropped |
| vMCP policy denies the tool | vMCP | Tool error | Call denied | Nothing |
| No provider credential | vMCP | MCP URL-mode elicitation with the connect link | `mcp_authorization_pending`; Alice connects GitHub; until #2592, the `connection_required` tool error with that link | Nothing |
| Provider credential refresh or storage failure | vMCP | 5xx | Unknown outcome; not retried automatically. A new tool call can be made | Nothing |
| Dispatch happened, no completion observed | Broker | Unknown outcome | Reported as unknown; not replayed | Nothing |

## Error reasons

RFC 8693 §2.2.2 requires `invalid_request` for any subject or actor token that is invalid or unacceptable by policy, so the error code alone cannot tell the broker what to do. AS-1 and AS-2 therefore start `error_description` with a reason code, either alone or followed by a colon and text: `error_description=revoked`, or `error_description=revoked: grant revoked`. The broker parses both forms, and treats an `error_description` that does not match `^[a-z_]+(: .*)?$` as no reason. RFC 6749 §5.2 limits `error_description` to the characters `%x20-21 / %x23-5B / %x5D-7E`, so the text never contains `"` or `\`; reason codes are lowercase letters and underscores. For grants, AS-1 returns only `token_used`, `revoked`, `parent_revoked`, `not_issuable`, and `grant_invalid` for an unknown, expired, or other client's grant, besides the reasons of the upstream re-check and the actor checks. At ID-JAG issuance it also returns `upstream_subject_missing`, `sub_id_missing`, `dpop_not_supported`, and `bound_elapsed`. The actor check returns `actor_token_expired`, `approval_required`, and `denied`; there is no `svid_expired` at AS-1. For a refused subject token at session open it returns `subject_token_invalid`, `subject_token_audience`, `subject_token_source_client`, or `subject_token_offline_access`. The broker carries the reason in a gRPC `google.rpc.ErrorInfo` detail, and mecak8s maps it to an outcome.

| Reason | Returned by | Broker gRPC status | mecak8s outcome |
| --- | --- | --- | --- |
| `subject_invalid` | Broker, for AS-1's `subject_token_invalid` at session open | `UNAUTHENTICATED` | Ask the client to refresh its access token and retry once. |
| `subject_token_audience`, `subject_token_source_client`, `subject_token_offline_access` | AS-1, session open | `INTERNAL` | Fail the open; a configuration fault: the token's audience or client is not allowed for `mecatl`, or the signing-in client did not request `offline_access`. |
| `grant_invalid` | AS-1 | `INTERNAL` | Fail the call; the broker checks the stored expiry first, so this is a broker bug or clock skew. |
| `token_used` | AS-1, session open | `UNAUTHENTICATED` | Ask the client to refresh its access token and retry once. |
| `record_not_accepted` | Broker, when its audit sink does not accept a record the event waits for ([write order](audit.md#delivery-protection-and-reconciliation)) | `UNAUTHENTICATED` for an open, schedule setup, or renewal that converted the request's token; `UNAVAILABLE` otherwise | A converted open, a schedule setup, or a renewal: as `token_used`, or 503 `identity_broker_unavailable` when it repeats the same caller's failure within a minute ([step (3)](#3-session-open-and-the-broker-refresh-token)); either way the token is spent, and the client refreshes it before retrying. A scheduled run's open: as its [failures](#scheduled-run-session-open) say. Any other open, an ID-JAG, or a call: fail as a retryable infrastructure error. A new helper's or team member's first registration or delegation report: not retried, it does not run. The root's registration, re-registrations, and re-reports are retried as [step (4)](#4-agent-instance-jwt-svid) and the [delegation report](#delegation-report) say. |
| `owner_mismatch` | Broker, session open | `PERMISSION_DENIED` | Fail the open with 403 and the client code `identity_broker_session_refused`; a mecak8s pairing bug. |
| `session_owned` | Broker, session open | `PERMISSION_DENIED` | Fail the open with 403 and the client code `identity_broker_session_refused`; a mecak8s pairing bug or a closed session ID reused. A create naming an explicit session ID that another owner's broker session holds is refused before saving, as for an ID that is taken. |
| `session_closed` | Broker | `FAILED_PRECONDITION` | Open a new broker session on the user's next request. At session open: 404 `session_not_found` if mecak8s no longer has the session, and 503 `identity_broker_unavailable` otherwise; a create, fork, or clear, whose session is not saved yet, gets 401 as for a refused token ([step (3)](#3-session-open-and-the-broker-refresh-token)). |
| `no_grant` | Broker | `FAILED_PRECONDITION` | Fail the call: the session was opened without the user's access token. The user's next request that carries one opens it again and converts the token. |
| `signed_out` | AS-1, broker | `FAILED_PRECONDITION` | Stop the run; the client shows the user as signed out. At session open: 401, and the client signs in again. |
| `upstream_revoked` | AS-1, broker | `PERMISSION_DENIED` | Stop the run; the client shows the user as signed out. At session open: 401, and the client signs in again. |
| `schedule_ended` | Broker | `FAILED_PRECONDITION` | The schedule was deleted; its run does not start. |
| `setup_required` | Broker; mecak8s for a lost grant | `FAILED_PRECONDITION` | A scheduled run's schedule needs setup again: it changed since setup, its horizon passed, or the broker no longer holds the grant of a schedule recorded as set up. The run does not start and ends with "needs owner action"; the client offers to set the schedule up again, since signing in again would not help. Not `owner_action_required`, which means signing in again at AS-1. |
| `owner_action_required` | AS-1, broker | `FAILED_PRECONDITION` | New outcome `mcp_owner_action_required`, next to `mcp_authorization_pending`: the user must sign in again. At session open: 401, and the client signs in again. |
| `revoked`, `parent_revoked` | AS-1 | The status of the reason the broker recorded | Not shown as such. The broker reports the reason it recorded when it revoked the grant, or that AS-1's upstream re-check reported. If the session holds a newer refresh token, the broker retries once with it. If it holds no newer token and recorded no reason, the broker treats the token as lost: it closes the session with `session_closed` and reports that. |
| `not_issuable` | AS-1 | `INTERNAL` | Fail the call; a broker bug. |
| `svid_expired` | Broker; also AS-1's `actor_token_expired`, which the broker reports as `svid_expired` | `UNAUTHENTICATED` | Renew the SVID and retry once; not shown to the user. |
| `approval_required` | AS-1 | `PERMISSION_DENIED` | Deny the call. The broker reports it as `denied`, because Mecatl has no per-agent approval flow yet. |
| `denied` | AS-1, broker | `PERMISSION_DENIED` | Deny the call. |
| `upstream_subject_missing`, `sub_id_missing` | AS-1 | `INTERNAL` | Fail the call; a configuration fault: the target requires a claim the grant never recorded. |
| `dpop_not_supported` | AS-1 | `INTERNAL` | Fail the call; a broker bug. |
| `bound_elapsed` | AS-1 | `INTERNAL` | As `grant_invalid`: the grant ended while the actor validator ran. |
| `consent_required` | AS-2 (`access_denied`) | `FAILED_PRECONDITION` | The existing `mcp_authorization_pending` outcome, using the `error_uri` AS-2 returned, when the gateway advertises the approval-continuation profile. |
| `invalid_assertion` | AS-2, only with `invalid_grant` | `INTERNAL` | Fail the call; a broker bug. No retry with a new ID-JAG. |
| `subject_unknown` | AS-2 (`access_denied`) | `FAILED_PRECONDITION` | The existing `mcp_authorization_pending` outcome, with the embedded gateway's [connect link](#pauses-and-restart): the user must sign in at the gateway once. Not `mcp_owner_action_required`, which means signing in again at AS-1. Mecatl offers no link for an external gateway, so there the call fails. For a listing, the session's workspace enrollment stays pending and presents the link instead. *Not yet enforced: until #2592, the call ends with the `connection_required` tool error carrying the link; the logged broker reason tells it apart from a missing provider connection.* |
| `actor_denied` | AS-2 (`access_denied`) | `PERMISSION_DENIED` | Deny the call, as for `denied`. |
| `resource_denied` | AS-2 (`access_denied`) | `INTERNAL` | Fail the call; a configuration fault. |
| `call_entry_missing`, `call_entry_mismatch` | Broker, [step (8a)](#8a-broker-output-check) | `INTERNAL` | Fail the call before it reaches the gateway; not retried. |
| HTTP 503, or 429, 502, or 504 from a proxy or rate limiter, or the error code `server_error` or `temporarily_unavailable` | AS-1, AS-2 | `UNAVAILABLE` | Fail the call as a retryable infrastructure error, not a denial or a configuration fault. At session open, a 502 or 504 follows the lost-response rule of [step (3)](#3-session-open-and-the-broker-refresh-token). |
| `invalid_client`, `unauthorized_client`, `invalid_target`, `access_denied` with no reason, or any other refusal with no reason | AS-1, AS-2 | `INTERNAL` | Fail the call; a configuration fault or broker bug. For an AS-2 `invalid_grant` with no reason code, see [step (8)](#8-as-2-access-token). |

A scheduled run has no client to show anything to: for every revocation reason except `schedule_ended`, it ends with "needs owner action" and Alice is notified.

## Lifetimes and renewal

An agent instance keeps its identity across runs. Each credential's lifetime is independent:

| Credential | Ends when | Renewed or replaced | By |
| --- | --- | --- | --- |
| AS-1 access token | AS-1 policy; short. Expiry ends API authentication, not the broker session. | Before expiry and before each session open, with the client refresh token. | Client |
| Client refresh token | AS-1 policy, sign out everywhere, or an upstream revocation or owner-action outcome. | Sign in again. | Alice |
| Workload credential | Expiry. | Before it expires. | Kubelet; mecak8s rereads the file |
| Agent-instance SVID | Expiry. | When less than half its lifetime remains, on the next use; the old one stays valid until its `exp`, while the instance stays registered to the same session. One renewal per instance at a time; the `ag_` identifier and the ceiling do not change. | Agent-instance issuer |
| Client assertion | After one use. | Every token-endpoint request. | Broker |
| `RT-A42` | Hard expiry, session close, sign out everywhere, or the upstream re-check. Losing it closes `A42`. | Never renewed; a new broker session for `hostS42`, opened with a fresh access token. | mecak8s and broker |
| Schedule grant | Its horizon, schedule deletion, sign out everywhere, or the upstream re-check. | Never extended. Renewal sets up a new grant while Alice is present; the old one runs out. Alice is notified before the horizon. | Alice |
| Upstream refresh token | IdP expiry or revocation. | At most once per re-check interval, at an ID-JAG exchange or scheduled-run open; one refresh per user at a time. | AS-1 |
| ID-JAG | Short lifetime. | Never renewed or re-submitted; one per `V`. | Broker |
| `V` | One call, a short lifetime, and single use: the vMCP records `jti` and refuses a second. AS-2 caps it at five minutes, ToolHive's limit for marked tokens, and at the ID-JAG's remaining validity. | Never renewed; a new `V` for every call, and one more within the same call after a 401. | Broker, through steps (7) and (8) |
| Key sets: AS-1's, AS-2's, the agent trust bundle, and the cluster JWKS | Operator rotation. | On an unknown `kid`, rate-limited, and periodically. | Each verifier |
| The broker client's configured key set (not `jwks_uri`) | Operator rotation. | Registered again at each server, which reads it only then; a hosted AS-1 registers it at process start. | Operator, or mecak8s at startup |
| Consent link | Revocation in the gateway UI or by Mecatl. | The user links again. | Alice |
| Provider credential | Provider expiry or revocation. | Refresh at the gateway, or the user connects again. | Gateway, or Alice |

When a renewal fails, the credential's users fail closed: a workload credential with `UNAUTHENTICATED`, an agent-instance SVID by failing that instance's calls, `V` with step (7) or (8)'s outcome, and tokens signed with a rotated key are rejected until the verifier's key-set refresh succeeds.

The example times are illustrative, not selected defaults: `J-reviewer` is valid `1800000001..1800000121`, `V-reviewer` `1800000005..1800000035`. `RT-A42`'s hard expiry and a schedule grant's horizon bound how long Mecatl acts without a fresh sign-in; the company IdP administrator should know them.

Closing or revoking the session revokes `RT-A42`, and the broker issues no further ID-JAG or `V` for it. vMCP sessions belong to the instance and user, not the broker session: they survive a replacement broker session and end when the instance ends or the user's grants are revoked. A recipient validating only a self-contained token may still accept an already-issued `V` until it expires.

## Sign-out and revocation

Signing out of one client and stopping Mecatl's agents are different actions.

| User action or event | What ends | What remains |
| --- | --- | --- |
| **Sign out** in the TUI or Studio | That client's own AS-1 tokens, revoked at AS-1. | Running agents and schedules. Their authority is held by the broker, not by the client. |
| **Sign out everywhere** | Every agent acting for Alice: live runs stop, tool calls parked for authorization are cancelled, broker sessions and their refresh tokens are revoked, each of her schedule grants is revoked, and every client's AS-1 refresh tokens and her AS-1 login sessions are revoked. | Transcripts. Each schedule stays configured; its next run ends with "needs owner action" until Alice renews it. |
| **The company IdP disables Alice's account or revokes her grants** | The same as sign out everywhere, within one re-check interval: AS-1 triggers the broker's sign-out-everywhere path. | Transcripts. |
| **Alice's upstream refresh token expires or needs her action** | The same, with "needs owner action" as the reason. | Transcripts. |
| **Closing a session** | That session's refresh token, revoked at AS-1 (retried until confirmed); local use stops at once. | Other sessions and schedules. |

**Sign out everywhere.** The steps, whether the client starts them or AS-1 does:

1. The broker revokes every grant it holds for Alice, her sessions' refresh tokens and her schedule grants, and records the reason with each. AS-1 records Alice's revocation time and reason, revokes every client's AS-1 refresh tokens, and ends her AS-1 login sessions, all in one transaction. From then on, AS-1 refuses any of her grants created no later than that time, which also ends grants the broker no longer holds, such as an orphan from a lost response. Session open and schedule setup refuse any access token whose `iat` is not later than that time. Issued access tokens still authenticate API requests until they expire, but can no longer open sessions or set up schedules. For `upstream_revoked` and `owner_action_required`, the next sign-in must go through the company IdP and bring a new upstream refresh token.
2. The broker issues no further ID-JAG or `V` for Alice, and mecak8s cancels the in-flight tool calls of her sessions and drops her vMCP session IDs.
3. mecak8s cancels each session's live run and any tool call parked for authorization. When the client starts sign-out, it calls Mecatl before clearing its own tokens. When AS-1 starts it, the broker tells mecak8s: in process while the broker is a modulith, through a revocation event once it is a separate service.

Today every session has one owner, so this ends each of her broker sessions. Revocation is by user, so a later [shared session](run-owner.md) would keep running for its other members. Runs and broker state can live on different replicas, so the revocation must reach every replica that serves one of Alice's sessions. Whether a durable revocation marker checked when a session lease is renewed, or shared broker state, does this is an implementation choice.

### Upstream re-check

AS-1 keeps one upstream refresh token per user, from her most recent sign-in at the company IdP, and re-checks it on behalf of every grant it holds for her; a client signing out does not remove it. AS-1 obtains it at sign-in ([step (1)](#1-as-1-access-token)) and records when it expires: the IdP's `refresh_expires_in` where the IdP sends one, otherwise the configured maximum for that IdP. Every ID-JAG exchange and scheduled-run session open compares the current time with that recorded expiry, which needs no call to the IdP. Reaching it ends Alice's authority with reason `owner_action_required`, through the sign-out-everywhere path above. If the IdP issued no refresh token at sign-in, every exchange ends the same way, unless the operator has turned off the re-check for that IdP ([configuration](#configuration)).

At an ID-JAG exchange or a scheduled-run session open, when the re-check interval has passed, AS-1 refreshes the upstream token first:

1. AS-1 takes a lease on Alice's upstream token and records that a refresh is in flight before calling the IdP. Other exchanges for Alice wait for the lease; if it times out, they fail closed with a 503 and retry later. A waiter that resumes re-reads its grant first, so it returns the grant's revocation reason if the lease holder revoked it.
2. AS-1 calls the IdP, then stores the new token, rotated or not, and clears the in-flight record.
3. If AS-1 crashed or lost the response while a refresh was in flight, it cannot know whether the IdP rotated the token. The next refresh's `invalid_grant` is then treated as "needs owner action", never as revocation.

The IdP's answer decides what happens:

| IdP answer | AS-1 action | Outcome |
| --- | --- | --- |
| Success | Stores the new token, records the time | The exchange continues. |
| `invalid_grant` before the recorded expiry, after a clean previous refresh | Runs the sign-out-everywhere path with reason `upstream_revoked`, and discards the upstream refresh token | The account was disabled or its grants revoked: the same as sign out everywhere. |
| `invalid_grant` at or after the recorded expiry, or after an ambiguous previous refresh (this row wins when both apply) | Runs the sign-out-everywhere path with reason `owner_action_required`, and discards the upstream refresh token | "Needs owner action": Alice signs in again. Not reported as a disabled account. |
| Network error or 5xx | Nothing | That exchange fails closed with a 503; the next one retries. |

A revoked grant stays revoked whatever its reason: signing in again starts a new session or sets up the schedule's grant again, and never revives the old grant. The reason only decides what Alice is told. Until she signs in again, AS-1 holds no upstream refresh token for her, so any exchange fails closed.

This works with any IdP that issues refresh tokens and needs no IdP-specific events. It catches account disable and administrator revocation within about one re-check interval; it does not catch a plain sign-out at the company IdP. The interval is not selected; it bounds how long a disabled account can keep acting.

**What remains after revocation.** Issued ID-JAGs and AS-2 access tokens cannot be revoked. The broker stops using them at once, but a `V` already issued stays valid at the gateway until it expires, and the vMCP does not check for revocation. Keep both lifetimes short.

## Sessions at the vMCP

Each agent instance has its own vMCP session (`Mcp-Session-Id`) for each user it acts for. mecak8s's MCP client, which sends the calls, creates it on the instance's first MCP call and closes it when the instance ends or the user's grants are revoked, so backend state such as an open page or a selected repository carries across that instance's runs. The session outlives each call's `V`: every `V` for the same user and instance names the same `iss`, `sub`, `client_id`, and `act`.

- Sessions are never shared between instances.
- The vMCP binds each session to the user and the acting instance: `V`'s `iss`, `sub`, `client_id`, `act.iss`, `act.sub`, and delegated-access marker. A token naming another instance in its `act` cannot use the session.
- The run is not part of the session or token; the run ID travels in trace headers.
- The MCP client stores each session ID under the instance, gateway, and user, not the broker session, so a [shared session](run-owner.md) never hands one user's backend state to another, and a replacement broker session keeps the instance's vMCP sessions. After a restart it reattaches. When the vMCP reports the session gone, the MCP client creates a new one. A wedged session can be reset explicitly.
- An instance has at most one active run at a time; Mecatl rejects a second concurrent run on the same session or child. Runs of one instance therefore never share a vMCP session concurrently. If that rule ever changes, session assignment must be revisited.

## Pauses and restart

The broker's session reference is separate from the host session ID. A broker session has no incarnation of its own: it carries its root host session's [incarnation](agent-definitions.md#definitions-and-executing-instances), which is also the main agent-instance incarnation. An existing stable broker session can recover a new process-local attachment through continuity checks. Those references do not combine user, agent, definition, and authority into one record.

Workload-only session access checks the exact authenticated workload and configured deployment. It never takes the owner from a workload's assertion: an owner mecak8s reports is only compared with AS-1's record, and a mismatch refuses. A replacement Pod with the same workload identity can serve the existing partition; a different identity cannot assume access.

An approval wait or provider-connection pause leaves the current run unfinished. Before dispatching the pending operation, mecak8s asks the broker to authorize it again, and the broker checks it against the applicable policy. Connecting a provider account does not approve the pending operation.

**Connect link.** A user AS-2 has never seen (`subject_unknown`, [step (8)](#8-as-2-access-token)) connects through a link on the embedded gateway's host, under AS-2's issuer. The link is the same for every user. Each open starts a fresh sign-in at AS-2 through the connect client: a confidential client at AS-2 that only the connect link uses, registered with a new ID and secret at each start while AS-2 trusts AS-1. It asks for `openid` only, with a fresh state and PKCE challenge, and returns to a callback on AS-2's origin, separate from workspace enrollment's. AS-2 shows no ToolHive consent page for this client: it runs the company IdP, normally silent, and each provider's consent, which creates the user and their connections. The callback shows a static page: with a code, it tells the user to go back and retry the call, and that being asked to connect again means they signed in with a different company account, which they sign out of before opening the new link; with an error, such as a cancelled company IdP sign-in, it says the sign-in did not complete. A cancelled or failed provider is skipped: the sign-in still returns a code, without that provider. Mecatl redeems nothing: it keeps no state for the sign-in, discards the state and PKCE verifier, and never exchanges the code, so AS-2 issues no token for it. Whoever signs in through the link is connected under their own user. A workspace enrollment parked on `subject_unknown` presents the same link, and its next listing is the check in the same way. The retried call is the check: AS-2 resolves its user from the ID-JAG's `upstream_subject` ([identifying claim](#identifying-claim)), so when someone else signed in, the user who asked is still unknown, and the retry ends with the link again. Opening the link needs no authentication. *Not yet enforced: the link is unbound, so whoever signs in through it is signed in and connected, and the user who asked learns of a mismatch only on the retry. This lasts until stacklok/toolhive#7411, under which AS-2 refuses a sign-in by someone other than an expected user, passed to it authenticated. Mecatl then passes the expected identity, sealed (#3049). Until then the connect client skips ToolHive's consent page as an accepted stopgap, so a link opened from outside a page, such as a forwarded link the user clicks in a native app, connects the clicker's own accounts with no click, and with no action at all when their company IdP session is live and they approved the providers before. A web page that sends the browser to the link, or straight to AS-2's authorization endpoint, gets ToolHive's consent page back: Mecatl asks for it when the browser's `Sec-Fetch-Site` header names another site, and a browser that sends no such header is not covered. It also lets a returning user who opens the link, forwarded or not, while their browser is signed in to a different provider account, replace the credentials stored for them at that provider, with no prompt when their company IdP session is live and that provider account already approved the app; their later gateway calls then act as that other provider account. The link's sender still gets no token. Nothing in the binding checks which provider account signed in, only the company identity. After #3049, a sign-in without a valid expected identity is refused, or no longer skips ToolHive's consent page, depending on where #3049 attaches the binding; the exemption of the whole client is temporary. Until #2772, the link is not rate limited, and AS-2's authorization routes are limited only by ToolHive's cap of 10 pending authorizations per second per replica at `/oauth/authorize`.* Mecatl offers the link for the embedded gateway only. A connect link a backend or gateway sends through a URL elicitation is a different link: Mecatl shows it only on AS-2's issuer origin ([step (9)](#9-vmcp-decision-and-provider-credential)), comparing scheme, host, and port, with a default port equal to none. Mecatl's own link does not go through that check, and is on that origin anyway.

After restart, recovering credentials is not enough to continue safely. Recovery must restore `A42` and its workload and host binding, find `RT-A42`'s AS-1 record still valid, and reestablish the registered actors and the unfinished execution, including each run's owner. If `RT-A42` has expired or been revoked, tool calls fail closed until a new session open supplies fresh authority. The harness decides whether execution resumes; the broker authorizes subsequent calls.

Under the [identity and selection continuity rules](agent-definitions.md#identity-continuity-across-runs-and-restarts), continuation retains the unfinished run's original bounds. With the authority work in place, the broker rechecks the stored effective ceiling; the harness retains its run and delegation restrictions. Credential renewal does not widen recovered authority.

An operation that may have been dispatched but has no recorded completion has an unknown outcome. Restoring credentials does not make replay safe. mecak8s's MCP client, which sends the calls, records each operation ID and argument hash before its first dispatch attempt, keeps the record across restarts, and never sends a recorded operation again automatically; a single-use `V` makes a replay with the same token fail at the vMCP as well. Reconciliation requires evidence about the original operation, such as provider status or an idempotency mechanism.

## Identifying claim

Two claims identify Alice. They answer different questions.

- **Session ownership** uses `sub_id`: the issuer and subject the company IdP gave AS-1. mecak8s's owner key, the broker's session-open owner check (broker check 1 in [step (3)](#3-session-open-and-the-broker-refresh-token)), AS-1's owner comparison in SVID check 8, the broker's run-owner check, and audit's owner fields all read it. Only AS-1's application registration is involved, so a per-application `sub` is enough.
- **The gateway** uses `upstream_subject`. AS-2 finds the local user from the ID-JAG's `upstream_subject` and compares it with the user who approves Mecatl. AS-1 and AS-2 are different application registrations, so the claim must be the same in both. Before deployment, choose it for each company IdP and configure it as ToolHive's subject claim at AS-1 and AS-2: `oid` for Entra; `sub` for an IdP whose `sub` is the same across applications, such as Okta or Google.

On Okta, Google, and Keycloak both claims carry the same value. On Entra they differ, because Entra gives each application registration its own `sub`. If AS-1's Entra registration is replaced, every user gets a new `sub` and loses access to their sessions until the owners are remapped. The data is not deleted and no access is exposed. With ToolHive's subject claim set to `oid`, AS-1's own subjects survive the change, so owners can be remapped through them. Rotating the registration's secret or certificate does not change `sub`.

AS-2 stores each user's company identity with the IdP issuer and claim it was created under, and resolves an `upstream_subject` only to an identity stored under the same issuer and claim. Changing AS-1's company IdP or identifying claim, which AS-2 takes from AS-1's, therefore gives every user a new gateway user, who connects their providers again; the old users stay in the store, unreachable. *Not yet enforced: an identity stored before ToolHive recorded the issuer and claim is accepted under any issuer and claim until its user next signs in at AS-2, which records the current ones. ToolHive tracks closing this in stacklok/toolhive#7360.*

## Configuration

The broker reads its own configuration file, named by one deployment flag, and validates it itself. The file holds the broker's keys, the agent trust domain, and one entry per gateway: its kind (embedded or external), AS-2's issuer and token endpoint, the vMCP resource, and the servers the gateway routes. mecak8s checks that each routed server is one of its configured MCP servers. The agent trust domain is configured, never defaulted: it is `act.iss` in every ID-JAG, and external approvals name it ([step (7)](#7-id-jag-from-as-1)).

Every signing key, and every secret that protects an authorization server's opaque tokens, such as its HMAC secret, is supplied by the operator, never generated at runtime. Each signing key accepts fallback keys, so it can rotate while verifiers still hold the old key. The broker client's public key set is an operator-supplied file that holds the old and new keys during rotation.

None of the values below is selected. Each bounds a risk the operator should know:

- **Lifetimes:** AS-1's maximum for grants that issue ID-JAGs, which bounds `RT-A42`'s hard expiry, and for grants that issue refresh tokens, which bounds a schedule's horizon; the ID-JAG lifetime, the `V` lifetime, which bounds how long a `V` taken from mecak8s stays usable (five minutes at most, ToolHive's limit for marked tokens, and no longer than the ID-JAG's remaining validity), the maximum call duration and the grace after a `V`'s expiry, which together bound how long the vMCP accepts messages for a call after its `V` expires, and the maximum SVID and workload-credential lifetimes. The broker's client-assertion lifetime is at most 60 seconds, and ToolHive's bound on it is fixed (step (5), check 5).
- **Clock skew**, and the margins derived from it: how long used ID-JAG and `V` `jti` values are kept past `exp` (a `V`'s, at least until the call it started ends). ToolHive fixes the skew it allows on a client assertion at 60 seconds.
- **Upstream re-check:** the re-check interval, the maximum upstream refresh-token lifetime per IdP when the IdP sends no `refresh_expires_in`, and the lease timeout for a refresh in flight.
- **Key refresh:** the rate limit on refreshing a key set after an unknown `kid`.
- **Closed sessions:** how long the broker keeps closed-session records. Session IDs must be unguessable and never reused, so a record kept for less than forever relies on the ID space alone.
- **IdPs without refresh tokens:** a per-IdP setting that skips the upstream re-check. It is off by default; with it on, a disabled account keeps acting until each refresh token's hard expiry.
- **IdP outage:** with no tolerance, every exchange fails closed once the re-check interval has passed while the company IdP is down. A grace period would keep agents working through a short outage, at the cost of a disabled account acting for that much longer.

## Later work

These are not part of the identity work. Run grants and the agent ceiling at the gateway come with the authority work; the rest are options, not selected.

**Ownership on `upstream_subject`.** mecak8s's `--oidc-owner-identity` would take `upstream_subject`, with an `(iss, claim)` allowlist; the broker's owner check, AS-1's owner comparison in SVID check 8, and the run owner follow. Owners stay the same where the claim is `sub` and move from `sub` to `oid` on Entra, a one-time remap. Owners would then survive replacing AS-1's Entra registration.

**Session-bound access token.** When a session is created, the user's client could silently refresh its AS-1 token with an entry naming that session, and use that token for it. The broker would then convert only a token bound to the session being opened. AS-1 would have to carry the client's session reference into the token without interpreting it, so that it still does not know Mecatl's sessions. The client, not only mecak8s, would witness the pairing, and a stolen access token would work for one session instead of the whole API. It needs `authorization_details` at AS-1's refresh grant, a session-bound token per session in the TUI and Studio, and a two-step session open. It changes nothing downstream of `RT-A42`.

**Run grants.** The [authority work](implementation.md#order-of-work) replaces the session's standing refresh token with a grant for each run, minted when the run starts from a fresh access token that arrives with the user's request. Sessions of users who are not present then carry no authority. Schedules keep their own authority. A compromised mecak8s could still turn any fresh token the user sends into a run of its choosing, one run per token; only a key held by the client and signing each run's start would prevent that.

**Signed session assertion.** AS-1 could return a signed session assertion JWT instead of a refresh token. It needs less authorization-server work but still requires the AS-1 record for revocation and one-conversion checks, and is an extension to the ID-JAG profile.

**Stronger agent-instance SVIDs.** Two strengthenings:

- **Owner claim.** The SVID names the owner of the session it was issued for, and the `ag_` identifier, so AS-1 can compare the owner with the grant's `sub_id` without asking the broker's registry. AS-1 still does not learn the session. It is still issued on mecak8s's word. Deregistration and closing the session then take effect only at the SVID's `exp`.
- **Key binding.** The SVID carries a `cnf` key, and the presenter proves possession, so a stolen SVID is useless without the private key. Inside one process, the key proves the process, not the agent.

**Per-agent attestation.** Attesting each agent's identity needs agents in their own pod, sandbox, or Kubernetes object, for example attested through the [SPIFFE Broker API](https://github.com/spiffe/spiffe/pull/340). That is out of scope for this design.

**DPoP for `V`.** Binding `V` to a broker key would make a stolen `V` useless at the vMCP. Binding a credential to a worker's key would still not establish which agent inside that worker made a call, protect against a compromised worker using its own key, or bind the MCP arguments.

**Faster revocation.** Two steps would make revocation faster or broader. AS-1 could receive logout and account events from the company IdP: OIDC Back-Channel Logout from Keycloak, or event hooks from Okta. Entra and Google Workspace send neither to third-party applications. And each broker refresh token could be bound to Alice's AS-1 login session, so that signing out at AS-1 itself ends her agents. Shared Signals (SSF, CAEP, RISC) carry the same events but have little IdP support today.

**SPIFFE client authentication.** The broker could authenticate as OAuth client `mecatl` with its SPIFFE workload identity instead of a separate private key.

**Delegation in the token.** A [chained exchange](mcp-authorization.md#chained-exchange) at delegation time would let AS-1 nest the delegating instance as a prior actor in `act`.

**Tighter approvals.** RFC 7662 introspection, with RFC 9701 signed responses, would let the vMCP ask AS-2 whether `V` is still active, so a revoked approval stops even an issued `V`; it puts AS-2 on every dispatch path. Carrying the approved connections in `V` as an RFC 9396 `authorization_details` entry would let the gateway refuse a provider Alice did not approve; every gateway must understand the entry first.

**The agent ceiling at the gateway.** The long-term plan is for AS-1 to write the instance's effective ceiling into the ID-JAG as scope or RFC 9396 `authorization_details`, for AS-2 to carry it into `V`, and for the gateway to enforce it as a second check. The broker enforces the ceiling; the gateway enforces user and connection.

**A Cedar policy in the token.** The per-call entry could carry a Cedar policy in place of a fixed shape, as the Cedar profile of RFC 9396 in an expired individual draft (draft-cecchetti-oauth-rar-cedar) describes. That would let operators express per-call policy in the language the vMCP already evaluates. It is not part of this design. It would need the policy's signing, its trust model, and the evaluation point defined first. The argument hash and single use stay in code either way, because Cedar cannot compute the hash and holds no state.

**The gateway checks the call entry.** The vMCP enforces that a `V` serves only the call its entry names, and only once, for tokens from the clients an embedder lists for the check (Mecatl lists `mecatl`). Other clients are unchanged.

## Reference

The following sections are reference material for the steps above.

### Workload authentication

Workload authentication identifies the Mecatl service contacting the broker. Agent-instance identity distinguishes the agents hosted by that service. The proposed deployment options separate these two roles:

| Workload authentication to the broker | Agent-instance identity |
| --- | --- |
| Kubernetes ServiceAccount bearer over TLS | None: workload-only identification |
| Kubernetes ServiceAccount bearer over TLS | Agent-instance JWT-SVID |
| SPIRE workload JWT-SVID over TLS | Agent-instance JWT-SVID |
| SPIRE workload X.509-SVID over mTLS | Agent-instance JWT-SVID |

These are alternatives, not a required implementation sequence. Broker-issued agent-instance JWT-SVIDs do not require SPIRE.

| SPIRE alternative | Credential example and custody | Broker validation |
| --- | --- | --- |
| Workload JWT-SVID | SPIRE supplies `{"sub":"spiffe://platform.example.com/ns/mecatl/sa/mecak8s","aud":["https://broker.example.com"],"exp":1800003500}` through the Workload API; the harness client holds and presents it. | Check signature against the configured platform JWT bundle, required claims, audience, expiry, and permitted SPIFFE ID. |
| Workload X.509-SVID / mTLS | SPIRE supplies a certificate with URI SAN `spiffe://platform.example.com/ns/mecatl/sa/mecak8s` and illustrative validity `1799999900..1800003500`. The client retains the private key and proves possession in TLS. | Check the chain against the configured platform trust bundle, validity, SPIFFE identity, and permitted workload. TLS termination elsewhere requires trusted identity propagation. |

For SPIRE authentication, audit evidence identifies the configured trust domain/bundle association and verified SPIFFE ID. A stolen bearer remains usable until expiry or an effective revocation check; signature validation alone does not prove possession of a private key.

A workload credential alone cannot distinguish `code-reviewer` from `deployer` when both run in the same Mecatl service. A self-declared agent name does not establish that distinction for broker policy.

### Instance identity and creation ancestry

The agent-instance SVID identifies the acting agent instance through its SPIFFE ID, `spiffe://<trust domain>/agent/<ag_ identifier>`. The ID is opaque. The broker's registry, not the ID, records the instance's definition category and name, its agent-instance incarnation, and the instances that created it, so no verifier reads creation ancestry from a credential.

Creation ancestry is distinct from execution delegation. The same instance can participate in multiple runs, so its SPIFFE ID alone does not identify which parent run delegated the current task. Run and call records supply that context.

A definition category and name are not enough to establish provenance. Two repositories can both define `code-reviewer`. Step (0) gives the broker that association for global definitions. For repository definitions, which mecak8s only names, it remains open.

#### Example instance identities

Alice's main instance, `system/main` with incarnation `inc_cejrv7re4uy3ubxyzj2gfxfp2u`:

```text
spiffe://agents.example.com/agent/ag_3kd8w1
```

A reviewer instance created by that main, `global/code-reviewer` with incarnation `inc_gh56irfcpnupjqgfdw7dhzzw4m`:

```text
spiffe://agents.example.com/agent/ag_7hq2x9
```

A new root instance after a fork or clear, with incarnation `inc_45bvtrrrpkekb6336hwe6bvape`:

```text
spiffe://agents.example.com/agent/ag_p2m4vz
```

The registry records that the main created the reviewer. A fork or clear creates a new root instance with a new incarnation, and so a new `ag_` identifier. Restoring an existing instance preserves its identity.

These IDs describe instance identity only. Creation ancestry is in the registry, and the initiating user and the current run's delegation context are recorded separately.
