//go:build kind_e2e

// Package k8se2e holds what the Kind end-to-end suites under e2e/k8s share:
// the cluster lifecycle, the images they load, and the command, port-forward,
// and Dex helpers their specs call. Each suite package creates the one
// mecatl-e2e cluster in its BeforeSuite and deletes it in its AfterSuite, so
// the packages run one after the other (go test -p 1, as task e2e:k8s does).
package k8se2e

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// Cluster and chart constants (deploy/helm/mecak8s/).
const (
	KindClusterName = "mecatl-e2e"
	KindNodeImage   = "kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0"
	AgentComponent  = "agent" // app.kubernetes.io/component label value
	AgentPodPort    = 8081    // the HTTP/SSE listener (--http-addr default in the pod)
)

// --- tool availability / cluster lifecycle -----------------------------------

// RequireTools skips the suite (ginkgo.Skip) if a container runtime (Docker OR
// podman), kind, ko, helm, or kubectl is not on PATH. This is a tool-availability
// gate, not a failure — the Taskfile also has preconditions, but the Go code
// skips too so a bare `go test -tags kind_e2e` does not hard-fail on a machine
// without the toolchain. The suite header says "Needs Docker + kind + ko + helm +
// kubectl", but podman is an ACCEPTABLE ALTERNATIVE container runtime: when
// KIND_EXPERIMENTAL_PROVIDER=podman is set, ko loads into podman's store and
// `podman save` feeds the kind `image-archive` load. So EITHER docker OR podman
// satisfies the runtime requirement (the other tools are mandatory);
// without a runtime those commands hit an Expect and fail the spec instead of
// skipping.
func RequireTools() {
	ginkgo.GinkgoHelper()
	// Docker OR podman (the chosen runtime saves the image to a tarball that
	// `kind load image-archive` reads, sidestepping the snapshotter bridge).
	_, dockerErr := exec.LookPath("docker")
	_, podmanErr := exec.LookPath("podman")
	if dockerErr != nil && podmanErr != nil {
		ginkgo.Skip("neither docker nor podman is on PATH — skipping the kind k8s e2e suite")
	}
	for _, tool := range []string{"kind", "ko", "helm", "kubectl"} {
		if _, err := exec.LookPath(tool); err != nil {
			ginkgo.Skip(fmt.Sprintf("%q is not on PATH — skipping the kind k8s e2e suite (needs container runtime + kind + ko + helm + kubectl)", tool))
		}
	}
}

// KindCreateCluster creates a fresh kind cluster. It is idempotent-ish: if a
// cluster with the same name already exists (a prior run left it), it is
// deleted first so the suite starts from a clean slate. The kind node image is
// pulled by kind itself.
func KindCreateCluster() {
	ginkgo.GinkgoHelper()
	// Best-effort delete of a leftover cluster (ignore errors — it may not exist).
	_ = exec.Command("kind", "delete", "cluster", "--name", KindClusterName).Run()
	RunCmd(SuiteCtx(), "kind", "create", "cluster",
		"--name", KindClusterName, "--image", KindNodeImage)
}

// KindDeleteCluster tears the cluster down. Called in AfterSuite / DeferCleanup.
func KindDeleteCluster() {
	_ = exec.Command("kind", "delete", "cluster", "--name", KindClusterName).Run()
}

// E2EImageRef is the deterministic local image ref KoBuildMecak8sImage produces:
// KO_DOCKER_REPO pins the repo path, --bare --tags=e2e make the tag reproducible.
// ko also prints a sha-tagged ref on its own stdout, but --tags adds a SECOND,
// deterministic tag to that SAME image — deploy/mecak8s-vmcp/Taskfile.yml's
// image-build-load task uses the identical pattern, so there is no ref to parse
// out of ko's output.
const E2EImageRef = "ko.local/mecak8s:e2e"

// KoBuildMecak8sImage builds the mecak8s image with ko into the local container
// daemon under E2EImageRef. Unlike the old one-shot kustomize-era `ko resolve`
// (which built the image AND rendered manifests with the ko:// placeholder
// substituted), the Helm chart takes explicit image.repository/image.tag values
// instead of a placeholder, so building and installing are two separate steps.
func KoBuildMecak8sImage() {
	ginkgo.GinkgoHelper()
	ctx := SuiteCtx()
	build := exec.CommandContext(ctx, "ko", "build", "--local", "--bare", "--tags=e2e", "./cmd/mecak8s")
	build.Dir = RepoRoot()
	build.Env = append(build.Environ(), "KO_DOCKER_REPO=ko.local/mecak8s")
	out, err := build.CombinedOutput()
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"ko build --local --bare --tags=e2e ./cmd/mecak8s failed\n--- output ---\n%s", out)
}

// GatewayFixtureImage is e2e/k8s/fixture/gatewayfixture's image: the
// embedded MCP gateway's protected upstream, run as --role provider or
// --role backend.
const GatewayFixtureImage = "ko.local/mecatl-gateway-fixture:e2e"

// KoBuildGatewayFixtureImage builds GatewayFixtureImage with ko into the
// local container daemon.
func KoBuildGatewayFixtureImage() {
	ginkgo.GinkgoHelper()
	ctx := SuiteCtx()
	build := exec.CommandContext(ctx, "ko", "build", "--local", "--bare", "--tags=e2e", "./e2e/k8s/fixture/gatewayfixture")
	build.Dir = RepoRoot()
	build.Env = append(build.Environ(), "KO_DOCKER_REPO=ko.local/mecatl-gateway-fixture")
	out, err := build.CombinedOutput()
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"ko build gateway fixture failed\n--- output ---\n%s", out)
}

// ContainerRuntime is the local daemon ko loaded the image into: podman when
// KIND_EXPERIMENTAL_PROVIDER=podman is set (ko routes there in that case),
// otherwise docker (ko's default). It is the runtime whose store holds the
// resolved image, so it is the runtime that must `save` it to a tarball.
func ContainerRuntime() string {
	if os.Getenv("KIND_EXPERIMENTAL_PROVIDER") == "podman" {
		return "podman"
	}
	return "docker"
}

// SaveAndLoadImage loads a local image into the kind cluster's node via a
// tarball: `<runtime> save <ref> -o <tar>` then `kind load image-archive <tar>`.
// This bypasses `kind load docker-image`'s containerd-snapshotter detection
// entirely — the snapshotter bridge is a known failure on some Docker daemons
// (the GitHub runner's overlayfs), and `image-archive` reads the tarball
// straight into the kind node's containerd regardless of the host's snapshotter.
// It works against EITHER docker OR podman (whichever holds the image, per
// ContainerRuntime). The tarball is a transient runtime artifact, cleaned up on
// return.
func SaveAndLoadImage(imageRef string) {
	ginkgo.GinkgoHelper()
	ctx := SuiteCtx()
	runtime := ContainerRuntime()

	tmp, err := os.CreateTemp("", "mecak8s-e2e-*.tar")
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(), "create image tarball")
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	// `<runtime> save` writes the image (under the EXACT resolved ref the pod
	// references) to a tarball. CombinedOutput captures save progress on stderr.
	saveOut, err := exec.CommandContext(ctx, runtime, "save", imageRef, "-o", tmpPath).CombinedOutput()
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"%s save %s -o %s failed\n--- output ---\n%s", runtime, imageRef, tmpPath, saveOut)

	// `kind load image-archive` loads the tarball into the kind node's containerd
	// without touching the host snapshotter — the portable path that works on
	// Docker (CI) and podman (local) alike.
	loadOut, err := exec.CommandContext(ctx, "kind", "load", "image-archive", tmpPath,
		"--name", KindClusterName).CombinedOutput()
	gomega.ExpectWithOffset(1, err).NotTo(gomega.HaveOccurred(),
		"kind load image-archive %s failed\n--- output ---\n%s", tmpPath, loadOut)
}
