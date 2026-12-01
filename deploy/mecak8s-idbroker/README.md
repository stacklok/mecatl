# Local mecak8s identity broker + hosted AS-1 Kind profile

This is an **operator-run**, disposable Kind profile for developing the
identity broker. One command creates the `mecatl-idbroker` cluster with
`mecak8s` hosting AS-1 (the identity broker's sign-in server) and the embedded
MCP gateway (its authorization server AS-2 and vMCP, in process), Dex as AS-1's
and AS-2's upstream IdP, the gateway fixture (`e2e/k8s/fixture/gatewayfixture`)
as the `calendar` MCP server's OAuth provider (`gateway-provider`) and MCP
backend (`gateway-backend`, an `echo` tool), cert-manager with a fixture CA,
and local Redis. It is not the production chart profile and not the `e2e/k8s/`
proof; the hosted AS-1 e2e journey uses the same Dex and gateway shape.

It uses its own cluster, namespace (`mecatl-idbroker`), kubeconfig, state
(`.scratch/kind/mecatl-idbroker`), image tags (`ko.local/mecak8s:idbroker`,
`ko.local/mecatl-gateway-fixture:idbroker`), and host ports, so it runs alongside the `mecatl-dev` fixtures. The ambient
kubeconfig is never modified.

## Prerequisites

`kind`, `kubectl`, `helm`, `ko`, `openssl`, `nc`, and Docker (or Podman with
`KIND_EXPERIMENTAL_PROVIDER=podman`). Host ports `127.0.0.1:18090`, `18091`,
`5557`, and `18443` must be free. Setup pulls cert-manager and Dex images.

## Use it

```sh
task mecak8s-idbroker:kind-setup   # recreate the cluster; prints these next steps
task mecak8s-idbroker:hosts-add    # once; sudo; loopback aliases in /etc/hosts
task build                         # ./bin/mecatui
task mecak8s-idbroker:login
task mecak8s-idbroker:connect
```

`login` and `connect` run `hosts-add` (no `sudo` prompt when the aliases are
present) and re-export the current fixture CA to
`.scratch/kind/mecatl-idbroker/fixture-ca.crt` first; every `kind-setup` mints a
new CA. `login` runs:

```sh
./bin/mecatui login mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18090 \
  --issuer https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091/as1 \
  --client-id mecatui \
  --audience https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091/api \
  --tls-ca .scratch/kind/mecatl-idbroker/fixture-ca.crt --private-issuer \
  --scopes openid,profile,offline_access
```

The browser opens AS-1's consent page, then Dex's login form. Dex v2.46 shows
its own approval page as well, because AS-1 asks for consent; approve it. Both are served
with the fixture CA, which the browser does not trust: accept the warning or
trust that CA file. Sign in as the dev-only Dex user `dev@example.com` with
password `password`. It exists only in this Dex's in-memory configuration.
Sessions are owned by the Dex identity in the access token's `sub_id`.

Export `OPENROUTER_API_KEY` or `ANTHROPIC_API_KEY` (not both) before
`kind-setup` for a real provider; without either, `mecak8s` runs the offline
mock provider. With Anthropic the model is `claude-sonnet-4-6` unless you pass
`MODEL=<id>`. The key reaches the cluster only as the `mecak8s-openrouter` or
`mecak8s-anthropic` Secret, from standard input.

## Names and ports

`hosts-add` aliases three names to `127.0.0.1`, marked `# mecatl-idbroker`;
`hosts-remove` deletes only those lines (backup `/etc/hosts.mecatl-idbroker.bak`) and
`hosts-status` shows them. The names are the in-cluster Service names, and each
Service port equals its host port, so the issuer URLs are the same for the
browser, `mecatui`, and `mecak8s` inside the cluster:

| URL | NodePort | Service |
| --- | --- | --- |
| `mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18090` | `30090` | `mecak8s` gRPC |
| `https://mecak8s-mecak8s.mecatl-idbroker.svc.cluster.local:18091` | `30091` | `mecak8s` HTTPS; AS-1 under `/as1` |
| `https://dex.mecatl-idbroker.svc.cluster.local:5557` | `30557` | Dex |
| `https://gateway-provider.mecatl-idbroker.svc.cluster.local:18443` | `30443` | `calendar`'s OAuth provider |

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
and `calendar-oauth-client` client secrets, keeping existing ones and
repairing an `identity-broker-client` Secret that lacks either key;
cert-manager issues `fixture-ca`, `mecak8s-tls`, `dex-tls`,
`gateway-provider-tls`, and `gateway-backend-tls`.
Sessions are file-less: the identity broker refuses a workspace beside its key
files.

## Call a gateway tool

Export `OPENROUTER_API_KEY` before `kind-setup`: the mock model calls no tools
without a script. After `login` and `connect`, ask the agent to call the
`calendar` server's `echo` tool:

1. The first call returns `connection_required` with the connect link,
   AS-2's issuer plus `/connect`, the same for every user.
2. Open the link in the browser you signed in with and approve AS-2's consent
   page. Dex reuses that sign-in, then the provider's form asks for a
   username: any value works. The sign-in ends on a page asking you to go back
   and retry the call.
3. Ask again: the tool returns `echoed`, called with your own provider token.

Whoever opens the link connects their own account; if the retry returns the
link again, you signed in as someone else. Tool listing shows the values
file's static `echo` definition until #2729.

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
p=gateway-provider.mecatl-idbroker.svc.cluster.local
curl --resolve $p:18443:127.0.0.1 --cacert $ca https://$p:18443/test/issued  # tokens the provider issued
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
