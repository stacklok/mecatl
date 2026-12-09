---
title: Secure mecak8s client access
description:
  Configure server TLS, verified caller identity, and global tool access.
sidebar_position: 4
---

# Secure mecak8s client access

Configure authentication and transport together before admitting callers.
Ownership scopes durable resources; shared filesystem isolation remains an
operator responsibility.

## Server TLS

Server TLS is independent of Redis TLS. It is off by default and uses an
operator-created, same-namespace `kubernetes.io/tls` Secret. The
[deployment quick start](/operating/mecak8s.md#quick-start) creates this Secret
and enables these values:

```yaml
tls:
  enabled: true
  secretName: mecak8s-tls
```

Create the Secret before enabling TLS. The chart projects `tls.certKey` and
`tls.keyKey` read-only with mode `0440`; their defaults are `tls.crt` and
`tls.key`. Set those values when your Secret uses different PEM key names. The
container receives the mounted paths `/var/run/secrets/tls/<certKey>` and
`/var/run/secrets/tls/<keyKey>` as `--tls-cert` and `--tls-key`.

TLS protects both gRPC and HTTP/SSE. The chart changes health and readiness
requests to HTTPS, while the Pod-only drain listener remains plaintext HTTP on
port 8082. Enable [OIDC](#enable-oidc) alongside TLS for a real-provider
deployment. For certificate rotation, follow the procedure below.

### Secure an edge-terminated backend

For an operator-owned edge TLS boundary, set
`security.tlsTerminatedUpstream=true` with OIDC. Keep `tls.enabled=true` for
re-encryption, or set it to `false` for a ClusterIP-only plaintext h2c backend
reachable only from the gateway or mesh.

Edge-terminated h2c sends the caller's bearer token across the pod network in
cleartext. Restrict the Service to gateway pods with NetworkPolicy or an mTLS
mesh. The chart does not verify the gateway or provide a general NetworkPolicy.
The gateway must forward the original bearer token and expose only the gRPC
route. Keep `/drain`, `/healthz`, and `/readyz` private.

The chart creates no Gateway, Route, Certificate, or `BackendTLSPolicy`.
Configure those resources or retain in-pod TLS for re-encryption.

## Rotate server TLS certificates

When `--tls-cert` and `--tls-key` point into a Kubernetes projected Secret,
`mecak8s` watches their parent directories and reloads a complete matching pair
after the projection settles. A malformed or mismatched intermediate generation
is rejected and the last valid certificate continues serving. Existing
connections are unaffected; new TLS handshakes use the replacement without a pod
restart. A fixed internal observer emits a bounded warning once for a
certificate generation that becomes expiring or expired; observation does not
disable the last-valid certificate. `--client-ca` is intentionally static and
still requires a pod restart to change the trusted client identities.

## Configure caller identity

Enable OIDC to authenticate every request and isolate sessions, schedules,
teams, and memory by the verified `(issuer, subject)` owner. See
[Caller identity and OIDC](/features/security-and-execution/caller-identity.md)
for the shared behavior and client workflows.

<span id="check-existing-data-first"></span>

## Ownership and storage safety

With OIDC enabled, callers can act on and list only their own sessions,
schedules, teams, memory, and event streams. Foreign resources appear absent.
Different callers can use the same memory keys and schedule names without
sharing data. Ownerless records are inaccessible through caller APIs and are
excluded from retention and scheduling; Mecatl does not adopt them.

OIDC does not isolate the shared pod filesystem. Isolate caller workspaces at
the deployment layer. Raw storage drivers also remain trusted infrastructure, so
keep them inaccessible to tenants.

<span id="before-admitting-callers-inventory-ownerless-records"></span>

### Investigate ownerless records

Configure one exact `storage_management.principals` issuer/subject pair for the
operator. Call the authenticated `GetStorageHealth` RPC (or
`GET /v1/storage/health`) as that principal and inspect the
`ownerless_session_count` / `ownerless_session_ids` and
`ownerless_schedule_count` / `ownerless_schedule_names` fields. The identifiers
are bounded samples (the corresponding `*_truncated` bit says when the count is
larger); no transcript, memory value, or schedule prompt is returned. If either
`*_available` field is false, the inventory is incomplete: verify that backend's
metadata-inventory support before making storage decisions.

Preserve backups or an authorized export of ownerless data while investigating.
Do not disable ownership enforcement to recover access on a tenant-facing
service: that exposes ownerless records without assigning an owner and does not
replay skipped work. Keep any direct storage recovery isolated from tenant
traffic and restricted to authorized operators.

## Validator and bounded signing-key cache

An invalid OIDC configuration, including an unreachable initial key fetch, fails
closed at startup rather than serving unauthenticated traffic. After a
successful fetch, the last good JWKS can cover a short IdP outage. The chart's
default `oidc.maxJWKSStaleness` sets `--oidc-max-jwks-staleness=1h`: once keys
are older than that, the validator refreshes before deciding and returns **503
Service Unavailable** when it cannot obtain current keys. A bad, expired,
wrong-issuer, or wrong-audience token remains **401**. Set the flag to `0` only
to deliberately accept unbounded cached-key availability and its signing-key
revocation exposure.

This bounds **signing-key** revocation exposure during an IdP outage; it does
not provide per-token revocation before normal token expiry. The JWKS cache is
process-local and unpersisted, so a restarted pod fetches current keys again.

## Enable OIDC

Add the OIDC settings to your Helm values:

```yaml
oidc:
  enabled: true
  issuer: https://idp.example.com/realms/mecatl
  audience: mecatl
```

|Value|Flag|Meaning|
|-|-|-|
|`oidc.issuer`|`--oidc-issuer`|your IdP's issuer URL, compared **byte-exact** against the token's `iss`|
|`oidc.audience`|`--oidc-audience`|the audience this deployment accepts. **Required**. An audience-less verifier accepts tokens minted for a different service|
|`oidc.jwksURI`|`--oidc-jwks-uri`|_optional._ Pin the signing-key endpoint and skip discovery. Only for an air-gapped or pinned-key deployment; leave it out and the issuer's discovery document is used|
|`oidc.maxJWKSStaleness` (default `1h`)|`--oidc-max-jwks-staleness`|Maximum time a last-good JWKS remains trusted when refresh cannot reach the IdP. `0` deliberately disables the bound.|

Use an HTTPS issuer. The validator rejects JWKS endpoints that resolve to
private, loopback, link-local, or metadata addresses unless you set
`oidc.allowPrivateHTTPSIssuer: true` and identify the CA with `oidc.caSecret`
and `oidc.caKey`.

Enabling OIDC creates a narrow NetworkPolicy for pods labelled as raw storage
drivers. It does not create a general workload NetworkPolicy. Keep raw driver
endpoints off tenant-facing Services and route callers through the authenticated
`mecak8s` Service.

## Advertise login metadata

To let remote `mecatui` discover login settings, configure the externally
reachable RFC 9728 resource URL, public client ID, and optional scopes:

```yaml
oidc:
  resource: https://mecatl.example.com
  clientID: mecatui
  scopes: [openid, profile, offline_access]
```

The chart rejects partial profiles and never derives the public resource URL
from pod addresses. With hosted AS-1, a `scopes` list must include
`offline_access`, or `mecak8s` refuses to start: `mecatui` requests the listed
scopes exactly, and the identity broker can convert only a sign-in that
includes `offline_access`. Metadata discovery is anonymous HTTPS and remains separate
from authenticated gRPC transport.

## Own sessions by the company identity

When users sign in through the authorization server that issues the identity
broker's user tokens (AS-1), point OIDC at that server and key owners by the
company identity in each token's `sub_id` claim:

```yaml
oidc:
  enabled: true
  issuer: https://auth.example.com/as
  audience: https://mecatl.example.com/api
  ownerIdentity: sub_id
  acceptedClientIDs: [mecatui]
```

`oidc.ownerIdentity` sets `--oidc-owner-identity` and accepts only `sub_id` or
the default empty string. `oidc.acceptedClientIDs` sets
`--oidc-accepted-client-ids`; the chart rejects one without the other, except
that a [hosted AS-1](#host-as-1-in-mecak8s) supplies its TUI client ID when
`oidc.acceptedClientIDs` is unset. Studio does not support this setting; see
[Mecatl Studio](/operating/studio.md). The
experimental identity broker requires this setting: with
`--enable-identity-broker` and OIDC enabled, `mecak8s` refuses to start without
it, and the chart refuses `identityBroker.enabled` without it. When `oidc.clientID` is set, the chart requires it in
`oidc.acceptedClientIDs`. Existing owners and principal settings keep matching
only if AS-1's upstream IdP returns each user's same issuer and `sub`, which
`mecak8s` cannot check at startup. For that precondition, the token checks, and
the requirements on AS-1, see
[Own resources by the `sub_id` identity](/features/security-and-execution/caller-identity.md#own-resources-by-the-sub_id-identity).

## Host AS-1 in mecak8s

`mecak8s` can host AS-1, Mecatl's own sign-in server, in front of your company
IdP. `mecatui` users sign in at AS-1, AS-1 signs them in at the company IdP,
and `mecak8s` validates the access tokens AS-1 issues, keyed by the company
identity in their `sub_id` claim.

Enabling AS-1 makes it the only issuer `mecak8s` accepts. Access tokens the
company IdP issues directly stop working, so every client must sign in through
AS-1. Studio does not support AS-1 yet and stops working until it does.

These values turn it on:

```yaml
replicaCount: 1
extraArgs: [--no-shell]
oidc:
  enabled: true
  audience: https://mecatl.example.com/api
  resource: https://mecatl.example.com
  ownerIdentity: sub_id
identityBroker:
  enabled: true
  trustDomain: agents.example.com
  audience: https://mecatl.example.com/identity-broker
  keys:
    agentIssuer:
      secretName: mecak8s-identity-broker
      key: agent-issuer.pem
    brokerClient:
      secretName: mecak8s-identity-broker
      key: broker-client.pem
      keySet:
        secretName: mecak8s-identity-broker
        key: broker-client-jwks.json
    as1Signing:
      secretName: mecak8s-as1
      key: signing-key.pem
  subjectClaim: oid
  as1:
    issuer: https://mecatl.example.com/as1
    tuiClientID: mecatui
    upstream:
      issuer: https://login.microsoftonline.com/<TENANT_ID>/v2.0
      clientID: <AS1_CLIENT_ID>
      clientSecret:
        secretName: mecak8s-as1
        key: upstream-client-secret
```

|Value|Flag|Meaning|
|-|-|-|
|`identityBroker.enabled`|`--enable-identity-broker`|Starts the identity broker. Requires `trustDomain`, `audience`, and `keys.agentIssuer` below. Also requires `replicaCount: 1`, `oidc.ownerIdentity: sub_id` when OIDC is enabled, an empty `workspace` (see [Keep the broker's keys out of sessions](#keep-the-brokers-keys-out-of-sessions)), and no shell in the process: `--no-shell` in `extraArgs`, or `--shell=` with `execution.enabled` to keep the remote Shell. The chart refuses to render without one. The Deployment rolls out with `Recreate`. This value is the only way to start the broker: the chart refuses `--enable-identity-broker` in `extraArgs`. With protected MCP servers configured, adding or removing a [gateway entry](#declare-the-embedded-gateway) changes the audience of the MCP gateway's tokens, so those servers must be [enrolled](/features/security-and-execution/mcp-oauth-and-credentials.md) again. Each session's main agent gets its own agent identity, and so does each [subagent and team member](/features/agent-behavior/subagents-and-teams.md) it starts. Agents call the MCP gateway's tools under their own identity. A helper that runs no named agent gets all of them. A helper running a named agent, and the main agent of a session created with one (`agent_definition_name`), get the tools of each server its `mcpServers` names by reference: all of them when its `tools` list names no MCP tool, otherwise only those it names as `mcp__<server>__<tool>`, in both cases minus each tool its `disallowedTools` names the same way (see [Limit MCP tools](/features/agent-behavior/named-agents.md#limit-mcp-tools)). An inline server entry adds no gateway tools. These agents never get another MCP broker tool, and team members of such a session get no gateway tools. A session created with a named agent cannot [enroll](/features/security-and-execution/mcp-oauth-and-credentials.md), so its main agent gets only the tools a server declares in `mcp.servers[].auth.oauth.tools`. The broker refuses a gateway call outside an agent's limit: the tools its agent allows, as above, narrowed by the limit of the agent that started it. Gateway tools come only from the servers a [gateway entry](#declare-the-embedded-gateway) routes, and calls to them run with the provider accounts each user connected at the gateway; see [Route servers through the gateway](#route-servers-through-the-gateway). The broker accepts only built-in agents or a [named agent](/features/agent-behavior/named-agents.md#choose-where-definitions-are-discovered) from a directory passed with `--agents-dir` in `extraArgs` and mounted with `extraVolumes` and `extraVolumeMounts`. A session that uses a named agent from any other location cannot run, a subagent or team member that names one cannot start, and a `--agents-dir` directory that does not exist stops startup. With an operator [`harness_context`](/operating/settings.md#select-harness-context-sources) policy, which can let another source win an agent name, only built-in agents can run.|
|`identityBroker.trustDomain`|`--identity-broker-config`|The agent trust domain, such as `agents.example.com`. It names every agent the broker vouches for, so keep it once agents act.|
|`identityBroker.audience`|`--identity-broker-config`|The broker audience every agent credential names.|
|`identityBroker.keys.agentIssuer`|`--identity-broker-config`|Secret key holding the PEM EC P-256 private key that signs agent credentials.|
|`identityBroker.keys.brokerClient`|`--identity-broker-config`|Secret key holding the PEM EC P-256 private key the broker authenticates with at AS-1. Its `keySet` names the Secret key holding the matching public JWK Set, whose `kid` is the key's RFC 7638 thumbprint. Every key in the set must be EC P-256. Required with `identityBroker.as1.issuer` or an `identityBroker.gateways` entry, which also registers the key at the MCP gateway.|
|`identityBroker.keys.as1Signing`|`--identity-broker-config`|Secret key holding AS-1's PEM signing key (EC P-256 or RSA). Required with `identityBroker.as1.issuer`, and allowed only with it.|
|`identityBroker.keys.agentIssuer.fallbacks`, `identityBroker.keys.as1Signing.fallbacks`|`--identity-broker-config`|_Optional._ Lists of `{secretName, key}` naming earlier signing keys during a [rotation](#rotate-keys-with-the-chart). Each requires the key it backs.|
|`identityBroker.settings`|`--identity-broker-config`|_Optional._ [Lifetimes, clock skew, and timeouts](#lifetimes-clock-skew-and-timeouts). Each value is empty by default, which keeps `mecak8s`'s default.|
|`identityBroker.subjectClaim`|`--identity-broker-subject-claim`|The company IdP's ID-token claim that names each user. Required with `identityBroker.as1.issuer`, and allowed only with it.|
|`identityBroker.as1.issuer`|`--identity-broker-as1-issuer`|AS-1's HTTPS issuer URL. Setting it hosts AS-1 and requires `oidc.enabled`, `oidc.audience`, and `oidc.resource`. AS-1 accepts only an absolute `http` or `https` URL with a host and no fragment as the audience, such as `https://mecatl.example.com/api`.|
|`identityBroker.as1.tuiClientID`|`--identity-broker-as1-tui-client-id`|The client ID `mecatui` uses at AS-1.|
|`identityBroker.as1.upstream.issuer`|`--identity-broker-as1-upstream-issuer`|The company IdP's HTTPS issuer URL.|
|`identityBroker.as1.upstream.clientID`|`--identity-broker-as1-upstream-client-id`|AS-1's client ID at the company IdP.|
|`identityBroker.as1.upstream.clientSecret`|`--identity-broker-as1-upstream-client-secret-file`|_Optional._ Secret key holding AS-1's client secret at the company IdP. Without it, AS-1 is a public client there.|
|`identityBroker.as1.upstream.caSecret`|`--identity-broker-as1-upstream-ca-file`|_Optional._ Secret key holding a PEM CA bundle AS-1 trusts for the company IdP's certificate, beside the system roots. It does not admit a private address. Required with `identityBroker.as1.upstream.allowPrivateAddresses`.|
|`identityBroker.as1.upstream.allowPrivateAddresses`|`--identity-broker-as1-upstream-allow-private-addresses`|_Optional._ Lets AS-1 reach a company IdP at a private or link-local address, such as an in-cluster Service. It applies to every request AS-1 makes to the company IdP, including discovery, the endpoints discovery returns, and redirects, not just the issuer host. Requires `identityBroker.as1.upstream.caSecret`.|
|`identityBroker.as2.upstream.clientID`|`--identity-broker-as2-upstream-client-id`|_Optional._ The client ID of the embedded MCP gateway's authorization server (AS-2) at the company IdP. Makes AS-2 trust AS-1, which a gateway entry that lists `servers` requires. Requires `identityBroker.as1.issuer` and an `identityBroker.gateways` entry, and every other `identityBroker.as2` value requires it.|
|`identityBroker.as2.upstream.clientSecret`|`--identity-broker-as2-upstream-client-secret-file`|_Optional._ Secret key holding AS-2's client secret at the company IdP. Without it, AS-2 is a public client there.|
|`identityBroker.as2.as1.caSecret`|`--identity-broker-as2-as1-ca-file`|_Optional._ Secret key holding a PEM CA bundle AS-2 trusts for AS-1's certificate when it fetches AS-1's signing keys, beside the system roots. It does not admit a private address. Required with `identityBroker.as2.as1.allowPrivateAddresses`.|
|`identityBroker.as2.as1.allowPrivateAddresses`|`--identity-broker-as2-as1-allow-private-addresses`|_Optional._ Lets AS-2 fetch AS-1's signing keys from a private or loopback address, such as an in-cluster Service. Requires `identityBroker.as2.as1.caSecret`.|

Create the Secrets before installing; the chart mounts each key read-only and
writes the trust domain, audience, and key paths to the identity broker's
configuration file, a ConfigMap. `mecak8s` refuses to start when a required key
is missing, when one key serves two roles, or when the key set lacks the broker
client's public key under its `kid`; the
[configuration file](#identity-broker-configuration-file) section lists every
rule.

The Deployment rolls out with `Recreate`, so the running pod stops before the
new one starts. A Secret or key that does not exist leaves the new pod in
`ContainerCreating` and the broker down. Before you install or upgrade, run
`kubectl describe secret <SECRET_NAME>` for each Secret to confirm it lists the
key the chart mounts; the command shows key names and sizes, not values. Run
`helm upgrade` with `--wait`: without it, Helm reports success while the new pod
is still starting.

Leave
`oidc.issuer`, `oidc.clientID`, and `oidc.acceptedClientIDs` empty: the chart
sets them to AS-1's issuer and `tuiClientID`. It refuses values that differ,
any `oidc.jwksURI` (AS-1's discovery document supplies its keys),
`oidc.allowPrivateHTTPSIssuer`, and identity broker flags in `extraArgs`.

### Create the broker's keys

Each role needs its own key. The broker client's key set is a JWK Set holding
the public half of `keys.brokerClient` under a `kid` equal to the key's RFC
7638 thumbprint. The repository's
[`broker-client-key-set.sh`](https://github.com/stacklok/mecatl/blob/main/deploy/mecak8s-idbroker/broker-client-key-set.sh)
derives it from the private key with `openssl`. From a checkout, these commands
create the Secret the example values name:

```sh
openssl ecparam -name prime256v1 -genkey -noout -out agent-issuer.pem
openssl ecparam -name prime256v1 -genkey -noout -out broker-client.pem
deploy/mecak8s-idbroker/broker-client-key-set.sh < broker-client.pem > broker-client-jwks.json
kubectl create secret generic mecak8s-identity-broker \
  --from-file=agent-issuer.pem --from-file=broker-client.pem --from-file=broker-client-jwks.json
```

Generate AS-1's signing key the same way, as `signing-key.pem` in the
`mecak8s-as1` Secret, beside `upstream-client-secret`. Delete the private key
files once the Secrets exist.

### Identity broker configuration file

`mecak8s` reads the identity broker's trust domain, audience, and key paths
from the JSON file `--identity-broker-config` names, which
`--enable-identity-broker` requires. The chart renders this file from the
`identityBroker` values and mounts it; without the chart, write it yourself:

```json
{
  "trust_domain": "agents.example.com",
  "audience": "https://mecatl.example.com/identity-broker",
  "keys": {
    "agent_issuer": {
      "key_file": "/var/run/secrets/identity-broker/agent-issuer/key.pem",
      "fallback_key_files": ["/var/run/secrets/identity-broker/agent-issuer-old/public.pem"]
    },
    "broker_client": {
      "key_file": "/var/run/secrets/identity-broker/broker-client/key.pem",
      "key_set_file": "/var/run/secrets/identity-broker/broker-client/jwks.json"
    },
    "as1_signing": {
      "key_file": "/var/run/secrets/identity-broker/as1-signing/signing-key.pem"
    }
  }
}
```

|Field|Chart value|Meaning|
|-|-|-|
|`trust_domain`|`identityBroker.trustDomain`|The agent trust domain: lowercase letters, digits, `.`, `-`, and `_`. Required.|
|`audience`|`identityBroker.audience`|The broker audience every agent credential names. Required.|
|`keys.agent_issuer.key_file`|`identityBroker.keys.agentIssuer`|EC P-256 private key that signs agent credentials. Required.|
|`keys.agent_issuer.fallback_key_files`|`identityBroker.keys.agentIssuer.fallbacks`|_Optional._ Earlier agent issuer keys. Credentials they signed keep verifying while they are listed.|
|`keys.broker_client.key_file`, `key_set_file`|`identityBroker.keys.brokerClient` and its `keySet`|EC P-256 private key the broker authenticates with at AS-1, and at the MCP gateway's authorization server when the file declares a gateway, and the public JWK Set those servers register for it. Every key in the set must be EC P-256. Required together, required with `--identity-broker-as1-issuer`, and required with a gateway entry.|
|`keys.as1_signing.key_file`|`identityBroker.keys.as1Signing`|AS-1's EC P-256 or RSA private key, which signs access tokens. Required with `--identity-broker-as1-issuer`, and refused without it.|
|`keys.as1_signing.fallback_key_files`|`identityBroker.keys.as1Signing.fallbacks`|_Optional._ Earlier AS-1 signing keys. AS-1 publishes them in its key set, so tokens they signed keep verifying, and never signs with them. Requires `key_file`.|

The chart mounts each key, and each fallback, in its own directory under
`/var/run/secrets/identity-broker` and writes those paths into the file. It
writes a fallback list only when the list is non-empty.

Every path is absolute. A private key is a PEM file in PKCS #1
(`RSA PRIVATE KEY`), SEC 1 (`EC PRIVATE KEY`, as `openssl ecparam -genkey`
writes), or PKCS #8 (`PRIVATE KEY`) form; only its first PEM block is read.
`mecak8s` refuses an unknown field, so a misspelled field fails startup rather
than being ignored. The error names the file and the field.

Signing keys rotate through their fallbacks and the broker client key through
its key set; [Rotate keys with the chart](#rotate-keys-with-the-chart) gives
the steps, which apply to the file's fields as well.

`mecak8s` reads the file and the keys only at startup. The chart rolls the pod
when the rendered file changes, such as a new key path. After changing a key
inside a Secret, restart the Deployment yourself, for example for a release
named `mecak8s` in the `mecatl` namespace:

```sh
kubectl rollout restart deployment/mecak8s-mecak8s --namespace mecatl
```

AS-1's signing key is part of this file: `mecak8s` refuses to start with the
removed `--identity-broker-as1-signing-key-file` flag, so set
`keys.as1_signing.key_file` instead.

#### Lifetimes, clock skew, and timeouts

The file can also set how long the broker's sessions and tokens last, how much
clock difference it tolerates, and how long it waits for the authorization
servers it calls in process. Each field is optional and takes a Go duration
string, such as `"30s"` or `"12h"`. With the chart, set them under
`identityBroker.settings`; the chart writes a field only when its value is
set, so an empty value keeps the default:

```yaml
identityBroker:
  settings:
    credentialLifetime: 30m
    clockSkew: 10s
```

Without the chart, add the fields to the file:

```json
"id_jag_max_lifetime": "12h",
"id_jag_lifetime": "60s",
"credential_lifetime": "1h",
"client_assertion_lifetime": "60s",
"clock_skew": "30s",
"as1_request_timeout": "10s",
"as2_request_timeout": "10s"
```

|Field|Chart value|Default|Allowed values|What it bounds|
|-|-|-|-|-|
|`id_jag_max_lifetime`|`identityBroker.settings.idJAGMaxLifetime`|`12h`|`1s` to `720h` in whole seconds, and at least ten times `clock_skew`|Every broker session's hard expiry: AS-1 grants the broker access for each session for this long after the session opens, and does not extend it. It caps how long agents act for a user without a fresh sign-in. A session whose agents keep running past it loses gateway access until the user's next request reopens it. Requires `--identity-broker-as1-issuer`.|
|`schedule_grant_max_lifetime`|`identityBroker.settings.scheduleGrantMaxLifetime`|Unset|`1s` to `720h` in whole seconds, and at least ten times `clock_skew`; unset or `0s` turns it off|The longest a [scheduled task](/features/sessions/scheduled-tasks.md#set-up-a-schedule-to-act-for-you) set up once can run unattended before its owner sets it up again: AS-1's maximum lifetime for the grant a schedule's setup gets, which every setup asks for in full. It is separate from `id_jag_max_lifetime` and never derived from it. Unset, the default, AS-1 issues no schedule grants and setup fails with `schedule_setup_unavailable`. A stolen broker client key used with one fresh user access token can act for that user for this long. Requires `--identity-broker-as1-issuer`.|
|`id_jag_lifetime`|`identityBroker.settings.idJAGLifetime`|`60s`|`1s` to `300s` in whole seconds|How long each grant AS-1 issues for a gateway call (an ID-JAG) stays valid, and so the longest the gateway token issued for it lasts. It applies to the servers a gateway entry routes. Requires `--identity-broker-as1-issuer`.|
|`credential_lifetime`|`identityBroker.settings.credentialLifetime`|`1h`|More than `0s`, up to `1h`|How long an agent credential, and so a stolen one, stays usable.|
|`client_assertion_lifetime`|`identityBroker.settings.clientAssertionLifetime`|`60s`|`1s` to `60s` in whole seconds|How long each client assertion the broker signs to authenticate at AS-1 and the gateway's authorization server stays valid. Each is accepted once.|
|`clock_skew`|`identityBroker.settings.clockSkew`|`30s`|`0s` to `60s`|How far the broker's clock may differ from other servers'. The broker accepts an agent credential for this long past its expiry, ends each session this long before its hard expiry, and remembers each user access token it converted into a session, refusing its reuse, for this long past the token's expiry. A larger value keeps an expired credential working longer and shortens every session. The maximum is `60s` because AS-1 tells an agent to renew its credential only within 60 seconds of its expiry.|
|`as1_request_timeout`|`identityBroker.settings.as1RequestTimeout`|`10s`|`1s` to `30s`|How long the broker waits for each request to AS-1. Other requests that open the same session wait while a session open makes up to two of them.|
|`as2_request_timeout`|`identityBroker.settings.as2RequestTimeout`|`10s`|`1s` to `1m`|How long a gateway call waits for each request to the gateway's authorization server.|

`mecak8s` refuses to start when a value is not a duration or is outside its
allowed values, when `clock_skew` is more than a tenth of
`id_jag_max_lifetime` or a set `schedule_grant_max_lifetime`, or when the file sets `id_jag_max_lifetime`,
`schedule_grant_max_lifetime`, or `id_jag_lifetime` without
`--identity-broker-as1-issuer`. The chart refuses
to render a value that is not a Go duration, any setting with the broker
off, and `idJAGMaxLifetime`, `idJAGLifetime`, or `scheduleGrantMaxLifetime`
without `identityBroker.as1.issuer`. It leaves the allowed values to `mecak8s`, so a
value out of range renders and the pod then fails to start.

### Declare the embedded gateway

The configuration file can list the MCP gateway the broker authorizes agent
calls through. The list is optional and takes at most one entry, which
describes the embedded gateway `mecak8s` runs for MCP servers with
`auth.mode: oauth`. With the chart, set `identityBroker.gateways`:

```yaml
identityBroker:
  gateways:
    - kind: embedded
      as2Issuer: https://mecatl.example.com/v1/mcp/broker
      tokenEndpoint: https://mecatl.example.com/v1/mcp/broker/oauth/token
      resource: https://mecatl.example.com/v1/mcp/broker/mcp
      servers: []
```

Without the chart, add `gateways` to the file. The fields below use the
file's names; the chart names `as2_issuer` and `token_endpoint` as
`as2Issuer` and `tokenEndpoint`.

```json
"gateways": [{
  "kind": "embedded",
  "as2_issuer": "https://mecatl.example.com/v1/mcp/broker",
  "token_endpoint": "https://mecatl.example.com/v1/mcp/broker/oauth/token",
  "resource": "https://mecatl.example.com/v1/mcp/broker/mcp",
  "servers": []
}]
```

|Field|Meaning|
|-|-|
|`kind`|`embedded`. `mecak8s` refuses `external`: external gateways are not supported yet.|
|`as2_issuer`|The issuer of the gateway's authorization server: the scheme and host of `mcp.broker.callback_url` followed by `/v1/mcp/broker`. It must differ from AS-1's issuer, comparing the path too, because the broker authenticates to both with the same key.|
|`token_endpoint`|That issuer followed by `/oauth/token`, as the authorization server advertises it.|
|`resource`|That issuer followed by `/mcp`.|
|`servers`|MCP server names, matched exactly, each with `auth.mode: oauth`. Listing any requires a hosted AS-1 and AS-2's client at the company IdP, and then every `auth.mode: oauth` server must be listed; see [Route servers through the gateway](#route-servers-through-the-gateway).|

`mecak8s` derives the embedded gateway's issuer, token endpoint, and resource
from `mcp.broker.callback_url` and refuses to start when the entry names
others, when it runs no embedded gateway, or when the file names no broker
client key. An entry also requires the gateway's own signing key, below.
Without an entry, the MCP broker runs as it does with the identity broker off.

The entry also decides the audience of the tokens the MCP gateway issues:
without an entry it is the gateway's issuer, and with one it is the entry's
`resource`. Adding or removing the entry therefore changes the audience, and
users must [enroll](/features/security-and-execution/mcp-oauth-and-credentials.md)
their protected MCP servers again.

An entry with no servers routes no calls through the gateway: it registers the
broker as a client of the gateway's authorization server and keeps that
server's signing key across restarts.

#### Set the gateway's signing key

The embedded gateway's authorization server signs its tokens with the key in
the `mcp.broker.signing_key_file` setting. Earlier keys listed in
`mcp.broker.fallback_key_files` keep verifying the tokens they signed, so the
key can rotate the same way as the broker's keys. Both take absolute paths to
PEM private keys. `mecak8s` requires the key with the identity broker on and a
gateway entry, refuses it otherwise, and refuses a key, or a fallback, that is
also one of the broker's keys. With the chart, name an existing Secret key in
`mcp.broker.signingKey` and its fallbacks in `mcp.broker.signingKey.fallbacks`;
the chart projects them read-only and renders the setting. See the
[configuration reference](/reference/configuration.md) for the setting.

`mecak8s` reads the key at startup, so restart the Deployment after changing it
in a Secret.

#### Route servers through the gateway

To route servers through the gateway, the gateway's authorization server
(AS-2) must trust the grants AS-1 issues for each call. AS-2 signs each user in
at the same company IdP as AS-1 and matches them by the same `subjectClaim`.
`mecak8s` refuses to start when the entry lists `servers` without a hosted
AS-1 and AS-2's client ID, and the chart refuses to render. It also refuses to
start when the entry lists `servers` but leaves out an `auth.mode: oauth`
server: list every one, or remove the ones you don't route.

```yaml
identityBroker:
  gateways:
    - kind: embedded
      as2Issuer: https://mecatl.example.com/v1/mcp/broker
      tokenEndpoint: https://mecatl.example.com/v1/mcp/broker/oauth/token
      resource: https://mecatl.example.com/v1/mcp/broker/mcp
      servers: [<SERVER_NAME>]
  as2:
    upstream:
      clientID: <AS2_CLIENT_ID>
      clientSecret:
        secretName: mecak8s-as2
        key: upstream-client-secret
```

Ask the IdP administrator to register a second web application, for AS-2, at
the IdP of `identityBroker.as1.upstream.issuer`, with the redirect URI
`<AS2_ISSUER>/oauth/callback`, where `<AS2_ISSUER>` is the entry's
`as2Issuer`. AS-2 reaches the IdP with AS-1's `upstream.caSecret` and
`upstream.allowPrivateAddresses` settings. AS-2 requests the `openid` and
`offline_access` scopes and forces no prompt, so the IdP must issue it a
refresh token without showing a consent screen. Otherwise, a user's gateway
sign-in stops working when the IdP's access token expires.

With AS-2's client set, every sign-in at the gateway starts at the company IdP.
The step is silent while the user's IdP session is live.
AS-2 then keys users by their company identity, so after you set the client on
a running deployment, users must enroll again and connect their providers
again. Expect these effects of IdP policy at the gateway sign-in:

- The IdP shows a consent screen the first time each user signs in, unless an
  administrator has consented for the organization. In Microsoft Entra ID,
  grant admin consent to AS-2's application.
- A user signed in to several accounts in the browser sees the IdP's account
  picker and must choose the account they sign in to Mecatl with. AS-2 treats
  any other account as a different user.
- A conditional access or MFA policy that targets AS-2's application can
  prompt users during the gateway sign-in.

AS-2 takes the company IdP and identifying claim from AS-1's
`identityBroker.as1.upstream.issuer` and `identityBroker.subjectClaim`, and
records both with each user's company identity. Changing either one gives every
user a new gateway user, so users enroll and connect their providers again.
An identity AS-2 stored before it began recording them gets the IdP and claim
the next time its user signs in at the gateway. Until then, AS-2 accepts that
identity under any IdP or claim, so a user at a new IdP whose value matches it
is treated as its old user. Roll out this upgrade and a later IdP or claim
change separately, and make the change after most users have signed in at the
gateway once. Any user who has not signed in by then can still be matched to a
user at the new IdP.

AS-2 verifies AS-1's grants with the keys AS-1 publishes at
`<ISSUER>/.well-known/jwks.json`, where `<ISSUER>` is
`identityBroker.as1.issuer`. AS-2 fetches them over HTTPS from the `mecak8s`
pod, so the pod must reach that URL. When the certificate served there comes
from a private CA, name the CA in `identityBroker.as2.as1.caSecret`.
When the issuer's host is a private or loopback address from the pod, such as
an in-cluster Service, also set `identityBroker.as2.as1.allowPrivateAddresses`.
Without it, `mecak8s` refuses to start when the issuer names a private IP
address. When the issuer's hostname resolves to a private address, `mecak8s`
starts, but AS-2 refuses to fetch AS-1's keys, so every gateway call fails.

Agent calls to the listed servers run with the provider accounts each user
connected at the gateway, and the gateway refreshes an expired provider token
without the user. When it can't, as after the provider revoked the user's
consent, the call fails with a link that connects that provider again; the user
opens it and retries.
[Enrollment](/features/security-and-execution/mcp-oauth-and-credentials.md)
lists the servers' tools with the user's sign-in at AS-1, with no sign-in at the
gateway. A user who has never signed in at the gateway gets a connect link
instead: `<AS2_ISSUER>/connect`, the same link for every user. Enrollment
presents it and stays pending, and an agent call to a listed server returns it
in the tool error. Opening it signs the user in at the company IdP, with no consent
page, and asks them to approve each provider.
Canceling at the company IdP fails the sign-in. A provider the user cancels, or
whose approval fails, is skipped, and the sign-in completes without it. The last
page tells the user to go back and retry. A pending enrollment lists again when
the client checks it, at most once every 15 seconds. A listed server whose
provider the user hasn't connected doesn't hold up enrollment: the session gets
that server's `sign_in` tool in place of its tools. A named agent whose
`tools` [lists some of the server's tools](/features/agent-behavior/named-agents.md#limit-mcp-tools)
gets `sign_in` too, unless its `disallowedTools` excludes it. An agent call to `sign_in`
returns a connect link for that server's provider only:
`<AS2_ISSUER>/oauth/connect?provider=<PROVIDER>`. Opening it signs the user in
at the company IdP, with no consent page, and asks them to approve that one
provider; the last page says whether it connected. Once the user has connected,
refreshing the session's MCP tools (`/mcp-refresh` in `mecatui`; a new session
or `/clear` refreshes them on its own) replaces
`sign_in` with the server's tools. A call to a tool the gateway no longer offers
the user fails without reaching the server. The gateway reserves the name
`sign_in` on every listed server, so a server's own tool of that name isn't
offered.

Both connect links connect whoever signs in through them, under their own
company account. When the browser is signed in to the company IdP with another
account than the one the user signs in to Mecatl with, the retry asks them to
connect again. They sign out of that account in the browser and open the new
link. Provider accounts connected before an upgrade that enables this are not
read, so users connect them once more.

Give each installation its own Redis database. The gateway stores provider
tokens by user and provider under a fixed key prefix, so two installations
sharing one database, with the same company IdP and a server of the same name,
would read and refresh each other's users' provider tokens.

### Keep the broker's keys out of sessions

The broker reads its keys from files in the `mecak8s` pod, so it runs only
where sessions cannot read that filesystem. With `identityBroker.enabled`, the
chart refuses a `workspace` and `mecak8s` refuses `--workspace`. Sessions are
then file-less. To give them files, use the
[Redis virtual workspace](state-and-execution.md#redis-virtual-workspace)
(`redis.filesystem.enabled`) or [Kubernetes execution](native-execution.md)
(`execution.enabled`); both keep session files outside the pod's filesystem.

### Collect `mecak8s` audit records

`mecak8s` writes its audit records to standard output, one JSON audit event
per line in the toolhive-core audit format, which your log collector picks up
with the pod's other output. The identity broker's records say who acted and
for whom: session opens and closes, agent registrations, delegations from one
agent to another, ID-JAG issuance, each gateway call's decision, the
dispatch and result `mecak8s` reports for each call attempt, and, in a
`mecatl_schedule_run_report`, a scheduled run's lapse, naming the server that
lapsed, or the tools its setup recorded that the run's listing lacked. `mecak8s` adds
its own records of each API request, and of each check that a request's caller
owns a session the request names. When protected MCP servers are served through the
[embedded gateway entry](#declare-the-embedded-gateway), the MCP gateway adds
an event for each request it serves, naming the acting agent. Records carry
credentials only by token ID, and issuer where recorded, never their values.
Later events name session-open, registration, and delegation events, and a
schedule's setup and renewal events, by their `audit_id`, so keep those
longer; the
[retention classes](#deliver-the-records-to-storage-mecak8s-cannot-change)
say how long.

The broker waits until a record is written before it opens a session, admits
an agent, accepts a delegation report, or issues an ID-JAG or a gateway token.
When the destination fails or takes longer than 10 seconds to accept that
record, the operation changes nothing and fails with reason
`record_not_accepted`, so a stalled destination also stops agents and helpers
from starting:

- A session open that used the client's access token fails as unauthenticated,
  because the token is spent. The client refreshes the token and opens again;
  a second such failure for the same caller within a minute fails as
  unavailable.
- Any other session open, an ID-JAG, or a gateway call fails as unavailable and
  is retried.
- A new helper or team member whose first registration or delegation report
  fails does not run.

Closes and refusals take effect without waiting, and so do API requests. The
broker sends their records, and `mecak8s` its own, in the background, and
`mecak8s` logs any it could not deliver.

`mecak8s` records every request that reaches its API, refused ones included, so
audit volume grows with unauthenticated traffic. Rate-limit that traffic in the
service mesh or ingress in front of `mecak8s`; when its own queue of records is
full, `mecak8s` drops refused requests first and logs each record it drops.

#### Deliver the records to storage `mecak8s` cannot change

A record is evidence once it is in storage that a compromised `mecak8s` cannot
change or delete. The reference collector in
[`deploy/mecak8s-audit-collector`](https://github.com/stacklok/mecatl/tree/main/deploy/mecak8s-audit-collector)
delivers the records to S3-compatible object storage with object lock in
compliance mode. It is a Fluent Bit DaemonSet in its own `mecatl-audit`
namespace: on each node it reads the `agent` container's standard output and
uploads each record, unchanged, to the bucket of its retention class. It holds
the store's only write credential; nothing in the `mecak8s` namespace holds
one.

Create one bucket per retention class with object lock turned on, and give each
a default retention in compliance mode. Turn object lock on when you create the
bucket: not every store can turn it on for an existing one. No credential can shorten or remove a
delivered record's retention, but the bucket's default applies only to records
delivered later, so restrict who can change a bucket's lock configuration:

|Setting|Records|Default retention|Why|
|-|-|-|-|
|`AUDIT_SESSION_BUCKET`|The broker's (`component` `mecatl-broker`) `mecatl_session_open`, `mecatl_instance_registered`, and `mecatl_delegation`|Your retention period plus `identityBroker.settings.idJAGMaxLifetime` (`mecak8s` applies 12 hours when it is empty)|Every later record of a session names these by `audit_id` for as long as the session lasts, up to its hard expiry.|
|`AUDIT_SCHEDULE_BUCKET`|The broker's `mecatl_schedule_setup`, a schedule's setup and renewal records|Your retention period plus `identityBroker.settings.scheduleGrantMaxLifetime`|Every record of a schedule's runs names the setup or renewal record it runs on, until that grant's horizon.|
|`AUDIT_STANDARD_BUCKET`|Every other record|Your retention period|Each record is kept for the period from when it was written.|

`mecatl_schedule_expired` and `mecatl_schedule_revoked` records go to the
standard bucket. The `mecak8s` scheduler records a grant's expiry within one
`--scheduler-tick-interval` of its horizon. An expiry recorded later, because
the scheduler was not running at the horizon, or a revocation after the
horizon can outlive the setup record it names. Each carries the schedule's
owner, the grant's user, and `source_jti` itself, and the expiry record the
horizon too.

You choose the retention period and the store enforces it; these are the
minimums. Object lock counts from the upload, which follows the record's
`logged_at`. A line on standard output that is not an audit event goes to the
standard bucket under `unparsed/` rather than being dropped.

Give the collector a credential that can only put objects into the buckets,
and give investigators one that can only list and read their versions and locks
(`s3:ListBucketVersions`, `s3:GetObjectVersion`, and `s3:GetObjectRetention` on
AWS S3, or your store's equivalents). Copy
`settings.example.yaml`, fill in the buckets, the store's endpoint, the
credential, `MECAK8S_FULLNAME`, the chart's fullname
(`<RELEASE>-mecak8s` unless you set `fullnameOverride`), and
`MECAK8S_NAMESPACE`, the namespace the release runs in. Take both from the
running Deployment: with a wrong value the rollout succeeds and the collector
reads no logs. Then apply the
collector, its routing of the broker's records to the session and schedule
buckets (`broker-routing.yaml`), and your settings:

```sh
kubectl apply -f deploy/mecak8s-audit-collector/collector.yaml
kubectl apply -f deploy/mecak8s-audit-collector/broker-routing.yaml
kubectl apply -f <SETTINGS_FILE>
kubectl rollout status daemonset/mecatl-audit-collector -n mecatl-audit
```

:::info[Changed in v0.71.0]

`broker-routing.yaml` adds the schedule bucket. Before you apply the new file
to a running collector, create the schedule bucket, add
`AUDIT_SCHEDULE_BUCKET` to your settings, and apply the settings. After
applying the new file, restart the collector so its pods read both:

```sh
kubectl -n mecatl-audit rollout restart daemonset/mecatl-audit-collector
```

Without the setting, the collector has no bucket for schedule setup and
renewal records.

:::

A ready DaemonSet does not show that records arrive. Send one call through
`mecak8s`, then list the object versions in each bucket the record should reach
and read one version's lock, as shown below. The version's mode is `COMPLIANCE`
and its retain-until date matches the bucket's default retention.

The collector reads its settings when it starts, so restart the DaemonSet after
changing them. Add the node selector and tolerations your `mecak8s` pods use.
Its NetworkPolicy allows no ingress, and egress only to DNS and to TCP port 443
on any address. Narrow that rule to your store's addresses, add one for a store
inside the cluster if your network plugin does not match pod addresses by IP
block, and allow your metrics scraper in on port 2020.

A record is delivered once the store has it. Until the collector reads a
record, `mecak8s` can lose it but cannot change it. The record leaves the
container as it is written, and the collector reads it within about a second,
but `mecak8s` can write enough output to rotate unread records off the node,
and nothing detects that loss yet. Size the kubelet's container log rotation
(`containerLogMaxSize` and `containerLogMaxFiles`) for your audit volume.
Alert when a node runs no ready collector pod and on the collector's retries
and output errors, since records stay unread while the collector is missing or
stalled. A record the collector has read waits on the
node until it is uploaded, out of `mecak8s`'s reach. If the node is deleted
instead of restarted (autoscaler scale-down, a reclaimed spot node, a replaced
node), those records are lost. Keep `AUDIT_UPLOAD_TIMEOUT` short, and wait that
long after a node's last record before you delete it.

A compromised `mecak8s` can also add records. Any line it writes to standard
output that parses as an event is stored as a delivered record, including one
whose `mecatl.supersedes` names a genuine record. The stored bytes never change,
but a reader can be misled. Trust the upload time of an object version, which
the store sets, and not `logged_at` or a `mecatl.supersedes` link, and treat a
record that cancels or repeats the `audit_id` of one uploaded much earlier as
suspect. The collector also reads every pod in the release's namespace whose
name starts with the fullname and a dash and that has a container named
`agent`, and stores its records as the release's, so keep who can create pods
there as narrow as who can change the release.

Everything delivered is locked for the full retention period. A flood of output
from a compromised `mecak8s` is stored for that long, and it fills the
collector's state directory on the node while the store is slow or down. The
records carry owner and user identifiers, so an erasure request cannot be met
until the period ends. Choose the period with that in mind.

Object lock keeps every version of an object. A write to an existing key adds
a version and leaves the delivered one as it was, so investigators list and
read object versions, not only the latest object under each key. With the AWS
CLI (add `--endpoint-url <STORE_ENDPOINT>` for another S3-compatible store):

```sh
aws s3api list-object-versions --bucket <BUCKET> --prefix records/
aws s3api get-object-retention --bucket <BUCKET> --key <KEY> --version-id <VERSION_ID>
```

To have the broker's records on disk before it acts, write them to a file
instead: pass `--identity-broker-audit-file=<ABSOLUTE_PATH>` in `extraArgs`
and mount a writable volume at that file's directory, where the gateway's file
and rotated files are created too. The broker syncs each of its records to the
file before it acts, so a call's decision is on disk before the call is sent.
`mecak8s`'s own records go to the same file without a sync of their own, so a
crash can lose the most recent ones. The embedded MCP gateway writes its
events to a file of its own in the same directory, named with `-gateway`
before the extension: `audit.jsonl` gives `audit-gateway.jsonl`. Set
`--identity-broker-gateway-audit-file=<ABSOLUTE_PATH>` to choose another path.
`mecak8s` can rewrite or delete any record in these files until a collector
has shipped it, and nothing detects a rewrite. Ship both files promptly from a
volume that outlives the pod, since an `emptyDir` is deleted with it. The
reference collector reads standard output only.

:::info[Changed in v0.0.53]

The embedded MCP gateway's events moved out of the
`--identity-broker-audit-file` file into the gateway's own file. If your
shipper reads only the broker's file, add the gateway's file to it. The
gateway's file is created in the broker's file's directory, so that directory
must be writable. If you mount only the file itself, for example with a
`subPath` mount, set `--identity-broker-gateway-audit-file` to a path on a
writable volume.

:::

A write cut short by a full disk or a crash can leave part of a line in the
file. The broker never rewrites it. The next broker or `mecak8s` record, even
after a restart or a reopen, starts on a new line. The gateway writes its own
file and doesn't do this, so a gateway event written first after a crash can
join a partial line in the gateway's file. The broker's file can also gain
empty lines: one each time `mecak8s` opens it when it can append to the file
but not read it, such as at a restart, and one after a failed write that still
wrote its whole line. Skip lines that are not JSON when you read the files:
the examples below start with `jq -cR 'fromjson?'`, which keeps only the
complete events.
`mecak8s lineage` handles such lines itself.

#### Rotate the audit files

Set `--identity-broker-audit-file-max-size=<MIB>` to rotate the broker's audit
file by size. Before a record would take the file past that size, the broker
syncs and closes the file, renames it with the rotation time in UTC before its
extension, such as `audit-2026-12-02T10-07-18.123.jsonl`, and starts a new
file at the configured path. A record is never split across two files. When
the rename or the new file fails, the record is not written, as for any other
write failure: an operation waiting for it fails with `record_not_accepted`,
and the next record tries the rotation again.

The broker keeps every rotated file. Deleting a rotated file deletes its
records, so let the store you ship to enforce retention, and remove a rotated
file once your shipper has delivered it. To bound disk use instead, set
`--identity-broker-audit-file-max-backups=<COUNT>`: after each rotation, the
broker deletes the oldest rotated files beyond that count. That is your own
retention choice, and it is safe only when the shipper always delivers a file
before it is deleted.

A shipper that tails the file must follow it through a rename, tracking the
file rather than its name, as Fluent Bit's `tail` input does. A shipper that
follows only the name misses the records written just before each rotation.
Ship rotated files, like the file itself, to
[storage `mecak8s` cannot change](#deliver-the-records-to-storage-mecak8s-cannot-change).

To rotate the files with an external tool instead, rename them and send
`mecak8s` a `SIGHUP`. The broker opens its file at its path again before the
next record, and the embedded MCP gateway opens its own file again at once.
Events written before a file is reopened stay in the renamed file, later ones
go to a new file at the path, and no event is split between the two. Don't
rotate with `copytruncate`, which loses any record written between the copy
and the truncate.

`--identity-broker-audit-file-max-size` rotates only the broker's file. The
gateway's file grows until you rename it and send a `SIGHUP`, so size its
volume for that growth or rotate it on a schedule.

If the gateway cannot open a new file at its path, `mecak8s` logs the warning
`identity broker gateway audit file`, and the gateway keeps writing to the
renamed file. It does not try again on its own: the renamed file stays its
live file until you fix the cause, such as the directory's permissions, and
send another `SIGHUP`. Until then, don't compress or delete the renamed file.
`logrotate` doesn't check for this, so set `delaycompress`, and resolve the
warning before the next rotation compresses or removes the file.

#### Read the records

The examples below read every audit file in the directory under the default
names: `audit-*.jsonl audit.jsonl` matches the broker's rotated files, the
gateway's `audit-gateway.jsonl`, and the broker's current file. Gateway events
are only in the gateway's file, so if you set
`--identity-broker-gateway-audit-file`, add that file to the command. Add the
files an external rotation tool renamed too, such as `audit.jsonl.1`.

Each complete line is one event, and records are never edited. A record whose
`metadata.extra["mecatl.supersedes"]` names another record's
`audit_id` cancels it: the earlier event did not take effect. For
example, the broker withheld a gateway token because it could not confirm the
call's decision was written. Leave cancelled records out when you count or
alert on successes:

```sh
jq -cR 'fromjson?' audit-*.jsonl audit.jsonl |
jq -s 'map(.metadata.extra["mecatl.supersedes"] // empty) as $cancelled
       | map(select(.audit_id as $id | $cancelled | index($id) | not))'
```

Records about the same call attempt share `metadata.extra["mecatl.attempt_id"]`.
The `mecatl.supersedes` link holds even after records from several files are
merged or re-sorted.

A `mecatl_tool_decision` with outcome `success` means the broker allowed the
call and issued its gateway token. It does not mean the call ran. The MCP
gateway's events (`component` `vmcp-server`), in the gateway's own file,
record whether the gateway served the request; a tool that failed inside a successful response is still
`success` there.

Each gateway event of a request the gateway admitted names the gateway token it
accepted and the call that token was issued for, both taken from the token AS-2
signed. Join a
gateway event to its decision by these fields rather than by agent, tool, and
time, which can match two calls an agent makes at once:

|Gateway event|Broker decision|Names|
|-|-|-|
|`subjects.gateway_token_jti`|`data.gateway_token.jti`|One attempt of one call|
|`subjects.operation_id`|`metadata.extra["mecatl.operation_id"]`|The call, across its attempts|

A retried call keeps its operation ID and gets a new gateway token for each
attempt. A listing event has no operation ID, so join it by token ID only. A
decision with `data.gateway_token_unreferenced` set names no token ID, so join
its gateway event by operation ID. To pair each gateway event with its
decision by token ID:

```sh
jq -cR 'fromjson?' audit-*.jsonl audit.jsonl |
jq -s '(map(select(.type == "mecatl_tool_decision" and .outcome == "success"
                   and .data.gateway_token.jti))
        | INDEX(.data.gateway_token.jti)) as $decision
       | map(select(.component == "vmcp-server" and .subjects.gateway_token_jti))
       | map({decision: $decision[.subjects.gateway_token_jti].audit_id,
              type, outcome, operation: .subjects.operation_id})'
```

The call's result is in `mecatl_tool_outcome`. `mecak8s` reports each
attempt the broker issued, and the broker records it as a
`mecatl_tool_dispatch` and, for a sent request, a `mecatl_tool_outcome`. Both
set `data.decision_record` to the decision's `audit_id` and carry its target
and subjects. A dispatch is `success` when the request was or may have been
sent, and `failure` when it never was. An outcome is `success`, `failure`,
`error`, or `unknown` when the call may have run but no result was seen, for
example after the run was cancelled. To list each decision's reported result:

```sh
jq -cR 'fromjson?' audit-*.jsonl audit.jsonl |
jq -s 'map(select(.type == "mecatl_tool_outcome" and (.data.mismatch // "") == ""))
       | map({decision: .data.decision_record, outcome, cause: .data.cause})'
```

These records are what `mecak8s` reported, marked `data.provenance`
`reported:mecak8s`. A decision with no dispatch record means the attempt was
not reported, not that it did not run.

A dispatch or outcome with `data.mismatch` set does not agree with what the
broker issued or already recorded for that attempt. Investigate it; don't
count it. With `attempt_unknown` or `operation_mismatch` it names no decision
and no target. `attempt_unknown` is expected for an attempt issued before the
broker restarted, or reported more than an hour after its session closed: the
broker keeps issued attempts in memory. Its `mecatl.operation_id` and
`mecatl.attempt_id` still link it to the decision. A
`mecatl_tool_report_rejected` record is a report the broker refused as
malformed. It describes the report, not the call.

An outcome with `data.late_result` set adds to the `unknown` outcome whose
`audit_id` is in `data.follows`. It does not replace that record.

Records with `component` `mecak8s` come from the API in front of the broker. A
`mecatl_api_request` records whether `mecak8s` admitted a request, not whether
the request succeeded:

- `success`: the request was admitted. Its subjects name the owner
  (`owner_iss` and `owner_id`, the company identity sessions belong to), the
  sign-in subject (`user_iss` and `user_id`), and the client the access token
  was issued to (`user_client_id`, with the token's issuer in
  `user_client_iss`).
- `denied`: the request was refused. With `data.code` `bearer_rejected` the
  bearer was refused, and the record names no one, because `mecak8s` verified
  no one. With `rate_limited` the bearer was verified first, so the record
  names the caller.
- `error`: the identity provider was unavailable, or the caller ended the
  request first.

An admitted request's `data.access_token.jti` matches `data.source_jti` on the
broker's successful `mecatl_session_open` with `data.kind` `converted`, the
open that converted the same token. Refused opens and later opens with the same
token carry that `source_jti` too, so match only the converting open. One
token covers many requests, so many requests can match one session open:

```sh
jq -cR 'fromjson?' audit-*.jsonl audit.jsonl |
jq -s '(map(select(.type == "mecatl_session_open" and .outcome == "success"
                   and .data.kind == "converted")) | INDEX(.data.source_jti)) as $open
       | map(select(.type == "mecatl_api_request" and .outcome == "success"))
       | map({request: .audit_id, session_open: $open[.data.access_token.jti].audit_id})'
```

A `mecatl_session_ownership_check` records whether the caller of the request
in `data.api_request` owns the session in `target.name`: `success`, or
`denied` when the caller does not. Only a request that names an existing
session directly records a check. A session ID that does not exist, session
listings, team lookups, and scheduled tasks record none, so probing unknown
session IDs leaves only request records. One request can record the same
check more than once, so count requests, not checks. A run of `denied` checks
from one owner across many sessions is worth investigating. To list which
owner reached each session, and with which request:

```sh
jq -cR 'fromjson?' audit-*.jsonl audit.jsonl |
jq -s '(map(select(.type == "mecatl_api_request")) | INDEX(.audit_id)) as $req
       | map(select(.type == "mecatl_session_ownership_check" and .outcome == "success"))
       | map({session: .target.name, owner: .subjects.owner_id,
              request: $req[.data.api_request].target})'
```

A `mecatl_instance_registered` record names the agent's creating parent, and
a `mecatl_delegation` record names the run that handed work to an agent.
Members of a team created through the API from a session have neither, so
`mecak8s` reports the session's main agent as their parent and a run of it
as the delegating run. Those records set `data.lineage.stand_in_parent` or
`data.lineage.stand_in_delegating_run` to `true`: the main agent stands in
for the API request and did not create the members or delegate to them.
When you trace an agent back to its origin, stop at a record with either mark
set. The delegation's `run_owner_id` subject is the user who ran the team. No
record links it to the request that ran the team. A delegation reported
again after a broker session reopens gets a new record, so first follow
`data.lineage.previous_record` back to the delegation's first record. Then
find the request among the `mecatl_api_request` records above by its owner
(`owner_id` matches `run_owner_id`), its target, and a time just before that
first record. A team run over gRPC has `target.method`
`/mecatl.v1.HarnessService/RunTeam`, and one over HTTP has `target.endpoint`
`/v1/teams/<TEAM_ID>/run`. Every other registration and delegation record
sets its mark to `false`.

A tool-call decision's `data.transcript_point.tool_call_id` names the model's
tool call the decision is for, as `mecak8s` reported it. With the host session
(`data.lineage.host_session_id`) and incarnation (the `agent_instance_ref`
subject) of the registration in the decision's
`data.lineage.registration_record`, it leads to the point in the agent's
transcript where the call was made. The record holds no transcript content.
The session's owner opens that point:

```sh
curl -H "Authorization: Bearer $TOKEN" \
  "https://mecak8s.example.com/v1/sessions/<HOST_SESSION_ID>/transcript?incarnation=<INCARNATION>&tool_call_id=<TOOL_CALL_ID>"
```

The response's `point` names the message that made the call, in the transcript
or in the compaction archive that removed it. Otherwise it says the call is no
longer kept, or that the ID is ambiguous because more than one call used it. A
helper's compaction archive is not kept, so a helper's call that compaction
removed answers `not_kept`.
Only the owner can read it; anyone else gets `404`. The transcript is context,
not evidence: it lives in the session store, which `mecak8s` can change. If
the host session was deleted, a `mecatl_session_deleted` record with
`target.name` set to the host session ID says why: `data.cause` is
`owner_delete`, or `retention` with `data.retention_reason` `age` or `cap`.
Its `data.incarnation` tells it apart from a session created again under the
same ID, and `data.api_request` names the request that deleted it, when one
did. Helper and scheduled-run transcripts are deleted after seven days by
default while their audit records stay; see
[session retention](/operating/session-storage-operations.md#put-retention-in-operator-settings).

`metadata.extra["mecatl.provenance"]` says how the recording component knows
each subject:
`verified`, `credential-verified`, `record:<AUDIT_ID>` (taken from an earlier
verified record), `reported:mecak8s`, or `unavailable`.

#### Trace a call to the agents and user behind it

A gateway event names only the acting agent's SPIFFE ID, which is opaque.
`mecak8s lineage` follows the lineage records from that event to the agent,
each agent above it up to the session's main agent, the run each one
delegated from, and the session and its owner. It only reads records: give it
the audit files, in any order, or pipe them to it.

```sh
mecak8s lineage --record <GATEWAY_EVENT_AUDIT_ID> audit-*.jsonl audit.jsonl
```

The `mecak8s` image runs the command too, so you can use it wherever you can
read the records:

```sh
cat audit-*.jsonl audit.jsonl | docker run --rm -i ghcr.io/stacklok/mecatl/mecak8s:<VERSION> \
  lineage --record <GATEWAY_EVENT_AUDIT_ID>
```

The walk trusts the records it reads: any line with the broker's `component`
counts as a broker record. Run it over the files from
`--identity-broker-audit-file`, its rotated files and the gateway's file, as
[Read the records](#read-the-records) names them, once they reach storage
that `mecak8s` cannot change, not over the pod's mixed standard output.

From a gateway event, the walk joins the decision that issued the event's
gateway token, and only an event that names no token by its operation ID. An
event whose token no decision names stays unjoined, even when a decision of
the same operation exists: that decision belongs to another attempt, so
investigate the token. When the event names its acting agent or operation,
the decision must name the same ones.

`--record` also starts from a broker decision, dispatch, outcome, ID-JAG,
registration, or delegation record. `--gateway-token-jti` and
`--operation-id` start from those values instead of an event. `--agent` takes
a SPIFFE ID, such as the gateway event's `act.sub`, and finds only the agent's
creation ancestry: one agent has many registrations, so its SPIFFE ID names no
single session or run, and the trail reports both as unresolved. It starts
from the agent's latest registration, and stops at any registration of the
agent it cannot read, because that one may be the latest.

The command exits with status 0 when it writes a trail, complete or not, 1
when it cannot read the records or start the walk, and 2 for a usage error.
Check `complete` in the trail rather than the exit status.

The command writes the trail as JSON:

|Field|Holds|
|-|-|
|`start`|The `audit_id` given to `--record`; empty for the other starts|
|`rolled_back_by`|The record that cancelled the start record, when one did; the trail is then never complete|
|`start_outcome`|The outcome of a decision, ID-JAG, registration, or delegation start record the broker refused, such as `denied`; its lineage was never accepted, so the trail is never complete. A failed dispatch or outcome is not a refusal|
|`decision`|The `audit_id` of the broker decision the walk joined|
|`complete`|`true` when the walk reached the session and its owner, every chain ended at its root or at a stand-in mark with its run owner, and the start record was neither cancelled nor refused|
|`delegation`|The delegation records from the acting run up, ending at `root_run`, or at a stand-in mark with the `run_owner` who ran the team|
|`creation`|The registration records from the acting agent up to the session's main agent, or to a stand-in mark|
|`session`|The `record` that opened the session, and its owner and user, with the provenance of each. A user can sign in after the session opens, or again with a new grant, so the owner and user come from the open the start record names in `user_record`, through its decision for a dispatch or outcome. Without one, the session had no signed-in user when that record was made, and the owner is the one the session was opened for. For a session opened from a schedule, `schedule` names the schedule and, for a run, the `grant_record` it was opened from: the setup record, or a renewal record with `renewal` and the `replaced_record` it replaced. The owner and user then come from that grant record|
|`stand_in_disagreements`|Delegations whose stand-in mark differs from the receiving agent's registration; each chain ends at its own mark|

Each link merges the records written again for the same registration or
delegation, after a reopen, a move, or a credential renewal, and lists the
earlier ones in `previous_records`. Records that `mecatl.supersedes` cancels
are skipped. A chain or session the walk could not finish has a `stop` naming
the `record` it could not follow and the `reason`:

- `unresolved`: no record has that `audit_id`, only a cancelled one has, or a
  record names a parent, delegation, or session without its `audit_id`.
  Records can be missing when standard output dropped them; see
  [Collect `mecak8s` audit records](#collect-mecak8s-audit-records).
- `malformed`: the record is not valid JSON or not an audit event, is of
  another type or component, was refused, or disagrees with the record that
  refers to it. For example, a registration is of another agent than the call
  or child that names it, or a session open is of another session or owner
  than the registration.
- `truncated`: the references form a cycle, or the chain goes past eight
  levels below the main agent.

A broker restart gives every agent a new SPIFFE ID, and no record links the
identities from before and after it, so a trail never crosses a restart.

### Rotate keys with the chart

`mecak8s` reads every key only at startup, so each rotation step ends with a
restart. A `helm upgrade` that changes a key's Secret or key name rolls the pod
by itself; after changing a key inside an existing Secret, run
`kubectl rollout restart deployment/<RELEASE>-mecak8s`.

AS-1, the embedded gateway's authorization server (AS-2), and the broker run
in one `mecak8s` process with one replica and the `Recreate` strategy, so
every restart is a brief outage. Each restart drops the in-memory broker
sessions, agent registrations, and AS-1's sign-ins and refresh tokens, and
users sign in again, as [Sign-in and restarts](#sign-in-and-restarts)
describes. Plan rotations for a maintenance window.

#### Rotate the broker client key

AS-1 and AS-2 accept the broker client's assertions signed by any key in
`identityBroker.keys.brokerClient.keySet`, so the key set holds both keys
while the broker switches:

1. Generate the next key and its key set, and merge the old and new key sets:

   ```sh
   openssl ecparam -name prime256v1 -genkey -noout -out broker-client-next.pem
   deploy/mecak8s-idbroker/broker-client-key-set.sh < broker-client-next.pem > broker-client-next-jwks.json
   jq -s '{keys: (.[0].keys + .[1].keys)}' broker-client-jwks.json broker-client-next-jwks.json > broker-client-both-jwks.json
   ```

2. Put the merged key set in the Secret key `keySet` names, and restart.
3. Put the next private key in the Secret key `brokerClient` names, or point
   `brokerClient.key` at a new Secret key holding it, and restart.
4. Put the next key's key set alone in the `keySet` Secret key, and restart.

Because every server that checks the broker client's key restarts with the
broker, the overlap prevents no refused request in this layout. It matters
for a server outside the process, such as an external gateway, which reads
the key set on its own schedule.

#### Rotate a signing key

The agent issuer, AS-1, and AS-2 signing keys rotate the same way: make the
new key current with the old one as a fallback, restart, and remove the
fallback once everything the old key signed has expired.

|Key|Chart values|Keep the fallback for|
|-|-|-|
|Agent issuer|`identityBroker.keys.agentIssuer` and its `fallbacks`|`credential_lifetime` plus `clock_skew`: one hour and 30 seconds by default.|
|AS-1|`identityBroker.keys.as1Signing` and its `fallbacks`|AS-1's access token lifetime: one hour.|
|AS-2|`mcp.broker.signingKey` and its `fallbacks`|AS-2's token lifetime: one hour.|

For example, to rotate AS-1's key, add the new key to the `mecak8s-as1`
Secret as `signing-key-next.pem` and run `helm upgrade` with:

```yaml
identityBroker:
  keys:
    as1Signing:
      secretName: mecak8s-as1
      key: signing-key-next.pem
      fallbacks:
        - secretName: mecak8s-as1
          key: signing-key.pem
```

An hour after the pod restarts, set `fallbacks: []`, run `helm upgrade`
again, and delete the old key from the Secret.

AS-1's and AS-2's fallbacks must be private keys, because their servers load
every key file as a signing key and publish its public key. The broker only
verifies with an agent issuer fallback, so name its public key, in PKIX
(`PUBLIC KEY`) form, and the retired private key leaves the pod:

```sh
openssl ec -in agent-issuer.pem -pubout -out agent-issuer-old-public.pem
```

The restart that makes a new agent issuer key current also drops every agent
registration, and the broker refuses a credential issued before it whichever
key signed it. The agent issuer fallback therefore has no effect while the
broker runs in the `mecak8s` process, but the same procedure applies.

Fallbacks serve a planned rotation only. Remove a compromised key at once
instead of keeping it as a fallback.

### Keep keys in a secret manager

The chart mounts the broker's keys from Kubernetes Secrets. To hold them in
a secret manager such as HashiCorp Vault or AWS Secrets Manager, sync them
into the Secrets the `identityBroker.keys` and `mcp.broker.signingKey` values
name, for example with the External Secrets Operator or the Secrets Store CSI
Driver's Secret sync. The broker reads its keys only at startup, so restart
the Deployment after a sync changes a key. `mecak8s` cannot read keys from a
secret manager or use a signing service directly.

`mecak8s` refuses to start when the broker client's key set does not hold the
broker client key's public key. If the two sync at different times, a
restart between the syncs, such as one caused by a node drain, leaves the pod
failing to start until both arrive. Keep the broker client key and its key
set in one Secret that syncs both together, pointing
`identityBroker.keys.brokerClient` and `identityBroker.keys.brokerClient.keySet`
at it. During a rotation, sync the key set that holds both public keys before
the new private key.

### Choose the issuer

AS-1 serves its sign-in endpoints and discovery documents under the issuer
URL's path on the `mecak8s` HTTP listener. The issuer can be a dedicated
hostname, such as `https://signin.example.com`, or a path on the `mecak8s`
host, such as `https://mecatl.example.com/as1`. Route that hostname or path
prefix to the HTTP listener so browsers reach it.

AS-1's sign-in endpoints are anonymous. Behind an ingress, `mecak8s` cannot
tell users apart, so its rate limits are global: 50 requests per second, with
bursts of 200, for the browser sign-in endpoints, and a separate budget of the
same size for `<ISSUER>/oauth/token`, so a sign-in flood does not block token
refresh. One client can still use up the budget for everyone, so configure a
per-client rate limit for `<ISSUER>/oauth/*` at your ingress.

AS-1 also holds at most 10,000 sign-ins that have not been approved yet. Past
that, new sign-ins fail with a `server_error` until pending ones complete or
expire, within 15 minutes.

Keep the issuer once users have signed in. It is in every token, in each user's
saved `mecatui` login, and in the redirect URI registered at the company IdP.

### Register AS-1 at the company IdP

Ask the IdP administrator to register one web application for AS-1 with the
redirect URI `<ISSUER>/oauth/callback`. This registration replaces the separate
`mecatui` and Studio registrations: every client signs in through AS-1, so
per-application IdP policies can no longer tell those clients apart. AS-1
requests the `offline_access` scope with `prompt=consent`.

Set `subjectClaim` to a claim that is the same for a user across applications;
it has no default. For Microsoft Entra ID, use `oid`, because Entra ID issues a
different `sub` to each application. Use `sub` for an IdP whose `sub` does not
depend on the application. The claim names the user to MCP gateways; session
ownership still keys on the access token's `sub_id`.

### Sign-in and restarts

Users approve a consent page at AS-1 when they sign in. AS-1 keeps its users,
pending sign-ins, and refresh tokens in memory, so every pod restart or rollout
signs all users out of AS-1 and they run `mecatui login` again. The broker's
sessions live in the same memory, so a restart drops them too, and each
signed-in user's next request opens a new broker session. AS-1's signing key
comes from a Secret, so the access tokens AS-1 issued before a restart keep
verifying until they expire. AS-1 accepts each access token for one session
open, but it forgets which tokens it has accepted when the pod restarts. A token
used before a restart can open one more session after it, until the token
expires. Without a gateway entry, the MCP gateway's embedded authorization
server generates its own signing key at each start, so the tokens it issued
stop verifying after a restart; with one, it signs with
[the key you supply](#set-the-gateways-signing-key).

Turning on `oidc.ownerIdentity: sub_id` for a deployment with existing sessions leaves
those sessions with their previous owners; see
[Own resources by the `sub_id` identity](/features/security-and-execution/caller-identity.md#own-resources-by-the-sub_id-identity)
before switching.

## Security boundaries

|Boundary|Operator responsibility|
|-|-|
|**Filesystem isolation**|Ownership does not isolate a shared pod filesystem. Use separate workspaces or deployments for tenants that must not share files.|
|**Raw storage drivers**|Drivers are trusted infrastructure and do not authenticate end users. Restrict them to agent workloads and keep them off public Services.|
|**Ownerless data**|Caller APIs, retention, and scheduling exclude it. Preserve backups and use the [ownerless-record investigation](#investigate-ownerless-records); do not disable ownership on a tenant-facing service.|
|**Signing-key revocation**|The default one-hour JWKS staleness bound permits cached signing keys during a short IdP outage. Tokens remain valid until their own expiry.|
|**Rate limits and quotas**|`mecak8s` has no rate-limit flags. Enforce caller limits at the gateway or mesh.|
|**Identity broker and AS-1**|The identity broker and AS-1 run inside the `mecak8s` process and keep their state in its memory, so there is no separate broker listener or store for executor Pods to reach. AS-1's sign-in endpoints are public by design. Keep executor workloads on the `mecatl-execution` default-deny network policy, and do not give a workload profile egress to the `mecak8s` Service.|
|**Store confidentiality**|Production Redis requires verified TLS. Client-certificate authentication is not supported.|
|**Identity data**|The token's `name` claim, often an email address, is stored unredacted in session snapshots, schedule records, and durable event actor metadata. Configure retention and deletion accordingly.|
|**Authentication visibility**|Mecatl emits no authentication metric and does not log authentication failures. The caller sees the 401 or 503 response.|

## Connect global MCP servers

Use `mcp.servers` for global streaming-HTTP connections. The chart supports no
authentication, a bearer from a Kubernetes Secret, or an OAuth profile. It does
not accept inline credentials, arbitrary headers, stdio/SSE transports, browser
credentials, or a writable credential store.

Global OAuth profiles enforce an exact-origin network policy. Broker OAuth must
set `additionalOrigins: []`, `privateOrigins: []`, and `maxRedirects: 0`.
Startup performs the final URL, origin, and loopback validation after Helm has
validated the values and Secret references.

```yaml
mcp:
  servers:
    - name: public
      url: https://public-mcp.example/mcp
      auth: { mode: none }
    - name: github
      url: https://github-mcp.example/mcp
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: { name: mecak8s-mcp, key: github-token }
```

The static token is projected as `MCP_GITHUB_TOKEN`; it never appears in Helm
values, arguments, or a ConfigMap. For a browser-based GitHub OAuth App, use
`auth.mode: oauth` with
`upstream: {mode: oauth2, oauth2: {authorizationEndpoint, tokenEndpoint}}`
instead of `issuer`, and optionally declare a static `tools` catalog. OAuth uses
the per-session broker. One enrollment can cover several protected upstreams;
each token is sent only to its configured backend.

Set `mcp.broker.callbackURL` to the final public HTTPS callback. Route the full
`/v1/mcp/broker/` prefix to the `mecak8s` HTTP listener. Broker mode requires
OIDC caller identity.

Declared protected tools appear as placeholders before enrollment. Successful
enrollment discovers every protected backend and atomically replaces the
placeholders with a frozen per-session catalog. Failure exposes no partial
catalog. Keep preregistered client secrets in `SecretKeyRef`; broker metadata
and profiles remain non-secret ConfigMap data.

:::caution[Snapshots without provenance need a fresh session]

A session snapshot without workspace broker provenance cannot identify which
broker tools its authority covered. Mecatl cannot infer or repair that provenance.
Start a fresh session before using `/mcp-refresh`.

:::

:::caution[Broker mode is single-replica]

Broker sessions and OAuth state are process-local. The chart requires
`replicaCount: 1` and uses the `Recreate` strategy when `mcp.broker.callbackURL`
is set. Broker mode does not provide high availability or zero-downtime
rollouts.

:::

For a preregistered OAuth client, add this shape to the server entry:

```yaml
auth:
  mode: oauth
  oauth:
    issuer: https://issuer.example
    client:
      mode: preregistered
      preregistered:
        id: mecak8s
        secretKeyRef: { name: mecak8s-mcp-oauth, key: client-secret }
    scopes: [mcp.read]
    requestRefreshToken: true
    network:
      additionalOrigins: []
      privateOrigins: []
      maxRedirects: 0
```

Set `client.mode: cimd` with `cimd.documentURL` for client ID metadata, or
`client.mode: dcr` with an HTTPS RFC 8414 discovery URL for dynamic client
registration. A plain OAuth2 upstream uses explicit `authorizationEndpoint` and
`tokenEndpoint` values instead of `issuer`.

For an OAuth provider or MCP backend behind a private CA or at a private
address, such as one in the cluster, add `trust` to the server's `oauth` block.
Set either value without the other:

|Value|Description|
|-|-|
|`mcp.servers[].auth.oauth.trust.caSecret`|_Optional._ Secret key holding a PEM CA bundle the embedded MCP gateway trusts, beside the system roots, for this server's OAuth provider and its MCP backend URL. It does not admit a private provider address.|
|`mcp.servers[].auth.oauth.trust.allowPrivateAddresses`|_Optional._ Lets the embedded MCP gateway reach this server's OAuth provider, including its dynamic client registration endpoints, at a private (RFC 1918 or IPv6 unique local), loopback, or link-local address, such as an in-cluster Service. Link-local includes cloud metadata addresses such as `169.254.169.254`. The provider still requires HTTPS. The MCP backend URL may be a private address without it.|

The chart mounts the CA read-only and names it in the server's
`trust.ca_file` setting. `mecak8s` reads the CA for the provider at startup, so
roll the Deployment after changing the Secret.

## Maintain MCP network access and credentials

Keep MCP and OAuth endpoints on HTTPS and permit their egress through your
NetworkPolicy or mesh. `insecureHTTP: true` is accepted only for non-loopback,
non-OAuth HTTP servers and allows a bearer to cross the pod network in
cleartext. Use it only for an isolated in-cluster endpoint.

OAuth profile changes trigger a rollout. After changing a static bearer or OAuth
client Secret, roll the Deployment and keep both credentials valid during the
transition. The chart reserves these environment names:
`MECATL_INSTALLATION_ID`, `MECATL_DRIVER_AUTH_TOKEN`, and authentication names
generated by `mcp.servers`. Rendering fails when `extraEnv` collides with one.

Broker authorization storage uses a separate Redis connection that does not
reload Redis CA or ACL files. Restart the pod after rotating those files. The
main session-store connection can remain healthy, so `/readyz` does not detect a
stale broker connection.

## Give clients connection details

Give users the public gRPC address, server CA requirements, and advertised login
metadata. They can then follow [Connect to a server](/mecatui/remote-servers.md)
without access to Kubernetes or server credentials. Broker catalog inspection
also belongs to the connected client workflow.

## Next steps

- [Observe and troubleshoot the service](/operating/mecak8s/observe-and-troubleshoot.md).
- [Scale and recover the deployment](/operating/mecak8s/scale-recover-and-upgrade.md).

<span id="troubleshooting-start-here"></span>

## Troubleshooting

For a first-deployment 401, check the token audience and issuer:

1. **The audience is not in the token.** Keycloak, for example, puts only
   `account` in `aud` by default; your client ID appears only if you attach an
   Audience protocol mapper. Then `--oidc-audience=<CLIENT_ID>` never matches
   and **every** caller gets 401. Inspect `aud` locally without sharing or
   logging the token.
2. **The issuer string does not match.** `iss` is compared byte-exact, and an
   IdP stamps whatever external hostname it is configured to advertise,
   regardless of how your pods reach it. Take `--oidc-issuer` from the IdP's
   `/.well-known/openid-configuration`, never from the in-cluster Service URL.

Beyond that: a **401** means the credential was rejected (see the
[authentication errors](/reference/http-sse-api.md#authentication-errors)
reference for its challenge). A **503** means a
required JWKS refresh could not obtain current keys after the configured
staleness bound. Before that bound, a last-good JWKS can keep validation
available during a short IdP outage. Authn failures are **not currently
logged**, so inspect the caller response's status code.
