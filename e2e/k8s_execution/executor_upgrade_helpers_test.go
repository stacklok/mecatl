//go:build kind_execution_e2e

package k8s_execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blang/semver/v4"
	corev1 "k8s.io/api/core/v1"
)

const providerVersionLabel = "execution.mecatl.dev/provider-version"

// upgradeImages is the release-stamped provider and distinct executor that
// run.sh builds for the compatible upgrade.
type upgradeImages struct{ version, provider, executor string }

func readUpgradeImages(t *testing.T, state string) upgradeImages {
	t.Helper()
	path := filepath.Join(state, "images", "upgrade")
	images := upgradeImages{
		version:  fixtureValue(t, path, "version"),
		provider: fixtureValue(t, path, "provider"),
		executor: fixtureValue(t, path, "executor"),
	}
	if _, err := semver.ParseTolerant(images.version); err != nil ||
		!strings.HasPrefix(images.version, "v") ||
		!strings.Contains(images.provider, "@sha256:") ||
		!strings.Contains(images.executor, "@sha256:") {
		t.Fatalf("invalid upgrade images: %+v", images)
	}
	return images
}

// newerRelease returns a release label the provider at version must not replace.
func newerRelease(t *testing.T, version string) string {
	t.Helper()
	v, err := semver.ParseTolerant(version)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("v%d.0.0", v.Major+1)
}

func executorPod(t *testing.T, ctx context.Context, kubeconfig, environment string) corev1.Pod {
	t.Helper()
	var pods corev1.PodList
	selector := "execution.mecatl.dev/environment=" + environment
	raw := runKubectl(
		t,
		ctx,
		kubeconfig,
		"get",
		"pods",
		"-n",
		namespace,
		"-l",
		selector,
		"-o",
		"json",
	)
	if err := json.Unmarshal(raw, &pods); err != nil || len(pods.Items) != 1 {
		t.Fatalf("environment %s executor Pods=%d err=%v", environment, len(pods.Items), err)
	}
	return pods.Items[0]
}

func executorImageVolume(pod corev1.Pod) string {
	for _, v := range pod.Spec.Volumes {
		if v.Image != nil {
			return v.Image.Reference
		}
	}
	return ""
}

type replacementReceipt struct {
	OperationID, PreviousPodUID, ReplacementPodUID, PVCUID string
	PreviousEpoch, ReplacementEpoch                        uint64
}

func readReplacementReceipt(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	name string,
) replacementReceipt {
	t.Helper()
	var object struct {
		Status struct{ LastReplacement replacementReceipt }
	}
	raw := runKubectl(
		t,
		ctx,
		kubeconfig,
		"get",
		"executionenvironment",
		name,
		"-n",
		namespace,
		"-o",
		"json",
	)
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	return object.Status.LastReplacement
}

// waitUpgradeReplaced waits for the automatic replacement of before's Pod and
// checks it kept the PVC, advanced the epoch by exactly one, and runs the
// upgraded release's executor.
func waitUpgradeReplaced(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	name string,
	upgrade upgradeImages,
	before executionStatus,
	within time.Duration,
) executionStatus {
	t.Helper()
	replaced := func(s executionStatus) bool {
		return s.Ready && !s.Outdated && s.OperationID == "" && s.PodUID != before.PodUID
	}
	after := waitExecutionStatusWithin(t, ctx, kubeconfig, name, within, replaced)
	want := replacementReceipt{
		OperationID:       "upgrade/ReplaceExecutor/" + before.PodUID,
		PreviousPodUID:    before.PodUID,
		ReplacementPodUID: after.PodUID,
		PVCUID:            before.PVCUID,
		PreviousEpoch:     before.Epoch,
		ReplacementEpoch:  before.Epoch + 1,
	}
	got := readReplacementReceipt(t, ctx, kubeconfig, name)
	if got != want || after.PVCUID != before.PVCUID {
		t.Fatalf(
			"automatic replacement of %q: receipt=%+v want %+v pvc_kept=%t",
			name,
			got,
			want,
			after.PVCUID == before.PVCUID,
		)
	}
	pod := executorPod(t, ctx, kubeconfig, name)
	if string(pod.UID) != after.PodUID || pod.Labels[providerVersionLabel] != upgrade.version ||
		executorImageVolume(pod) != upgrade.executor {
		t.Fatalf(
			"replacement Pod for %q is not from the upgrade: version=%q executor=%q",
			name,
			pod.Labels[providerVersionLabel],
			executorImageVolume(pod),
		)
	}
	return after
}

type runWait struct {
	Msg, Outcome string
	Calls        int
}

// runWaitedReady reports whether mecak8s logged a wait ending ready since
// since. Wait lines name no environment.
func runWaitedReady(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	since time.Time,
) ([]runWait, bool) {
	t.Helper()
	logs := runKubectl(
		t,
		ctx,
		kubeconfig,
		"logs",
		"-n",
		namespace,
		"-l",
		"app.kubernetes.io/name=mecak8s",
		"--all-containers=true",
		"--tail=-1",
		"--since-time="+since.UTC().Format(time.RFC3339),
	)
	var waits []runWait
	waiting, ready := false, false
	for line := range bytes.SplitSeq(logs, []byte("\n")) {
		var entry runWait
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		switch entry.Msg {
		case "execution run waiting for executor":
			waiting = true
		case "execution run wait ended":
			ready = ready || waiting && entry.Outcome == "ready"
		default:
			continue
		}
		waits = append(waits, entry)
	}
	return waits, ready
}

// waitAgentCatalog waits until mecak8s reaches the restarted provider.
func waitAgentCatalog(t *testing.T, ctx context.Context, addr, token string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		url := "http://" + addr + "/v1/execution-templates"
		status, _ := request(t, ctx, http.MethodGet, url, token, nil)
		if status == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("mecak8s did not reach the restarted provider: catalog status=%d", status)
		}
		time.Sleep(2 * time.Second)
	}
}

type upgradeEnvironment struct {
	Metadata struct{ Name, DeletionTimestamp string }
	Spec     struct{ Desired string }
	Status   struct {
		FenceState         string
		LifecycleOperation struct{ ID string }
		Conditions         []struct{ Type, Status, Reason string }
	}
}

// replacementPending reports a running or status-due automatic replacement.
func (e upgradeEnvironment) replacementPending() bool {
	s := e.Status
	if strings.HasPrefix(s.LifecycleOperation.ID, "upgrade/ReplaceExecutor/") {
		return true
	}
	conditions := map[string]string{}
	for _, c := range s.Conditions {
		conditions[c.Type] = c.Status + "/" + c.Reason
	}
	outdated := conditions["ExecutorOutdated"]
	if !strings.HasPrefix(outdated, "True/") || outdated == "True/ReplacementRefused" {
		return false
	}
	exempt := strings.HasPrefix(conditions["Retired"], "True/") ||
		conditions["Ready"] == "False/InvalidTemplate" ||
		s.FenceState != "Healthy" || e.Spec.Desired != "Active" ||
		e.Metadata.DeletionTimestamp != ""
	return !exempt
}

// waitUpgradeSettled waits until no automatic replacement of ids is running or
// due, so later identity snapshots cannot race the reconciler.
func waitUpgradeSettled(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	ids ...string,
) {
	t.Helper()
	// Three lost cap races: retries back off to 765s, then ~2m to replace.
	deadline := time.Now().Add(15 * time.Minute)
	for {
		var list struct{ Items []upgradeEnvironment }
		raw := runKubectl(
			t,
			ctx,
			kubeconfig,
			"get",
			"executionenvironments",
			"-n",
			namespace,
			"-o",
			"json",
		)
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		var pending []string
		for _, item := range list.Items {
			if slices.Contains(ids, item.Metadata.Name) && item.replacementPending() {
				pending = append(pending, item.Metadata.Name)
			}
		}
		if len(pending) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("automatic executor replacements did not settle: pending=%q", pending)
		}
		time.Sleep(2 * time.Second)
	}
}

func aliceFixtureToken(t *testing.T, ctx context.Context, state, kubeconfig string) string {
	t.Helper()
	issuer := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	defer issuer.stop()
	return fixtureToken(t, ctx, issuer.addr, filepath.Join(state, "pki"), "alice")
}
