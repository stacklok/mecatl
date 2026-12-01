# Reference audit collector for mecak8s

This directory holds the reference configuration that takes the audit records
`mecak8s` writes to standard output and delivers them to object storage that
`mecak8s` cannot change. It covers the identity broker's records, `mecak8s`'s
own, and the embedded MCP gateway's. The operator guide is
[Collect the broker's audit records](../../user-docs/operating/mecak8s/identity-and-client-access.md#collect-the-brokers-audit-records);
this README covers only the files.

| File | What it is |
| --- | --- |
| `collector.yaml` | The `mecatl-audit` namespace and a Fluent Bit DaemonSet that reads the release's agent container logs on each node, routes each record by `type` to the bucket of its retention class, and uploads it unchanged |
| `settings.example.yaml` | The collector's settings and its store credential, to copy and fill in |
| `collector_test.go` | Offline checks: the retention-class route matches the broker's record types, every output keeps every record, and the DaemonSet has no API access and reads logs read-only |

The Kind end-to-end test in `e2e/k8s` (`audit_store_test.go`) applies
`collector.yaml` unchanged against an S3-compatible store with object lock and
checks delivery, retention, and that `mecak8s` cannot reach the records.

## Create the store

Create two buckets with object lock enabled, each with a default retention in
compliance mode:

- the session bucket (`AUDIT_SESSION_BUCKET`): your retention period plus
  AS-1's maximum hard expiry of a grant that issues ID-JAGs;
- the standard bucket (`AUDIT_STANDARD_BUCKET`): your retention period.

Give the collector a credential that may only put objects into both buckets,
and investigators one that may only read and list them. Nothing in the
`mecak8s` namespace gets either.

## Apply

```sh
cp settings.example.yaml settings.yaml   # fill in; never commit it
kubectl apply -f collector.yaml
kubectl apply -f settings.yaml
kubectl rollout status daemonset/mecatl-audit-collector -n mecatl-audit
```

`collector.yaml` creates the namespace, so apply it first. The DaemonSet waits
for its settings and starts once they exist.
