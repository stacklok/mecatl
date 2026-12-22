# Implementation and verification

This companion records implementation and verification requirements for the [agent identity and authority design](README.md). Requirements here are not claims about current implementation status or known vulnerabilities. The credential flow follows [credentials and lifecycle](credentials-and-lifecycle.md).

## Session ownership and isolation

Verify that session enumeration, session access, and event replay enforce the authenticated caller's ownership, including on shared storage. Include negative tests proving another user cannot obtain session titles, prompts, or archived conversation content.

Session ownership is keyed by the company identity in the validated AS-1 access token's `sub_id`, not by the token's own `(iss, sub)`, so existing owners need no migration, provided the IdP gives the same issuer and subject across application registrations rather than pairwise subjects per application. mecak8s keys ownership on the `sub_id` identity alone, so the audit records must also carry AS-1's own subject and the client the token was issued to, `user_client_id` (see [audit](audit.md#auditevent-profile) and the evidence for [step (1)](credentials-and-lifecycle.md#1-as-1-access-token)). Test the following:

- mecak8s rejects an AS-1 token without `sub_id`.
- It accepts `sub_id` only from tokens AS-1 issued.

AS-1 must never issue the same company identity to two of its subjects.

Verify that scheduled invocations preserve owner attribution without treating saved ownership as fresh user authentication or permission to use a provider connection.

## SPIFFE identifier construction

An agent instance's SPIFFE ID is `spiffe://<trust domain>/agent/<ag_ identifier>` and nothing more: no definition name, incarnation, or creation ancestry. The ID has no version segment, so changing its shape requires migration. The registry keys each instance by its incarnation and keeps its definition reference and creating instance. Agent-instance incarnations use persisted `inc_` values with 26 lowercase base32 characters, or deterministic `legacy_` values for older snapshots.

Use literal, nonempty definition names (`[A-Za-z0-9._-]+`, except `.` and `..`); reject invalid names rather than rewriting them. The proposed caps are the definition category and name each up to 63 bytes, and up to 8 child levels below the root; registration past either cap is refused. Legacy-name compatibility is also open.

## Grant record

The flow has four integration points: AS-1 sign-in, the session-open exchange, the per-call ID-JAG, and AS-2 redemption. [Credentials and lifecycle](credentials-and-lifecycle.md#interactive-execution) gives each one's request, ordered checks, response, and errors; this section adds only what an implementer needs beyond that. The original company token never leaves AS-1: AS-1 is an ordinary OIDC client of the company IdP, keeps only the upstream refresh token for its re-check, and nothing downstream receives or exchanges AS-1's company token. AS-2 signs users in at the company IdP itself, with its own registration, and keeps the tokens of that sign-in, including a refresh token: ToolHive's outbound strategies take a subject token from a user's stored upstream tokens, and whether a gateway call may later use the company IdP as that subject provider, such as an on-behalf-of exchange, is open.

**Grant record.** AS-1 keeps one record per broker refresh token or schedule grant. The broker never sees it; the refresh token is opaque to the broker.

| Field | Example | Purpose |
| --- | --- | --- |
| Client | `mecatl` | Only the authenticated broker can use it. |
| AS-1 `sub` and `sub_id` | `u-alice-91` | Subject of every ID-JAG issued from it; `sub_id` is what SVID check 8 compares with the instance's session owner. |
| Output | `id-jag` or `refresh_token` | What the grant can be exchanged for. A session's refresh token issues ID-JAGs; a schedule grant issues a run's refresh token. |
| Source access-token `jti` | | Refuses a second conversion of the same token. |
| Parent | | For a scheduled run's refresh token only: the schedule grant, checked on every use. |
| Issue time and expiry | | Authority horizon. |
| Revoked at | | Set when revoked. AS-1 keeps no reason. |

**Broker grant record.** The broker keeps, with each refresh token it holds, what AS-1 does not know:

| Field | Example | Purpose |
| --- | --- | --- |
| Broker session or schedule | `A42`, `sch-nightly-7` | The session or schedule that holds the grant. One live refresh token per session. |
| Owner | `(https://login.example.com, alice-204)` | Verified when AS-1 first accepts a token for the session; until then the owner mecak8s reports only pairs the session. Later opens for another user are refused. |
| Host session and incarnation | `hostS42` | Restart and recovery continuity. |
| Source access-token `jti` | | Joins the broker's open record to AS-1's conversion record. |
| Open record | `rec_…` | The `AuditID` of the open record that stored the refresh token, so a later open names the token it replaces. |
| Expiry | | The `expires_at` AS-1 echoed; the broker does not use a grant past it. |
| Revocation reason | | Set when the broker revokes it: `session_closed`, `signed_out`, `upstream_revoked`, `owner_action_required`, or, for a schedule grant, `schedule_ended`. |

**Open.** The persistence ordering of the correlation records across a restart. Whether external gateways adopt the AS-2 reason codes in `error_description`; until one does, the broker follows step (8). No callback or private mapping-response fields are specified. Every gateway reports a missing provider connection ("needs authorization") with MCP URL-mode elicitation. How an external AS-2 that does not send reason codes reports "consent required" as a structured outcome is also open; candidates include an AS-2 login chain through AS-1, MCP URL elicitation, and the connector gateway's connect and status APIs. So is whether the "Allow Mecatl" step and the provider's consent screen can be one redirect chain. How a gateway tells the MCP client whether it sent a failed call to the backend, in a way a backend cannot forge, is open (#2822): ToolHive's vMCP returns backend failures, including those after it sent the call, as ordinary tool error results.

## Credential verification

Operator configuration fixes accepted workload and agent issuers, audiences, identities, and trusted signing keys. Token claims do not select verification endpoints, CA trust, or server names. For each call, the broker authenticates the workload and validates the agent-instance JWT-SVID against its configured trust bundle, registered subject, broker audience, expiry, and permitted presenter. JWT-SVID does not require `iss` or `jti`.

Test client authentication at both servers:

- AS-1 and AS-2 reject requests without a valid `private_key_jwt` assertion for `mecatl`, including a wrong `aud`, an expired assertion, a reused `jti`, and a key not registered for `mecatl`.
- A leaked AS-1 access token or broker refresh token presented without the broker's key is rejected.

Test the session-open exchange:

- AS-1 rejects access tokens it did not issue, tokens for another audience, tokens issued without `offline_access`, expired or revoked tokens, a second conversion of the same `jti`, and a `scope` parameter.
- AS-1 accepts `typ` `at+jwt` and `application/at+jwt`.
- AS-1 accepts a Mecatl-API-audience token only from client `mecatl`; another client presenting the same token is rejected.
- AS-1's grant record names the client, the user, and `id-jag` as its only output, and no session; session close revokes it; presenting it at the refresh-token grant returns `invalid_grant`; a second conversion of the same `jti` is refused with `token_used`; a reuse by the grant's own client also revokes that grant, and any child grants stop working, while a reuse by another client revokes nothing.
- A crash between writing the converted-`jti` record and the refresh-token record leaves neither.
- The response echoes the exchange-grant entry with the granted `expires_at`; the broker accepts an `expires_at` no later than requested and stores it. An echo with another type or output makes the broker revoke the refresh token and fail the open.
- The broker refuses, without calling AS-1, an open whose token `sub_id` differs from the owner mecak8s sends (`owner_mismatch`), and an open of a session owned by another user or closed (`session_owned`).
- mecak8s sends no token to a session that holds a live refresh token, nor from a gRPC stream after its first response. An open without a token pairs the session and gets no refresh token, and its gateway calls fail with `no_grant` until a request with a token opens it again.
- An open of a session that has a stored expiry requests `expires_at` no later than it. If an open by the same owner converts a token while the session holds a live one, the broker stores the new token and revokes the old one; an exchange still holding the old one gets `revoked` and retries once with the new one. Two opens with one `jti` for two sessions: the second revokes the first's grant, and the client refreshes and opens again. *Not yet enforced; see the ToolHive work list.*
- After a lost response, or a 502 or 504, the broker resends once with a new client assertion. If AS-1 had not processed the request, the resend succeeds. If it had, the resend is refused with `token_used`, the first grant is revoked, and the client refreshes its access token and opens again. After a broker crash, the client refreshes and opens again, and the first refresh token stays unused until its expiry and is ended by sign out everywhere.
- Losing the refresh token closes the session, and a new open of the same session ID is refused.

Test ID-JAG issuance:

- AS-1 rejects an expired, revoked, or foreign-client refresh token, a schedule grant, and a run's refresh token whose schedule grant is revoked.
- AS-1 rejects an untrusted or expired SVID, an SVID with an audience not accepted by both AS-1 and the broker, and an instance whose session is closed or owned by a user other than the grant's, with `denied` in both cases. The broker rejects an instance not registered to the session before it calls AS-1.
- The broker records each ID-JAG `(iss, jti)` with its session, run, instance, operation, and attempt.
- The issued ID-JAG has `typ=oauth-id-jag+jwt`, the `sub` from the refresh token record, `client_id=mecatl`, AS-2 `aud`, a fresh `jti`, and an `act` with exactly one level, whose `sub` is the validated actor's agent ID, `spiffe://<trust domain>/agent/<ag_ identifier>`, and which has no nested `act` and has `act.iss` set to the agent trust domain. A caller cannot change `sub` or `act` through request parameters. The ID-JAG carries the requested `resource`.
- AS-1 refuses a request that asks for details and is granted none, with `invalid_authorization_details` and `empty_grant`. The broker omits the parameter when it has no entry; that is Mecatl's client rule, and the broker's tests must cover it.
- AS-1 refuses a request whose `authorization_details` is not a JSON array of objects, or whose entry has no string `type` or a type not registered for token exchange, with `invalid_authorization_details`. AS-1 reads no field of a call entry; the type's hook checks the fields.
- AS-1 signs the granted entry, as the same JSON value, into the ID-JAG's `authorization_details` claim. When the request carries no entry, AS-1 issues the ID-JAG without the claim and does not refuse it.
- Each refusal carries the reason code in `error_description` that [error reasons](credentials-and-lifecycle.md#error-reasons) assigns, and the broker maps it to the listed gRPC status and mecak8s outcome, including `mcp_owner_action_required`.
- An exchange after the upstream token's recorded expiry is refused without calling the IdP.
- A client assertion or ID-JAG replayed inside the clock-skew window after its `exp` is rejected; `jti` stores are shared across replicas.

Test AS-2 redemption:

- AS-2 rejects a wrong `typ`, untrusted issuer, wrong `aud`, expired ID-JAG, and `client_id` that does not match the authenticated client.
- AS-2 never resolves through `sub_id` or email; a matching `sub_id` without a mapping fails closed.
- In external mode, AS-2 refuses an ID-JAG that has no approval, a revoked approval, or an approval for another client, source issuer, or actor issuer, including an approval for the same trust domain from another AS-1. The refusal carries `access_denied` with `consent_required` and an `error_uri`. A forwarded link approved by a different IdP identity activates nothing. A revoked approval stops new `V`s. A `V` issued before stays valid until it expires.
- In embedded mode, AS-2 redeems with no approval record, by configuration.
- `V` from an approved redemption carries the delegated-access marker; a token from an unapproved RFC 8693 delegate (wildcard client or `may_act`), or one with only `act`, does not; a marked `V` is refused as a token-exchange subject or actor token.
- Administrator pre-approval is used only when the gateway administrator has turned it on.
- Approval matching follows check 9 in [step (8)](credentials-and-lifecycle.md#8-as-2-access-token).
- Embedded AS-2 refuses a second redemption of the same ID-JAG `jti` with `invalid_grant` and `invalid_assertion` (stacklok/toolhive#7030), including two concurrent redemptions on different replicas; after a lost response, the broker's new ID-JAG redeems successfully.
- An `access_denied` with no reason code produces no prompt and no retry; an `invalid_grant` with no reason code is retried once with a new ID-JAG and produces no prompt. A refusal with an `error_uri` but no `consent_required` produces no prompt. A storage outage at AS-2 returns `server_error`, and a `V` already issued still dispatches.
- Closing a session stops local use at once even when AS-1 is unreachable; termination at AS-1 is retried until confirmed.
- `V` carries the native user, the ID-JAG's single-level `act` unchanged, `client_id=mecatl`, and the vMCP audience, with no refresh token.
- After a lost redemption response, the broker mints a new ID-JAG instead of resending the first.
- A requested `resource` other than the ID-JAG's `resource` claim is refused with `invalid_target`.
- An unknown or ambiguous user is refused with `access_denied` and `subject_unknown`.
- An actor issuer AS-2 does not accept, or an actor policy that denies, is refused with `access_denied` and `actor_denied`.
- A redemption that AS-2's policy does not allow for this issuer, client, and resource is refused with `access_denied` and `resource_denied`.
- `invalid_assertion` appears only with `invalid_grant`, and no `access_denied` refusal makes the broker retry.

Test the per-call `V`:

- Every allowed call gets its own `V`, bound to that call's server, tool, argument hash, and operation ID. Neither the broker nor mecak8s caches it, and mecak8s never logs or stores it.
- AS-2 copies the signed entry into `V` unchanged when it grants it, and never widens `V` beyond the claim. It refuses a claim that is not a JSON array, or repeats a member name, with `invalid_grant` and `invalid_assertion`. It refuses an unknown type (`unknown_type`) and a second call entry (`single_entry_required`; the same entry listed twice included) with `invalid_authorization_details`, and an empty grant with `invalid_authorization_details` and `empty_grant`. A type hook's refusal carries `invalid_authorization_details` with the hook's reason.
- The broker sends a call entry on every gateway call, tool calls and tool listings alike. A gateway call with no entry never reaches AS-1.
- After redemption and before it uses `V`, the broker compares `V`'s `authorization_details` with the entry it sent, as decoded JSON values. Test a dropped claim, a different hash, a different operation ID, a list entry where a tool-call entry was sent, and an additional entry. Each fails the call before it reaches the gateway, is recorded with its check result, and is not retried.
- On a 401 `invalid_token` from the vMCP, before the call ran, mecak8s reports the rejection, the broker repeats the exchange once within the same call, and a second 401 fails the call.
- The `ag_` identifier in `act` is unchanged after the instance's SVID is renewed.

Test the binding at the vMCP. The vMCP enforces that a `V` serves only the call its entry names, and only once, for tokens from the clients an embedder lists for the check (Mecatl lists `mecatl`); other clients are unchanged:

- A `tools/call` whose server, tool, or arguments differ from `V`'s entry is refused, including arguments that differ only after the vMCP rewrites the request; the vMCP hashes the request as received.
- A JSON-RPC batch carrying a call-bound token is refused, and so is any body that does not hold exactly one parsed operation for that token. The check counts parsed operations, not array brackets. Batches with other tokens are unchanged; this check does not reach them. If the gateway stops accepting batches altogether, the same refusal can cover every batch.
- The call-entry check is a Go check. It runs whether or not Cedar authorization is configured, and Cedar does not decide it.
- A second `tools/call` with the same `V` is refused on the same replica. The target is one record shared by all replicas. The first release keeps it per replica, a named shortcut in the work list, so a replay to another replica within the token's lifetime is accepted until the shared record lands. The session handshake for the bound call is accepted during `V`'s lifetime, and its cancellation and elicitation replies while the call is open.
- A vMCP session created with one `V` continues with the next `V` for the same user and instance, and refuses a `V` naming another instance.
- A cancellation or an elicitation reply for an open call is accepted after its `V` has expired, for the configured grace, and refused once the call has ended, the grace has passed, or the call has passed the maximum call duration.
- A `V` issued for a list call cannot start a `tools/call`, and the vMCP answers it with only that server's tools.
- The MCP client does not freeze a session's tool catalogue when any configured gateway server's listing fails or returns no tools. A server that returns only its sign-in tool freezes as that one tool, beside the other servers' tools. A test freezes such a catalogue, connects the provider, enrolls again, and checks that the new catalogue has the server's real tools and no sign-in tool.
- The MCP client and the vMCP produce the same argument hash for every case in one shared set of test vectors: number formatting, large and negative numbers, Unicode escapes, key order, nesting, and absent `arguments`. The MCP client refuses arguments outside I-JSON, and arguments with member names that differ only by case, which the vMCP refuses, before asking for authorization.

Test schedule grants:

- Setting up a schedule converts a fresh access token, with an exchange-grant entry listing `refresh_token`, into a schedule grant; AS-1 caps its horizon at the configured maximum.
- When the schedule fires, the broker exchanges the schedule grant for a child refresh token listing `id-jag`, whose expiry is no later than the horizon; the run's calls then pass steps (6) to (9). Revoking the schedule grant stops that child refresh token.
- Renewing a schedule creates a new schedule grant and leaves runs started from the old one running.
- A schedule created without an access token, such as by an agent, has no grant: its runs list nothing and have no gateway tools, not even statically declared ones, and their fire records say so with authority `no_grant`, until its owner sets it up from a client. A setup that fails, in its listing or its record, stores nothing, and setting it up again succeeds.
- A run whose schedule's digest differs from the one recorded at setup is refused with `setup_required` before AS-1 is called: a change to the prompt, content, mode, whether runs may change things, carrying the previous conversation, model, limits, profile, or environment needs setup again, and a change to the trigger does not. A fire that races an edit never runs the new schedule on the old grant.
- The digest covers stored values only: changing the deployment's default model or default limits does not change it. It carries a version, and a schedule set up under an older version is compared under that version. A golden test pins each version's encoding.
- A run of a schedule mecak8s's store records as set up, whose grant the broker no longer holds, fails with `setup_required` rather than running without gateway tools.
- Setup lists in a broker session of its own, closed when setup ends, whose records name the schedule and mark it as setup's; the grant stays pending until the listing passes and the setup record is accepted. It records the definition's ceiling narrowed to the servers mecak8s reports listed real tools, and a tool list naming the tools each listed, both marked as reported; the record prints the tool list one entry per server, such as `github=create_issue,list_issues`; a server that lists no tools or only its sign-in tool, or that AS-2 refuses with `subject_unknown` or `consent_required`, is left out and reported to the owner. Renewing after connecting it takes it in. Any other listing failure fails the setup.
- A run's root instance registers a newer revision of the schedule's definition with that revision's ceiling intersected with the schedule's. A gateway server added after setup is not in a run's ceiling until renewal, and the run still starts. A tool a set-up server adds is outside the tool list: the broker refuses a call to it from any instance in the run, helpers included, and the run's catalogue leaves it out. A tool setup recorded that the run's listing lacks leaves the run going with the rest, and its fire record names the missing tool. A root registration naming another definition is refused.
- A scheduled run lists the servers in its root's ceiling at its start, after its broker session opens and before the model's first turn; statically declared gateway tools are dropped. A server that lists no tools or only its sign-in tool, a listing AS-2 refuses with `subject_unknown` or `consent_required`, or the run's broker session closing during the listing, is a lapse: the run does not start, its fire record's authority is `needs_owner_action`, and a manual fire fails with `schedule_needs_owner_action`. A call answered with `connection_required` or refused with `consent_required`, from the main agent or a helper, is a lapse too: the run is cancelled before the model sees the result, the result carries no link, the fire stops with `error`, and its fire record keeps authority `schedule_grant` with ending `needs_owner_action`. The model never sees a sign-in tool or a connect link. A run of a named definition lists nothing and has no gateway tools. A listing that fails with a 503, a timeout, or a configuration fault such as `resource_denied` fails the fire, not as a lapse.
- A schedule grant is refused as the subject token of an ID-JAG exchange, and a session's refresh token is refused for opening a scheduled run.
- A scheduled run whose owner differs from the owner recorded with the schedule grant is refused.
- A scheduled-run open retried after a lost response succeeds; a schedule grant past its horizon or revoked is refused, and the broker reports `setup_required` or the reason it recorded.
- A run's session closes, revoking its refresh token, when the run ends.
- A schedule grant presented at the refresh-token grant is refused: `unauthorized_client` for the broker's client, which is not allowed that grant, and `invalid_grant` for a client that is.

Test vMCP and the provider credential:

- vMCP rejects a `V` with the wrong issuer, audience, `typ`, or expiry.
- vMCP loads the credential for (gateway, native user, routed provider) only for a `V` that carries the delegated-access marker, and answers with an MCP URL-mode elicitation carrying the connect link when none exists; the MCP client passes it through as `mcp_authorization_pending`, and a call the vMCP refused before running is not counted as sent. For a server with no provider connection, the listing carries the sign-in tool with the `com.stacklok.toolhive/sign_in` key on its list item, and a call to that tool returns the needs-authorization answer as a URL elicitation carrying AS-2's connect link for that one provider, `<AS-2 issuer>/oauth/connect?provider=<provider>`. The MCP client returns that answer as the tool outcome `sign_in_required` with the link; when the gateway's link is not on AS-2's origin, Mecatl's own [connect link](credentials-and-lifecycle.md#pauses-and-restart) stands in. Once the provider is connected, a repeat call to the sign-in tool carrying a call-bound token is refused with a 403 whose `error.data.reason` is `tool_not_found`, and the client's result, `already_connected`, asks the user to refresh the session's MCP tools, which enrolls the session again. The embedder supplies the link text. A `V` without the marker gets no delegated lookup. A row whose owner differs from `V`'s user is refused. One user's `V` never loads another user's credential. *Not yet enforced: until #2592 a connect link Mecatl shows arrives as the `connection_required` tool error, and until #3101 only a manual refresh lists a newly connected server's tools.*
- Two agent instances acting for the same user get separate vMCP sessions.
- vMCP records the operation ID from `V`'s call entry as verified, with `V`'s `jti`, and the operation ID mecak8s propagated in each request's `_meta` as reported; the reported value must match the verified one.
- mecak8s's MCP client records each operation ID and argument hash before the first dispatch attempt, keeps the record across a restart, and never sends a recorded operation again automatically.

Verify that preliminary broker denial, AS-1 denial, AS-2 denial, and vMCP denial each prevent provider dispatch, and that a missing consent link or upstream credential surfaces as `mcp_authorization_pending`. Verify that AS-1 access tokens, broker refresh tokens, ID-JAGs, `V`, and client assertions never reach model or tool content, transcripts, logs, environment variables, or audit records, including errors and diagnostics. The server side never stores the AS-1 access token durably. An expired or revoked broker refresh token denies new ID-JAG issuance; it must not be replaced by a reported issuer/subject pair or a fabricated continuation.

Verify issuance rejects a known definition without a trusted particular-instance registration, an unauthorized workload, mismatched ancestry, or a stale agent-instance incarnation. These are proposed checks under the [workload-authenticated mecak8s lifecycle registration](agent-definitions.md#registering-instances); the exact wire API, durable schema, and protection from same-process substitution remain unspecified.

Verify [identity continuity](agent-definitions.md#identity-continuity-across-runs-and-restarts) preserves the instance identity, fixed definition selection, and original bounds. Test [attachment recovery](credentials-and-lifecycle.md#pauses-and-restart) with a replacement process in the same authenticated workload and deployment partition; reject a different workload or possession of a noncredential broker session reference alone.

Test user resolution and connection entitlement separately: neither an OAuth success nor a native-user match grants access to a provider connection.

## ToolHive work list

This table is the ledger of ToolHive changes the design needs. Rows link existing ToolHive issues where one covers the work; the rest are not filed yet. AS-1 and AS-2 are ToolHive authorization server instances, and vMCP is ToolHive's. The capabilities were checked against ToolHive main `ce74cfa37` and the revocation rows against `9adad0abb`, by reading, not running, the code. The ID-JAG issuance and actor-validator rows were rechecked against v0.66.0. Sizes are estimates. A "Not yet enforced" marker in the design names a row here; the change that lands the row removes the marker.

| Capability | Today | Size | When |
| --- | --- | --- | --- |
| Exchange of a self-issued access token presented by another confidential client (the Mecatl-API-audience exception) | Yes, from v0.61.0: a configured delegate client lists the Mecatl API audience in `subject_token_audiences`, an input-only setting, so it cannot obtain Mecatl API access tokens ([#7026](https://github.com/stacklok/toolhive/issues/7026)) | Small | Identity work |
| Refresh token in a token-exchange response: a grant bound to the client and user, with an exchange-grant `authorization_details` entry that fixes its one output and its capped expiry, echoed with the granted expiry; one grant per source `jti` | Yes from v0.60.0 ([#6897](https://github.com/stacklok/toolhive/issues/6897)) | None | Identity work |
| Issue ID-JAGs (`typ=oauth-id-jag+jwt`, audience = another AS) | Yes, from v0.66.0 ([#6898](https://github.com/stacklok/toolhive/issues/6898)) | None | Identity work |
| Refresh token as `subject_token`: a child grant from a grant that issues refresh tokens, listing one other output and expiring no later than its parent, which is checked on every use; and an ID-JAG from a grant that issues ID-JAGs | Yes; child grants from v0.62.0 ([#6897](https://github.com/stacklok/toolhive/issues/6897)), ID-JAGs from a grant from v0.66.0 ([#6898](https://github.com/stacklok/toolhive/issues/6898)) | None | Identity work |
| Single-level `act` from the registered actor input, with `act.iss` set to the agent trust domain and `act.sub` to the agent ID (nesting later, with the chained exchange) | Yes, from v0.66.0 ([#6899](https://github.com/stacklok/toolhive/issues/6899)): `act` is `{iss, sub}`, from the issuer registered with the validator and the validator's agent ID, one level | None | Identity work |
| ID-JAG redemption keeps `act`, including `act.iss` | Yes, copied unchanged | None; verify only | Identity work |
| AS-2 processes the `authorization_details` claim of a signed ID-JAG, as ID-JAG §4.4.1 and RFC 9396 require: it copies the granted entries into `V`, grants `mcp_tool_call` entries unchanged, and refuses with the codes in [step (8)](credentials-and-lifecycle.md#8-as-2-access-token). Mecatl's wiring registers the call type at the embedded AS-2; ToolHive's defaults do not, and AS-2 refuses a type it has no registered validator for. Also a configurable `V` lifetime per client. Owner: Jakub (ToolHive side) | Yes, from v0.70.0 ([#7061](https://github.com/stacklok/toolhive/issues/7061)) | Medium | Identity work |
| AS-1 accepts the call entry on the ID-JAG request (shape check and registered types only; the type's hook checks fields; ToolHive owns the validator; Mecatl's wiring registers the type at its embedded AS-1 and AS-2, and an authorization server refuses any type it has no registered validator for) and signs the granted entries into the ID-JAG's `authorization_details` claim. Owner: Jakub (ToolHive side) | Yes, from v0.70.0 ([#7061](https://github.com/stacklok/toolhive/issues/7061)) | Small to medium | Identity work |
| Broker output check ([step (8a)](credentials-and-lifecycle.md#8a-broker-output-check)): after redemption and before use, the broker compares `V`'s `authorization_details` with the entry it sent, and refuses the call on a missing or different claim. Owner: Chris (Mecatl side) | Built ([#2727](https://github.com/stacklok/mecatl/issues/2727)) | Small | Identity work |
| Pin the ToolHive release that contains the AS-2 and AS-1 rows above in Mecatl, and send the call entry only after the pin, in the same release as the vMCP setting that lists client `mecatl`. Bind each gateway token to its call ([#2727](https://github.com/stacklok/mecatl/issues/2727)) merges with the pin bump. Owner: Chris (Mecatl side) | Done: Mecatl pins a release from v0.70.0 on and sends the call entry ([#2727](https://github.com/stacklok/mecatl/issues/2727)) | Configuration | Identity work |
| vMCP enforces that a `V` serves only the call its entry names, and only once, for tokens from the clients an embedder lists for the check (Mecatl lists `mecatl`); other clients are unchanged. Owner: Jakub (ToolHive side). It refuses any batch carrying a call-bound token, and any body that does not hold exactly one parsed operation for that token, and it consumes the token atomically on first use. It accepts a `V` for one `tools/call` matching its entry, computing the argument hash as specified in [step (8)](credentials-and-lifecycle.md#8-as-2-access-token), or for one list call matching it, answered with only that server's tools; refuses a second call with the same `jti`, recording each `jti` with the call it started until `exp` plus the clock skew or the end of that call, whichever is later, in the memory of the replica that serves the call (the target is one record shared by all replicas; the first release keeps it per replica, a named shortcut that this row removes); accepts the session handshake during `V`'s lifetime, and messages that belong to the open call (cancellation, progress, elicitation replies) until it ends, after `V`'s expiry only for the grace an embedder configures (Mecatl: the maximum call duration, 30 minutes), within a configured maximum call duration. Session binding for list methods is [#6779](https://github.com/stacklok/toolhive/issues/6779) | Yes, from v0.70.0 ([#7062](https://github.com/stacklok/toolhive/issues/7062)), with the single-use record per replica until [#7261](https://github.com/stacklok/toolhive/issues/7261) | Medium | Identity work |
| vMCP refuses a `V` whose `typ` is not `at+jwt` or `application/at+jwt` ([step (9)](credentials-and-lifecycle.md#9-vmcp-decision-and-provider-credential) check 1, RFC 9068 §4), for tokens from the issuers an embedder lists for the check (Mecatl lists AS-2, which issues `at+jwt` because Mecatl opts in); other issuers are unchanged. Today the vMCP refuses only an ID-JAG's `typ`. Mecatl then pins the release and turns the check on for AS-2 | No ([#7345](https://github.com/stacklok/toolhive/issues/7345)) | Small | Identity work |
| vMCP names a refusal of a `V` that has already started a call with a stable, machine-readable reason (an error code or a `WWW-Authenticate` parameter), not only the text `(token_reused)` in `error_description`, which Mecatl's MCP client matches today ([step (9)](credentials-and-lifecycle.md#9-vmcp-decision-and-provider-credential) check 3). If that text changes, a spent `V` reads as a plain `invalid_token`, which Mecatl retries with a new `V`: the replay step (9) forbids. Needed before Mecatl calls an external gateway ([#2812](https://github.com/stacklok/mecatl/issues/2812)). Owner: ToolHive | Yes, from v0.70.1 ([#7362](https://github.com/stacklok/toolhive/issues/7362)): a `reason` parameter on the challenge and a `reason` field in the body. Mecatl's client still matches the description text until [#3167](https://github.com/stacklok/mecatl/issues/3167) | Small | Identity work |
| **M1.** Subject mode per trusted source issuer: namespaced `iss#sub` (default), SSO identity with a configurable claim set (embedded), or approval record (external). One resolution function for both the JWT-bearer and token-exchange grants, failing closed. Per issuer also: `jti` reuse policy, allowed actor issuers per client, and implicit approval per (issuer, client, resource) | No; ID-JAG redemption always issues `iss#sub` (`id_jag_handler.go`), and token exchange passes self-issued subjects through (`tokenexchange/handler.go`); [#6887](https://github.com/stacklok/toolhive/issues/6887) | Medium | Identity work |
| **M2.** Delegated access approval (gateway, local user, client, source `iss`, `actor_iss`, revoked), checked at redemption; the approval link with `error_uri`, under an approval-continuation profile advertised in AS-2's metadata (RFC 8414); revocation by the owning client. AS-2 returns `server_error` when the store is unavailable | No; `ClientApproval` and remembered consent are the nearest records and lack these fields; [#7158](https://github.com/stacklok/toolhive/issues/7158), whose record has no source issuer yet | Medium, plus Large for the approval link | Identity work |
| **M3.** A delegated-access marker in `V` that only an approved redemption emits, on either grant; the gateway reads credentials only for tokens with it, from its own AS-2. | Yes, in v0.70.1: an ID-JAG redemption emits the marker ([#6887](https://github.com/stacklok/toolhive/issues/6887)), and the authorization server refuses a token carrying it at token exchange, grant opening, and ID-JAG issuance from v0.67.0 ([#6404](https://github.com/stacklok/toolhive/issues/6404)) | Medium | Identity work |
| **M4.** User-keyed credential read keyed (gateway, native user, routed provider), ownership-checked, gated on M3, no `tsid`. The gateway dimension is the auth server's Redis key prefix | Yes, in v0.70.1 ([#6407](https://github.com/stacklok/toolhive/issues/6407)): user-keyed upstream storage under the authorization server's own key prefix, and a credential read for a marked token by its user and the routed provider, ownership-checked, refreshing an expired provider token without the user. Mecatl turns both on at the embedded AS-2 while it trusts AS-1 ([#2537](https://github.com/stacklok/mecatl/issues/2537)) | Medium | Identity work |
| `private_key_jwt` for client `mecatl` at AS-1 and AS-2 | Yes | Configuration | Identity work |
| SPIFFE client authentication at the authorization server, on both the token-exchange and the JWT-bearer (ID-JAG redemption) grants; with it, the ID-JAG's `client_id` must equal the client resolved from the SPIFFE ID | Partly; `jwt-spiffe` assertions work for token exchange only, and the bundle source is not wired (#6199) | Small to medium | Later |
| AS-1 and AS-2 audit records following the [AuditEvent profile](audit.md#auditevent-profile), including sign-in, access-token issuance, and refresh-token revocation at AS-1 | No; the authorization server records no audit events. toolhive-core's audit logger exists, with no HTTP sink, so an HTTP destination needs an adapter ([emission and destination](audit.md#delivery-protection-and-reconciliation)); the authorization server's own events are tracked by [#3919](https://github.com/stacklok/toolhive/issues/3919); the delegated-agent events are in [#6886](https://github.com/stacklok/toolhive/issues/6886) | Not sized | Identity work |
| The AS-2 record of the access token's `jti` at redemption, and the authorization server's events for exchange grants, ID-JAG issuance and redemption, and revocation | No ([#7375](https://github.com/stacklok/toolhive/issues/7375)), which waits on [#3919](https://github.com/stacklok/toolhive/issues/3919) and [#3918](https://github.com/stacklok/toolhive/issues/3918) | Not sized | Identity work |
| Revoke a broker refresh token and its record, by an RFC 7009 endpoint or, while the broker runs inside mecak8s, in process | No; no endpoint is wired ([#6966](https://github.com/stacklok/toolhive/issues/6966)); revoking a grant in storage is part of the grants in progress ([#6897](https://github.com/stacklok/toolhive/issues/6897)) | Small | Identity work |
| Record a user's revocation time and reason: AS-1 refuses her grants created before it, revokes her client refresh tokens, and ends her AS-1 login sessions; session open and schedule setup refuse a source token issued before it. Only the user's own fresh token, or AS-1 itself, may start it | No; there is no per-user revocation record and no `/oauth/revoke` route ([#6972](https://github.com/stacklok/toolhive/issues/6972)) | Medium | Identity work |
| Upstream re-check when issuing an ID-JAG, with the upstream token kept independent of client sign-out, its expiry recorded, and refreshes single-flight per user | No ([#6978](https://github.com/stacklok/toolhive/issues/6978)); the refresh grant never contacts the upstream IdP (checked at main `9adad0abb`). A grant records the user, not an upstream session, so AS-1 finds the upstream token by user; upstream tokens are stored per `tsid` today | Small to medium | Identity work |
| The vMCP records the operation ID from the token's call entry as verified, with the token's `jti`, and the operation and attempt IDs mecak8s passes in `_meta`, marked as reported | No ([#6979](https://github.com/stacklok/toolhive/issues/6979)); a mecatl subject enricher is an interim stopgap ([#3023](https://github.com/stacklok/mecatl/issues/3023)), to be removed once #6979 lands | Small | Identity work |
| A reason code in `error_description` for each refusal at AS-1 and AS-2, in the [error reasons](credentials-and-lifecycle.md#error-reasons) grammar | Partly; AS-1's session-open reasons from v0.60.0, AS-1's ID-JAG issuance and actor reasons from v0.66.0, AS-2's redemption reasons from v0.67.0 (in [#7030](https://github.com/stacklok/toolhive/issues/7030), now closed); the call-entry reasons from v0.70.0 ([#7061](https://github.com/stacklok/toolhive/issues/7061)) | Small | Identity work |
| On a reused source `jti`, revoke the grant that `jti` created when the same client reuses it, and refuse the request with `token_used` as before, so a resend after a lost response leaves no orphan | No; the `jti` marker already holds the grant ([#6973](https://github.com/stacklok/toolhive/issues/6973)) | Small | Identity work |
| AS-1 refuses a subject token (check 4) with `subject_token_invalid` when a fresh access token can pass and `subject_token_audience`, `subject_token_source_client`, or `subject_token_offline_access` for a configuration fault, and an unknown or expired grant with `grant_invalid` | Yes; subject-token reasons from v0.60.0 ([#7003](https://github.com/stacklok/toolhive/pull/7003)), `subject_token_offline_access` from v0.61.0 ([#7029](https://github.com/stacklok/toolhive/issues/7029)), and `grant_invalid` from v0.62.0 ([#7007](https://github.com/stacklok/toolhive/pull/7007)) | None | Identity work |
| AS-1 exchanges only an access token issued with the `offline_access` scope (check 4) | Yes, from v0.61.0 ([#7029](https://github.com/stacklok/toolhive/issues/7029)) | Small | Identity work |
| Pluggable actor-token validator at ID-JAG issuance ([stacklok/toolhive#6899](https://github.com/stacklok/toolhive/issues/6899)): AS-1 passes the actor token, the client, and the grant's `sub` and `sub_id`, and gets back allow or deny, a reason, the agent ID for `act.sub`, the SPIFFE ID, and the actor credential's expiry. A built-in JWT-SVID validator (trust domain, bundle, lifetime, path prefix) is later work | Yes, from v0.66.0, with the refusal reasons `actor_token_expired`, `approval_required`, and `denied`; the built-in JWT-SVID validator is still to do | None; the built-in validator Medium | Identity work |
| AS-2's token response returns the granted `resource`, `scope`, and `authorization_details` (ID-JAG §4.4.1) | Partly: `authorization_details` from v0.70.0 ([#7061](https://github.com/stacklok/toolhive/issues/7061)); `resource` and `scope` not checked | Small | Identity work |
| AS-1 emits `sub_id` and `upstream_subject` from the authenticated upstream identity, never from client input, and puts them in the ID-JAG, where AS-2 resolves the user from `upstream_subject` in both modes and compares it at approval | Partly; emission in access tokens ([#6900](https://github.com/stacklok/toolhive/issues/6900)); the ID-JAG part is done in v0.66.0 ([#6898](https://github.com/stacklok/toolhive/issues/6898)): the ID-JAG carries the subject claims a target requires | Small | Identity work |
| vMCP session bound to `iss`, `sub`, `client_id`, `act.iss`, `act.sub`, and the delegated-access marker | Yes, in v0.70.1 ([#6888](https://github.com/stacklok/toolhive/issues/6888)): a session from a delegated token binds its issuer, subject, admission route, `client_id`, and outermost actor | Small | Identity work |
| Broker client keys fetched from a registered `jwks_uri`, with SSRF protection, instead of inline keys only | No; `jwks_uri` is rejected (`provider.go`, `registration/dcr.go`). Decided: inline keys, registered again on each rotation ([step (5)](credentials-and-lifecycle.md#5-broker-client-authentication)) | Medium | Not planned |
| Carry the requested `resource` into the ID-JAG and check it at redemption | No; [#6892](https://github.com/stacklok/toolhive/issues/6892) | Small | Identity work |
| One upstream refresh token per user, with its expiry and an in-flight marker, refreshed under a lease | No (part of [#6978](https://github.com/stacklok/toolhive/issues/6978), storage in [#6885](https://github.com/stacklok/toolhive/issues/6885)) | Small to medium | Identity work |
| Accept a client assertion whose `aud` is the issuer identifier alone, as draft-ietf-oauth-rfc7523bis requires | Yes, from v0.58.0 ([toolhive#6946](https://github.com/stacklok/toolhive/pull/6946)); v0.57.0 and earlier accept only the token-endpoint URL | None | Identity work |
| Allow clock skew on a client assertion's `exp`, `iat`, and `nbf`, and keep used `jti`s until `exp` plus the skew | Yes, from v0.65.0 ([#7088](https://github.com/stacklok/toolhive/pull/7088)): a fixed 60-second skew; `exp` is bounded at 5 minutes plus the skew ahead, and nothing caps `exp - iat`, which the design accepts ([step (5)](credentials-and-lifecycle.md#5-broker-client-authentication), check 5) | Small | Identity work |
| Refuse every failed client-assertion check with 401 `invalid_client` | Partly; from v0.61.0 every failed check gets 401 `invalid_client`, but the accepted `aud` still includes the token-endpoint URL ([#7039](https://github.com/stacklok/toolhive/issues/7039)) | Small | Identity work |
| Request a refresh token from the upstream IdP at sign-in (`offline_access`, or the IdP's equivalent) | Unknown; verify per IdP | Configuration | Identity work |
| Reject a token whose upstream session records were deleted | Yes from v0.56.0 ([#6846](https://github.com/stacklok/toolhive/pull/6846)) | None | Identity work |
| vMCP asks the user to connect a provider through URL elicitation before the call, instead of failing it | No ([#6970](https://github.com/stacklok/toolhive/issues/6970)) | Medium | Identity work |
| With the embedder option on, vMCP keeps a session alive with a pending backend, lists a sign-in tool for each pending backend, marks it with a vMCP-owned field, answers a call to it with the needs-authorization error, and refuses a call-bound call for a tool that is no longer listed with `tool_not_found`, token not spent, so Mecatl asks the user to refresh, which re-lists and finds the sign-in tool | Yes ([#7189](https://github.com/stacklok/toolhive/issues/7189), ToolHive v0.72.0) | Medium | Identity work |
| The connect link for a pending backend's sign-in tool: its builder, its text from the embedder, and the needs-authorization answer as a URL elicitation | Yes ([#7188](https://github.com/stacklok/toolhive/issues/7188), ToolHive v0.73.0) | Medium | Identity work |
| AS-2 refuses a sign-in by someone other than the expected user, named in an authenticated parameter (sealed, or a signed request object) and checked at the first leg before any user or token is stored. Mecatl's [connect link](credentials-and-lifecycle.md#pauses-and-restart) for a user who has never signed in then passes that user's identity, and a sign-in without a valid expected identity is refused, or no longer skips ToolHive's consent page, depending on where the handle attaches; the exemption of its client, in place now as a temporary stopgap, then applies only with a valid expected identity, or not at all if the link moves to ToolHive's connect entry point | No ([#7411](https://github.com/stacklok/toolhive/issues/7411)) | Not sized | Identity work |
| Refresh token bound to the AS-1 login session (`sid`), so that signing out at AS-1 revokes it | No; `tsid` is per authorization request, not per login | Large | Later |
| Receive logout and account events from the company IdP (OIDC Back-Channel Logout, Okta event hooks, Shared Signals) | No | Large | Later |
| RFC 9396 `authorization_details` on the refresh grant, embedded in the access token, and a session-bound check at conversion | Unknown | Not sized | Later |
| End vMCP sessions when the user's grants are revoked | No; sessions bind issuer and subject with no revocation check | Not sized | Later |
| DPoP issuance and validation for `V` | No | Large | Later |
| Scope or `authorization_details` (RFC 9396) narrowing enforced per tool at the gateway | Scope intersection only | Large | Later |
| Cedar at the gateway reading `act` | No | Part of the narrowing work | Later |

**Rollout order.** ToolHive ships the AS-2 change before the AS-1 change. The vMCP check for client `mecatl` and Mecatl's sending of entries ship in the same release, after the pin. The list the embedder sets is empty by default, so an upgrade enforces nothing until the embedder sets it; Mecatl set it in Bind each gateway token to its call ([#2727](https://github.com/stacklok/mecatl/issues/2727)), which removed phase 1's shortcut. The target is one single-use record shared by all replicas. The first release keeps it per replica, a named shortcut in the work list, so a replay to another replica within the token's lifetime is accepted until the shared record lands. External gateways are not used for tool calls in the first release: a token whose response does not carry the call entry is refused, and a per-gateway setting follows only once an operator's support is verified.

M1–M4 are generic delegated client access, with Mecatl as the first client; the AS-1 side is [#6886](https://github.com/stacklok/toolhive/issues/6886).

The approval link needs the approval, a pending approval created at redemption and returned through `error_uri`, the approval screen with its identity comparison, and revocation. Its creation flow is under [external approval link](#external-consent-link); its requirement is in [MCP gateway modes](mcp-gateway-modes.md#how-as-2-resolves-the-user). Whether "Allow Mecatl" and the provider's consent screen can be one redirect chain is open.

Until the narrowing work lands, the broker alone enforces the agent ceiling; the gateway enforces user and connection.

## External consent link

In external mode the approval is the user's first-hand statement at the gateway that Mecatl may act for them; AS-2 finds the user from the ID-JAG's `upstream_subject`. The mechanisms below are candidates, not decisions.

**Record:** see [gateway modes](mcp-gateway-modes.md#how-as-2-resolves-the-user). It does not list providers in v1: approval covers "use your connections", and a bound nothing enforces is not stored.

**Creation, once per user and gateway:**

1. The first redemption finds no approval record. AS-2 creates a pending approval from the verified ID-JAG (source issuer, subject, client, gateway, actor issuer). The pending approval is single use and valid for minutes. AS-2 refuses the redemption with `access_denied`, `consent_required`, and an `error_uri` that points at the pending approval.
2. The broker returns `mcp_authorization_pending` with that link, in the Mecatl session whose call failed. The link is AS-2's own URL. Mecatl does not wrap it or add state to it.
3. The user opens the link and signs in through AS-2's own login. The screen shows two accounts: the Mecatl account being linked (from the verified ID-JAG) and the gateway account the user signed in as. It asks "Allow Mecatl (any Mecatl agent) to use your connections". An actor's display name comes from the gateway administrator's registration, never from the token.
4. When the user approves, AS-2 compares two company IdP identities: the one the user signed in with, and the one AS-1 put in the ID-JAG (`upstream_subject`). If they match, AS-2 activates the approval record. If they differ, AS-2 refuses, discards the pending approval, and activates nothing. The run resumes when the broker next redeems successfully.

**Link swapping.** An attacker starts a link flow with their own AS-1 subject and tricks the victim into completing it. The victim's gateway account is then linked to the attacker's AS-1 subject, and the attacker's Mecatl sessions use the victim's upstream credentials. Defenses:

- The identity comparison is the defense. If someone else approves a forwarded link, the approval fails, because their IdP identity is not the one in the ID-JAG. The comparison does not depend on the browser, so it also covers CLI, cross-device, and silent approvals.
- The comparison uses a stable identifier (IdP issuer and a non-pairwise subject, or a configured immutable claim), never email or display name. When the approval is created, AS-2 trusts its own comparison, not AS-1's claim (ID-JAG §9.8). On each later redemption, AS-2 finds the user from the ID-JAG's `upstream_subject`, which is AS-1's claim. So a compromised AS-1 can name any user who has approved Mecatl, but no one else.
- AS-2 offers user approval only for source issuers that share its company IdP. For other issuers, it refuses with plain `access_denied` and no link. For those issuers, administrator pre-approval is the only option.

**Shared upstream IdP.** When AS-1 and AS-2 federate to the same company IdP:

- **Silent step:** AS-2's login is silent through single sign-on, and the gateway administrator may pre-approve the screen for client `mecatl`, so the approval needs no UI. Mecatl can open the link right after the user's first sign-in. It stays safe, unlike blanket admin pre-consent, because AS-2 still runs the identity comparison.
- **The sign-in is still required.** A shared IdP does not let AS-2 accept AS-1's `sub_id = (IdP, user)` directly: AS-1, not the IdP, signs that claim (§9.8), so a compromised AS-1 could name any user.

**Removing the link entirely** has two routes, each with a stated cost:

- **Administrator pre-approval:** see [gateway modes](mcp-gateway-modes.md#how-as-2-resolves-the-user); the same trust as embedded mode. About Medium, or Large with directory sync.
- **Future enterprise path:** the company IdP itself issues the ID-JAG for AS-2 (XAA at the IdP), with AS-1 as the IdP's client using its stored upstream refresh token. It needs IdP support and loses `act` at the gateway.

## Definition provenance

- Mecatl: `AgentDefSource` stays storage-independent: provenance profiles travel as metadata, not as additions to the core interface. Each profile defines required fields, schema, hashing rules, and revision semantics. `AgentDefSource` resolution returns source evidence; the definition loader produces the [provenance record](agent-definitions.md#definition-provenance) with both digests, rejects profiles the operator has not allowed, and registration carries the record. Prove a locally modified file yields a source digest that does not match its claimed commit's content.
- Broker: validate the record against its profile contract and the operator's evidence requirements, retain it with the instance record, and mark verified versus asserted facts in audit.

## Workload-specific verification

### Kubernetes ServiceAccount bearer

The broker validates the configured Kubernetes issuer, audience, and ServiceAccount allowlist. A stolen ServiceAccount token remains a bearer credential until expiry.

### SPIRE workload JWT-SVID

`mecak8s` obtains a platform JWT-SVID for the broker's audience through the SPIFFE Workload API and presents it on issuance and invocation requests. The broker checks signature, audience, expiry, and allowed workload SPIFFE ID. Platform credential renewal and trust-bundle refresh are separate from the broker issuer's key rotation; platform identity neither replaces agent-instance issuance nor creates federation.

### SPIRE workload X.509-SVID

`mecak8s` obtains an X.509-SVID and key through the Workload API and proves possession during mTLS to both broker endpoints. The broker checks platform trust and permitted workload IDs. A TLS-terminating ingress needs explicitly trusted identity propagation; a forwarded header alone is insufficient. Rotation, bundle refresh, and connection renewal must preserve mTLS checks without bearer fallback.

Workload mTLS does not bind an OAuth access token to its certificate, prove user consent, or isolate agents sharing a harness process.

## Cedar authorization and audit verification

The ceiling checks below belong to the [authority work](#order-of-work), which follows the identity work; the audit checks belong to the identity work. Cedar is the selected engine for the effective MCP server/tool ceiling. Policy representation is an implementation choice; user, resource, argument, and dynamic delegation policies are deferred. Required focused checks are:

- Resolve `Tools`, `DisallowedTools`, and `MCPServers` with existing defaults, selection, and exclusion semantics into registered server/tool pairs. Reject ambiguous or unresolved grants; the same tool name on another server must not inherit access.
- Prove deterministic generation from fixed admitted definition inputs, with retained source, definition revision, and generated policy revision. Prose and model output must not affect grants; source edits and restoration must not silently replace the admitted ceiling.
- Select the actor's policy through trusted registration. Reject caller substitution of actor, definition, revision, or policy. Require an explicit resolved main ceiling, without name-based privilege.
- Compute each instance's effective ceiling at registration as its definition ceiling intersected with its parent's effective ceiling, and store it with the incarnation. Property-test `effective(child) ⊆ definition(child)` and `effective(child) ⊆ effective(parent)`, and cross-check against the harness's delegated-authority intersection. Prove a `deployer` child of a read-only reviewer is denied merge. Reject registration under an unregistered, revoked, or other-session parent; an empty intersection registers an instance whose MCP calls all deny. Revoking an instance revokes its descendants. Renewal and restoration reload the stored set and never recompute or widen it.
- Evaluate each call, including calls using cached credentials and retries after enrollment. Default deny; generation/loading failures, evaluation failures, and any evaluation diagnostic errors deny, even if the nominal Cedar result is allow.
- Check the exact dispatched server/tool pair and recheck changed requests. Prove the reviewer read passes its ceiling while excluded merge fails; PR 42 and PR 43 reads on the same pair have the same ceiling result. Do not claim this proves PR-specific delegation.
- Preserve existing local checks, AS-1 and AS-2 decisions, and vMCP checks. A ceiling permit must not bypass their denials or substitute for user entitlement. The gateway does not evaluate the agent ceiling; Cedar reading `act` there is later work.
- Verify audit provenance, definition and policy revision correlation, safe reasons and policy IDs, and distinct decision/dispatch/outcome evidence per operation and attempt. Diagnostic errors must yield an effective deny in the record. Redaction must exclude secrets and unrestricted payloads. Test unknown outcomes without automatic replay and durability across restart once storage, ordering, and failure handling are specified; no transactional ledger is selected here.

## Audit profile checks

Verify the [AuditEvent profile](audit.md#auditevent-profile) through the real toolhive-core logger, reading the configured destination:

- Each field means the same in the JSON record and in the slog output, including `Metadata.Extra`, `Data`, and the occurrence time; the two outputs name some fields differently.
- A caller-supplied `AuditID` and `LoggedAt` are unchanged when the event is sent again.
- Records with a missing identity, a reported-only identity, and an unauthenticated denial carry the right provenance marks, and an unverified identity never appears as `user_id`.
- A retry after an unknown outcome is a new attempt. A late result is a new observed-outcome event in the unknown outcome's attempt, with the same operation and attempt IDs, `Data.late_result` set, and `Data.follows` naming the `unknown` outcome's record.
- Each event type rejects outcomes outside its fixed set.
- `Data` is valid JSON matching its structure version, and `Subjects`, `Target`, and `Data` contain only keys allowlisted for the type.
- No token, assertion, refresh token, authorization header, or token-endpoint request body appears in any record, including errors.
- `DelegationChain` output matches what toolhive-core produces for the same `act` chain.
- A three-level delegation chain, main to reviewer to specialist, can be reconstructed from lineage events after a broker restart and after session cleanup.
- Two instances of the same definition under different parents stay distinct in reconstruction.
- A missing or malformed lineage record makes reconstruction report an incomplete chain, not a shorter one.
- In the reference deployment, nothing mecak8s holds can change or delete a delivered record, an investigator's credential reads it but cannot change or delete it, and each record lands in its retention class by `type` and `component`.
- From a helper's gateway record, the operation ID leads to the decision, and its `transcript_point` with the registration's host session and incarnation leads to the message that made the call, in the transcript or, for a main or scheduled-run session, in the compaction archive that removed it. Another user gets not found. A deleted host session leads to its deletion record with the cause, and a host session created again under its ID leads to no conversation. No record contains transcript content.
- A delivery failure is reported through the logger, as toolhive-core [#343](https://github.com/stacklok/toolhive-core/issues/343) proposes.
- With a lossless sink configured, an unavailable sink blocks dispatch, and no record is dropped under back-pressure or when the sink restarts.
- The broker refuses to dispatch when its decision record cannot be delivered, and dispatches only after the sink accepts it.
- A session open, instance registration, or accepted delegation report whose record the sink does not accept leaves no session, instance, or delegation behind, and the broker records a refusal that supersedes it. The open fails as for `token_used` when it converted the request's token, as `UNAVAILABLE` otherwise, and with 503 `identity_broker_unavailable` when the same caller, the owner mecak8s verified, failed the same way within the last minute, whichever host session each open used, schedule setup and renewal included. Registration and delegation reports fail as `UNAVAILABLE`: a new helper's first registration or report is not retried and the helper does not run, the root's registration is retried when the run starts, and re-registrations and re-reports after a reopen on the next call. Schedule setup and renewal, the decision for a tool listing, and a scheduled run's open each fail as the write-order table says, and a refusal supersedes an accepted record when a close undoes its event. A close or a refusal whose record is not accepted still takes effect, and a refused open never leaves a session.
- An open of a host session deleted, with that incarnation, in the last 5 minutes fails with `session_closed` before AS-1 is called, and spends no token; so does an open queued behind the deleted one. mecak8s answers 404 `session_not_found` when it no longer has the session, and 503 `identity_broker_unavailable` when it does, as for a scheduled run whose session is kept. A create with a new incarnation is not blocked.
- Removing a record or ending a stream without its stop event shows as a sequence gap.
- Each reconciliation check flags an injected mismatch: an AS-2 redemption without AS-1 issuance, a vMCP call without broker dispatch, a dispatch without a vMCP call, and a session-open conversion without AS-1 issuance.
- The broker's lineage check rejects a delegation whose instances are in different session trees or whose parent delegation's receiving run differs.

## Root eligibility checks

- The broker refuses to register a root instance whose definition is not root-eligible for that user, and records the refusal.
- A child instance's definition need not be root-eligible.

## Session binding checks

- The broker refuses a session open when the token's `sub_id` differs from the owner mecak8s sends, and records the refusal.
- After `A42` is opened for Alice, the broker refuses to open `A42` again with Bob's token, including after a broker restart.
- A session ID is never reused for a new session.

**Later work for session-bound tokens.** Before adopting [session-bound tokens](credentials-and-lifecycle.md#later-work), check how each client would hold them. The TUI keeps tokens in the OS keyring and Studio in sealed server-side cookies; both would need one session-bound token per open session, refreshed silently. Studio's server holds those tokens for the browser, so check how it stores and selects them per session and whether that changes its cookie and CSRF handling.

## Run owner checks

- The broker refuses a call whose reported run owner differs from the owner recorded with the grant in use, the company identity, and records the denial.
- A child run's owner equals its parent run's owner; the broker refuses a delegation that changes it.
- mecak8s records an interactive run's owner from the verified caller on the request that starts it, including a `RunTeam` call, and keeps it with the run: an approval or other resume, including one after a restart, continues the run under that owner, whatever the session's owner value is by then. A run with no recorded owner names no run, so its calls fail closed.
- `ReportDelegation` is refused for an unknown delegating run whose instance is not a root instance, an instance not registered to the session, or a delegating run that is not its parent delegation's receiving run. A repeat with the same content succeeds; a repeat with different content returns `ALREADY_EXISTS`.
- A call naming a delegation that was not reported is denied.
- Registration into a closed session, or a session bound to another workload, is refused.
- A call whose SVID instance differs from the run record's instance is denied; a new run naming no delegation from a child instance is denied; two replicas recording the same new run keep one record.
- `ReportDelegation` for a delegating root run with no record yet records it and succeeds when the reported owner is the session's owner, and is refused otherwise.
- `ReportDelegation` naming a receiving run that already has a record is refused, so one run is never bound to two delegations.
- Re-registering an instance into a new session for the same host session keeps its incarnation and `ag_` identifier; re-registering an incarnation with a different host session, owner, definition revision, or parent is refused; a repeated registration with the same content returns the same reference, with different content `ALREADY_EXISTS`.

Test the checks at each hop:

- mecak8s rejects each failing step (1) check, returning 401 `invalid_token` for checks 1–7 and, for check 8, the 404 `session_not_found` an absent session gets.
- The broker rejects a legacy ServiceAccount token, a token with the Kubernetes API server's audience, a token whose `exp - iat` exceeds the maximum, and a ServiceAccount not on the allowlist.
- SVID validation rejects a platform SVID with the broker's audience (wrong trust domain and bundle), a header without `kid`, an `aud` with two values, a disallowed `alg`, and an `exp` beyond the maximum lifetime.
- Registration rejects names over 63 bytes, nesting past 8 child levels, `.` and `..`, a parentless registration of a definition that is not root-eligible, and a child whose reported parent host session is not its parent's recorded host session.
- An AS-1 503 maps to `UNAVAILABLE` and is reported as a retryable failure, not a denial; `invalid_client` and a bare `invalid_request` map to `INTERNAL`; each reason in [error reasons](credentials-and-lifecycle.md#error-reasons) maps to its gRPC status and mecak8s outcome.
- Two users' calls through the same instance never share a `V`, ID-JAG, or vMCP session ID.
- Signing out everywhere revokes only that user's grants and drops only that user's vMCP sessions.

## Sign-out and revocation checks

Verify the behavior in [sign-out and revocation](credentials-and-lifecycle.md#sign-out-and-revocation):

- Signing out of one client revokes only that client's tokens; running agents and schedules continue.
- Signing out everywhere cancels live runs, parked tool calls, and in-flight tool calls; closes the broker sessions, keeping closed-session records; revokes their refresh tokens and every client's AS-1 refresh tokens at AS-1; issues no further `V`; and revokes every schedule grant. Transcripts remain.
- After it, session open and schedule setup refuse an access token issued before the revocation time, including one opened concurrently with the revocation.
- It reaches sessions served by another replica.
- After it, an ID-JAG exchange with any revoked refresh token fails, and each schedule's next run ends with "needs owner action".
- When the upstream IdP returns `invalid_grant` before the upstream token's recorded expiry, after a clean previous refresh, AS-1 runs the sign-out-everywhere path with reason `upstream_revoked`, revoking all the user's grants and client refresh tokens, and the exchange fails.
- When it returns `invalid_grant` at or after the recorded expiry, or the recorded expiry passes, or the IdP issued no refresh token and the re-check is not turned off for it, AS-1 runs the same path with reason `owner_action_required`.
- A later exchange for a revoked session returns the stored reason, not `session_closed`; a grant is never revived by a new sign-in.
- A network error or 5xx fails that exchange and revokes nothing.
- Concurrent exchanges for one user, across replicas, cause one upstream refresh. When the refresh lease times out, waiting exchanges fail with 503 and revoke nothing.
- After a lost IdP response or a crash during a refresh, a rotating IdP's `invalid_grant` on the next refresh revokes with reason `owner_action_required`, not `upstream_revoked`.
- An upstream revocation runs the broker's sign-out-everywhere path: live runs stop, parked and in-flight calls are cancelled, and no further `V` is issued.
- A second sign-in replaces the user's upstream refresh token. A client's own sign-out does not remove it. Re-checks happen at most once per interval.

## Order of work

Mecatl builds this design in two steps. The identity work comes first, and the authority work follows once the identity work is in place. The order follows the dependencies: a ceiling attaches to a definition and to the chain of instances that created each other, so the broker can enforce ceilings only once definitions and registrations are recorded. Recording first also lets attribution ship without committing to a policy model.

Until the authority work is in place, the only ceiling checks are the harness's delegation restrictions. The identity work already records the definition reference and creation parent at registration, so the authority work adds computation, not a migration.

## Work breakdown

The full breakdown:

The **identity work** establishes who acts and records it:

- the broker modules: definition loader, agent-instance issuer, AS-1, and broker core;
- root eligibility: the broker refuses to register a root instance whose definition the operator has not made root-eligible;
- definitions loaded with their provenance;
- instance registration, with the incarnation, definition reference, and creation parent;
- agent-instance credentials;
- the credential flow: sign-in at AS-1, the broker refresh token held for each session, ID-JAG issuance, AS-2 redemption, and per-user provider credentials at the gateway;
- the broker's identity checks: session, workload, and that the acting instance is registered to the broker session;
- the run owner on every call, checked against the grant in use, so that shared sessions can come later without a call using the wrong user's credentials;
- sign-out and revocation: signing out of one client leaves background agents running, so signing out everywhere stops every agent and schedule acting for the user, and AS-1's upstream re-check does the same when the company IdP disables the account;
- audit of who acted, for whom, through which delegation, and what was decided, dispatched, and observed.

The **authority work** decides what each agent may do:

- the definition loader resolving each loaded definition's ceiling into one entry per referenced server, permitting every tool when the definition names no MCP tool, otherwise only the server's tools it names, and in both cases not those it excludes by name; a definition the broker did not load gets no ceiling of its own and inherits the ceiling of the instance that creates it;
- each instance's effective ceiling, its definition ceiling narrowed by its parent's;
- Cedar policy generation and a ceiling check on every call;
- grants scoped to a run the user started, replacing the session's standing refresh token, so that sessions of absent users carry no authority;
- task-specific delegation bounds, and user, resource, and argument policy.


## Modulith constraints

While the broker runs as modules inside mecak8s, these constraints keep the later move to a separate service a deployment change rather than a redesign:

- **Fixed issuer URLs.** AS-1 uses its final issuer URL, such as `https://broker.example.com/as`, from the start, and the broker audience is fixed the same way. External approvals name the AS-1 issuer and the agent trust domain, so changing either later would break every approval. AS-1 takes its issuer from configuration and is served under the issuer URL's path, so a dedicated hostname or a path on mecak8s's host is a deployment choice.
- **One tree.** AS-1's ToolHive adapter lives under `internal/identitybroker/adapter/` with the broker's other adapters, so the broker still moves into its own service as one tree, with the [configuration file](credentials-and-lifecycle.md#configuration) it reads and validates itself. It has its own depguard rule that allows ToolHive's authorization-server packages. The definition loader's rule also allows `agentdef`, the agent definition format module, which imports nothing from Mecatl. The other broker adapters keep the rule that allows only the standard library, the broker core, and the JWT library.
- **The same contract in-process.** mecak8s calls the broker over the same RPC contract it will use across processes, with real workload authentication, and the broker identifies the caller from authenticated metadata. No in-process shortcut may skip a check. The same holds for the broker's own calls to AS-1, a broker module it reaches in process in every deployment: they go through the handler AS-1 serves on its network routes, with the same checks and limits, and AS-1 decides what it exposes in process.
- **Separate storage.** The broker's records, including refresh tokens, the instance registry, and audit, use their own schema and database credentials, with no joins or shared transactions with mecak8s's session store.
- **One key per role.** AS-1, the broker client `mecatl`, and the agent-instance issuer each use their own key behind a signer interface, so moving a key means moving its permission, not changing code. The gateway's AS-2 has its own signing key, held by the gateway and never by the broker.
- **Real workload identity.** Sessions bind to the real mecak8s workload identity from the start, so the move needs no rebinding of open sessions.
- **No executor access.** Executor Pods have no route to the broker's listener, database, or KMS.

## Parking and recovery: implementation status

Protected MCP calls can park while awaiting provider reauthorization and resume with account, connection, catalogue, and permission checks. Offline fixtures cover credential and enrolled-connection recovery after host and broker replacement.

Parked broker flows remain process-local. Resuming the same pending operation after broker replacement and renewing agent-instance JWT-SVIDs across runs remain unfinished integration work. The existing recovery path does not establish authenticated human ownership. After broker replacement, recovery must restore the broker session and its workload and host binding and find the broker refresh token's AS-1 record still valid; if the refresh token has expired or been revoked, tool calls fail closed until a new session open. Credential recovery does not recover external effects; unknown outcomes remain fenced against automatic replay.
