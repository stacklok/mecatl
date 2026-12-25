---
title: Configure Kubernetes execution
description:
  Provision session workspaces with the separate Kubernetes execution provider.
sidebar_position: 2
---

# Configure Kubernetes execution

Give selected sessions filesystem tools and foreground Shell commands through an
operator-controlled Kubernetes execution provider. The provider runs as a
separate service and controller with its own `mecatl-execution` chart. `mecak8s`
is its client and receives no Pod, PVC, custom-resource, or controller
management permissions.

This deployment is intended for trusted teams. It does not establish general
production maturity, hostile-tenant isolation, or force-takeover recovery. Keep
the default no-filesystem placement for sessions that do not need execution
tools.

<span id="kubernetes-execution-provider"></span>

## Prerequisites

Start with an [authenticated mecak8s deployment](identity-and-client-access.md)
and a namespace dedicated to this provider release. The cluster must run
Kubernetes 1.35 or later, where image volumes are enabled by default: executor
Pods mount the `mecatl-executor` image as an image volume. You need Helm 3.16 or
newer, `kubectl`, and an operator-owned system for delivering images and Secrets.
Production isolation requires a CNI that enforces NetworkPolicy and a
RuntimeClass that supplies your platform's required isolation.

Before installation, prepare:

- Digest-pinned `mecatl-execution-provider` and `mecatl-executor` images from the
  same release, and a digest-pinned
  [environment image](#choose-an-environment-image) for each template.
- Security files in operator-owned Kubernetes Secrets. Use `securitySecretName`
  for one Secret or `securitySources` for mappings from multiple Secrets. The
  provider mounts projected files without `subPath`; your Secret delivery system
  continues to own their contents.
- A `mecak8s` client mTLS Secret containing `ca.crt`, `tls.crt`, and `tls.key`,
  issued with the [required SAN, EKU, and trust configuration](#prepare-platform-managed-tls-and-client-policy).
- A provider client certificate Secret for connections to executor Pods, in the
  provider namespace, issued by the same platform PKI.
- Provider-client pod and namespace selectors, API-server CIDRs, and DNS
  resolver CIDRs.

See
[native Kubernetes lifecycle and retention](/features/security-and-execution/execution-environments.md#native-kubernetes-lifecycle-and-retention)
for restart recovery, fencing, and capacity behavior.

<span id="build-a-downstream-workload-image"></span>

## Choose an environment image

A template's `image` is its environment image: the interpreters, tools, and
libraries that agent commands run with. Any image that meets the requirements
below works, including an unmodified public image, and it doesn't need a rebuild
when you upgrade Mecatl. The provider mounts the executor into each Pod from the
separate `mecatl-executor` image that you pin in
[`provider.executorImage`](#configure-the-provider-and-execution-templates).

| Requirement | Environment image contract |
| --- | --- |
| Shell | A POSIX `/bin/sh`. Every template provides foreground commands, and the executor runs each one with `/bin/sh -c` in `/workspace`. |
| Identity | The Pod runs as UID **65532**, GID **65532**, with filesystem group **65532**, without privilege escalation or Linux capabilities. Tools must be readable and executable by that identity; a tool under a private home such as `/root` doesn't run. |
| Writable paths | The root filesystem is read-only. `/workspace` is the persistent workspace PVC and `/tmp` is a size-bounded ephemeral `emptyDir`; nothing else is writable, so install packages and tools at build time. |
| Startup | The provider ignores the image's `ENTRYPOINT` and `CMD`. It runs `/.mecatl/mecatl-executor serve` as the container's main process, listening on TCP port 7443, with readiness on port 7444. Kubernetes restarts the container in the same Pod if the server exits. |
| Reserved paths | Mounts hide anything the image has at `/.mecatl`, `/workspace`, `/tmp`, `/etc/mecatl-executor/tls`, or `/etc/mecatl-executor/provider`. |
| Architecture | The image must run on your nodes' architecture. The `mecatl-executor` image is published for `linux/amd64` and `linux/arm64`. |

Commands inherit the container's environment: the image's `ENV`, including its
`PATH`, and the variables Kubernetes injects, such as service links. Mecatl sets
no `PATH`, so the agent runs any tool on the image's `PATH` by plain name, such
as `python`, `node`, or `Rscript`. The provider sets `HOME=/workspace`,
`TMPDIR=/tmp`, `USER=nonroot`, and `LOGNAME=nonroot`, which override the image's
values. The provider never puts credentials in container environment variables.
It mounts only the executor's own mTLS certificate and provider trust bundle as
files under `/etc/mecatl-executor`.

Programs that look the user up directly, such as `whoami` or Node's
`os.userInfo()`, fail when the image's `/etc/passwd` has no entry for UID 65532.
Programs that read `USER`, such as Python's `getpass.getuser()`, work without
one. For tools that need the lookup, add this optional line to the image's
`/etc/passwd`:

```text
nonroot:x:65532:65532::/workspace:/bin/sh
```

### Use the Brood Box base image

If you don't have an environment image of your own, use the Brood Box base
image. It meets the contract unmodified. Mecatl qualifies one digest-pinned
reference to it for each release: the `image` line of
[`deploy/execution-templates/recipes.example.yaml`](https://github.com/stacklok/mecatl/blob/main/deploy/execution-templates/recipes.example.yaml)
in the source matching your provider release. Copy that line into your recipe.

It's a Wolfi-based development image with Git, Go, Python, Node.js, GCC, Make,
curl, jq, and ripgrep on its `PATH`, and an `/etc/passwd` entry for UID 65532.

### Example: run commands in `python:3.13-slim`

The official `python:3.13-slim` image meets the contract unmodified. Look up
its current digest:

```sh
docker buildx imagetools inspect docker.io/library/python:3.13-slim
```

Copy the hex digest after `sha256:` on the `Digest` line and use it as
`<PYTHON_DIGEST>` in the `image` of the `coding` recipe when you
[author the template revision](#author-and-validate-template-revisions-offline):

```yaml
recipes:
  coding:
    image: docker.io/library/python:3.13-slim@sha256:<PYTHON_DIGEST>
```

Commands in this template's environments run `python` and `pip` from the
image's `PATH`. To add libraries or the optional `/etc/passwd` entry, build a
small image on top of it and use that image's digest instead:

```dockerfile
FROM docker.io/library/python:3.13-slim@sha256:<PYTHON_DIGEST>
RUN pip install --no-cache-dir <PACKAGES> \
 && echo 'nonroot:x:65532:65532::/workspace:/bin/sh' >> /etc/passwd
```

Build the image for your nodes' platform, such as `linux/amd64` or
`linux/arm64`, push it, and pin the manifest digest that the registry reports:

```sh
docker build --platform <NODE_PLATFORM> -t registry.example.com/<TEAM>/python-tools:1 .
docker push registry.example.com/<TEAM>/python-tools:1
docker buildx imagetools inspect registry.example.com/<TEAM>/python-tools:1
```

The last line of the `docker push` output,
`1: digest: sha256:<MANIFEST_DIGEST> size: ...`, and the `Digest` line from
`imagetools inspect` show the same value. Use it in the recipe:

```yaml
recipes:
  coding:
    image: registry.example.com/<TEAM>/python-tools@sha256:<MANIFEST_DIGEST>
```

`docker image inspect --format '{{.Id}}'` prints the local image ID instead.
That ID exists only on your machine, and Kubernetes can't pull an image by it.

A tag or catalog description doesn't pin an image; the provider accepts only a
digest-pinned `image`. After deployment, check the image through a real session
with the [deployed-image smoke test](#smoke-test-the-deployed-image).

## Prepare registry access

Each node pulls the environment image and the `mecatl-executor` image with its
own registry credentials by default: a kubelet credential provider or the
node's registry configuration. For a registry the nodes can't pull from, create
pull Secrets in the execution namespace before installing the provider chart.
Import a locally prepared Docker config without putting credential contents in
Helm values or command arguments:

```sh
kubectl --namespace <NAMESPACE> create secret generic provider-registry \
  --type=kubernetes.io/dockerconfigjson \
  --from-file=.dockerconfigjson=<LOCAL_DOCKER_CONFIG_JSON>
```

Set `provider.imagePullSecrets: [provider-registry]` for the provider image and
`templates.<ID>.revisions.<REVISION>.execution.imagePullSecrets: [workload-registry]`
for each template that needs one. A template's pull Secrets also cover the
`mecatl-executor` image, which Kubernetes pulls as an image volume of the same
Pod. If you mirror `mecatl-executor` to a private registry, make it pullable
with node credentials, or with a pull Secret that every revision with live
environments already carries. Revisions are immutable, so an environment whose
revision lacks that Secret can't pull the executor image when the provider
replaces its Pod after an upgrade, and stays `Ready=False` with reason
`ReplacementStarting`.
Each optional list accepts up to eight unique Kubernetes Secret names.

The chart creates a release-derived executor ServiceAccount with no RBAC, no
pull Secrets, and token automount disabled, retained while executor Pods may
survive provider removal; executor Pods also disable token automount. Template
execution definitions are immutable while retained allocations exist; publish a
new pinned revision for changed pull Secrets and retain the old definition.

## Author and validate template revisions offline

From a source checkout matching the provider release, use the standalone
`deploy/execution-templates` generator with Go and the module dependencies already
available. It needs no cluster, provider process, or credentials. The Kind harness
uses the same generator; the two-argument form below accepts your own reviewed
recipes without fixture-specific image substitution.

Create `recipes.yaml`. Each `recipes.<ID>` entry contains execution fields plus
`maxEnvironments`, optional `display` metadata, and an optional
`workspaceRetention` of `Retain` or `Delete`, the default. To start from the
[Brood Box base image](#use-the-brood-box-base-image), copy
`deploy/execution-templates/recipes.example.yaml`: it contains this recipe with
the qualified image in place of `<ENVIRONMENT_IMAGE>`. Otherwise replace
`<ENVIRONMENT_IMAGE>` with your own environment image's digest-pinned reference.
In both cases, replace the class placeholders:

```yaml
recipes:
  coding:
    maxEnvironments: 1000
    display:
      name: Coding workspace
      description: Approved development toolchain
    image: <ENVIRONMENT_IMAGE>
    storageClass: <STORAGE_CLASS>
    storageSize: 2Gi
    cpuRequest: 100m
    memoryRequest: 128Mi
    cpuLimit: '1'
    memoryLimit: 1Gi
    ephemeralStorageRequest: 64Mi
    ephemeralStorageLimit: 1Gi
    tmpSizeLimit: 256Mi
    runtimeClassName: <RUNTIME_CLASS>
    maxFileBytes: 5242880
    maxCommandBytes: 1048576
    maxCommandDuration: 5m
```

An optional `capabilities` list declares the most access the template's
environments provide: `filesystem` for the file tools and `foreground-command`
for `Shell`. Omit it to declare both. Validation requires both, so it rejects an
empty list, an unknown name, a duplicate, or a single capability. The revision
covers the set rather than its spelling: listing the names in either order or
omitting the field produces the same revision.

Generate a new values file and validate it independently:

```sh
go run ./deploy/execution-templates recipes.yaml template-values.yaml
go run ./deploy/execution-templates -validate template-values.yaml
```

Generation refuses to overwrite an existing file and validates the result with
the provider's loader before publishing it. Validation exits successfully without
output; invalid input exits nonzero. The generated file contains only `templates`,
ready to pass to Helm alongside the provider values below. Validation checks
schema, bounds, and exact revision identity; class existence, image pulls, and
runtime compatibility still require cluster qualification.

The generated values have this structure. Use the complete generator output,
including its exact `v1-...` key in both revision positions; placeholders below
illustrate the mapping, not a deployable digest. The optional revision policy
flags can be added without changing that key:

```yaml
templates:
  coding:
    maxEnvironments: 1000
    default: v1-<CANONICAL_EXECUTION_DIGEST>
    revisions:
      v1-<CANONICAL_EXECUTION_DIGEST>:
        deprecated: false
        revoked: false
        display:
          name: Coding workspace
          description: Approved development toolchain
        execution:
          image: <ENVIRONMENT_IMAGE>
          storageClass: <STORAGE_CLASS>
          storageSize: 2Gi
          cpuRequest: 100m
          memoryRequest: 128Mi
          cpuLimit: '1'
          memoryLimit: 1Gi
          ephemeralStorageRequest: 64Mi
          ephemeralStorageLimit: 1Gi
          tmpSizeLimit: 256Mi
          runtimeClassName: <RUNTIME_CLASS>
          maxFileBytes: 5242880
          maxCommandBytes: 1048576
          maxCommandDuration: 5m
```

`maxEnvironments` is a required positive integer at the template-ID level.
Quota, display, `deprecated`, `revoked`, and
[`workspaceRetention`](execution-provider-lifecycle.md#choose-workspace-retention)
are adjustable policy or metadata; they are outside the immutable execution
recipe hash. Keep the emitted revision identity rather than hashing YAML
yourself. A default must name a selectable revision. Omit `default` only when
all of that ID's retained revisions are deprecated or revoked.

Revoking a revision is permanent for its existing environments. The provider
records the revocation on each environment of that revision, so setting
`revoked: false` again or pruning the revision doesn't return them to service.

For an update, generate to a fresh filename, then merge the new revision into
your retained `template-values.yaml` and choose its `default`. Preserve every
historical execution definition still required by the
[lifecycle and pruning procedure](execution-provider-lifecycle.md). Rerun
`-validate` on the merged template file before deployment. The generator creates
one revision per input ID; it does not merge or prune history. Keep provider,
network, and other Helm values in `execution-values.yaml`, separate from this
strictly validated template file.

A new template ID also needs client scope. Add it to the `executionTemplates`
list of the `mecak8s` client in the
[security manifest](#configure-the-provider-and-execution-templates) and
increase the manifest's `generation`; admission refuses a changed client
policy at the same generation. Until the client is in scope, the template is
missing from `GET /v1/execution-templates`, and creating a session that selects
it fails with `404 placement_selector_not_found`.

## Configure the provider and execution templates

The provider checks RuntimeClasses and StorageClasses used by selectable
revisions and by **any existing allocation**, including allocations of deprecated
or revoked revisions. It skips ineligible retained definitions with no
allocations. These are global startup checks: one missing required class blocks
the provider, not just that revision's allocations. After a template change,
the provider still loads the new catalog and logs `execution template catalog
names unavailable cluster classes` when one is missing. RuntimeClasses must have no
scheduling selectors or tolerations; only an operator template may define
executor scheduling. The chart grants cluster-scoped `get` only for names in
pinned revisions, with no cluster-wide list or watch access.

Prepare `execution-values.yaml` with provider identity and policy, network limits,
and namespace resource budgets. Replace every placeholder below and use the
separate `template-values.yaml` generated above:

```yaml
fullnameOverride: mecatl-execution
provider:
  image: <PROVIDER_IMAGE>@sha256:<PROVIDER_DIGEST>
  imagePullPolicy: IfNotPresent
  executorImage: <EXECUTOR_IMAGE>@sha256:<EXECUTOR_DIGEST>
  replicas: 2
  securitySecretName: <PROJECTED_SECURITY_SECRET>
  securityManifest: |
    {
      "version": 1,
      "generation": 42,
      "tls": {
        "certificateFile": "tls.crt",
        "privateKeyFile": "tls.key",
        "clientCAFile": "clients.pem"
      },
      "clients": [{
        "uri": "spiffe://cluster.example.com/ns/mecatl/sa/mecak8s",
        "mayAttestOwner": true,
        "administrator": false,
        "executionTemplates": ["coding"]
      }, {
        "uri": "spiffe://cluster.example.com/ns/mecatl/sa/execution-admin",
        "mayAttestOwner": false,
        "administrator": true,
        "administratorFor": ["spiffe://cluster.example.com/ns/mecatl/sa/mecak8s"]
      }]
    }
  executorClientTLS:
    secretName: <PROVIDER_EXECUTOR_CLIENT_SECRET>
    uri: spiffe://cluster.example.com/ns/<NAMESPACE>/sa/mecatl-execution
    caSecretName: <EXECUTOR_CA_SECRET>
  clientIngressSelectors:
    - namespaceLabels: { kubernetes.io/metadata.name: <CLIENT_NAMESPACE> }
      podLabels: { app.kubernetes.io/name: mecak8s }
  apiServerCIDRs: [<API_SERVER_IP>/32]
  dnsCIDRs: [<CLUSTER_DNS_IP>/32]

service:
  port: 8443

networkPolicy:
  enabled: true
  dnsPorts: [53]
  apiServerPorts: [443]
  workloadProfiles: {} # default deny; add explicit coding egress only if required

resourceGovernance:
  enabled: true
  pods: '1100'
  persistentVolumeClaims: '1000'
  executionEnvironments: '1000'
  requestsCPU: '120'
  requestsMemory: 150Gi
  requestsStorage: 2100Gi
  requestsEphemeralStorage: 100Gi
  limitsCPU: '1100'
  limitsMemory: 1100Gi
  limitsEphemeralStorage: 1100Gi
```

Set `provider.executorImage` to `ghcr.io/stacklok/mecatl/mecatl-executor` from
the same release as `provider.image`, pinned by digest; the chart refuses a
missing or unpinned value. The provider mounts it read-only at `/.mecatl` in
every executor Pod. The provider and executor have no version negotiation, so
change both together in every
[upgrade](execution-provider-lifecycle.md#upgrade-a-compatible-release). The
executor image isn't part of any template revision, so changing it creates no
new revision.

`nodeSelector` and `tolerations` are optional, immutable, operator-only
execution settings; clients cannot select or change them. Omit either when
unused: the chart rejects explicit empty maps and lists. A revision accepts at
most 32 qualified label selectors and 16 unique tolerations. Retain historical
execution definitions while allocations refer to them; publish a new canonical
revision instead of changing an existing definition. Deprecating a revision
stops new selection; revocation also prevents use and renewal. The per-template
capacity bound applies across retained revisions. Change `templates.<ID>.maxEnvironments`
without generating a new revision; increasing it admits additional allocations,
while decreasing it below current use only rejects new reservations. The chart
requires explicit nonempty `resourceGovernance` budgets when enabled; the above
example budgets 1,000 2Gi workspaces with provider headroom. Size these quotas for
your own workloads and cluster capacity. In a shared namespace, set
`resourceGovernance.enabled: false` to skip the chart's quota and LimitRange and
own those limits yourself. The provider reserves each environment's capacity
with a Lease named `mecatl-exec-<ID>-slot-<n>`, owned by that environment. The
combined rendered templates ConfigMap has a Kubernetes 1 MiB data limit. The
1,000-workspace example is a budgeting example, not a measured throughput
guarantee. A large declared quota cannot override that byte limit.

The provider reads the templates ConfigMap through the Kubernetes API and
watches it, so a template change applied with `helm upgrade` reaches every
running replica within seconds, without a restart. Until a replica loads a new
revision, creating a session for that revision on it fails with the retryable
`503 placement_unavailable`. Existing environments keep running from the recipe
recorded on them, so a replica never treats a revision missing from its catalog
as revoked. If the ConfigMap holds a catalog the provider can't load, each
replica keeps its last valid catalog and logs
`execution template catalog rejected`.

### Set withdrawal intervals

Three intervals bound how quickly withdrawn
[execution authority](/features/security-and-execution/execution-environments.md#withdrawal-timing)
takes effect on calls already running. Shorter intervals withdraw access sooner
at the cost of more traffic between the provider, the Kubernetes API, and
executor Pods. Set the first two in `execution-values.yaml`; the defaults are:

```yaml title="execution-values.yaml"
provider:
  policyRecheckInterval: 10s
  executorKeepalive:
    interval: 10s
    timeout: 10s
```

`provider.policyRecheckInterval` is how often the provider reauthorizes each
file and command call it is forwarding, and closes the call once revocation, a
lapsed run claim, a revoked template, or a client policy or TLS trust change
refuses it. It accepts `1s` to `60s` or `1m`. Each recheck reads every
environment with calls in progress and the security manifest once, so a
shorter interval costs more Kubernetes API reads.

When the connection between the provider and an executor Pod breaks, the
executor stops every command that connection carried. To detect a connection
that stays open but stops responding, the executor pings the provider after
`provider.executorKeepalive.interval` without traffic and closes the connection
when no reply arrives within `provider.executorKeepalive.timeout`, so an
unresponsive provider is detected in about 20 seconds by default. Each accepts
whole seconds from `1s` to `600s` or whole minutes from `1m` to `10m`. The
provider pings executors with the same settings, but no more often than every
10 seconds, to fail calls to an unresponsive executor. Shorter values stop
orphaned commands sooner at the cost of more ping traffic. A change applies to
executor Pods created afterwards; existing Pods keep the timing they started
with.

The run claim lifetime has no setting. `mecak8s` requests a one-minute claim
for each run and renews it every 20 seconds; if renewal fails, `mecak8s`
cancels the run. When a `mecak8s` replica stops renewing, for example because
it crashed, its claim lapses within a minute and the provider closes the run's
calls at the next policy recheck.

## Prepare platform-managed TLS and client policy

The provider's TLS certificate, private key, and client CA bundle come from your
platform PKI. Use short-lived identities, projected Secrets, and independent
renewal. Arrange the following before installing:

| Material | Required identity and trust |
| --- | --- |
| Provider `tls.crt` and `tls.key` | A matching, currently valid certificate/key pair with server-auth EKU and a DNS SAN matching the client endpoint, such as `mecatl-execution.<NAMESPACE>.svc`. Include the serving certificate chain. |
| Provider `clients.pem` | PEM CA bundle that trusts the issuing chains of the `mecak8s` and administrator client certificates. |
| Each client's `tls.crt` and `tls.key` | A matching, currently valid certificate/key pair with client-auth EKU and **exactly one URI SAN** matching its `clients[].uri`. Include the client certificate chain. Use a separate identity for administration. |
| Each client's `ca.crt` | PEM CA bundle that trusts the provider's serving chain; server DNS verification remains enabled. |
| Provider executor client `tls.crt` and `tls.key` | A matching, currently valid certificate/key pair with client-auth EKU and exactly one URI SAN equal to `provider.executorClientTLS.uri`. The provider refuses to start without it. |
| Executor CA bundle | PEM CA bundle that trusts the issuer of the provider executor client certificate. Its Secret must not hold private key material; the provider `clients.pem` Secret qualifies when it holds no key. |

Use a canonical URI with nonempty scheme and host, lowercase scheme and host,
and no userinfo, query, fragment, or wildcard, for example
`spiffe://cluster.example.com/ns/mecatl/sa/mecak8s`. The URI is an exact
allowlist identity; a Kubernetes ServiceAccount name alone does not issue or
authorize that certificate.

### Executor certificates and provider trust

The provider authenticates itself to executor Pods with the certificate in
`provider.executorClientTLS`. The chart projects its `certificateKey` and
`privateKeyKey` into the provider without `subPath`, so renewals take effect in
place. Each executor Pod mounts the CA bundle from `caSecretName` under
`caKey`, and the URI from the chart-owned `<FULLNAME>-executor-trust` ConfigMap
(with the example values, `mecatl-execution-executor-trust`), through a
projected volume that also updates in place.

The CA Secret must not hold private key material. A node can read every key of
a Secret its Pods reference, including keys the Pod does not mount, so executor
Pods referencing a Secret with a key would expose that key to every node that
runs an executor. Before it creates an executor Pod, the provider reads the CA
Secret and logs a warning if it has type `kubernetes.io/tls`, a `tls.key`
entry, or a PEM private key block in any entry. The warning does not block the
Pod. Other entries, such as additional PEM bundles or JKS and PKCS12
truststores, are fine. The chart also refuses a `caSecretName` equal to `secretName` or
`securitySecretName`. Publish the CA bundle in a key-free Secret, for example as
a trust-manager `Bundle` target, rather than reusing the `ca.crt` key that
cert-manager adds to a certificate's Secret.

```yaml
provider:
  executorClientTLS:
    secretName: provider-executor-client
    certificateKey: tls.crt
    privateKeyKey: tls.key
    uri: spiffe://cluster.example.com/ns/mecatl-execution/sa/mecatl-execution
    caSecretName: platform-roots
    caKey: ca.crt
```

One key-free Secret can serve as both the provider's `clients.pem` and the
executor CA when the same CA bundle trusts the `mecak8s`, administrator, and
provider executor client certificates. Name it in `securitySources` with a
single item that projects `caKey` to the manifest's `clientCAFile`, and set it
as `caSecretName`. The chart refuses any other `securitySources` entry as
`caSecretName`.

```yaml
provider:
  securitySecretName: ''
  securitySources:
    - name: server-tls
      items:
        - { key: tls.crt, path: tls.crt }
        - { key: tls.key, path: tls.key }
    - name: platform-roots
      items:
        - { key: ca.crt, path: clients.pem }
  executorClientTLS:
    caSecretName: platform-roots
    caKey: ca.crt
```

With a shared Secret, a CA rotation changes both trust decisions at once. Add
the new CA to the bundle alongside the old one, wait for the provider and
executor Pods to load it, reissue the client and provider executor
certificates from the new CA, and only then remove the old CA.

The provider does not hold a signing key. Before it starts an executor Pod, it
generates a key pair and a self-signed certificate for that environment, stores
both in an immutable Secret named `executor-tls-<ENVIRONMENT>-<FINGERPRINT>`,
and records the certificate's SHA-256 fingerprint in the environment's
`status.serverCertificate`. It adds the executor Pod's UID to that status once
the Pod exists. A container restart keeps the Pod and its certificate; a
replacement Pod gets a new Secret and fingerprint. The provider deletes the
Secret after its Pod is gone during replacement, retirement, and retained
deletion.

The chart therefore grants the provider `create`, `get`, and `delete` on
Secrets in its namespace, with no `list`, `watch`, `update`, or `patch`.
Kubernetes RBAC cannot restrict `create` by name, and the generated names are
not known in advance, so the grant is namespace-wide. The chart adds a
`ValidatingAdmissionPolicy` that lets the provider create and delete only
`kubernetes.io/tls` Secrets named `executor-tls-*` with the
`execution.mecatl.dev/executor-tls: "true"` label. Installing the chart
requires permission to create
`ValidatingAdmissionPolicy` and `ValidatingAdmissionPolicyBinding` objects.
Admission policies don't cover reads, so `get` stays namespace-wide: keep
unrelated Secrets out of the provider namespace.

Changing `caSecretName`, `caKey`, or `fullnameOverride` changes the executor Pod
specification. Existing executor Pods then report `ExecutorUnavailable` until
you [replace them](execution-provider-lifecycle.md#replace-or-retire-an-executor).
Renewing the certificate or CA bundle under the same Secret and key needs no
replacement.

### Service and user identity

This mTLS authenticates the **service** connecting to the execution provider.
The user's identity is the OIDC `(issuer, subject)` verified by `mecak8s` and
attested under `mayAttestOwner`. The workload helper receives neither these
credentials nor a Kubernetes API token. This setup is not a complete agent
identity system.

A policy change increments `generation`; certificate and trust renewal does
not. Never place private-key bytes in Helm values or command arguments.

To split TLS files across Secrets, replace `securitySecretName` with explicit
`securitySources` mappings:

```yaml
provider:
  securitySecretName: ''
  securitySources:
    - name: server-tls
      items:
        - { key: cert, path: tls.crt }
        - { key: key, path: tls.key }
    - name: client-roots
      items:
        - { key: ca, path: clients.pem }
```

Create the named Secrets in the provider namespace before installation. Each
`path` is a unique basename in the mounted directory. The chart projects only
the listed Secret keys and `manifest.json` from its ConfigMap. The chart accepts
up to eight unique Secret names and 32 mappings total; source names, keys, and
paths are bounded. It rejects duplicate keys, duplicate file paths,
`manifest.json` as a Secret destination, and paths with directories. Secret
values belong in Kubernetes Secrets, not Helm values. The provider reloads valid
projected TLS files without changing the manifest generation. A client-policy
change requires a higher-generation manifest: the chart's admission policy
refuses a lower generation or a changed manifest at the same generation.

## Install the provider

Install the provider chart separately from `mecak8s`, before allocating any
execution environments. Helm 3.16 is the minimum supported version. Helm 4 uses
server-side apply by default, so each chart lifecycle command selects
client-side mode when needed.

Choose a published chart version from
[GitHub releases](https://github.com/stacklok/mecatl/releases). Replace
`<VERSION>` with its number without the leading `v`. Use a namespace dedicated
to this provider release:

```sh
HELM_APPLY_MODE=
case "$(helm version --template '{{.Version}}')" in
  v4.*) HELM_APPLY_MODE=--server-side=false ;;
esac
helm install mecatl-execution oci://ghcr.io/stacklok/mecatl/charts/mecatl-execution \
  --version <VERSION> \
  --namespace <NAMESPACE> \
  --values execution-values.yaml \
  --values template-values.yaml \
  $HELM_APPLY_MODE
kubectl rollout status deployment/mecatl-execution --namespace <NAMESPACE>
```

## Connect mecak8s to the provider

Add the following block to the existing `mecak8s` values. The endpoint is a
`host:port` gRPC target (no URL scheme) and must use the provider certificate's
DNS identity. The provider's private gRPC services use mandatory mTLS; run
`mecak8s` and the provider from the same release. Keep OIDC caller
authentication enabled; the remote binding is scoped to the verified issuer and
subject.

```yaml
execution:
  enabled: true
  endpoint: mecatl-execution.<NAMESPACE>.svc:8443
  templateID: coding
  templateRevision: v1-<CANONICAL_EXECUTION_DIGEST>
  allowedPrincipals:
    - issuer: <VERIFIED_OIDC_ISSUER>
      subject: <VERIFIED_OIDC_SUBJECT>
  tlsSecret: <MECAK8S_EXECUTION_MTLS_SECRET>
  caKey: ca.crt
  certKey: tls.crt
  keyKey: tls.key
```

`allowedPrincipals` decides who can list templates and bind or reattach an
execution environment. A caller is allowed only when both its issuer and its
subject match an entry exactly. Name the identity that owns the caller's
sessions: the `oidc.issuer` and the token's `sub`, or, with
`oidc.ownerIdentity: sub_id`, the issuer and subject inside the token's
`sub_id` claim. See [caller identity](/features/security-and-execution/caller-identity.md).

The older `allowedSubjects` list is deprecated. Each entry means a subject of
`oidc.issuer`. It keeps working while `oidc.ownerIdentity` is unset, but the
chart and `mecak8s` refuse it with `oidc.ownerIdentity: sub_id` or alongside
`allowedPrincipals`. To upgrade, replace each subject with an entry whose
`issuer` is your `oidc.issuer`, or the IdP's issuer if you enable
`oidc.ownerIdentity: sub_id`.

An enabled client conflicts with `workspace`, `redis.filesystem.enabled`,
Parallel, and Team. Copy `execution.templateRevision` from the generated
revision key. Changing `templates.coding.default` on the provider does not
update this explicit `mecak8s` pin; change the client values deliberately when
choosing a different default for new sessions. Existing sessions keep their
bound environment.

A remote session gets filesystem tools and foreground Shell from the
template's declared `capabilities`, or exactly the capabilities its client
requests. The provider records the set it admitted as the immutable
`spec.admittedCapabilities` of the session's `ExecutionEnvironment`; a session
can use less, for example under `--no-shell`. To withhold Shell, add
`--no-shell` to the `mecak8s` `extraArgs`. New sessions then get file tools
only. Because a request must name both capabilities, the server refuses every
explicit capability request, along with `/clear` and fork of sessions that
already have Shell. See
[Execution capabilities](/features/security-and-execution/execution-environments.md#execution-capabilities)
for how requests are honored or refused. An explicit `execution.none` gets no
filesystem, even when a template default is configured. Remote sessions do not
ingest project instructions, rules, skills, or source from the PVC.
[In-chat schedules](/features/sessions/scheduled-tasks.md#placement-and-deletion)
can borrow the session's workspace. SkillDraft, background Shell, and delegated
filesystem execution are outside this deployment.

## Smoke-test the deployed image

Use this check after installing the environment image's generated revision and
updating `mecak8s` values. It exercises the deployed image, not repository fixtures.
Prerequisites are an authorized OIDC account, available template capacity, and
session capabilities that include `filesystem` and `foreground-command`, so
`mecak8s` must run without `--no-shell`. Configure an
operator permission rule to **Ask** for the tool command, following
[Permissions and posture](/features/security-and-execution/permissions-and-posture.md).
Choose a harmless, deterministic invocation of a tool from your environment
image; the example below uses `python --version`, which reports a known
version without network access in both the Brood Box base image and
`python:3.13-slim`.

1. Connect to the authenticated deployment with
   [mecatui](/mecatui/remote-servers.md) or [Studio](/operating/studio.md).
   In the [TUI execution picker](/mecatui/using-the-tui.md#start-a-session-with-an-execution-choice)
   or [Studio Execution menu](/operating/studio.md#choose-execution-for-a-new-chat),
   select `coding` and the exact generated revision containing your environment
   image digest. Record that revision and the resulting session ID; a display name
   alone does not identify the image.
2. As the operator, identify the allocation by its `spec.bindingID` (the session
   ID) and verify its selected revision and readiness:

   ```sh
   kubectl --namespace <NAMESPACE> get executionenvironments \
     -o custom-columns='NAME:.metadata.name,SESSION:.spec.bindingID,TEMPLATE:.spec.templateID,REVISION:.spec.templateRevision,CAPABILITIES:.spec.admittedCapabilities,READY:.status.conditions[?(@.type=="Ready")].status'
   ```

   Expect the recorded session, `coding`, the exact revision, both
   `filesystem` and `foreground-command`, and `True`.
3. Send this prompt, using a filename unique to this smoke test:

   ```text
   Use Write to create smoke-<UNIQUE_ID>.txt containing "image smoke one\n".
   Read that file. Use Edit to replace exactly "image smoke one" with
   "image smoke two", then Read it again. Use foreground Shell to run
   python --version. Do not install anything or access credentials.
   ```

   Review the actual tool calls and results, not only the model's summary.
   Approve only the expected tool command when prompted. Expect Write and
   Edit success, final file content `image smoke two`, and exit code 0 with the
   tool's expected version. A denied permission is not an image failure;
   investigate the policy rather than bypassing it.
4. Wait for the run to finish, disconnect, and reopen **the same session** using
   the same account and server. With the TUI, use
   `mecatui connect <ADDRESS> --resume <SESSION_ID>` and the same TLS/login
   options as the initial connection. In Studio, reload and open that chat from
   history. Ask for another `Read` of the file and another approved tool
   invocation. Expect the edited contents and the same tool version. Unless
   `redis.readLedger.enabled` is `true`, read again before any subsequent Edit;
   each prompt starts without read-version evidence, but file contents remain.

This smoke test checks file operations, the environment image's tools,
approvals, and same-session reattachment. It is not production qualification, a fencing proof,
or a test of node-loss recovery. Keep the test session until its evidence is
reviewed; deleting it deletes its workspace unless the revision sets `Retain`.
Use the
[lifecycle procedure](execution-provider-lifecycle.md#replace-or-retire-an-executor)
for deliberate retirement and storage deletion.

## Verify allocation and diagnose failures

Apply the updated values through your normal `mecak8s` Helm upgrade, then start
a new session using the pinned default or an eligible catalog template. Confirm
that its allocation reaches `Ready=True` before using filesystem or Shell tools.

### Provider startup fails on a class dependency

Check provider startup diagnostics for `profile preflight` and the reported
RuntimeClass or StorageClass name. `profile-resource-unavailable` is the
readiness reason for this check. Inspect the class and the provider's named
`get` permissions; a RuntimeClass with scheduling selectors or tolerations is
also rejected.

Restore the required class and its intended platform implementation, or restore
missing RBAC, then restart the failed provider process. Do not create a
same-named class backed by a less isolated runtime to bypass the check. If the
class is no longer supported, restore service long enough to finish the
supported retirement and storage-deletion workflow for affected allocations.
Keep their data if disposal is not authorized. For an unused revision, mark it
deprecated or revoked in `template-values.yaml`, select another eligible default
(or omit the default for a wholly ineligible ID), and update any explicit
`mecak8s` pin through a reviewed deployment. Use the quiesced lifecycle procedure
to apply configuration; retain the immutable recipe unless explicit pruning is
safe. A deprecated or revoked revision with an allocation still requires its
classes. There is no runtime fallback or per-allocation startup isolation.

### Provider startup fails on capacity migration

If the provider Pod enters `CrashLoopBackOff` and its log reports
`capacity migration`, the provider could not move a retained
`mecatl-exec-alloc-*` ConfigMap from an earlier release onto slot Leases. The
provider deletes each ledger after migrating it and rejects one whose
`slots.json` is not a JSON array of unique allocation names. Recover the ledger
from trusted state and the provider migrates it on its next restart; never reset
it to an empty array.

### mecak8s or an environment reports a version mismatch

If `mecak8s` fails to start with `execution provider does not serve the executor
file and command services`, or an environment reports `IncompatibleSchema`, the
provider or the environment comes from v0.0.52 or earlier. Follow
[Upgrade from v0.0.52 or earlier](execution-provider-lifecycle.md#upgrade-from-v0052-or-earlier).

### Allocation or image startup fails

If allocation reports `Ready=false` with `PVCUnavailable` or
`ExecutorUnavailable`, inspect namespace quota, admission failures, and the
executor Pod's events. For a private-image pull failure, use
`kubectl --namespace <NAMESPACE> get pods` and
`kubectl --namespace <NAMESPACE> describe pod <POD_NAME>` for the provider or
executor Pod; check the named pull Secret and the digests of both the
environment image and `provider.executorImage`. If the executor itself doesn't
start, see
[Diagnose an executor that doesn't start](observe-and-troubleshoot.md#diagnose-an-executor-that-doesnt-start).
Correct the failed
prerequisite and wait for `Ready=True`. The controller keeps retrying through
its rate-limited queue while the allocation exists; no reference edit, restart,
or manual reconciliation is needed. Missing authoritative PVCs or Pods and
ownership mismatches remain fail-closed and are never repaired by creating a
replacement.

If allocation is refused before a CR appears, check the ID's pooled
`maxEnvironments` usage against its slot Leases:

```sh
kubectl --namespace <NAMESPACE> get leases \
  -l execution.mecatl.dev/slot-template=<ID>
```

Increase the quota only within reviewed namespace and cluster budgets, or retire
and explicitly delete storage for environments you no longer need. A slot without
an owner reference belongs to a reservation in progress; the provider adopts or
removes it within a few minutes. Do not delete owned slots or unrelated
workspaces to clear a capacity error.

For an mTLS failure, check certificate validity, client URI SAN, EKUs, serving
DNS identity, and both trust bundles without printing credentials. If provider
startup reports `load executor client certificate`, check that the
`provider.executorClientTLS` Secret is current, has client-auth EKU, and names
exactly `provider.executorClientTLS.uri`. If an executor Pod reports a mismatched
certificate or provider trust volume, replace the executor rather than editing
the Pod or its Secret. If an environment's `Ready` condition reports that
`status.serverCertificate` was pruned, the cluster still has an older
ExecutionEnvironment CRD: apply the CRD from the installed release as in
[Upgrade a compatible release](execution-provider-lifecycle.md#upgrade-a-compatible-release).
A connection
timeout also requires checking client ingress selectors and client-side egress.
For denied run acquisition or renewal, check current client template scope and
revision revocation; replaying an existing claim cannot bypass withdrawn policy.
Reference release and authorized administrative cleanup remain available under
their own safety checks.

### An environment is not ready because of its workspace volume

The executor Pod is ready only while `/workspace` accepts a new file within
30 seconds. The executor checks every 2 seconds and serves the result over
plaintext gRPC health on port 7444, which the kubelet's readiness probe calls.
A full volume stays ready so the agent can delete files; its writes fail with a
`workspace storage is full` tool error. The Pod also stays ready when the agent
removes write permission from `/workspace`, so the agent can restore it.

`mecak8s` waits at most one minute for each file operation. After that, the
tool call fails with `workspace storage did not respond in time; a write may
still have completed`. An operation blocked on storage can't be stopped and
may complete once storage recovers, so read the file before retrying a write.
Commands aren't bounded this way and can stay blocked on storage.

### Session creation refuses a capability request

A request the deployment can't honor fails with `FAILED_PRECONDITION` (HTTP
`412`) and names the reason. The causes an operator controls are `--no-shell`
in the `mecak8s` `extraArgs` and an agent definition that doesn't allow the
requested capability.

## Preserve workspace state during recovery

The provider retains one PVC per logical environment. Chart uninstall preserves
committed workspace data. Retirement requires no live references and a terminal
executor. On a `Retain` revision, session deletion and retirement keep the PVC
until an explicit storage-deletion operation succeeds.

The provider moves an environment to `FenceUnknown` when its executor
disappears, its workspace PVC is reported `Lost`, or a command's outcome is
unknown. It never provisions a replacement PVC. A missing executor requires
external operator fencing. The built-in recovery RPC
accepts only a still-observable Pod in `Succeeded` or `Failed` phase with every
container terminated and the exact PVC still present. If that proof is missing,
use your platform's external fencing runbook; there is no acknowledgement flag.

Follow
[execution-provider recovery](execution-provider-lifecycle.md#recover-a-fenced-environment)
when terminal proof is required.

After an executor container restart, the session reattaches once the server is
ready. A command that was running ends with an unknown outcome, which fences
the environment, and isn't retried. The executor writes files without `fsync`, so a node or storage failure
can lose a recent write, and a restart during a write can leave the file partly
written.

Run claims renew before expiry while the exact peer identity and current
client policy remain valid. Exact retained retries preserve the claim and
original expiry. Conflicting or expired replay cannot extend or resurrect the
claim. Withdrawn trust or an expired certificate refuses new calls and closes
calls in progress within `provider.policyRecheckInterval`.

## Next steps

- [Maintain execution-provider authority and state](/operating/mecak8s/execution-provider-lifecycle.md).
- [Configure session state](/operating/mecak8s/state-and-execution.md).
