# Reference audit collector for mecak8s

This directory holds the reference configuration that takes the audit records
`mecak8s` writes to standard output and delivers them to object storage that
`mecak8s` cannot change. It covers the identity broker's records, `mecak8s`'s
own, and the embedded MCP gateway's. The operator guide is
[Collect `mecak8s` audit records](../../user-docs/operating/mecak8s/identity-and-client-access.md#collect-mecak8s-audit-records);
this README covers only the files.

| File | What it is |
| --- | --- |
| `collector.yaml` | The `mecatl-audit` namespace and a Fluent Bit DaemonSet that reads the release's agent container logs on each node and uploads each record, unchanged, to the bucket of its retention class: the standard bucket unless an included route sets it apart |
| `broker-routing.yaml` | The identity broker's routing, which `collector.yaml` pulls in with `@INCLUDE`: it sends the broker's session-open, instance registration, and delegation records to the session bucket, and its schedule setup and renewal records to the schedule bucket, matched by `component` and `type`. Remove it, and its `@INCLUDE` line, with the broker; every record then goes to the standard bucket |
| `settings.example.yaml` | The collector's settings and its store credential, to copy and fill in |
| `collector_test.go` | Offline checks: each kind of record reaches its class's bucket, with the broker's routing and without it; the session and schedule routes match the broker's record types; every output keeps every record; and the DaemonSet has no API access and reads logs read-only |

The identity broker's Kind end-to-end suite
(`e2e/k8s/idbroker/audit_store_test.go`) applies `collector.yaml` and
`broker-routing.yaml` unchanged against an S3-compatible store with object
lock and checks delivery, retention, and that `mecak8s` cannot reach the
records.

## Create the store

Create three buckets with object lock enabled when you create them (not every
store can turn it on later), each with a default retention in compliance mode:

- the session bucket (`AUDIT_SESSION_BUCKET`, used by `broker-routing.yaml`),
  for the broker's session-open, instance registration, and delegation
  records: your retention period plus the session hard expiry,
  `identityBroker.settings.idJAGMaxLifetime` (12 hours when it is empty);
- the schedule bucket (`AUDIT_SCHEDULE_BUCKET`, used by `broker-routing.yaml`),
  for the broker's schedule setup and renewal records
  (`mecatl_schedule_setup`): your retention period plus
  `identityBroker.settings.scheduleGrantMaxLifetime`, the longest a
  schedule's runs reference one;
- the standard bucket (`AUDIT_STANDARD_BUCKET`): your retention period.

`mecatl_schedule_expired` and `mecatl_schedule_revoked` records go to the
standard bucket. The mecak8s scheduler records a grant's expiry within one
`--scheduler-tick-interval` of its horizon. An expiry recorded later, because
the scheduler was not running at the horizon, or a revocation after the
horizon can outlive the setup record it names. Each carries the schedule's
owner, the grant's user, and `source_jti` itself, and the expiry record the
horizon too.

Give the collector a credential that may only put objects into the buckets,
and investigators one that may only read and list their versions and locks. Nothing in the
`mecak8s` namespace gets either.

## Apply

```sh
cp settings.example.yaml <SETTINGS_FILE>   # outside the repository: it holds the credential
kubectl apply -f collector.yaml
kubectl apply -f broker-routing.yaml
kubectl apply -f <SETTINGS_FILE>
kubectl rollout status daemonset/mecatl-audit-collector -n mecatl-audit
```

`collector.yaml` creates the namespace, so apply it first. The DaemonSet waits
for its settings and starts once they exist; while its `@INCLUDE` line is
there, it also refuses to start without `broker-routing.yaml`, so the broker's
records never fall into the shorter class unnoticed.

To upgrade a collector that has only the session bucket, create the schedule
bucket and add `AUDIT_SCHEDULE_BUCKET` to your settings file, apply the
settings, then apply the new `broker-routing.yaml`, and restart the collector
so its pods read both:

```sh
kubectl -n mecatl-audit rollout restart daemonset/mecatl-audit-collector
```

Without the setting, the schedule output has no bucket to deliver schedule
setup and renewal records to.

The collector's NetworkPolicy allows egress to DNS and to TCP port 443 on any
address; narrow it to your store's addresses. A store inside the cluster needs
an egress rule to its namespace and port, as `e2e/k8s/idbroker/audit_store_test.go` adds
for its test store.
