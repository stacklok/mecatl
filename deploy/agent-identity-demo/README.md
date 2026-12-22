# Agent identity demo: the audit trail, live

**Demo only.** This directory shows the identity broker's audit trail as it is
written, on top of the [`mecatl-idbroker` Kind profile](../mecak8s-idbroker/README.md).
Nothing else depends on it. To remove it, delete `deploy/agent-identity-demo/`
and its `agent-identity-demo` entry under `includes:` in the root
`Taskfile.yml`.

```text
mecak8s stdout -> reference collector (Fluent Bit, mecatl-audit) -> SeaweedFS, two object-locked buckets (mecatl-audit-store) -> lineageview (investigator credential, polls every 1s) -> Grafana + Infinity (agent-identity-demo)
```

The collector is [`deploy/mecak8s-audit-collector`](../mecak8s-audit-collector/README.md),
applied unchanged; `collector-demo.yaml` holds its settings and the egress to
the in-cluster store. `lineageview/` is a small read-only viewer that serves
the records as JSON for Grafana and as an audit-trail console: lists of calls,
sessions, and agents, and a page per tool call with its lineage and records.

| File | What it is |
| --- | --- |
| `namespaces.yaml` | The `mecatl-audit-store` and `agent-identity-demo` namespaces (restricted) |
| `audit-store.yaml` | SeaweedFS with object lock, S3 on port 8333; its data is an `emptyDir` |
| `setup-buckets-job.yaml` | `lineageview setup-buckets` with the store's admin credential: the three buckets, compliance-mode retention |
| `collector-demo.yaml` | The collector's settings (`AUDIT_UPLOAD_TIMEOUT=5s`) and its egress to the store |
| `observe.yaml` | lineageview and Grafana (Infinity data source, anonymous viewer, dashboard as home) |
| `grafana/dashboard.json` | The "Agent identity: audit trail" dashboard |
| `Taskfile.yml` | The tasks below, as `task agent-identity-demo:<task>` |

## Prerequisites

Those of the profile: `kind`, `kubectl`, `helm`, `ko`, `openssl`, `nc`, and
Docker (or Podman with `KIND_EXPERIMENTAL_PROVIDER=podman`), plus `curl` for
`status`. Export `ANTHROPIC_API_KEY` or `OPENROUTER_API_KEY`: the offline mock
model calls no tools, so the trail stays nearly empty. For GitHub instead of
the demo server, also export `GITHUB_OAUTH_CLIENT_ID` and
`GITHUB_OAUTH_CLIENT_SECRET` as the
[profile's README](../mecak8s-idbroker/README.md#use-github-instead-of-the-demo-server)
describes. Grafana downloads the Infinity plugin from grafana.com when it
starts.

## Run it

```sh
export ANTHROPIC_API_KEY=...             # or OPENROUTER_API_KEY; not both
task agent-identity-demo:up              # everything, ending in mecatui
task agent-identity-demo:open            # second terminal, once up prints it: Grafana :3000, lineageview :8080
```

`up` runs `mecak8s-idbroker:up`'s steps with the demo added after
`kind-setup`: recreate the cluster, add the store, collector, lineageview, and
Grafana, then `hosts-add` (sudo when an alias is missing), `build`, `login`
(browser: AS-1 consent, Dex as dev@example.com / password), `gateway-connect`
(browser: no AS-2 consent page, Dex reuses your sign-in; with GitHub,
authorize the GitHub App), and `connect`. Each step is also a task of its own.

`up` deletes and recreates the `mecatl-idbroker` cluster, as
`mecak8s-idbroker:kind-setup` does. On a running cluster, `audit-apply` and
`observe-apply` add the demo without a reset.

Open <http://localhost:3000>. In `mecatui`, ask for something that calls a
tool (the demo server's `echo`, or with GitHub, have `repo-reviewer`
review a pull request). A tool the agent's definition does not allow is hidden from
the agent, so the broker's refusal does not happen live yet.

Records appear in Grafana about 5 to 10 seconds after the call: the collector
uploads every 5 seconds (`AUDIT_UPLOAD_TIMEOUT`), lineageview polls every
second, and the dashboard refreshes every second. Refused calls are listed
at the top. Click an operation ID or a summary to open its lineage trail in
lineageview.

## Tasks

| Task | What it does |
| --- | --- |
| `up` | `mecak8s-idbroker:kind-setup`, then `audit-apply` and `observe-apply` |
| `audit-apply` | Store, credentials, buckets, and the reference collector |
| `observe-apply` | lineageview and Grafana, with the dashboard from `grafana/dashboard.json` |
| `image-refresh` | Rebuild and reload lineageview and restart it |
| `open` | Port-forward Grafana to `localhost:3000` and lineageview to `localhost:8080` until Ctrl-C |
| `status` | The demo's pods and the records lineageview reads from each bucket |
| `down` | Delete the demo's namespaces and credentials; the cluster keeps running |
| `login`, `connect` | The profile's `login` and `connect` |

The store's three credentials (admin, collector, investigator) are generated
once into `.scratch/kind/mecatl-idbroker/agent-identity-demo/` (mode 0600) and
reach the cluster only as Secrets; `kind-setup` and `down` delete them.
`task mecak8s-idbroker:destroy` deletes the whole cluster.

The store keeps its data in an `emptyDir`: a restart of its pod loses the
records. The collector keeps its read positions on the node, so after `down`
and `audit-apply` the new store gets only records written since.

## Troubleshooting

```sh
task agent-identity-demo:status
K='kubectl --kubeconfig=.scratch/kind/mecatl-idbroker/kconfig.yaml --context=kind-mecatl-idbroker'
$K -n mecatl-audit logs daemonset/mecatl-audit-collector --tail=50       # uploads and their errors
$K -n agent-identity-demo logs deployment/lineageview --tail=50         # "poll failed" lines
$K -n mecatl-audit-store logs job/setup-buckets                          # bucket creation
$K -n agent-identity-demo logs deployment/grafana --tail=50             # plugin install, provisioning
```

lineageview's `/healthz` answers 503 until its first poll of the buckets
succeeds; a lasting 503 means it cannot list them (credentials or buckets).
An empty dashboard with a healthy lineageview means no records yet: check
that the model has a key and that the collector's log shows uploads.
