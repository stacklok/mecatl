# Bring your own execution environment

Design for [#3050](https://github.com/stacklok/mecatl/issues/3050). Supersedes [#2109](https://github.com/stacklok/mecatl/issues/2109) for this concept and answers part of [#2091](https://github.com/stacklok/mecatl/issues/2091) point 3. Status: approved, not implemented.

Code references are on `origin/main` (`c8b29322575a`). Bare file names are under `internal/adapter/kubernetes/provider/`, `placement/provider.go` is under `internal/adapter/kubernetes/`, and other paths are from the repository root.

## Goal

- An operator picks the image agent commands run in: Python, Node, R, or any other interpreter.
- The agent runs it by plain name (`python`, `node`, `Rscript`).
- No rebuild against a Mecatl base image, and no rebuild when Mecatl is upgraded.
- Mecatl keeps what it owns: the executor binary, its protocol, its mTLS identity, and `/workspace`.

## Problem today

- **The environment image must contain the executor.** The provider runs `/mecatl-executor serve` from the container's own root filesystem (`executor_server.go:29`). Every environment is a downstream build `FROM mecatl-execution-workload@sha256:...` ([Build a downstream workload image](../../user-docs/operating/mecak8s/native-execution.md#build-a-downstream-workload-image)). `python:3.13-slim` can't be used as is, and every release forces a rebuild.
- **Commands get a fixed environment.** `commandEnv` (`internal/executor/supervisor/command_linux.go:26`) hardcodes `PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin`, and `runShell` uses it as the whole environment (`command_linux.go:54`). Interpreters in `/opt/conda/bin` or a `pyenv` shim directory aren't found. Image variables such as `JAVA_HOME`, `PYTHONPATH`, `CONDA_PREFIX` are dropped.
- **The helper gets no environment either.** `newCommandServer` passes `[]string{}` as the helper's environment (`cmd/mecatl-executor/serve.go:218-221`).

## Design

### Two images

| Image | Owner | How it reaches the Pod |
|---|---|---|
| Environment image (interpreters, tools, libraries) | Operator, per template | The container image |
| Executor image (`mecatl-executor` only) | Mecatl, pinned per provider install | Read-only [image volume](https://kubernetes.io/docs/reference/storage/volume-types/#image) at `/.mecatl` |

- The executor image reference lives in provider config and Helm values, digest-pinned to the release.
- It is not per template and not part of the template revision hash. Revisions hash only the template's execution definition (`CanonicalTemplateRevision`, `templates.go:172`; `templates.go:138`), so upgrading Mecatl doesn't create new revisions.
- The executor is static (`CGO_ENABLED=0`, `build/execution-workload/Dockerfile:9`), so it doesn't depend on the environment image's libc or distribution.

### Pod shape

```
 executor Pod
 ┌──────────────────────────────────────────────────────────────────────┐
 │ container "executor"   image: <operator's environment image>         │
 │ command: /.mecatl/mecatl-executor serve                              │
 │ env:     HOME=/workspace TMPDIR=/tmp USER=nonroot LOGNAME=nonroot    │
 │                                                                      │
 │ /                      environment image rootfs (ro)                 │
 │ ├── usr/local/bin/python      ◄── operator's interpreter             │
 │ ├── bin/sh                                                           │
 │ ├── etc/passwd                ◄── environment image's /etc           │
 │ ├── .mecatl/           image volume: executor image (ro)             │
 │ │   └── mecatl-executor   ◄── PID 1: serve -files -commands          │
 │ ├── workspace/         PVC, owned by Mecatl                          │
 │ ├── tmp/               emptyDir                                      │
 │ └── etc/mecatl-executor/{tls,provider}   Secret volumes (mTLS)       │
 └──────────────────────────────────────────────────────────────────────┘
```

Changes to the Pod built in `controller.go:470-538`:

- `containers[0].image` stays the template's image, now meaning "environment image".
- `volumes` gains `{name: mecatl, image: {reference: <executor image>}}`, mounted read-only at `/.mecatl`.
- `command` becomes `["/.mecatl/mecatl-executor", "serve"]`.
- Container `env` is set: `HOME=/workspace`, `TMPDIR=/tmp`, `USER=nonroot`, `LOGNAME=nonroot`.
- A label carries the provider's release version (see [Version guard](#version-guard)).

`validatePod` (`controller.go:612`) checks the new volume, mount, command and `env`. Today it requires exactly four volumes (`controller.go:646`) and doesn't look at `env` at all.

Unchanged: Pod and container security context, UID/GID 65532, read-only root, `/workspace`, `/tmp`, the mTLS Secret volumes, resources, scheduling.

### Executor image

- `FROM scratch` plus `/mecatl-executor`. Nothing else.
- No CA certificates: mTLS material comes from the mounted Secret volumes, not a system trust store.
- No `/etc/passwd`: processes see the environment image's `/etc`, and the executor doesn't use `os/user`.
- Multi-arch (`linux/amd64`, `linux/arm64`), signed and attested like the other execution images. Added as a new entry in the release image matrix next to `workload` (`.github/workflows/release.yml:1064`).
- `ENTRYPOINT`/`USER`/`ENV` are irrelevant: the image is only ever a volume.

### Command environment

- Mecatl never sets `PATH`. Commands inherit the container environment: the image's `ENV` plus what the kubelet injects. Service-link variables are acceptable; no `enableServiceLinks: false`.
- The provider sets the Mecatl-owned variables in the Pod spec `env`: `HOME=/workspace`, `TMPDIR=/tmp`, `USER=nonroot`, `LOGNAME=nonroot`. These override the image's `ENV`.
- `GOTMPDIR` is dropped.
- `commandEnv` is removed. `serve.go` passes `os.Environ()` to the helper instead of `[]string{}`, and the helper passes its environment to `/bin/sh`.
- Invariant, documented: the provider never puts credentials in container environment variables. They arrive as files, as today.

### Environment-image contract

What an operator's image needs, and nothing else:

- A POSIX `/bin/sh`, unless the template disables the Shell capability.
- Runs as UID/GID 65532 (forced by the Pod). Tools must be readable and executable by that user; tools under a private home such as `/root` won't work.
- Works on a read-only root filesystem. Only `/workspace` and `/tmp` are writable, so packages are installed at build time.
- `ENTRYPOINT` and `CMD` are ignored; the provider sets `command`.
- Anything the image has at `/.mecatl`, `/workspace`, `/tmp` or `/etc/mecatl-executor` is hidden by mounts.

Recommended, not required: an `/etc/passwd` entry for UID 65532.

```
nonroot:x:65532:65532::/workspace:/bin/sh
```

- Without it, only name lookups fail. On `python:3.13-slim` as 65532, `whoami` fails and Python `getpass.getuser()` raises unless `USER` is set.
- With `USER` set (the provider sets it), `getpass.getuser()` works. `whoami` still needs the passwd entry.

### Pull credentials

Documentation only; no new knobs.

- Default: node credentials (kubelet credential provider or node registry config).
- Otherwise: each template's existing `imagePullSecrets`. They also cover the image volume: Kubernetes builds image-volume pull credentials from node credentials, ServiceAccount pull secrets and Pod `imagePullSecrets`.
- So a template whose secret covers the executor registry too works with a private executor mirror, even if the environment image is public.
- No provider-level executor pull-secret knob.
- No ServiceAccount pull secrets: the upgrade contract requires the executor ServiceAccount to have none (`deploy/helm/mecatl-execution/templates/lifetime-check.yaml:176`).

## Why `noexec` doesn't block this

`noexec` is a mount flag. The kernel checks it before the file's `x` bit:

```
execve("/.mecatl/mecatl-executor")
        │
        ▼
 resolve path ──► mount: /.mecatl
        │
 mount has noexec? ── yes ──► EACCES (file mode never consulted)
        │ no
 file has x bit?   ── no ───► EACCES
        │ yes
        ▼
   binary runs
```

It could only ever apply to one mount here:

```
 /           environment image  → python, node, /bin/sh   rootfs, never noexec
 /.mecatl    executor image     → mecatl-executor        decided by the runtime
```

- Interpreters live in the container rootfs, which is never `noexec`.
- The image volume is mounted by the runtime. Kubernetes has no setting for it.
- containerd 2.3.4 mounts it `ro` without `noexec` (tested, see [Evidence](#evidence)). CRI-O's container-side mount has no `noexec` from 1.31 to main (source reading).
- KEP-4639 dropped its `noexec` recommendation ([kubernetes/enhancements#5354](https://github.com/kubernetes/enhancements/pull/5354)), and [kubernetes-sigs/cri-tools#2039](https://github.com/kubernetes-sigs/cri-tools/pull/2039) makes exec from image volumes a CRI conformance requirement. A runtime that differs is non-conformant. No further runtime checks are planned.

## Executor upgrades: lazy replacement

### Why it's needed

- Every reconcile compares the live Pod with the expected shape (`validatePod`, called at `controller.go:428`). Any difference sets `Ready=false` with reason `ExecutorUnavailable` (`controller.go:340`).
- `ReplaceExecutor` then refuses: admission needs `Ready=true` (`lifecycleAdmissionBlocked`, `admin_lifecycle.go:146`). The environment is stuck until recovered by hand.
- Releases have dodged this by also accepting the previous shape, as [#2995](https://github.com/stacklok/mecatl/pull/2995) did for the health server (`validExecutorServer`, `executor_server.go:99`).
- With the executor digest in the Pod spec, every release changes the shape. Accepting old shapes release after release doesn't scale. The provider must replace outdated executors itself.

### Today: administrator `ReplaceExecutor`

```
            ReplaceExecutor (administrator RPC)
            admitted only if: no run claim, fence Healthy, Ready
                 │
 ┌───────┐       ▼
 │ Ready │──► Quiescing ──► WaitingForTermination ──► RemovingPodFinalizer
 └───────┘                                                    │
     ▲                                                        ▼
     └──── new Pod ready ──── CreatingReplacement ◄── WaitingForPodDeletion
```

| Phase | What happens |
|---|---|
| `Quiescing` | `Ready=false`; delete the Pod with a UID precondition, 30s grace (`controller_lifecycle.go:64`) |
| `WaitingForTermination` | record a durable termination proof |
| `RemovingPodFinalizer` | release the Pod |
| `WaitingForPodDeletion` | delete the executor's server certificate |
| `CreatingReplacement` | create the Pod from the revision's profile; on ready, epoch+1 |

- Any identity mismatch (Pod UID, PVC UID, epoch) or a missing revision profile fences the environment (`FenceUnknown`). The PVC is never touched.
- During the phases, `AcquireRun` (`store_run.go:238`) and `ExecutorRoute` (`proxy.go:97`) answer `NotReady`. The client maps that to "placement unavailable" (`placement/provider.go:600`) and the turn fails.

### Today: a Pod whose shape no longer matches

```
 ┌───────┐  Pod shape differs     ┌─────────────────────┐
 │ Ready │ ─────────────────────► │ ExecutorUnavailable │ ──✗── ReplaceExecutor
 └───────┘  (upgrade or tamper)   └─────────────────────┘       (needs Ready)
```

### Proposed

Drift is split in two:

- **Outdated:** only provider-owned per-release fields differ: the executor image volume and its mount, the executor command, args, container `env`, and readiness probe. Today's Pods (no executor volume, `/mecatl-executor serve` from the image, no `env`) are outdated, so existing environments migrate automatically.
- **Anything else** (environment image, security context, other mounts, identity): `ExecutorUnavailable`, as today.

An outdated environment:

- keeps `Ready=true` and gets an `ExecutorOutdated` condition;
- keeps its old Pod running;
- gets no new run routed to it.

```
                                                any other drift
 ┌─────────┐  upgrade: only executor  ┌──────────┐ ─────────────► ExecutorUnavailable
 │ Current │ ───────────────────────► │ Outdated │
 └─────────┘     fields differ        └──────────┘
      ▲          (Ready stays true,        │  AcquireRun arrives,
      │           ExecutorOutdated)        │  or reconciler finds it idle
      │                                    ▼
      └──────── new Pod ready ──────── Replacing
                                   (same ReplaceExecutor phases,
                                    admitted by the provider)
```

- **Triggers**, whichever comes first:
  - `AcquireRun` on an outdated environment: the provider admits the replacement itself and answers `executor_replacing`.
  - The reconciler finds it idle (no run claim, fence `Healthy`). A concurrency cap stops it replacing every environment at once after an upgrade.
- **Admission:** the existing idle rule. Reuses the `ReplaceExecutor` phases unchanged; they never touch the PVC and any UID mismatch fences.
- **Operation ID:** derived from the old Pod UID, so it is deterministic across replicas and retries and distinct per replacement. (`reconcilerOperationID`, `controller_reclaim.go:15`, keys on the environment UID, which would repeat across replacements.)
- **Not replaced:** revoked, retired, retiring, or fenced environments.
- The administrator `ReplaceExecutor` RPC keeps working.
- Deadline and cap values are implementation details.

##### Waiting instead of failing

```
 mecak8s server             placement        provider               Kubernetes
    │ prompt, under the        │                │                       │
    │ session lock             │                │                       │
    │── AcquireRun ───────────►│───────────────►│ outdated, idle: admit │
    │◄─ ErrExecutorReplacing ──│◄─ executor_ ───│── delete old Pod ────►│
    │                          │   replacing    │                       │
    │ undo admission,          │                │                       │
    │ release the lock         │                │                       │
    │── AwaitExecutor ────────►│── Attach ─────►│                       │
    │                          │◄─ executor_ ───│── create new Pod ────►│
    │          ...             │   replacing    │                       │
    │                          │── Attach ─────►│◄──── new Pod ready ───│
    │◄─ ready ─────────────────│◄─ attached ────│ epoch+1               │
    │                          │                │                       │
    │ re-enter the prompt from │                │                       │
    │ the top, same inputs     │                │                       │
    │── AcquireRun ───────────►│───────────────►│                       │
    │◄─ run claim granted ─────│◄───────────────│                       │
```

- Only `executor_replacing` means "wait". Any other `NotReady` (provider unready, allocation conflict) fails fast, as before.
- `placement` makes a single `AcquireRun` or `Reattach` call and maps the code to `ErrExecutorReplacing`, which wraps `ErrPlacementUnavailable`.
- The server waits outside the session lock, so other calls on the session aren't blocked. It undoes the admission, polls `AwaitExecutor` (100ms to 2s backoff), then re-runs the entry: a prompt or schedule, `RetryFailedRun`, an ask or plan-ask answer, or resume. The wait ends after 3 minutes, on caller cancellation, or on drain.
- Calls that need the executor but don't start a run fail fast with `ErrExecutorReplacing`.
- The deadline must cover 30s termination grace, scheduling, volume reattach, and the first executor image pull on the node.

# Version guard

- The provider labels each executor Pod with its release version.
- A replica refuses to replace a Pod labelled with a newer version than its own. This blocks downgrades by stale replicas.
- The label is advisory: changing it can block or allow a replacement, but editing it needs Pod write access, which already allows deleting the Pod.
- Only releases compare: a build ID or Pod label that is a plain `vX.Y.Z`. Anything else skips the guard, including `dev` builds and the `git describe` IDs that Kind and Taskfile builds stamp (`v0.9.0-4-gabc1234` parses as a prerelease and sorts below `v0.9.0`). Released provider images are stamped with their tag.

### Mixed versions

- Rely on the existing upgrade procedure: scale providers to zero before upgrading ([Upgrade a compatible release](../../user-docs/operating/mecak8s/execution-provider-lifecycle.md#upgrade-a-compatible-release)). The docs say so explicitly for this change.
- The version label is the extra guard if an old replica survives anyway.

## Security

- **Commands can read the executor's TLS key**, exactly as today: same UID, Secret mounted `0440` to group 65532 (`executor_tls.go:313`). Accepted as low risk: the key is self-signed, valid for one environment, and pinned by fingerprint in the provider.
- **The operator picks the binaries that run next to the executor.** That's the point. The executor itself comes only from the provider-pinned image volume, and the environment image can't replace it.
- **The executor image is visible under `/.mecatl`.** With a `scratch` image that's one file.
- **No secrets in container `env`.** Commands now inherit it, so this becomes a documented invariant.

## Not doing

- Kubernetes version check: no chart `kubeVersion`, no startup check, no documented minimum. We expect to require 1.37 soon. Without image-volume support, Pod creation or validation fails closed anyway.
- [Wire API compatibility assessment](../architecture/api-surface.md#wire-api-compatibility). The provider RPCs are unchanged, but `executor_replacing` is a new error code: an older `mecak8s` decodes it as a non-retryable internal error and fails the turn, as it already did for `NotReady`.
- ADR.
- CRI-O node verification: CRI-O support rests on source reading and CRI conformance (see [Why `noexec` doesn't block this](#why-noexec-doesnt-block-this)), not a run on a real node.
- Sidecar running the executor: it can't start processes in another container's rootfs.
- Init container copying the binary into an `emptyDir`.
- A per-template executor image.
- Provider-level executor pull secrets or ServiceAccount pull secrets.

## Migration and cleanup

- Existing environments are outdated after the upgrade and are replaced lazily (see above). Workspaces are kept.
- `mecatl-execution-workload` stays for one release as a ready-made environment image, then is removed.
- [`native-execution.md`](../../user-docs/operating/mecak8s/native-execution.md): "Build a downstream workload image" becomes the environment-image contract; the "Foreground commands" row changes to environment inheritance; "Prepare registry access" covers the image volume.
- [`execution-provider-lifecycle.md`](../../user-docs/operating/mecak8s/execution-provider-lifecycle.md): describe `ExecutorOutdated` and lazy replacement, and restate the scale-to-zero requirement.

## Evidence

Kind v1.35.8, containerd 2.3.4, runc:

- A busybox Pod mounted the executor image at `/.mecatl`. `/proc/mounts` showed `ro,relatime` with no `noexec`, and the executor ran from it.
- A Pod with `python:3.13-slim` as its image and the executor image as an image volume, running `serve` with mTLS under the provider's security context:
  - wrote a script through the Files RPC;
  - ran `python` on it through the Commands RPC (UID 65532, cwd `/workspace`), exit 0.
- On the same image as 65532 without a passwd entry: `whoami` fails; `getpass.getuser()` raises without `USER` and works with it.

CRI-O: source reading only (container-side overlay has no `noexec`, 1.31 to main).

## References

- [#3050](https://github.com/stacklok/mecatl/issues/3050): this proposal
- [#2109](https://github.com/stacklok/mecatl/issues/2109): execution templates
- [#2091](https://github.com/stacklok/mecatl/issues/2091): Projects
- [#2995](https://github.com/stacklok/mecatl/pull/2995): accepting the previous executor Pod shape for the health server
- [KEP-4639: OCI volume source](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/4639-oci-volume-source)
- [kubernetes/enhancements#5354](https://github.com/kubernetes/enhancements/pull/5354): drops the `noexec` recommendation
- [kubernetes-sigs/cri-tools#2039](https://github.com/kubernetes-sigs/cri-tools/pull/2039): exec from image volumes in CRI conformance
- [Kubernetes image volumes](https://kubernetes.io/docs/reference/storage/volume-types/#image)
