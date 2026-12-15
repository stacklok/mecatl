#!/bin/sh
set -eu

# Re-exec once with a deliberately small environment. In particular, no
# provider/API credential or ambient kube context can reach any subprocess.
if [ "${MECATL_EXECUTION_QUAL_CLEAN_ENV:-}" != 1 ]; then
  exec env -i \
    HOME="$HOME" USER="${USER:-user}" PATH="$PATH" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" \
    DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" CONTAINER_HOST="${CONTAINER_HOST:-}" DOCKER_HOST="${DOCKER_HOST:-}" \
    CONTAINER_ENGINE="${CONTAINER_ENGINE:-}" MECATL_EXECUTION_QUAL_CI="${MECATL_EXECUTION_QUAL_CI:-}" MECATL_EXECUTION_QUAL_PROFILE="${MECATL_EXECUTION_QUAL_PROFILE:-}" \
    TOOLBOX_PATH="${TOOLBOX_PATH:-}" MECATL_EXECUTION_DEV_TOOLBOX="${MECATL_EXECUTION_DEV_TOOLBOX:-}" MECATL_EXECUTION_K8S_TOOLBOX="${MECATL_EXECUTION_K8S_TOOLBOX:-}" \
    MECATL_EXECUTION_QUAL_OUTPUT="${MECATL_EXECUTION_QUAL_OUTPUT:-}" MECATL_EXECUTION_QUAL_RESUME_STATE="${MECATL_EXECUTION_QUAL_RESUME_STATE:-}" \
    MECATL_EXECUTION_QUAL_NATURAL_EXPIRY="${MECATL_EXECUTION_QUAL_NATURAL_EXPIRY-0}" MECATL_EXECUTION_QUAL_HANDOFF="${MECATL_EXECUTION_QUAL_HANDOFF-0}" \
    GITHUB_ACTIONS="${GITHUB_ACTIONS:-}" GITHUB_RUN_ID="${GITHUB_RUN_ID:-}" GITHUB_RUN_ATTEMPT="${GITHUB_RUN_ATTEMPT:-}" GITHUB_SHA="${GITHUB_SHA:-}" GITHUB_OUTPUT="${GITHUB_OUTPUT:-}" \
    MECATL_EXECUTION_HANDOFF_SHA="${MECATL_EXECUTION_HANDOFF_SHA:-}" TMPDIR="${TMPDIR:-}" MECATL_EXECUTION_QUAL_SHARD="${MECATL_EXECUTION_QUAL_SHARD:-}" \
    MECATL_EXECUTION_QUAL_CLEAN_ENV=1 "$0" "$@"
fi

[ "$#" -eq 0 ] || { echo "usage: $0" >&2; exit 2; }
natural_expiry=${MECATL_EXECUTION_QUAL_NATURAL_EXPIRY-0}
case "$natural_expiry" in 0|1) ;; *) echo "MECATL_EXECUTION_QUAL_NATURAL_EXPIRY must be 0 or 1" >&2; exit 2 ;; esac
if [ "$natural_expiry" = 1 ] && [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" != production ]; then
  echo "natural expiry qualification requires the production profile" >&2
  exit 2
fi
case "${MECATL_EXECUTION_DEV_TOOLBOX:-}" in ''|dev) ;; *) echo "MECATL_EXECUTION_DEV_TOOLBOX must be empty or dev" >&2; exit 2 ;; esac
case "${MECATL_EXECUTION_K8S_TOOLBOX:-}" in ''|sre) ;; *) echo "MECATL_EXECUTION_K8S_TOOLBOX must be empty or sre" >&2; exit 2 ;; esac
runtime=${CONTAINER_ENGINE:-docker}
case "$runtime" in docker|podman) command -v "$runtime" >/dev/null 2>&1 ;; *) echo "CONTAINER_ENGINE must be docker or podman" >&2; exit 2 ;; esac
command -v timeout >/dev/null 2>&1 || { echo "GNU timeout is required on PATH (coreutils or uutils)" >&2; exit 2; }
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd -P)
cd "$root"
handoff=${MECATL_EXECUTION_QUAL_HANDOFF-0}
case "$handoff" in 0|1) ;; *) echo "MECATL_EXECUTION_QUAL_HANDOFF must be 0 or 1" >&2; exit 2 ;; esac
if [ "$handoff" = 1 ]; then
  [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" = production ] &&
  [ "${MECATL_EXECUTION_QUAL_CI:-}" = 0 ] && [ -z "${MECATL_EXECUTION_QUAL_RESUME_STATE:-}" ] &&
  [ -n "${GITHUB_OUTPUT:-}" ] && [ "${MECATL_EXECUTION_QUAL_OUTPUT:-}" = "$GITHUB_OUTPUT" ] || { echo "handoff requires fresh retained production CI state and GitHub output" >&2; exit 2; }
  . "$root/deploy/mecatl-execution-kind/handoff.sh"
  handoff_ci_identity || { echo "handoff requires the exact reviewed same-run checkout" >&2; exit 2; }
fi
# A CI shard runs only its rows of shards.txt plus every unlisted test, on its
# own cluster. Empty runs the complete serial suite.
shard=${MECATL_EXECUTION_QUAL_SHARD:-}
inflight_renewal=1
third_party_image=1
if [ -n "$shard" ]; then
  [ "$handoff" = 0 ] || { echo "handoff requires the complete unsharded suite" >&2; exit 2; }
  shards="$root/deploy/mecatl-execution-kind/shards.txt"
  case "$shard" in none|*[!0-9]*) echo "MECATL_EXECUTION_QUAL_SHARD must name a shard in shards.txt" >&2; exit 2 ;; esac
  shard_owns() { awk -v s="$shard" -v t="$1" '!/^#/ && $1 == s && (t == "" || $2 == t) {found = 1} END {exit !found}' "$shards"; }
  shard_owns "" || { echo "MECATL_EXECUTION_QUAL_SHARD must name a shard in shards.txt" >&2; exit 2; }
  shard_owns TestKindExecutionAutomaticCertificateRenewal || natural_expiry=0
  shard_owns TestKindExecutionInFlightAutomaticRenewal || inflight_renewal=0
  shard_owns TestKindExecutionThirdPartyEnvironmentImage || third_party_image=0
fi
run_id=$(date -u +%Y%m%d%H%M%S)-$$
cluster="mecatl-execution-qual-$run_id"
context="kind-$cluster"
state="$root/.scratch/k8s-execution/$run_id"
resume=${MECATL_EXECUTION_QUAL_RESUME_STATE:-}
if [ -n "$resume" ]; then
  case "$resume" in "$root"/.scratch/k8s-execution/*) ;; *) echo "resume state outside owned fixture" >&2; exit 1 ;; esac
  [ -f "$resume/ownership" ] && [ ! -L "$resume/ownership" ] && [ -f "$resume/kubeconfig" ] || { echo "resume fixture ownership unavailable" >&2; exit 1; }
  state=$(CDPATH= cd -- "$resume" && pwd -P)
  case "$state" in "$root"/.scratch/k8s-execution/*) ;; *) echo "resolved resume state outside owned fixture" >&2; exit 1 ;; esac
  cluster=$(awk -F= '$1=="cluster" {print $2}' "$state/ownership")
  case "$cluster" in mecatl-execution-qual-*) ;; *) echo "resume fixture cluster mismatch" >&2; exit 1 ;; esac
  [ "$(awk -F= '$1=="runtime" {print $2}' "$state/ownership")" = "$runtime" ] &&
  [ "$(awk -F= '$1=="profile" {print $2}' "$state/ownership")" = "${MECATL_EXECUTION_QUAL_PROFILE:-development}" ] &&
  [ "$(awk -F= '$1=="kubeconfig" {print $2}' "$state/ownership")" = "$state/kubeconfig" ] &&
  [ "$(awk -F= '$1=="context" {print $2}' "$state/ownership")" = "kind-$cluster" ] || { echo "resume fixture record mismatch" >&2; exit 1; }
  [ "$("$runtime" inspect "${cluster}-control-plane" --format '{{index .Config.Labels "io.x-k8s.kind.cluster"}}')" = "$cluster" ] || { echo "resume fixture container mismatch" >&2; exit 1; }
  context="kind-$cluster"
fi
kubeconfig="$state/kubeconfig"
if [ -z "$resume" ]; then
  mkdir -p "$root/.scratch/k8s-execution"
  umask 077
  mkdir "$state"
  mkdir "$state/pki" "$state/images"
  printf 'cluster=%s\ncontext=%s\nkubeconfig=%s\nnamespace=execution-qualification\nowner=%s\nruntime=%s\nprofile=%s\ncreated_at=%s\n' \
    "$cluster" "$context" "$kubeconfig" "${USER:-user}" "$runtime" "${MECATL_EXECUTION_QUAL_PROFILE:-development}" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$state/ownership"
fi

# Refuse collisions; never delete or reuse any cluster.
if [ "$runtime" = podman ]; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
else
  unset KIND_EXPERIMENTAL_PROVIDER
fi
clusters=$(kind get clusters) || { echo "qualification cluster discovery failed" >&2; exit 1; }
if [ -z "$resume" ] && printf '%s\n' "$clusters" | grep -Fx "$cluster" >/dev/null; then
  echo "qualification cluster already exists: $cluster" >&2
  exit 1
fi
# Publish the exact owned identity before creation can partially fail. Downstream
# CI steps consume these outputs, never the mutable local convenience pointer.
if [ -n "${MECATL_EXECUTION_QUAL_OUTPUT:-}" ]; then
  printf 'state=%s\ncluster=%s\n' "$state" "$cluster" >>"$MECATL_EXECUTION_QUAL_OUTPUT"
fi
printf '%s\n' "$state" >"$root/.scratch/k8s-execution/current"

test_build_pid=
cleanup_test_build() {
  if [ -n "$test_build_pid" ]; then
    kill "$test_build_pid" 2>/dev/null || :
    wait "$test_build_pid" || :
  fi
}
if [ "${MECATL_EXECUTION_QUAL_CI:-}" = 1 ]; then
  cleanup_cluster() {
    status=$?
    cleanup_test_build
    artifact="$state/production-failure-artifact.txt"
    if [ "$status" -ne 0 ]; then
      set -- sh "$root/deploy/mecatl-execution-kind/collect-failure.sh" "$kubeconfig" "$context" "$artifact"
      if [ -n "${MECATL_EXECUTION_K8S_TOOLBOX:-}" ]; then
        set -- toolbox run -c "$MECATL_EXECUTION_K8S_TOOLBOX" "$@"
      fi
      timeout --kill-after=5s 80s "$@" || printf 'qualification_diagnostics_incomplete\n' >&2
    fi
    kind delete cluster --name "$cluster"
    return "$status"
  }
  trap cleanup_cluster EXIT
else
  trap cleanup_test_build EXIT
fi
export KUBECONFIG="$kubeconfig"
printf '{}\n' >"$state/registry-auth.json"
chmod 600 "$state/registry-auth.json"
export REGISTRY_AUTH_FILE="$state/registry-auth.json"
phase_start=$(date +%s)
phase_done() {
  now=$(date +%s)
  printf 'qualification phase=%s elapsed=%ss\n' "$1" "$((now - phase_start))"
  phase_start=$now
}

kind_config="$state/kind.yaml"
production_kind=0
[ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" != production ] || production_kind=1
{
  printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\n'
  if [ "$production_kind" = 1 ]; then
    cat <<'EOF'
networking:
  disableDefaultCNI: true
  podSubnet: 192.168.0.0/16
  serviceSubnet: 10.96.0.0/12
EOF
  fi
  printf 'nodes:\n- role: control-plane\n  kubeadmConfigPatches:\n'
  if [ "$production_kind" = 1 ]; then
    cat <<'EOF'
  - |
    apiVersion: kubelet.config.k8s.io/v1beta1
    kind: KubeletConfiguration
    syncFrequency: 5s
EOF
  fi
  # Every profile waits on ResourceQuota status, which the default 5m resync outlasts.
  cat <<'EOF'
  - |
    # Kind's kubeadm patch matcher uses v1beta3 for the pinned node image.
    apiVersion: kubeadm.k8s.io/v1beta3
    kind: ClusterConfiguration
    controllerManager:
      extraArgs:
        resource-quota-sync-period: "10s"
EOF
} >"$kind_config"
node_image=docker.io/kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
if [ -z "$resume" ]; then
  retained=$(printf '%s\n' "$clusters" | grep -c '^mecatl-execution-qual-' || :)
  [ "$retained" -lt 2 ] || echo "warning: $retained retained qualification clusters share this host's disk" >&2
  # Workspace PVCs live on the node's disk, which is the container runtime's.
  df_out=$("$runtime" run --rm --entrypoint df "$node_image" -Pk /) || { echo "could not probe the container runtime disk with $node_image" >&2; exit 1; }
  free_kib=$(printf '%s\n' "$df_out" | awk 'NR==2 {print $4}')
  [ "${free_kib:-0}" -ge 15728640 ] || { echo "container runtime disk has under 15 GiB free" >&2; exit 1; }
  kind create cluster --name "$cluster" --image "$node_image" --config "$kind_config" --kubeconfig "$kubeconfig"
fi
phase_done cluster

dev() {
  if [ -n "$MECATL_EXECUTION_DEV_TOOLBOX" ]; then
    (cd "$root" && toolbox run -c "$MECATL_EXECUTION_DEV_TOOLBOX" "$@")
  else
    (cd "$root" && "$@")
  fi
}
kube() {
  if [ -n "$MECATL_EXECUTION_K8S_TOOLBOX" ]; then
    toolbox run -c "$MECATL_EXECUTION_K8S_TOOLBOX" kubectl --kubeconfig "$kubeconfig" --context "$context" "$@"
  else
    kubectl --kubeconfig "$kubeconfig" --context "$context" "$@"
  fi
}
helm_kube() {
  if [ -n "$MECATL_EXECUTION_K8S_TOOLBOX" ]; then
    toolbox run -c "$MECATL_EXECUTION_K8S_TOOLBOX" helm --kubeconfig "$kubeconfig" --kube-context "$context" "$@"
  else
    helm --kubeconfig "$kubeconfig" --kube-context "$context" "$@"
  fi
}

if [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" = production ]; then
  sh "$root/deploy/mecatl-execution-kind/install-cmctl.sh" "$state"
  cni_manifest="$state/calico-v3.32.2.yaml"
  curl --fail --location --proto '=https' --tlsv1.2 \
    https://raw.githubusercontent.com/projectcalico/calico/v3.32.2/manifests/calico.yaml \
    --output "$cni_manifest"
  printf '%s  %s\n' a8c828a06a87c629a282ebbc424895b77f3a030251993e41ea400a743675bb02 "$cni_manifest" | sha256sum -c -
  sed \
    -e 's|quay.io/calico/cni:v3.32.2|quay.io/calico/cni@sha256:0ef740bc587f25565905adf1d1f61a7faff0d571c449c6bdd789feed743d3ef7|g' \
    -e 's|quay.io/calico/kube-controllers:v3.32.2|quay.io/calico/kube-controllers@sha256:7870b67ebb13fabc3005252b44fe6e78b21635649bd3072b80afa1684b6565d0|g' \
    -e 's|quay.io/calico/node:v3.32.2|quay.io/calico/node@sha256:99b03fe91e8bfbcb153ae65ef4b701b24ce541ffdd74ff314eb041096008f7fd|g' \
    "$cni_manifest" >"$state/calico-pinned.yaml"
  kube apply -f "$state/calico-pinned.yaml"
  kube -n kube-system rollout status daemonset/calico-node --timeout=5m
  kube -n kube-system rollout status deployment/calico-kube-controllers --timeout=5m
  kube wait --for=condition=Ready node --all --timeout=3m
fi
phase_done network
image_step_start=$(date +%s)
image_step_done() {
  now=$(date +%s)
  printf 'qualification image_step=%s elapsed=%ss\n' "$1" "$((now - image_step_start))"
  image_step_start=$now
}

# Synthetic keys are generated by the fixture only and never printed. Resume
# keeps the original PKI so mounted trust and running identities cannot drift.
if [ ! -s "$state/pki/ca.crt" ]; then
  dev go run -tags kind_execution_e2e ./e2e/k8s_execution/fixture/pki "$state/pki"
fi
image_step_done pki

# Build the three static Go images in the development toolbox. ko emits a
# content tag; after loading, the fixture resolves the node's actual manifest
# digest and creates a matching digest alias for Kubernetes.
ko_platform=linux/$(kube get node -o jsonpath='{.items[0].status.nodeInfo.architecture}')
build_ko() {
  package=$1 repo=$2 version=${3:-}
  dev env VERSION="$version" KO_DEFAULTPLATFORMS="$ko_platform" KO_DOCKER_REPO="$repo" \
    ko build --local --bare "$package" | tail -n 1
}
# The provider labels executor Pods with its version.
provider_version=$(git -C "$root" describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null ||
  printf %s dev)
provider_tag=$(build_ko ./cmd/mecatl-execution-provider ko.local/mecatl-execution-provider \
  "$provider_version")
image_step_done provider_build
# The Helm lifetime test upgrades to a newer release with a different executor.
upgrade_version=v99.0.0
upgrade_provider_tag=$(build_ko ./cmd/mecatl-execution-provider \
  ko.local/mecatl-execution-provider "$upgrade_version")
image_step_done upgrade_provider_build
agent_tag=$(build_ko ./cmd/mecak8s ko.local/mecak8s)
image_step_done agent_build
oidc_tag=$(dev env GOFLAGS=-tags=kind_execution_e2e KO_DEFAULTPLATFORMS="$ko_platform" KO_DOCKER_REPO=ko.local/mecatl-oidc-fixture ko build --local --bare ./e2e/k8s_execution/fixture/oidcissuer | tail -n 1)
image_step_done oidc_build
netprobe_tag=$(dev env GOFLAGS=-tags=kind_execution_e2e KO_DEFAULTPLATFORMS="$ko_platform" KO_DOCKER_REPO=ko.local/mecatl-netprobe-fixture ko build --local --bare ./e2e/k8s_execution/fixture/netprobe | tail -n 1)
image_step_done netprobe_build

# Compile the test binary while the remaining images are built and loaded and
# the fixture is deployed. It is run only after the owned cluster is ready; no
# test starts in the background. Host-side compiles use ko's CGO_ENABLED=0
# -trimpath configuration so they reuse the packages ko just compiled.
test_build_start=$(date +%s)
(
  compile_child=
  trap 'kill "$compile_child" 2>/dev/null || :; wait "$compile_child" 2>/dev/null || :; exit 143' TERM
  set -- env -i HOME="$HOME" PATH="$PATH" CGO_ENABLED=0 timeout --kill-after=5s 8m \
    go test -c -trimpath -tags kind_execution_e2e -o "$state/qualification.test" ./e2e/k8s_execution
  if [ -n "$MECATL_EXECUTION_DEV_TOOLBOX" ]; then
    (cd "$root" && exec toolbox run -c "$MECATL_EXECUTION_DEV_TOOLBOX" "$@") &
  else
    (cd "$root" && exec "$@") &
  fi
  compile_child=$!
  wait "$compile_child"
  compile_child=
  trap - TERM
  printf 'qualification test_build=compiled elapsed=%ss\n' "$(( $(date +%s) - test_build_start))"
) &
test_build_pid=$!

# Resolve the public Go base from the local OCI store, then feed its observed
# digest to the production workload recipe without weakening its pin check.
if [ "$runtime" = podman ]; then
  podman image exists docker.io/library/golang:1.27.3 || podman pull docker.io/library/golang:1.27.3 >/dev/null
  go_digest=$(podman image inspect docker.io/library/golang:1.27.3 --format '{{.Digest}}')
else
  docker image inspect docker.io/library/golang:1.27.3 >/dev/null 2>&1 || docker pull docker.io/library/golang:1.27.3 >/dev/null
  go_ref=$(docker image inspect docker.io/library/golang:1.27.3 --format '{{index .RepoDigests 0}}')
  go_digest=${go_ref#*@}
fi
go_image="docker.io/library/golang@${go_digest}"
image_step_done base_image
workload_tag="localhost/mecatl-execution-workload:e2e"
"$runtime" build --build-arg GO_IMAGE="$go_image" -f "$root/build/execution-workload/Dockerfile" -t "$workload_tag" "$root" >/dev/null
image_step_done workload_build
executor_tag="localhost/mecatl-executor:e2e"
"$runtime" build --build-arg GO_IMAGE="$go_image" -f "$root/build/execution-executor/Dockerfile" \
  -t "$executor_tag" "$root" >/dev/null
image_step_done executor_build
upgrade_executor_tag="localhost/mecatl-executor:e2e-upgrade"
"$runtime" build --build-arg GO_IMAGE="$go_image" --label dev.mecatl.qualification=upgrade \
  -f "$root/build/execution-executor/Dockerfile" -t "$upgrade_executor_tag" "$root" >/dev/null
image_step_done upgrade_executor_build
# A third-party environment image, used unmodified (python:3.13-slim). Shards
# that skip it render the python recipe with the go recipe's image.
python_tag=
python_path=
if [ "$third_party_image" = 1 ]; then
  python_digest=sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7
  python_source="docker.io/library/python@$python_digest"
  python_tag="localhost/mecatl-execution-python:e2e"
  "$runtime" image inspect "$python_source" >/dev/null 2>&1 ||
    "$runtime" pull "$python_source" >/dev/null
  "$runtime" tag "$python_source" "$python_tag"
  python_path=$("$runtime" image inspect --format '{{range .Config.Env}}{{println .}}{{end}}' \
    "$python_tag" | sed -n 's/^PATH=//p')
  [ -n "$python_path" ] || { echo "python image declares no PATH" >&2; exit 1; }
  image_step_done python_pull
fi
# Give BuildKit a resolvable, run-unique local name; verify it still names the
# exact built image before using it as FROM (a raw config ID is not a FROM ref).
executor_base="localhost/mecatl-execution-base:qual-$run_id"
base_id=$("$runtime" image inspect "$workload_tag" --format '{{.Id}}')
printf '%s\n' "$base_id" | grep -Eq '^(sha256:)?[0-9a-f]{64}$' || { echo "executor base image ID unavailable" >&2; exit 1; }
"$runtime" tag "$workload_tag" "$executor_base"
[ "$("$runtime" image inspect "$executor_base" --format '{{.Id}}')" = "$base_id" ] || { echo "executor base image identity changed" >&2; exit 1; }
derivative_tag="localhost/mecatl-execution-operator-utility:e2e"
if [ "$runtime" = podman ]; then
  pull_policy=--pull=never
else
  pull_policy=--pull=false
fi
"$runtime" build "$pull_policy" --build-arg EXECUTOR_BASE="$executor_base" -f "$root/deploy/mecatl-execution-kind/fixture/derivative/Dockerfile" -t "$derivative_tag" "$root/deploy/mecatl-execution-kind/fixture/derivative" >/dev/null
image_step_done derivative_build
incompatible_tag="localhost/mecatl-execution-incompatible:e2e"
"$runtime" build "$pull_policy" --target incompatible --build-arg EXECUTOR_BASE="$executor_base" -f "$root/deploy/mecatl-execution-kind/fixture/derivative/Dockerfile" -t "$incompatible_tag" "$root/deploy/mecatl-execution-kind/fixture/derivative" >/dev/null
image_step_done incompatible_derivative_build

load_index=0
for item in "$provider_tag" "$agent_tag" "$oidc_tag" "$netprobe_tag" "$executor_tag" \
  "$upgrade_provider_tag" "$upgrade_executor_tag" ${python_tag:+"$python_tag"}; do
  archive="$state/images/$(printf '%s' "$item" | sha256sum | cut -c1-16).tar"
  "$runtime" save "$item" -o "$archive" >/dev/null
  kind load image-archive "$archive" --name "$cluster"
  load_index=$((load_index + 1))
  image_step_done "archive_load_$load_index"
done
# The workload and both derivatives share the Go base layers. One archive
# carries and imports those layers once instead of three times.
multi_archive=
[ "$runtime" = docker ] || multi_archive=--multi-image-archive
archive="$state/images/$(printf '%s\n' "$workload_tag" "$derivative_tag" "$incompatible_tag" | sha256sum | cut -c1-16).tar"
"$runtime" save ${multi_archive:+"$multi_archive"} "$workload_tag" "$derivative_tag" "$incompatible_tag" -o "$archive" >/dev/null
kind load image-archive "$archive" --name "$cluster"
image_step_done archive_load_workload_family
. "$root/deploy/mecatl-execution-kind/images.sh"
provider_image=$(pin_loaded "$provider_tag")
agent_image=$(pin_loaded "$agent_tag")
oidc_image=$(pin_loaded "$oidc_tag")
netprobe_image=$(pin_loaded "$netprobe_tag")
workload_image=$(pin_loaded "$workload_tag")
derivative_image=$(pin_loaded "$derivative_tag")
incompatible_image=$(pin_loaded "$incompatible_tag")
executor_image=$(pin_loaded "$executor_tag")
upgrade_provider_image=$(pin_loaded "$upgrade_provider_tag")
upgrade_executor_image=$(pin_loaded "$upgrade_executor_tag")
python_image=
if [ -n "$python_tag" ]; then
  python_image=$(pin_loaded "$python_tag")
fi
printf '%s\n' "provider=$provider_image" "agent=$agent_image" "oidc=$oidc_image" \
  "netprobe=$netprobe_image" "workload=$workload_image" "derivative=$derivative_image" \
  "incompatible=$incompatible_image" "executor=$executor_image" "python=$python_image" \
  "go_base=$go_image" >"$state/images/proof"
printf '%s\n' "provider=$upgrade_provider_image" "executor=$upgrade_executor_image" \
  "version=$upgrade_version" >"$state/images/upgrade"
if [ -n "$python_path" ]; then
  printf 'path=%s\n' "$python_path" >"$state/images/python"
fi
image_step_done pin_loaded
phase_done images

kube create namespace execution-qualification --dry-run=client -o yaml | kube apply -f -
kube label namespace execution-qualification pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/audit=restricted pod-security.kubernetes.io/warn=restricted --overwrite

# Kind v0.33 installs its pinned local-path provisioner and default "standard"
# StorageClass as part of cluster creation. The fixture RuntimeClass names Kind's
# existing runc handler so provider startup can exercise the production preflight.
kube apply -f "$root/deploy/mecatl-execution-kind/runtimeclass.yaml"

if [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" = production ]; then
  cat >"$state/network-fixtures.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: network-fixture
  namespace: execution-qualification
  labels: {app: network-fixture}
spec:
  automountServiceAccountToken: false
  restartPolicy: Always
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: fixture
    image: $netprobe_image
    imagePullPolicy: IfNotPresent
    args: ["-listen=:8080"]
    securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
    resources: {requests: {cpu: 5m, memory: 8Mi}, limits: {cpu: 100m, memory: 32Mi}}
---
apiVersion: v1
kind: Pod
metadata:
  name: network-intruder
  namespace: execution-qualification
  labels: {app: network-intruder}
spec:
  automountServiceAccountToken: false
  restartPolicy: Always
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: probe
    image: $netprobe_image
    imagePullPolicy: IfNotPresent
    command: ["/ko-app/netprobe"]
    args: ["-listen=:8080"]
    securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
    resources: {requests: {cpu: 5m, memory: 8Mi}, limits: {cpu: 100m, memory: 32Mi}}
EOF
  kube apply -f "$state/network-fixtures.yaml"
  kube -n execution-qualification wait --for=condition=Ready pod/network-fixture pod/network-intruder --timeout=2m
fi

# Compile against the current CRD only. Older stored objects must be refused
# without deleting any of their Pods or PVCs.

# The issuer is scoped to this qualification namespace; no cluster-wide
# certificate controller is part of the production execution chart.
helm_kube upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager \
  --version=v1.17.2 --namespace=cert-manager --create-namespace \
  --set crds.enabled=true --wait --timeout=4m
kube -n execution-qualification create secret tls execution-fixture-ca \
  --cert="$state/pki/ca.crt" --key="$state/pki/ca.key" --dry-run=client -o yaml | kube apply -f -
kube apply -f "$root/deploy/mecatl-execution-kind/fixture-tls.yaml"
kube -n execution-qualification wait --for=condition=Ready \
  certificate/execution-provider-tls certificate/execution-client-tls \
  certificate/execution-intruder-tls certificate/execution-operations-tls \
  certificate/execution-wrong-scope-tls certificate/execution-executor-client-tls --timeout=3m
# Host-side test clients need the actual initially issued leaf identities; this
# snapshot is not used as a Kubernetes workload Secret or a renewal mechanism.
for name in provider:execution-security intruder:execution-intruder-tls mecak8s:execution-client-tls operations:execution-operations-tls wrong-scope:execution-wrong-scope-tls; do
  label=${name%%:*} secret=${name#*:}
  kube -n execution-qualification get secret "$secret" -o 'jsonpath={.data.tls\.crt}' | base64 -d >"$state/pki/$label.crt"
  kube -n execution-qualification get secret "$secret" -o 'jsonpath={.data.tls\.key}' | base64 -d >"$state/pki/$label.key"
done
kube -n execution-qualification create secret generic execution-trust \
  --from-file=clients.pem="$state/pki/ca.crt" --dry-run=client -o yaml | kube apply -f -
kube -n execution-qualification create secret generic execution-executor-ca \
  --from-file=ca.crt="$state/pki/ca.crt" --dry-run=client -o yaml | kube apply -f -
# cert-manager's client Secret includes ca.crt from this same issuer. The OIDC
# issuer is separately signed by the task-owned CA, so it remains trusted.

kube -n execution-qualification create secret generic oidc-fixture-identity \
  --from-file=tls.crt="$state/pki/oidc.crt" --from-file=tls.key="$state/pki/oidc.key" --from-file=jwt-key.pem="$state/pki/oidc-jwt-key.pem" --dry-run=client -o yaml | kube apply -f -

sed "s|OIDC_IMAGE|$oidc_image|g" "$root/deploy/mecatl-execution-kind/oidc.yaml" | kube apply -f -
kube -n execution-qualification rollout restart deployment/oidc-issuer
kube -n execution-qualification rollout status deployment/oidc-issuer --timeout=180s

runtime_values="$state/network-runtime-values.yaml"
# Kindnet enforces NetworkPolicy in both profiles, including API service DNAT.
valid_ipv4() {
  printf '%s\n' "$1" | awk -F. 'NR != 1 || NF != 4 {exit 1} {for (i = 1; i <= NF; i++) if ($i !~ /^[0-9]+$/ || length($i) > 3 || $i > 255) exit 1}'
}
api_service=$(kube -n default get service kubernetes -o jsonpath='{.spec.clusterIP}')
api_endpoint=$(kube -n default get endpoints kubernetes -o jsonpath='{.subsets[0].addresses[0].ip}')
api_endpoint_port=$(kube -n default get endpoints kubernetes -o jsonpath='{.subsets[0].ports[0].port}')
for address in "$api_service" "$api_endpoint"; do
  valid_ipv4 "$address" || { echo "invalid discovered IPv4 network-policy endpoint" >&2; exit 1; }
done
case "$api_endpoint_port" in
  ''|*[!0-9]*) echo "invalid discovered network-policy port" >&2; exit 1 ;;
esac
[ "$api_endpoint_port" -ge 1 ] && [ "$api_endpoint_port" -le 65535 ] || { echo "invalid discovered network-policy port" >&2; exit 1; }
cat >"$runtime_values" <<EOF
provider:
  replicas: 2
  apiServerCIDRs:
    - $api_service/32
    - $api_endpoint/32
  dnsCIDRs:
    - 10.96.0.10/32
networkPolicy:
  apiServerPorts:
    - 443
    - $api_endpoint_port
EOF
if [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" = production ]; then
  fixture_endpoint=$(kube -n execution-qualification get pod network-fixture -o jsonpath='{.status.podIP}')
  valid_ipv4 "$fixture_endpoint" || { echo "invalid discovered IPv4 network-policy fixture endpoint" >&2; exit 1; }
  cat >>"$runtime_values" <<EOF
  workloadProfiles:
    go:
      egress:
        - cidr: $fixture_endpoint/32
          ports:
            - protocol: TCP
              port: 8080
EOF
fi

# Render one operator-approved revision per fixture recipe using the provider's
# canonical encoding and validate the result with its real loader before install.
template_values="$state/templates-values-$run_id.yaml"
go_revision=$(dev env CGO_ENABLED=0 go run -trimpath ./deploy/execution-templates \
  "$root/deploy/mecatl-execution-kind/template-recipes.yaml" "$workload_image" \
  "$derivative_image" "$incompatible_image" ${python_image:+"$python_image"} "$template_values")
case "$go_revision" in v1-*) ;; *) echo "missing generated go template revision" >&2; exit 1 ;; esac
printf '%s\n' "$go_revision" >"$state/go-template-revision"

# The chart requires a quiesced provider for every upgrade. On explicit
# task-owned resume, stop only this fixture's provider and retain Pods/PVCs
# belonging to existing execution environments.
if [ -n "$resume" ] && kube -n execution-qualification get deployment/mecatl-execution >/dev/null 2>&1; then
  kube -n execution-qualification scale deployment/mecatl-execution --replicas=0
  kube -n execution-qualification wait --for=delete pod -l app.kubernetes.io/name=mecatl-execution --timeout=4m
  # A previous interrupted qualification may have published a policy with
  # kubectl client-side apply. Return only this release-owned manifest's field
  # ownership to Helm before upgrading; preserve its data until Helm writes the
  # configured candidate and never touch the durable authority ConfigMap.
  kube -n execution-qualification get configmap/mecatl-execution-security-manifest -o yaml |
    kube -n execution-qualification apply --server-side --field-manager=helm --force-conflicts -f -
fi
set -- upgrade --install mecatl-execution "$root/deploy/helm/mecatl-execution" \
  --namespace execution-qualification \
  -f "$root/deploy/mecatl-execution-kind/execution-values.yaml" -f "$template_values" \
  -f "$root/deploy/mecatl-execution-kind/fixture-security-values.yaml" -f "$runtime_values"
helm_kube "$@" \
  --set fullnameOverride=mecatl-execution \
  --set-string provider.image="$provider_image" \
  --set-string provider.executorImage="$executor_image" \
  --set provider.imagePullPolicy=IfNotPresent \
  --set-file provider.securityManifest="$state/pki/manifest.json" \
  --wait --timeout=4m
if [ -n "$resume" ]; then
  kube -n execution-qualification scale deployment/mecatl-execution --replicas=2
  kube -n execution-qualification rollout status deployment/mecatl-execution --timeout=4m
fi
# The API server refuses creates under a ResourceQuota until the quota controller
# has computed both its hard limits and its usage for every listed resource; for
# the custom ExecutionEnvironment count that waits on CRD discovery. A test that
# starts right after install would otherwise see Forbidden. Wait (bounded) until
# no quota reports a pending resource.
quota_wait_start=$(date +%s)
while :; do
  quota_pending=$(kube -n execution-qualification get resourcequota -o go-template='{{range .items}}{{$h := .status.hard}}{{$u := .status.used}}{{if and $h $u}}{{range $k, $v := .spec.hard}}{{if or (ne (printf "%v" (index $h $k)) (printf "%v" $v)) (not (index $u $k))}}{{$k}} {{end}}{{end}}{{else}}{{.metadata.name}} {{end}}{{end}}')
  [ -n "$quota_pending" ] || break
  [ $(( $(date +%s) - quota_wait_start )) -lt 180 ] || { echo "execution ResourceQuota status not computed: $quota_pending" >&2; exit 1; }
  sleep 2
done
printf 'qualification quota_status=ready elapsed=%ss\n' "$(( $(date +%s) - quota_wait_start ))"

kube -n execution-qualification create configmap execution-mock --from-file=mock-script.json="$root/deploy/mecatl-execution-kind/mock-script.json" --dry-run=client -o yaml | kube apply -f -
helm_kube upgrade --install mecak8s "$root/deploy/helm/mecak8s" \
  --namespace execution-qualification -f "$root/deploy/mecatl-execution-kind/mecak8s-values.yaml" \
  --set-string image.repository="${agent_image%@*}" --set-string image.digest="${agent_image#*@}" --set-string image.tag= \
  --set-string execution.templateRevision="$go_revision" \
  --wait --timeout=5m
kube -n execution-qualification rollout restart deployment/mecak8s
kube -n execution-qualification rollout status deployment/mecak8s --timeout=240s
phase_done deployment
printf 'qualification phase=tests starting\n'
test_build_wait_start=$(date +%s)
wait "$test_build_pid"
test_build_pid=
printf 'qualification test_build=wait elapsed=%ss\n' "$(( $(date +%s) - test_build_wait_start))"

set --
if [ "${handoff:-0}" = 1 ]; then set -- -test.skip '^TestKindExecutionQualification$'; fi
if [ -n "${shard:-}" ]; then
  # Skip only listed tests this shard does not own, so a test listed under two
  # shards runs on both rather than on neither.
  shard_skip=$(awk -v s="$shard" '!/^#/ && NF {if ($1 == s) own[$2] = 1; else other[$2] = 1} END {for (t in other) if (!(t in own)) {printf "%s%s", sep, t; sep = "|"}}' "$root/deploy/mecatl-execution-kind/shards.txt")
  printf 'qualification shard=%s skip=%s\n' "$shard" "$shard_skip"
  set -- -test.skip "^(${shard_skip})\$"
fi
dev env -i HOME="$HOME" PATH="$PATH" TOOLBOX_PATH="${TOOLBOX_PATH:-}" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-}" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
  KUBECONFIG="$kubeconfig" MECATL_KUBE_CONTEXT="$context" MECATL_EXECUTION_K8S_TOOLBOX="${MECATL_EXECUTION_K8S_TOOLBOX:-}" MECATL_EXECUTION_TEMPLATE_REVISION="$go_revision" MECATL_EXECUTION_QUAL_STATE="$state" MECATL_EXECUTION_QUAL_PROFILE="${MECATL_EXECUTION_QUAL_PROFILE:-development}" \
  sh -c 'cd e2e/k8s_execution && exec "$@"' sh "$state/qualification.test" "$@" -test.v -test.count=1 -test.timeout=45m
phase_done tests

if [ "${MECATL_EXECUTION_QUAL_PROFILE:-development}" = production ]; then
  if [ "$natural_expiry" = 1 ]; then
    printf 'qualification phase=automatic_certificate_renewal starting (initial expiry plus two issuer renewals; ceiling=80m)\n'
    dev env -i HOME="$HOME" PATH="$PATH" TOOLBOX_PATH="${TOOLBOX_PATH:-}" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-}" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
      KUBECONFIG="$kubeconfig" MECATL_KUBE_CONTEXT="$context" MECATL_EXECUTION_K8S_TOOLBOX="${MECATL_EXECUTION_K8S_TOOLBOX:-}" MECATL_EXECUTION_TEMPLATE_REVISION="$go_revision" MECATL_EXECUTION_QUAL_STATE="$state" MECATL_EXECUTION_QUAL_PROFILE=production MECATL_EXECUTION_QUAL_RENEWAL=1 \
      sh -c 'cd e2e/k8s_execution && exec "$@"' sh "$state/qualification.test" -test.v -test.count=1 -test.run '^TestKindExecutionAutomaticCertificateRenewal$' -test.timeout=80m
    phase_done automatic_certificate_renewal
  else
    printf 'qualification phase=automatic_certificate_renewal skipped selector=0 elapsed=0s\n'
  fi
  if [ "${inflight_renewal:-1}" = 1 ]; then
    printf 'qualification phase=inflight_controlled_renewal starting (test ceiling=8m; outer ceiling=10m)\n'
    dev env -i HOME="$HOME" PATH="$PATH" TOOLBOX_PATH="${TOOLBOX_PATH:-}" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-}" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
      KUBECONFIG="$kubeconfig" MECATL_KUBE_CONTEXT="$context" MECATL_EXECUTION_K8S_TOOLBOX="${MECATL_EXECUTION_K8S_TOOLBOX:-}" MECATL_EXECUTION_TEMPLATE_REVISION="$go_revision" MECATL_EXECUTION_QUAL_STATE="$state" MECATL_EXECUTION_QUAL_PROFILE=production MECATL_EXECUTION_QUAL_RENEWAL=1 \
      timeout --kill-after=5s 10m sh -c 'cd e2e/k8s_execution && exec "$@"' sh "$state/qualification.test" -test.v -test.count=1 -test.run '^TestKindExecutionInFlightAutomaticRenewal$' -test.timeout=8m
    phase_done inflight_controlled_renewal
  else
    printf 'qualification phase=inflight_controlled_renewal skipped shard=%s elapsed=0s\n' "${shard:-}"
  fi
fi

if [ "${handoff:-0}" = 1 ]; then
  printf 'qualification phase=final_mock starting\n'
  dev env -i HOME="$HOME" PATH="$PATH" TOOLBOX_PATH="${TOOLBOX_PATH:-}" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-}" DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
    KUBECONFIG="$kubeconfig" MECATL_KUBE_CONTEXT="$context" MECATL_EXECUTION_K8S_TOOLBOX="${MECATL_EXECUTION_K8S_TOOLBOX:-}" MECATL_EXECUTION_TEMPLATE_REVISION="$go_revision" MECATL_EXECUTION_QUAL_STATE="$state" MECATL_EXECUTION_QUAL_PROFILE=production MECATL_EXECUTION_LIVE_CLUSTER="$cluster" \
    sh -c 'cd e2e/k8s_execution && exec "$@"' sh "$state/qualification.test" -test.v -test.count=1 -test.run '^TestKindExecutionQualification$' -test.timeout=15m
  phase_done final_mock
  # A successful binary exit includes its deferred cleanup. No later mutation
  # precedes credential staging; ownership outputs above are only cleanup hints.
  cleanup_test_build
  handoff_ready
  qualified_digest=$(handoff_digest)
  printf 'handoff_digest=%s\nhandoff_sha=%s\nhandoff_run_id=%s\nhandoff_run_attempt=%s\nhandoff_complete=1\n' \
    "$qualified_digest" "$GITHUB_SHA" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" >>"$GITHUB_OUTPUT"
fi

if [ "${MECATL_EXECUTION_QUAL_CI:-}" = 1 ]; then
  echo "qualification cluster is CI-owned and will be removed: $cluster"
else
  echo "qualification cluster retained: $cluster"
  echo "kubeconfig: $kubeconfig"
  echo "cleanup (requires human confirmation): CONTAINER_ENGINE=$runtime kind delete cluster --name $cluster"
fi
