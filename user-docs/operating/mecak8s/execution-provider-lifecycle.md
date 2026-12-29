---
title: Maintain the execution provider
description:
  Rotate authority and safely upgrade or retire Kubernetes execution state.
sidebar_position: 3
---

# Maintain the execution provider

Use these procedures for an existing [execution provider](native-execution.md).
Preserve retained authority and workspace state during every lifecycle
operation.

## Rotate execution-provider authority

Client authorization policy and TLS materials rotate independently. Publish a
higher `provider.securityManifest` generation for changed client URI, owner, or
template scope. The chart writes the generation to the
`execution.mecatl.dev/security-generation` annotation of the
`mecatl-execution-security-manifest` ConfigMap, and a ValidatingAdmissionPolicy
refuses any update that lowers it or changes the manifest at the same
generation. Providers read the manifest from the Kubernetes API, reload it when
it changes, and check every authorization against the live object, so a lagging
replica fails closed. A provider applies a new generation only once the kubelet
has also projected it next to the TLS files, which can take about a minute;
until then the replica is not ready and refuses calls with a retryable error.
For provider/client
certificates, the provider's executor client certificate, and CA bundles, use
platform PKI and projected Secrets. Stage trust
overlap, renew identities, and withdraw old trust only after the new chain is
accepted. Valid TLS renewals need no policy-generation increment; expiry or
trust withdrawal refuses new calls and closes file and command calls in
progress within `provider.policyRecheckInterval` (default `10s`, from `1s` to
`1m`). A shorter interval withdraws access sooner at the cost of more
Kubernetes API reads: each recheck reads every environment with calls in
progress and the security manifest once. Verify readiness and a known authorized operation after
each change without logging private keys or credential values.

## Upgrade, uninstall, and reinstall the execution provider

The supported lifecycle keeps the **same Helm release name, namespace, resource
names, retained template definitions, network policy configuration, and security Secret
source mode**. Keep both values files in your operator configuration store:

- `execution-values.yaml` owns provider settings, the nonsecret client-policy
  manifest, network policy, and namespace resource budgets.
- `template-values.yaml` owns `templates`, including ID quotas, defaults,
  retained execution recipes, and revision policy.

Pass both files to every install or upgrade. Keep operator-owned Secrets and
TLS trust overlap independently; the chart neither owns nor reads Secret contents.
The provider creates and deletes only its per-executor certificate Secrets.

Upgrade the provider and `mecak8s` together, from the same release.

Finish and verify any external authority rotation before starting a chart
upgrade. Each Helm lifecycle command below initializes `HELM_APPLY_MODE` for
the current shell. Helm 4 selects client-side field ownership, while Helm 3.16
leaves the value empty. Continue to use reviewed current values. Do not use
`--force-conflicts` or `--take-ownership` as a blanket takeover.

Before upgrading, verify that the retained templates ConfigMap contains a
nonempty `data["lifetime.json"]` and the release still owns its retained executor
ServiceAccount. That account must have token automount disabled and no inherited
pull Secrets. Stop if any check fails; do not synthesize missing history or
lower the security manifest generation. `templates.<ID>.maxEnvironments` and explicit namespace
`resourceGovernance` budgets can change with reviewed values without changing
recipe digests; shrinking an ID quota below current use prevents only new
reservations.

The provider reserves capacity with one Lease per slot, named
`mecatl-exec-<ID>-slot-<n>` and owned by the environment that holds it, so
deleting an environment frees its slot. Helm does not render or check
capacity state. When a release that still has legacy
`mecatl-exec-alloc-<first 32 hex of SHA-256 of ID>` ConfigMaps starts, the
provider moves each `slots.json` reservation onto a slot Lease and then deletes
the ConfigMap. On a malformed legacy ledger the provider exits at startup, so its
Pod enters `CrashLoopBackOff` and its log reports `capacity migration`, until you
recover the ledger; never reset or copy reservations to get past it.

### Upgrade a compatible release

:::warning[Upgrading from v0.0.52 or earlier deletes every environment]

Don't use this procedure for an upgrade from v0.0.52 or earlier. Follow
[Upgrade from v0.0.52 or earlier](#upgrade-from-v0052-or-earlier) instead.

:::

A compatible upgrade keeps your templates and their images. In
`execution-values.yaml`, set `provider.image` and `provider.executorImage` to
the new release's `mecatl-execution-provider` and `mecatl-executor` images,
both pinned by digest. Template revisions, environment images, and the
`mecak8s` `execution.templateRevision` pin stay as they are, so you don't
regenerate recipes or rebuild images.

Before you start, confirm with `kubectl version` that the cluster runs
Kubernetes 1.35 or later. After the upgrade, the provider replaces existing
executor Pods with Pods that mount the executor as an image volume, and those
replacements can't start on an older cluster. If you pin `provider.executorImage`
to a private mirror, set up [registry access](native-execution.md#prepare-registry-access)
that covers every revision with live environments first.

The provider keeps serving clients during the upgrade. Helm replaces provider
replicas one at a time: it starts a new replica, waits until it's ready, and
only then stops an old one. A PodDisruptionBudget keeps at least one replica
available during node drains. Replicas of both releases serve clients side by
side until the rollout finishes, while only the leader reconciles environments.
A stopping replica closes requests still open on it, such as a long-running
command, after a short grace period. Clients see those requests fail and reach
a remaining replica on their next request. The surge Pod counts against the
namespace `resourceGovernance` budgets, so keep room for one more provider Pod
than `provider.replicas`; otherwise the rollout can't start a new replica.
Downgrading the provider, including a `helm rollback` to an earlier release, is
unsupported.

1. Check whether the installed release can run beside the new one. It can when
   the namespace has the admission policy that guards the security manifest:

   ```sh
   kubectl get validatingadmissionpolicy \
     <NAMESPACE>-mecatl-execution-security-manifest
   ```

   If the policy is `NotFound`, the installed release keeps shared state in
   ConfigMaps that the chart rewrites, and its replicas can't run beside the
   new release's. For this upgrade only, stop new client traffic, finish or
   explicitly fence active work, including any executor replacement or
   retirement in progress, and stop every provider replica:

   ```sh
   kubectl --namespace <NAMESPACE> scale deployment/mecatl-execution --replicas=0
   kubectl --namespace <NAMESPACE> wait --for=delete pod \
     --selector app.kubernetes.io/name=mecatl-execution --timeout=2m
   ```

   The upgrade in step 3 restores the replica count from `provider.replicas`.
   `kubectl scale` took ownership of the replica count, so keep the client-side
   field ownership that `HELM_APPLY_MODE` selects for Helm 4.

2. Apply the reviewed CRD schema **before** upgrading the provider. Helm does
   not upgrade existing CRDs:

   ```sh
   helm show crds oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
     --version <VERSION> > execution-crds.yaml
   kubectl apply -f execution-crds.yaml
   kubectl wait --for=condition=Established \
     crd/executionenvironments.execution.mecatl.dev --timeout=60s
   ```

3. Upgrade with the preserved lifetime configuration and the current security
   manifest, or one with a higher generation. Helm checks the new values against
   the retained `lifetime.json` history:

   ```sh
   HELM_APPLY_MODE=
   case "$(helm version --template '{{.Version}}')" in
     v4.*) HELM_APPLY_MODE=--server-side=false ;;
   esac
   helm upgrade mecatl-execution oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
     --version <VERSION> \
     --namespace <NAMESPACE> --values execution-values.yaml \
     --values template-values.yaml \
     --wait --timeout=4m $HELM_APPLY_MODE
   ```

4. Verify readiness, exact environment/PVC UIDs, data, and network
   confinement. If you stopped traffic in step 1, resume it afterward. Every
   environment requires schema version 3 in spec and status. Preserve rejected
   objects and their data while diagnosing a mismatch; do not reset or delete
   them to bypass validation. Environments carry an `ExecutorOutdated`
   condition until their executor is replaced, and report `Ready=False` briefly
   during that replacement, as described after these steps. The provider copies
   each environment's recipe from the retained `lifetime.json` history; an
   environment whose revision is missing from that history reports
   `Ready=False` with reason `RecipeUnavailable`. An environment whose recorded
   recipe no longer passes this release's template validation reports
   `Ready=False` with reason `RecipeRejected` and keeps its workspace.

5. Releases before this one kept a security generation high-water mark in the
   `mecatl-execution-security-authority` ConfigMap. The provider no longer reads
   it, and the chart no longer manages it. Once the provider is ready, delete it:

   ```sh
   kubectl --namespace <NAMESPACE> delete configmap \
     mecatl-execution-security-authority --ignore-not-found
   ```

After the upgrade, retained environments still run the previous executor. Each
reports `Ready=True` with an `ExecutorOutdated` condition, and the provider
replaces its executor Pod, keeping the workspace PVC, at the environment's next
turn or once it's idle, whichever comes first. The provider replaces up to four
idle environments at a time. A turn already running finishes on the old
executor first. During the replacement the environment reports
`Ready=False` with reason `Quiescing`, then `AwaitingTerminalExecutor`, and
finally `ReplacementStarting`. List the environments still waiting for
replacement:

```sh
kubectl --namespace <NAMESPACE> get executionenvironments \
  -o custom-columns='NAME:.metadata.name,READY:.status.conditions[?(@.type=="Ready")].status,OUTDATED:.status.conditions[?(@.type=="ExecutorOutdated")].status,REASON:.status.conditions[?(@.type=="ExecutorOutdated")].reason'
```

An environment shows `True` under `OUTDATED` until the provider replaces its
executor.
The first turn after an upgrade can take longer, because it waits for the
replacement: the old Pod's 30-second termination grace, scheduling, volume
reattachment, and the node's first pull of the new `mecatl-executor` image.
`mecak8s` waits up to 3 minutes; if the replacement takes longer, the turn fails
and a retried turn waits for the same replacement. A replacement whose new Pod
never becomes ready, for example because the node can't pull the
`mecatl-executor` image, leaves the environment `Ready=False` with reason
`ReplacementStarting`, and every turn on it waits and fails. See
[Diagnose an executor that doesn't start](observe-and-troubleshoot.md#diagnose-an-executor-that-doesnt-start).

One provider replica at a time reconciles environments: the holder of the
leader Lease, which carries the annotation
`mecatl.stacklok.com/session-id: mecatl-execution-reconciler`. Only that
replica checks executor Pods against its executor configuration and replaces
them. The other replicas keep serving clients, and a turn that reaches one of
them asks the leader to replace an outdated executor. During a rolling update
the old leader keeps the Lease until its Pod stops, and a replica from the new
release then takes over and replaces the outdated executors. A leader that
stops without releasing the Lease, for example after a crash, leaves no
replica reconciling for up to 15 seconds, the Lease duration. Clients are
still served during that time, but executor replacements and recovery wait.
Show the current leader:

```sh
kubectl --namespace <NAMESPACE> get lease \
  mecatl-lease-36c4905a8af65614d3d609749f86f2f9cec34bc1 \
  -o jsonpath='{.spec.holderIdentity}'
```

A reason of `ReplacementRefused` means the provider won't replace that executor
Pod: its `execution.mecatl.dev/provider-version` label names a newer release
than the provider's own, as after a rollback or when leadership passes back
to an old replica that is still stopping. The condition message names both
versions. The guard compares only plain `vX.Y.Z` versions, so a development
or `git describe` build of the provider, or a Pod label in another form, never
refuses a replacement. The environment gets no
new runs until a provider release at least as new as that Pod runs, or until
you [replace the executor](#replace-or-retire-an-executor) yourself. That
section also lists the environments the provider never replaces automatically.

### Upgrade from v0.0.52 or earlier

:::warning[This upgrade deletes every workspace]

Releases after v0.0.52 store execution environments at schema version 3 and
can't use an earlier environment. Retire and delete every environment through
the old provider before you upgrade. This deletes their PVCs, so copy out any
workspace data you need first.

:::

`mecak8s` must come from the same release as the provider.

1. While the old `mecak8s` and provider are still running, delete every session
   that uses an execution environment, including forks. The provider can't retire
   an environment that a session still references. `status.references` lists the
   ID of every session that holds each environment, with the state of its
   reference:

   ```sh
   kubectl --namespace <NAMESPACE> get executionenvironments \
     -o custom-columns='NAME:.metadata.name,SESSIONS:.status.references[*].bindingID,STATES:.status.references[*].state,OPERATIONS:.status.references[*].operationID'
   ```

   Each owner deletes their sessions permanently with
   `POST /v1/sessions/<SESSION_ID>/delete` or the gRPC `DeleteSession` call,
   which releases the session's reference. Closing a session with
   `DELETE /v1/sessions/<SESSION_ID>` keeps its reference.

   Keep `mecak8s` running until every remaining reference is `Published`. It
   settles pending references once a minute, and the provider can't release a
   pending one after `mecak8s` stops. A `PendingDelete` reference that stays
   means its session still exists: delete the session again. A `PendingCreate`
   reference whose session doesn't exist stays until you abort it in step 3.

2. Stop `mecak8s`:

   ```sh
   kubectl --namespace <MECAK8S_NAMESPACE> scale deployment/<MECAK8S_DEPLOYMENT> --replicas=0
   ```

3. For each environment,
   [capture its identity](#capture-the-exact-environment-identity), then run
   `RetireEnvironment` and `DeleteRetiredEnvironment` against the old provider
   as in [Replace or retire an executor](#replace-or-retire-an-executor), using
   `contracts/proto` from the old release's tag. If a run claim left by the
   stopped `mecak8s` blocks retirement, retry the same request with the same
   operation ID after it expires. Retirement also fails with `conflict` while
   `status.references` is nonempty.

   When a remaining reference doesn't belong to a session you can delete,
   remove it with the `mecak8s` client identity: the provider accepts these
   calls only from the client that created the environment, with
   `mayAttestOwner: true` in its policy. The administration Pod can't present
   that identity, and `mecak8s` is stopped. Run the calls from a temporary Pod
   in `<MECAK8S_NAMESPACE>` with the Pod labels that your `mecak8s` entry in
   `provider.clientIngressSelectors` matches, with the Secret named by
   `execution.tlsSecret` in the `mecak8s` values mounted read-only. Delete the
   Pod when you finish. Keep the administration identity in `CERT_FILE` and
   `KEY_FILE` for the retirement calls, and point separate variables at the
   `mecak8s` certificate:

   ```sh
   MECAK8S_CERT_FILE=<MECAK8S_TLS_MOUNT>/tls.crt
   MECAK8S_KEY_FILE=<MECAK8S_TLS_MOUNT>/tls.key
   ```

   Release a `Published` reference with `ReleaseReference`:

   ```sh
   grpcurl -cacert "$CA_FILE" -cert "$MECAK8S_CERT_FILE" -key "$MECAK8S_KEY_FILE" \
     -import-path contracts/proto -proto "$PROTO" \
     -d '{"context":{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"bindingId":"<BINDING_ID>"}}' \
     "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/ReleaseReference
   ```

   Abort a `PendingCreate` reference with `AbortReference`, passing the
   reference's `operationID` from step 1. `ReleaseReference` returns `conflict`
   for a pending reference.

   ```sh
   grpcurl -cacert "$CA_FILE" -cert "$MECAK8S_CERT_FILE" -key "$MECAK8S_KEY_FILE" \
     -import-path contracts/proto -proto "$PROTO" \
     -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"bindingId":"<BINDING_ID>","operationId":"<OPERATION_ID>"}' \
     "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/AbortReference
   ```

   Both calls succeed without changing anything when no reference matches
   `<BINDING_ID>`, so rerun the step 1 query and confirm the reference is gone
   before retrying retirement.

   Continue when the namespace has no `ExecutionEnvironment` left:

   ```sh
   kubectl --namespace <NAMESPACE> get executionenvironments
   ```

4. Set `provider.executorImage` in `execution-values.yaml` to the new release's
   `mecatl-executor` image, as in
   [Configure the provider](native-execution.md#configure-the-provider-and-execution-templates).
   Choose each template's image as in
   [Choose an environment image](native-execution.md#choose-an-environment-image).
   Regenerate each recipe using the new release's
   [`deploy/execution-templates`](native-execution.md#author-and-validate-template-revisions-offline).
   Replace `template-values.yaml` with the generated file rather than merging
   it: no environment uses an old revision, and the generated file sets each
   template ID's `default` to its generated revision. A recipe without
   `workspaceRetention` produces a `Delete` revision, so add
   `workspaceRetention: Retain` to each recipe whose workspaces must outlive
   their sessions.
5. Stop the provider and apply the new CRD as in steps 1 and 2 of
   [Upgrade a compatible release](#upgrade-a-compatible-release). The old
   revisions leave retained history in this upgrade, which the chart allows
   only with explicit consent for every removed revision of every template ID.
   Build that consent from the retained history, then upgrade:

   ```sh
   kubectl --namespace <NAMESPACE> get configmap mecatl-execution-templates \
     -o jsonpath='{.data.lifetime\.json}' |
     jq '{maintenance: {pruneRevisions: (.definitions | map_values(keys))}}' \
     > prune-values.yaml
   ```

   If `template-values.yaml` still defines a revision key from the retained
   history, because its recipe didn't change, delete that key from
   `prune-values.yaml`; the chart refuses to prune a revision that is still
   defined.

   ```sh
   HELM_APPLY_MODE=
   case "$(helm version --template '{{.Version}}')" in
     v4.*) HELM_APPLY_MODE=--server-side=false ;;
   esac
   helm upgrade mecatl-execution oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
     --version <VERSION> \
     --namespace <NAMESPACE> --values execution-values.yaml \
     --values template-values.yaml --values prune-values.yaml \
     --wait --timeout=4m $HELM_APPLY_MODE
   ```

   Steps 1 to 3 of this procedure already did the
   [pruning procedure's](#prune-an-unused-retained-revision) retirement step.
   Its inspection step is optional here: the chart repeats those checks and
   fails if an execution Pod or PVC remains. Omit `prune-values.yaml` from
   later upgrades.
6. Set `execution.templateRevision` in the `mecak8s` values to the regenerated
   key, then upgrade `mecak8s` to the same release. Helm restores the replica
   count from `replicaCount` in your values. `kubectl scale` in step 2 took
   ownership of the replica count, so keep client-side field ownership for
   Helm 4:

   ```sh
   HELM_APPLY_MODE=
   case "$(helm version --template '{{.Version}}')" in
     v4.*) HELM_APPLY_MODE=--server-side=false ;;
   esac
   helm upgrade <MECAK8S_RELEASE> oci://ghcr.io/stacklok/mecatl/charts/mecak8s \
     --version <VERSION> --namespace <MECAK8S_NAMESPACE> \
     --values <MECAK8S_VALUES_FILE> $HELM_APPLY_MODE
   ```

   Check that the provider is ready and `mecak8s` starts, then run the
   [deployed-image smoke test](native-execution.md#smoke-test-the-deployed-image).

<span id="reuse-a-full-template-history"></span>

### Prune an unused retained revision

The selectable catalog holds at most 64 ID/revision entries; retained-only
historical definitions do not consume those slots. The combined ConfigMap data
limit, rather than an arbitrary history count, bounds retained definitions. To
publish beyond that physical limit, remove an unused historical definition in
the same upgrade that adds the next revision. Keep every definition still used
by an environment. The chart requires explicit `maintenance.pruneRevisions`
consent for each removed ID/revision pair; ordinary upgrades reject any
removal. The combined rendered `templates.yaml` and `lifetime.json` must also
fit within Kubernetes's 1 MiB ConfigMap data limit. Pruning only stops new
environments from using the revision: the chart's checks for remaining
allocations are best effort, and an environment that still uses the revision
keeps running from the recipe recorded on it. This procedure requires
storage deletion for allocations of the revision being pruned. If that data
must remain, keep the definition instead.

1. While the provider is running, finish `RetireEnvironment` and
   `DeleteRetiredEnvironment` for every allocation of the **specific revision**
   being removed. On a `Delete` revision, the default, the provider reclaims
   unreferenced allocations itself unless they carry `ReclaimBlocked`. Unless
   the revision is revoked, it also deletes the PVC of each allocation you
   retire. Keep unrelated workspaces, including surviving revisions of the same
   ID.
2. An orphan executor/PVC without an identifiable allocation, or an
   environment of the removed revision, blocks pruning. A Pod or PVC with execution
   labels or an `ExecutionEnvironment` owner reference must have a nonempty
   `execution.mecatl.dev/environment` label and verifiable allocation identity.
   Ordinary resources without execution evidence and verified allocations of
   other IDs do not block pruning. Inspect the live resources before continuing:

   ```sh
   kubectl --namespace <NAMESPACE> get executionenvironments,pods,pvc
   ```

   If an affected check fails, finish supported lifecycle operations or recover
   trusted state; do not reset or delete retained resources.
3. Back up the existing `data["lifetime.json"]` and reviewed Helm values in
   your operator configuration store. Remove only the selected retired
   revision from `templates.<ID>.revisions` in `template-values.yaml`, add
   the next revision, and select an eligible default. Preserve the remaining
   recipes and network policy configuration. Validate the complete candidate
   template file before applying it:

   ```sh
   go run ./deploy/execution-templates -validate template-values.yaml
   ```

   For the single upgrade that removes it, pass the exact removed revision as
   consent:

   ```sh
   helm upgrade mecatl-execution oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
     --version <VERSION> --namespace <NAMESPACE> --values execution-values.yaml \
     --values template-values.yaml \
     --set-json 'maintenance.pruneRevisions.<ID>=["<RETIRED_TEMPLATE_REVISION>"]' \
     --wait --timeout=4m $HELM_APPLY_MODE
   ```

   Set `HELM_APPLY_MODE` as in the compatible-upgrade procedure. Omit the
   prune setting on subsequent upgrades; it is valid only when the named
   definition exists in retained history and is absent from the candidate
   values. Verify the new `lifetime.json` and provider readiness. If the
   upgrade fails, restore the trusted values/history or resolve the reported
   state mismatch before retrying. Do not use a rollback that would
   reintroduce a pruned definition in place of a subsequently published
   revision.

### Uninstall and reinstall with retained state

Default uninstall removes the provider but keeps runtime CRs, PVCs, surviving
executors and their capacity slot Leases, workload default-deny and profile
NetworkPolicies, and the template/security-manifest ConfigMaps. It removes the
admission policy that protects the security manifest generation. Uninstall is not
executor termination proof or storage disposal:

```sh
helm uninstall mecatl-execution --namespace <NAMESPACE>
```

Reinstall with the same identity and preserved values:

```sh
HELM_APPLY_MODE=
case "$(helm version --template '{{.Version}}')" in
  v4.*) HELM_APPLY_MODE=--server-side=false ;;
esac
helm install mecatl-execution oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
  --version <VERSION> \
  --namespace <NAMESPACE> --values execution-values.yaml \
  --values template-values.yaml \
  --wait --timeout=4m $HELM_APPLY_MODE
```

Helm adopts retained resources only when their managed-by label and release-name
and release-namespace annotations match. The chart rejects missing or empty
templates and security manifest ConfigMaps while allocations survive, and
rejects unconsented changes to retained execution definitions.
Use the [pruning procedure](#prune-an-unused-retained-revision) for a
retired definition.
Template removal or egress edits require careful retention: retained allow
policies are additive, so leaving an obsolete policy could widen access.
Uninstall and reinstall reset the security manifest generation floor: the
admission policy goes with the release, and no retained state records the
previous generation, so a reinstall accepts an older manifest. Reinstall with
the current generation or a higher one.

Use live Helm install/upgrade for this lifecycle. Offline `helm template` cannot
perform ownership or history lookups and is not an adoption mechanism.
Downgrade, changed release/namespace adoption, chart rollback,
`--force-conflicts`, `--take-ownership`, CRD or namespace deletion with
retained resources, and force-finalizer cleanup are unsupported.

### Preserve state when decommissioning

Final infrastructure decommission is not automated by this provider. Supported
`RetireEnvironment` and `DeleteRetiredEnvironment` operations can terminate and
dispose of eligible individual environments; they do not remove the retained
NetworkPolicies, configuration, or CRD. There is no supported final
infrastructure-cleanup procedure here. Manual destructive cleanup is outside the
supported lifecycle. Keep retention defaults and template history, and never
delete owned slot Leases or remove finalizers to bypass a failed safety check.

## Choose workspace retention

By default, the provider reclaims an environment and its workspace PVC after
the last session reference is removed. To keep them until you retire and delete
them, set `workspaceRetention: Retain` on the template revision in
`template-values.yaml`:

```yaml
templates:
  coding:
    revisions:
      v1-<CANONICAL_EXECUTION_DIGEST>:
        workspaceRetention: Retain
```

The policy is outside the recipe hash, so the revision key stays the same.
Validate the merged file with `-validate`, then apply it with the
[compatible upgrade procedure](#upgrade-a-compatible-release).

On a `Delete` revision, the provider retires the executor of each healthy
environment that is ready or recovered and has no references, then deletes its
PVC, releases its capacity slot, and deletes the `ExecutionEnvironment`. When a run still holds the
environment, the provider waits until the run ends or its claim expires. It
also deletes the PVC after an administrator retires an unreferenced
environment. List the environments it can't reclaim:

```sh
kubectl --namespace <NAMESPACE> get executionenvironments \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.conditions[?(@.type=="ReclaimBlocked")].reason}{"\n"}{end}'
```

An empty reason means nothing blocks that environment. For `ExecutorFenced`,
[recover the environment](#recover-a-fenced-environment); the provider then
retires it and deletes its storage. For
`TemplateRevoked`, retire it unless it's already retired, then call
`DeleteRetiredEnvironment` yourself, because the provider keeps the storage of a
revoked revision. For `ExecutorNotReady`, inspect the executor Pod and fix what
keeps it from becoming ready, such as an image pull failure or an unschedulable
Pod. The provider retires the environment once the executor is ready; until
then, the environment keeps its PVC and its capacity slot. `RetireEnvironment`
refuses it too: retirement needs a ready or terminated executor, and the
executor Pod restarts instead of terminating.
`RunClaimUnusable` means an
expired run claim belongs to an earlier execution epoch or grant generation.
Neither the provider nor `RetireEnvironment` clears that claim, so keep the
environment and its workspace.

## Run an administrative lifecycle operation

Administrative RPCs require `administrator: true`. For a distinct operations
identity, set its `administratorFor` list to the canonical URI of each client
that created the environments it may administer, as in the
[setup values](native-execution.md). An absent or empty list permits only
self-administration. Keep `mayAttestOwner: false` for an operations-only
identity; administrative scope confers no filesystem, Shell, attach, run, or
reference access. See the
[scope constraints](/features/security-and-execution/execution-environments.md#production-security-material).

Publish administrator scope changes in a reviewed manifest with a higher
`generation` and verify provider readiness. All provider replicas must use the same version.

Run the RPC examples from an operator-managed administration Pod inside the
cluster, not from an executor Pod. In `execution-values.yaml`, include an ingress
selector for its namespace and Pod labels alongside the `mecak8s` selector:

```yaml
provider:
  clientIngressSelectors:
    - namespaceLabels: { kubernetes.io/metadata.name: <CLIENT_NAMESPACE> }
      podLabels: { app.kubernetes.io/name: mecak8s }
    - namespaceLabels: { kubernetes.io/metadata.name: <ADMIN_NAMESPACE> }
      podLabels: { app.kubernetes.io/name: execution-admin }
```

Provision the administration Pod with that label, `grpcurl`, version-matched
protocol source, and a read-only mount of its client mTLS Secret. Its namespace
must permit DNS resolution and egress to the provider Service on TCP 8443 (or
your configured `service.port`). Apply these selectors through the
[compatible upgrade procedure](#upgrade-a-compatible-release) with both values
files. A certificate alone does not grant
network access, and a network selector alone does not authorize an RPC. Keep
execution workloads default-deny; do not give them administration credentials.

The `kubectl` inventory commands can run from a separate authorized operator
workstation with access to the execution namespace. The in-cluster RPC examples
use Service DNS and need no Kubernetes API token.

Every administrative request still requires the original exact owner and
revision plus the operation's epoch, UID, or generation preconditions.
The scope names creators, not owners; it can include a creator whose login has
been removed. After maintenance, remove its scope entry and increase
`generation` again. Subsequent requests, including receipt retries on
established connections, are denied; already admitted lifecycle operations may
finish safe reconciliation.

An administrative `not_found` response deliberately does not distinguish a
missing environment from a wrong owner, revision, or creator scope. Check the
exact environment ID/revision and original owner against your authorized
operations record, then check that `administratorFor` names the original
creator's exact canonical client URI. If the scope is wrong, publish a reviewed
manifest at a higher `generation` and verify readiness before retrying. The RPC
will not disclose another creator's data to diagnose a scope mismatch.

### Capture the exact environment identity

First capture the private identity while the environment exists. Its spec
keeps the owner fields after the last reference is released:

```sh
kubectl --namespace <NAMESPACE> get executionenvironment <ENVIRONMENT_ID> \
  -o jsonpath='{.spec.revision}{"\n"}{.spec.ownerIssuer}{"\n"}{.spec.ownerSubject}{"\n"}{.status.epoch}{"\n"}{.status.pod.uid}{"\n"}{.status.pvc.uid}{"\n"}{.status.grantGeneration}{"\n"}'
```

Record those seven lines as `<REVISION>`, `<OWNER_ISSUER>`, `<OWNER_SUBJECT>`,
`<EPOCH>`, `<POD_UID>`, `<PVC_UID>`, and `<GRANT_GENERATION>`. The owner hash is
not reversible, so retain the bounded `spec.ownerIssuer` and `spec.ownerSubject`
attestation in your authorized operations record before deleting the
environment.

Obtain `contracts/proto` from the
[Mecatl source](https://github.com/stacklok/mecatl) at the same release tag as
the provider. Run the RPC examples from that checkout root with `grpcurl`
installed.

Set file references to trusted, mounted mTLS material. Keep private-key bytes
out of shell arguments and manifests:

```sh
EXECUTION_ENDPOINT=mecatl-execution.<NAMESPACE>.svc:8443
CA_FILE=/var/run/secrets/mecatl-admin/ca.crt
CERT_FILE=/var/run/secrets/mecatl-admin/tls.crt
KEY_FILE=/var/run/secrets/mecatl-admin/tls.key
PROTO=contracts/proto/mecatl/execution/v1/execution.proto
```

### Replace or retire an executor

Replace one executor by reusing the same operation ID for every retry:

```sh
grpcurl -cacert "$CA_FILE" -cert "$CERT_FILE" -key "$KEY_FILE" \
  -import-path contracts/proto -proto "$PROTO" \
  -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"expectedExecutionEpoch":"<EPOCH>","expectedPodUid":"<POD_UID>","expectedPvcUid":"<PVC_UID>","operationId":"replace-<STABLE_UUID>"}' \
  "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/ReplaceExecutor
```

The provider replaces an outdated executor itself after an upgrade, as
described in [Upgrade a compatible release](#upgrade-a-compatible-release), and
`ReplaceExecutor` also works on an environment that reports `ExecutorOutdated`.
The provider doesn't automatically replace the executor of a fenced, retired,
or retiring environment, or one whose template revision is revoked.

To retire and then delete storage on a `Retain` or revoked revision, call
`RetireEnvironment` with the same identity fields and a new stable operation ID.
Poll until `.status.conditions[?(@.type=="Retired")].status` is `True`, then
call `DeleteRetiredEnvironment` with the retained PVC UID and another stable
operation ID. The provider refuses either request while references, claims,
identity proof, or UID checks are incomplete.

```sh
grpcurl -cacert "$CA_FILE" -cert "$CERT_FILE" -key "$KEY_FILE" \
  -import-path contracts/proto -proto "$PROTO" \
  -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"expectedExecutionEpoch":"<EPOCH>","expectedPodUid":"<POD_UID>","expectedPvcUid":"<PVC_UID>","operationId":"retire-<STABLE_UUID>"}' \
  "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/RetireEnvironment
kubectl --namespace <NAMESPACE> wait executionenvironment/<ENVIRONMENT_ID> \
  --for='jsonpath={.status.conditions[?(@.type=="Retired")].status}=True' \
  --timeout=10m
grpcurl -cacert "$CA_FILE" -cert "$CERT_FILE" -key "$KEY_FILE" \
  -import-path contracts/proto -proto "$PROTO" \
  -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"expectedPvcUid":"<PVC_UID>","operationId":"delete-<STABLE_UUID>"}' \
  "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/DeleteRetiredEnvironment
```

On a `Delete` revision that isn't revoked, the provider deletes the PVC and the
`ExecutionEnvironment` once retirement finishes, so the `Retired` wait can fail
with `NotFound`. After `RetireEnvironment`, skip that wait and
`DeleteRetiredEnvironment`, and wait for the deletion instead:

```sh
kubectl --namespace <NAMESPACE> wait executionenvironment/<ENVIRONMENT_ID> \
  --for=delete --timeout=10m
```

### Revoke an environment

Revoke an environment using its durable `grantGeneration` fence (the wire name),
not a signed grant. Supply the current generation and a stable operation ID. The
response returns the new generation; retrying the identical request returns the
same receipt. After this CAS succeeds, the provider refuses new calls under the
earlier generation and closes the environment's file and command calls in
progress: at once on the replica that served the request, and within
`provider.policyRecheckInterval` on the others.

```sh
grpcurl -cacert "$CA_FILE" -cert "$CERT_FILE" -key "$KEY_FILE" \
  -import-path contracts/proto -proto "$PROTO" \
  -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"expectedGrantGeneration":"<GRANT_GENERATION>","operationId":"revoke-<STABLE_UUID>"}' \
  "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/RevokeEnvironment
```

Foreground command cancellation is cooperative and bounded. The executor kills
the command's process group and reports the result. If it cannot confirm that
every process the command started has ended, or the provider's stream to the
executor breaks after the command started and before its result, the provider
fences the environment.
[Recover it](#recover-a-fenced-environment) once the executor Pod is terminal.
There is no detached command status or cancellation API for this deployment.

## Recover a fenced environment

Use the mTLS file references and version-matched protocol source configured
above.

The built-in recovery RPC requires the same exact identity and an independently
stable operation ID. It does not read a Secret and has no force or
acknowledgement field:

```sh
grpcurl -cacert "$CA_FILE" -cert "$CERT_FILE" -key "$KEY_FILE" \
  -import-path contracts/proto -proto "$PROTO" \
  -d '{"environment":{"id":"<ENVIRONMENT_ID>","revision":"<REVISION>"},"owner":{"issuer":"<OWNER_ISSUER>","subject":"<OWNER_SUBJECT>"},"expectedExecutionEpoch":"<EPOCH>","expectedPodUid":"<POD_UID>","expectedPvcUid":"<PVC_UID>","operationId":"recover-<STABLE_UUID>"}' \
  "$EXECUTION_ENDPOINT" mecatl.execution.v1.ExecutionProviderService/RecoverEnvironment
```

An environment fenced because its PVC is `Lost` stays healthy after recovery
while the recovered executor is the current one, so you can then
[retire it and delete its storage](#run-an-administrative-lifecycle-operation).
Replacing its executor fences it again.

## Next steps

- [Observe and troubleshoot mecak8s](/operating/mecak8s/observe-and-troubleshoot.md).
- [Scale and recover the service](/operating/mecak8s/scale-recover-and-upgrade.md).
