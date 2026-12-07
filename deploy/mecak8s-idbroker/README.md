# Local mecak8s identity broker + hosted AS-1 Kind profile

This is an **operator-run**, disposable Kind profile for developing the
identity broker. One command creates the `mecatl-idbroker` cluster with
`mecak8s` hosting AS-1 (the identity broker's sign-in server) and the embedded
MCP gateway (its authorization server AS-2 and vMCP, in process), Dex as AS-1's
and AS-2's upstream IdP and as the `demo` MCP server's OAuth provider, the
gateway fixture (`e2e/k8s/fixture/gatewayfixture`) as that server's MCP backend
(`gateway-backend`, an `echo` tool), cert-manager with a fixture CA, and local
Redis. It is not the production chart profile and not the `e2e/k8s/` proof.

The `demo` server stands in for an internal service that trusts the
company IdP, so you sign in once. The hosted AS-1 e2e journey instead gives
its `calendar` server its own provider with its own login form, as a third-party
service has.

It uses its own cluster, namespace (`mecatl-idbroker`), kubeconfig, state
(`.scratch/kind/mecatl-idbroker`), image tags (`ko.local/mecak8s:idbroker`,
`ko.local/mecatl-gateway-fixture:idbroker`), and host ports, so it runs alongside the `mecatl-dev` fixtures. The ambient
kubeconfig is never modified.

## Prerequisites

`kind`, `kubectl`, `helm`, `ko`, `openssl`, `nc`, and Docker (or Podman with
`KIND_EXPERIMENTAL_PROVIDER=podman`). Host ports `127.0.0.1:18090`, `18091`,
and `5557` must be free. Setup pulls cert-manager and Dex images.

## Use it

```sh
export ANTHROPIC_API_KEY=...       # or OPENROUTER_API_KEY; not both
task mecak8s-idbroker:up           # recreate the cluster, hosts-add, task build, login, gateway-connect, connect
task e2e:k8s:idbroker              # the identity broker Kind e2e specs, in their own cluster
```

`up` deletes and recreates the `mecatl-idbroker` cluster. It asks for `sudo`
only when an `/etc/hosts` alias is missing. Without a key, `mecak8s` runs the
offline mock model, which calls no tools, and `up` warns. With Anthropic the
model is `claude-sonnet-4-6` unless you pass `MODEL=<id>`; OpenRouter uses
`provider-real.yaml`'s model. The key reaches the cluster only as the
`mecak8s-anthropic` or `mecak8s-openrouter` Secret, from standard input.

At `login` the browser opens AS-1's consent page, then Dex's (Dex v2.46 asks
for approval too, because AS-1 asks for consent). Both use the fixture CA
(`.scratch/kind/mecatl-idbroker/fixture-ca.crt`, re-exported by `login` and
`connect`; every setup mints a new one), which the browser does not trust:
accept the warning or trust that file. Sign in as the dev-only Dex user
`dev@example.com` with password `password`. Sessions are owned by the Dex
identity in the access token's `sub_id`.

After `login`, `up` runs `gateway-connect`, which opens the embedded gateway's
connect link (AS-2's issuer plus `/connect`, the same for every user) in the
default browser. AS-2 shows no consent page. Dex reuses your sign-in for AS-2
and for the demo server, with no form, and the page ends asking you to go back.
`mecatui` also opens this link itself when a session starts for a user who has
not connected, so `gateway-connect` is a shortcut that runs the sign-in ahead of
time, not a requirement.
In `mecatui`, ask the agent to call the `demo` server's `echo` tool: it
returns `echoed`, called with your own Dex token for the demo server.

Without `gateway-connect`, the first call returns `connection_required` with
the connect link instead; open it in the browser you signed in with, then ask
again. Whoever opens the link connects their own account; if the call returns
the link again, you signed in as someone else. Dex asks for the password again
only when its session has lapsed (after an hour unused) or in another
browser. Tool listing shows the values
file's static `echo` definition until the session connects, which lists the
gateway's tools with your sign-in at AS-1. `mecatui` does this when a session
starts and after `/clear`; run `/mcp-refresh` to do it again. If you have not
signed in at the gateway yet, it opens the connect link first and lists once you
have.

To see a server's sign-in tool, skip the demo provider when you connect at
the gateway. Dex connects it without a page, so stop it first: run the steps
on their own and, before `gateway-connect`, block requests whose URL contains
`client_id=demo-client` in the browser's developer tools. The browser stops on
Dex's `/auth` URL; open its decoded `redirect_uri` with
`?error=access_denied&state=<STATE>`, taking `<STATE>` from the same URL, then
remove the block. The connection still completes, with the `demo` server's
`sign_in` tool in place of `echo`. Calling it returns `sign_in_required` with
AS-2's link for that provider alone,
`/v1/mcp/broker/oauth/connect?provider=demo` on AS-2's host. Open it, and run
`/mcp-refresh` again to get `echo` back.

`e2e:k8s:idbroker` needs kind v0.33.0 or newer and uses the mock model.
The steps `up` runs are tasks of their own: `kind-setup`, `hosts-add`,
`login`, `gateway-connect`, and `connect`.

## Use GitHub instead of the demo server

With `GITHUB_OAUTH_CLIENT_ID` and `GITHUB_OAUTH_CLIENT_SECRET` exported,
`kind-setup` (and `up`) layers `github-values.yaml`: the embedded gateway
fronts GitHub's remote MCP server (`https://api.githubcopilot.com/mcp/`) as
the `github` server, and `mecak8s` loads the agent definitions in
`agents/` (the read-only `repo-reviewer`) for both the harness and the
identity broker.

1. Register a GitHub App with:
   - the callback URL
     `https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091/v1/mcp/broker/oauth/callback`;
   - **Expire user authorization tokens** on, so GitHub returns a refresh
     token with each 8-hour user token;
   - read-only repository permissions: Metadata, Contents, and Pull
     requests (add Issues to read issues);
   - no webhook.

   Generate a client secret, and install the app on the account or
   organization whose repositories the agent may read, choosing those
   repositories.
2. Export the app's client ID and client secret as `GITHUB_OAUTH_CLIENT_ID`
   and `GITHUB_OAUTH_CLIENT_SECRET`, and run `task mecak8s-idbroker:up`. The
   secret reaches the cluster only as the `github-oauth-client` Secret, from
   standard input.
3. `up` opens the connect link (`gateway-connect`): Dex reuses your
   sign-in with no AS-2 consent page, then authorize the GitHub App.
4. In `mecatui`, ask the agent to have
   `repo-reviewer` review a pull request, such as `<owner>/<repo>#1`.

The token the gateway gets acts as you, limited to the app's permissions,
the repositories it is installed on, and what you can access, so GitHub
refuses writes whatever the agent asks for. A GitHub OAuth App also works
with the same values, but its `repo` scope lets the token write.

`repo-reviewer` may use only the `github` tools its `tools` list names,
`pull_request_read` and `get_file_contents`, plus the gateway's `sign_in`; it
has no built-in tools. After
editing `agents/`, run `task mecak8s-idbroker:agents-refresh`; the restart
signs everyone out of AS-1.

## Scheduled runs

The profile turns schedule grants on (`scheduleGrantMaxLifetime: 24h`). In
`mecatui`, create a schedule in `/schedule` and confirm its setup review: the
result lists the gateway servers it may use and those left out. Fire it from
`/schedule`; the run uses the gateway as you, with no one present, until the
grant ends 24 hours after setup. Schedule grants are held in memory, so any
`mecak8s` restart loses them: set the schedule up again with `s`.

## Names and ports

`hosts-add` aliases two names to `127.0.0.1`, marked `# mecatl-idbroker`;
`hosts-remove` deletes only those lines, and the `gateway-provider` alias
earlier setups added (backup `/etc/hosts.mecatl-idbroker.bak`), and
`hosts-status` shows them. The names are the in-cluster Service names, and each
Service port equals its host port, so the issuer URLs are the same for the
browser, `mecatui`, and `mecak8s` inside the cluster:

| URL | NodePort | Service |
| --- | --- | --- |
| `mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18090` | `30090` | `mecak8s` gRPC |
| `https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091` | `30091` | `mecak8s` HTTPS; AS-1 under `/as1` |
| `https://dex.mecatl-idbroker.svc.cluster.local:5557` | `30557` | Dex, also `demo`'s OAuth provider |

The embedded gateway's AS-2 is
`https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091/v1/mcp/broker`.
`gateway-backend.mecatl-idbroker.svc.cluster.local:8443` has no host port:
only `mecak8s` reaches it.

Do not use `localhost` as the `mecatui` target: `mecatui` then sends its own
working directory as the session workspace, which this deployment refuses.

Values: `deploy/helm/mecak8s/values-kind.yaml` plus
`deploy/helm/mecak8s/values-kind-idbroker.yaml`. Setup generates the
`as1-signing-key`, `identity-broker-agent-issuer`, and
`identity-broker-client`, and `gateway-signing-key` (EC P-256 keys;
`identity-broker-client` also holds the broker client's public key set, which
`broker-client-key-set.sh` derives) and the `dex-as1-client`, `dex-as2-client`,
and `demo-oauth-client` client secrets, keeping existing ones and
repairing an `identity-broker-client` Secret that lacks either key;
cert-manager issues `fixture-ca`, `mecak8s-tls`, `dex-tls`, and
`gateway-backend-tls`.
The identity broker refuses a workspace beside its key files, so sessions use
the shell-less Redis workspace (`redis.filesystem.enabled`). A file-less
session could not delegate to a named agent definition such as
`repo-reviewer`.

## Poke it

Without the aliases, pin the names with `curl --resolve`:

```sh
ca=.scratch/kind/mecatl-idbroker/fixture-ca.crt
h=mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local
curl --resolve $h:18091:127.0.0.1 --cacert $ca https://$h:18091/.well-known/oauth-protected-resource
curl --resolve $h:18091:127.0.0.1 --cacert $ca https://$h:18091/as1/.well-known/openid-configuration
d=dex.mecatl-idbroker.svc.cluster.local
curl --resolve $h:18091:127.0.0.1 --cacert $ca https://$h:18091/v1/mcp/broker/.well-known/openid-configuration
curl --resolve $d:5557:127.0.0.1 --cacert $ca https://$d:5557/.well-known/openid-configuration
k='kubectl --kubeconfig=.scratch/kind/mecatl-idbroker/kconfig.yaml --context=kind-mecatl-idbroker -n mecatl-idbroker'
$k get --raw /api/v1/namespaces/mecatl-idbroker/services/https:gateway-backend:https/proxy/test/calls  # calls the backend received
$k logs deployment/mecak8s-mecak8s
$k logs deployment/dex
task mecak8s-idbroker:status
```

## Iterate and restart

`task mecak8s-idbroker:image-refresh` rebuilds the `mecak8s` image from the
current tree, loads it, and restarts `mecak8s` without resetting the cluster;
it does not rebuild the gateway fixture (run `kind-setup` for that). AS-1 keeps its
users, sign-ins, and refresh tokens in memory, so any restart signs everyone out
of AS-1: run `login` again. AS-1's signing key is in a Secret, so the access
tokens AS-1 issued before the restart keep verifying until they expire.
Sessions persist in Redis.

`task mecak8s-idbroker:destroy` deletes only the `mecatl-idbroker` cluster and
its state. Remove the aliases separately with `hosts-remove`. A failed
`kind-setup` deletes the half-built cluster unless `MECAK8S_KEEP_ON_FAILURE=1`.
