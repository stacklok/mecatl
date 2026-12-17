---
title: Observe and troubleshoot mecak8s
description:
  Inspect durable events, logs, and readiness for a Kubernetes deployment.
sidebar_position: 5
---

# Observe and troubleshoot mecak8s

Start with pod readiness and Redis connectivity, then inspect logs and durable
session events for the affected workflow.

## Readiness and health

`mecak8s` exposes two unauthenticated probe endpoints on the HTTP port (default
`0.0.0.0:8081`). A separate plaintext, Pod-only drain listener defaults to
`0.0.0.0:8082` and serves only `GET /drain`:

|Endpoint|Purpose|
|-|-|
|`GET /healthz`|Liveness, returns 200 unless the process is hung|
|`GET /readyz`|Readiness, returns 200 only when `!draining && redisOK`; flips to 503 on drain or Redis failure|
|`GET /drain` on port 8082|preStop hook target, arms the drain gate, blocks ~3s for endpoint propagation, returns 200|

The Service exposes only ports 8080 and 8081, so normal Service/gateway API
traffic cannot invoke `/drain`. Direct Pod-IP access to 8082 remains an operator
network-isolation responsibility. The `readyz` probe is dynamic: it calls
`svc.StorageReady`, which pings the Redis store with a 2-second timeout. A Redis
failure shows up as not-ready and removes the pod from Service endpoints without
a restart. The startup and readiness probes use a 3-second kubelet timeout so
the 2-second Redis bound can complete before Kubernetes abandons the request.

## Inspect the event log

Use your authorized Redis connection with the deployment's TLS and ACL settings.
The following command assumes those connection options are already configured.

The durable event log at `mecatl:events:<SESSION_ID>` is a Redis Stream. Read it
with:

```sh
redis-cli XRANGE "mecatl:events:<SESSION_ID>" - +
```

Each entry's `r` field contains the event envelope, including its `Actor`
metadata. Do not modify the sibling cursor key,
`mecatl:events-gen:<SESSION_ID>`, independently of the event log.

## Size durable event followers

Each `mecak8s` process uses a dedicated Redis client for blocking durable-event
followers. This keeps session saves, event appends, and metadata operations on
the durability client when watches are idle.

|CLI flag|Helm value|Default|
|-|-|-|
|`--redis-follow-pool-size`|`redis.follow.poolSize`|`32`|
|`--redis-max-followers`|`redis.follow.maxFollowers`|`32`|

Both values must be positive integers, and the maximum follower count must not
exceed the follow pool size. `mecak8s` and the Helm chart reject invalid values
at startup or render time.

Keep the defaults unless one pod must serve more than 32 concurrent durable
watches. Size the follower limit for the expected per-pod watch concurrency,
then give the pool at least that many connections. Include every replica and
briefly overlapping credential generations in the Redis connection budget.

When the process has admitted the maximum number of followers, a new watch ends
with `watch_capacity`. gRPC reports `RESOURCE_EXHAUSTED`; HTTP retains its
status 200 event stream and sends a terminal `event: error` frame. The
TypeScript SDK reconnects from the last processed cursor with the same filter.
This code is separate from `watch_lagging`, which means a client did not consume
the server's bounded delivery buffer quickly enough.

## Configure logging

The chart exposes the process logging threshold separately from metrics and
OTLP:

```yaml
logging:
  level: debug
```

This renders `--log-level=debug`, including the embedded ToolHive, authserver,
and vMCP records in the `mecak8s` container logs. The default empty value
preserves the binary's `INFO` default. Supported values are `debug`, `info`,
`warn`, and `error`. `extraArgs` remains available for flags that are not
modeled by the chart; if it also contains `--log-level`, its later argument
takes precedence.

For collector configuration, use [observability](/operating/observability.md).
Diagnose identity failures in
[client access](identity-and-client-access.md#troubleshooting).

## Configure model recovery

Use `extraArgs` to set the server-owned recovery policy. Defaults are a 30-minute
recovery window and at most 60 calls for each model step. For example:

```yaml
extraArgs:
  - --llm-recovery-budget=10m
  - --llm-max-attempts=12
```

Recovery ends when semantic output becomes visible; a later failure is terminal.
Review [per-step limits and provider costs](/features/sessions/choose-models.md#a-provider-error-ended-a-model-step)
and the remaining [resilience controls](/features/runtime/observability-and-resilience.md#model-call-resilience)
before changing this policy.

## Diagnose an executor that doesn't start

Each executor Pod runs `/.mecatl/mecatl-executor` from the `mecatl-executor`
image, which Kubernetes mounts as a read-only image volume named `mecatl`. When
an [execution environment](native-execution.md) stays `Ready=False` with the
message `waiting for executor Pod readiness`, or with reason
`ReplacementStarting` after an
[executor replacement](execution-provider-lifecycle.md#upgrade-a-compatible-release),
find its Pod in the provider's namespace and read its events:

```sh
kubectl --namespace <NAMESPACE> get pods \
  --selector execution.mecatl.dev/environment=<ENVIRONMENT_ID>
kubectl --namespace <NAMESPACE> describe pod <POD_NAME>
```

If the events report a failed pull of the `mecatl-executor` image, check that
`provider.executorImage` names a digest from the provider's release and that
the node can pull it, with node credentials or the template's
[pull Secrets](native-execution.md#prepare-registry-access).

If the image is pulled but the container fails to start with a permission error
for `/.mecatl/mecatl-executor`, the container runtime on that node mounted the
image volume `noexec`. Check the mount flags with a throwaway Pod on the same
kind of node. Replace the placeholders with the template's environment image
and RuntimeClass and the provider's `provider.executorImage`. Uncomment the
`imagePullSecrets`, `nodeSelector`, and `tolerations` lines the template uses.
The check runs only `/bin/sh` built-ins, so it works on any environment image:

```yaml title="mount-check.yaml"
apiVersion: v1
kind: Pod
metadata:
  name: executor-mount-check
spec:
  restartPolicy: Never
  runtimeClassName: <RUNTIME_CLASS>
  # imagePullSecrets: [{ name: <PULL_SECRET> }]
  # nodeSelector: { <LABEL_KEY>: <LABEL_VALUE> }
  # tolerations: [{ key: <TAINT_KEY>, operator: Exists, effect: <TAINT_EFFECT> }]
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    seccompProfile: { type: RuntimeDefault }
  containers:
    - name: check
      image: <ENVIRONMENT_IMAGE>@sha256:<ENVIRONMENT_DIGEST>
      command:
        - /bin/sh
        - -c
        - |
          while read -r dev mnt rest; do
            if [ "$mnt" = /.mecatl ]; then echo "$dev $mnt $rest"; fi
          done < /proc/mounts
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: { drop: [ALL] }
      volumeMounts:
        - { name: mecatl, mountPath: /.mecatl, readOnly: true }
  volumes:
    - name: mecatl
      image: { reference: '<EXECUTOR_IMAGE>@sha256:<EXECUTOR_DIGEST>' }
```

```sh
kubectl --namespace <NAMESPACE> apply -f mount-check.yaml
kubectl --namespace <NAMESPACE> wait --for=jsonpath='{.status.phase}'=Succeeded \
  pod/executor-mount-check --timeout=2m
kubectl --namespace <NAMESPACE> logs executor-mount-check
kubectl --namespace <NAMESPACE> delete pod executor-mount-check
```

If the wait times out, the Pod failed or never started. Before deleting it, run
`kubectl --namespace <NAMESPACE> get pod executor-mount-check` for its status,
then `describe pod executor-mount-check` for pull and scheduling events and
`logs executor-mount-check` for the container's output.

The log shows one line for the `/.mecatl` mount. If its options include
`noexec`, the executor can't run on that node's runtime; run executor Pods on
nodes or a RuntimeClass whose runtime mounts image volumes without `noexec`.
If the options don't include `noexec`, check the image digest and the Pod's
events for another cause.

An environment that stays `Ready=False` with reason `ExecutorUnavailable` has
no usable executor Pod: the provider couldn't create one, or the existing Pod
fails validation. The provider doesn't log the cause, and a Pod the API server
rejects leaves no events, so check the likely causes directly:

- The cluster runs Kubernetes 1.35 or later. Older clusters reject or strip the
  executor's image volume.
- `provider.executorImage` is a valid reference pinned by digest.
- The executor Pod, if one exists, hasn't been changed or deleted outside the
  provider. A provider setting that changes the Pod beyond the executor image
  and command, such as `caSecretName`, needs an
  [executor replacement](execution-provider-lifecycle.md#replace-or-retire-an-executor).

During an executor replacement or retirement, reason `AwaitingTerminalExecutor`
means the provider deleted the old Pod and is waiting for the kubelet to report
it terminated. Check the old Pod's phase and node with
`kubectl --namespace <NAMESPACE> get pod <POD_NAME> --output wide`. If that node
is `NotReady` or unreachable, the kubelet can't report the Pod's termination
until the node returns.

## Next steps

- [Scale, recover, and upgrade](/operating/mecak8s/scale-recover-and-upgrade.md).
