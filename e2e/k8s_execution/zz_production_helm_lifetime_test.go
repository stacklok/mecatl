//go:build kind_execution_e2e

package k8s_execution_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/k8slease"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

// Last in the serial production suite: security rotation shares this
// throwaway release. Always restore its current authority, never the initial one.
func TestKindExecutionProductionHelmLifetime(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	stageStarted := time.Now()
	t.Log("stage=provision_and_probe starting")
	requireOwnedHelmFixture(t, state, kubeconfig)
	client, _ := productionClient(t, ctx, state, kubeconfig)
	owner, binding, attached := createProductionEnvironment(t, ctx, client, "helm-lifetime")
	rc, release := acquireRun(t, ctx, client, owner, binding, attached, "helm-lifetime-write")
	probe := []byte("package main\nimport (\"net\";\"os\";\"time\")\nfunc main(){c,e:=net.DialTimeout(\"tcp\",os.Args[1],2*time.Second);if e!=nil{os.Exit(42)};c.Close()}\n")
	for path, data := range map[string][]byte{"helm-sentinel": []byte("retained-helm-data\n"), "helm-probe.go": probe} {
		if _, err := client.Workspace(rc).CreateFile(ctx, path, data); err != nil {
			t.Fatal("create lifetime workspace data:", remoteErrorCode(err))
		}
	}
	built, err := runCommand(ctx, client, rc, "go build -o helm-probe helm-probe.go", 2*time.Minute)
	if err != nil || built.ExitCode != 0 {
		t.Fatal("build lifetime probe failed")
	}
	waitFileContent(t, ctx, client, rc, "helm-sentinel", "retained-helm-data\n", "current run after provisioning")
	release()
	// Occupy the single-slot profile; its reservation must still constrain Ensure
	// after adoption, rather than only matching a ConfigMap annotation.
	quotaBinding := fmt.Sprintf("helm-quota-%d", time.Now().UnixNano())
	quota, err := client.EnsureTemplate(ctx, quotaBinding, "quota-cas", kindTemplateRevision(t, ctx, client, "quota-cas"), owner, "ensure-"+quotaBinding)
	if err != nil {
		t.Fatal("reserve lifetime capacity:", remoteErrorCode(err))
	}
	if err := client.CommitReference(ctx, kubernetes.ReferenceRequest{Environment: quota.Environment, Owner: owner, BindingID: quotaBinding, OperationID: "ensure-" + quotaBinding}); err != nil {
		t.Fatal("commit lifetime capacity:", remoteErrorCode(err))
	}
	waitReady(t, ctx, client, owner, quotaBinding, quota.Environment)
	logQualificationStage(t, &stageStarted, "provision_and_probe", "prepare_upgrade_fixture")
	// Lazy replacement: a mecak8s session takes the first turn after the
	// upgrade, and one Pod claims a provider release newer than the upgrade.
	upgrade := readUpgradeImages(t, state)
	turnCall := borrowedCall(
		"upgrade-turn",
		"Shell",
		map[string]any{"command": "cat upgrade-sentinel.txt > upgrade-turn.txt"},
	)
	installBorrowedScript(
		t,
		ctx,
		kubeconfig,
		turnCall,
		borrowedScriptTurn{Text: "upgrade turn complete"},
	)
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(
		t,
		ctx,
		kubeconfig,
		"rollout",
		"status",
		"deployment/mecak8s",
		"-n",
		namespace,
		"--timeout=240s",
	)
	upgradeAgent := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer upgradeAgent.stop()
	turnOwner := kubernetes.Owner{Issuer: owner.Issuer, Subject: "alice"}
	turnToken := aliceFixtureToken(t, ctx, state, kubeconfig)
	turnSession := createSessionAfterProviderReload(t, ctx, upgradeAgent.addr, turnToken)
	turnRef := environmentForBinding(t, ctx, kubeconfig, turnSession)
	turnReady := waitReady(t, ctx, client, turnOwner, turnSession, turnRef)
	newerOwner, newerBinding, newer := createProductionEnvironment(t, ctx, client, "upgrade-newer")
	newerPod := executorPod(t, ctx, kubeconfig, newer.Environment.ID).Name
	newerLabel := providerVersionLabel + "=" + newerRelease(t, upgrade.version)
	runKubectl(
		t,
		ctx,
		kubeconfig,
		"label",
		"pod/"+newerPod,
		"-n",
		namespace,
		"--overwrite",
		newerLabel,
	)
	newerBefore := readExecutionStatus(t, ctx, kubeconfig, newer.Environment.ID)

	before := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	envUID := kubeValue(t, ctx, kubeconfig, "get", "executionenvironment", attached.Environment.ID, "-n", namespace, "-o", "jsonpath={.metadata.uid}")
	pod := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "execution.mecatl.dev/environment="+attached.Environment.ID, "-o", "jsonpath={.items[0].metadata.name}")
	if before.PVCUID != kubeValue(t, ctx, kubeconfig, "get", "pvc", "-n", namespace, "-l", "execution.mecatl.dev/environment="+attached.Environment.ID, "-o", "jsonpath={.items[*].metadata.uid}") || before.PodUID != kubeValue(t, ctx, kubeconfig, "get", "pod", pod, "-n", namespace, "-o", "jsonpath={.metadata.uid}") {
		t.Fatal("runtime status does not name the actual PVC/Pod UIDs")
	}
	fixtureIP := kubeValue(t, ctx, kubeconfig, "get", "pod/network-fixture", "-n", namespace, "-o", "jsonpath={.status.podIP}")
	peerIP := kubeValue(t, ctx, kubeconfig, "get", "pod/network-intruder", "-n", namespace, "-o", "jsonpath={.status.podIP}")

	// Only nonsecret chart values and manifests are captured. No Helm manifest or
	// Secret dump is written to artifacts; command errors report status only.
	raw, err := helmLifetime(ctx, kubeconfig, "get", "values", "mecatl-execution", "-o", "json")
	if err != nil {
		t.Fatal("read owned release values:", err)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatal("decode release values")
	}
	current := lifetimeConfigMap(ctx, t, kubeconfig, "mecatl-execution-security-manifest")
	oldManifest := current.Data["manifest.json"]
	var manifest map[string]any
	if err := json.Unmarshal([]byte(oldManifest), &manifest); err != nil {
		t.Fatal("decode nonsecret authority manifest")
	}
	generation, ok := manifest["generation"].(float64)
	if !ok || generation < 1 {
		t.Fatal("missing authority generation")
	}
	manifest["generation"] = generation + 1
	newManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	provider, ok := values["provider"].(map[string]any)
	if !ok {
		t.Fatal("missing provider values")
	}
	provider["securityManifest"] = string(newManifest)
	dir, err := os.MkdirTemp(state, "helm-lifetime-")
	if err != nil {
		t.Fatal(err)
	}
	valuesPath := filepath.Join(dir, "values.json")
	raw, err = json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valuesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(repoRoot(t), "deploy/helm/mecatl-execution")
	restore := func(ctx context.Context) error {
		_, err := helmLifetime(ctx, kubeconfig, "upgrade", "--install", "mecatl-execution", chart, "-f", valuesPath, "--wait", "--timeout=4m")
		return err
	}
	var restoreDefaultChoice func() error
	baseImage, baseExecutor := provider["image"], provider["executorImage"]
	baseProvider, _ := baseImage.(string)
	t.Cleanup(func() {
		cleanupStarted := time.Now()
		t.Log("stage=helm_cleanup starting")
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 7*time.Minute)
		defer cleanupCancel()
		requireOwnedHelmFixture(t, state, kubeconfig)
		if restoreDefaultChoice != nil {
			if err := restoreDefaultChoice(); err != nil {
				t.Error("restore default template selection failed:", err)
				return
			}
		}
		// The qualified images, not the upgrade target, stay deployed for later phases.
		provider["image"], provider["executorImage"] = baseImage, baseExecutor
		content, err := json.Marshal(values)
		if err == nil {
			err = os.WriteFile(valuesPath, content, 0o600)
		}
		if err != nil {
			t.Error("restore qualified provider images failed:", err)
			return
		}
		// Returning to the qualified images is a downgrade, which needs a stopped provider.
		if err := quiesceLifetimeProvider(cleanupCtx, kubeconfig); err != nil {
			t.Error("quiesce provider before downgrade failed:", err)
		} else if err := restore(cleanupCtx); err != nil {
			t.Error("restore owned release/current authority failed:", err)
		} else if err := waitProviderRolledOut(cleanupCtx, kubeconfig, baseProvider); err != nil {
			t.Error("restore qualified provider rollout:", err)
		}
		t.Logf("stage=helm_cleanup elapsed=%s", time.Since(cleanupStarted).Round(time.Millisecond))
	})
	slotUIDs := func() string {
		return kubeValue(
			t,
			ctx,
			kubeconfig,
			"get",
			"leases",
			"-n",
			namespace,
			"-l",
			"execution.mecatl.dev/slot-template",
			"-o",
			"jsonpath={.items[*].metadata.uid}",
		)
	}
	slotsBefore := slotUIDs()
	if slotsBefore == "" {
		t.Fatal("missing pre-upgrade capacity slots")
	}
	currentGeneration := strconv.FormatUint(uint64(generation), 10)
	if current.Annotations[securityGenerationAnnotation] != currentGeneration {
		t.Fatal("pre-upgrade security manifest generation annotation does not match its manifest")
	}
	policiesBefore := lifetimePolicies(ctx, t, kubeconfig)
	liveLedgers := map[string]corev1.ConfigMap{current.Name: current}
	liveLedgers["mecatl-execution-templates"] = lifetimeConfigMap(ctx, t, kubeconfig, "mecatl-execution-templates")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2)
	logQualificationStage(t, &stageStarted, "prepare_upgrade_fixture", "compatible_upgrade")
	provider["image"], provider["executorImage"] = upgrade.provider, upgrade.executor
	raw, err = json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valuesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Until this run is released the reconciler may not replace the executor,
	// so its outdated state is observable.
	hold, err := client.AcquireRun(
		ctx,
		kubernetes.RunClaimRequest{
			Environment: turnReady.Environment, Owner: turnOwner, BindingID: turnSession,
			RunID: "upgrade-hold", OperationID: "acquire-upgrade-hold",
			TTL: kubernetes.MaxRunTTL,
		},
	)
	if err != nil {
		t.Fatal("hold a run across the upgrade:", remoteErrorCode(err))
	}
	held := kubernetes.RequestContext{
		Environment: hold.Environment, Owner: turnOwner, BindingID: turnSession,
		RunID: hold.RunID, ClaimID: hold.ClaimID, Epoch: hold.Epoch,
		GrantGeneration: hold.GrantGeneration,
	}
	const upgradeSentinel = "written before the provider upgrade\n"
	_, err = client.Workspace(held).CreateFile(ctx, "upgrade-sentinel.txt", []byte(upgradeSentinel))
	if err != nil {
		t.Fatal("write upgrade sentinel:", remoteErrorCode(err))
	}
	heldStatus := readExecutionStatus(t, ctx, kubeconfig, turnRef.ID)
	monitor := monitorProviderRollout(
		ctx,
		kubeconfig,
		upgradeAgent.addr,
		aliceFixtureToken(t, ctx, state, kubeconfig),
		baseProvider,
		upgrade.provider,
	)
	if err := restore(ctx); err != nil {
		monitor()
		t.Fatal("compatible Helm upgrade with the provider running failed:", err)
	}
	rolloutErr := waitProviderRolledOut(ctx, kubeconfig, upgrade.provider)
	observed := monitor()
	t.Logf(
		"stage=compatible_upgrade samples=%d min_ready=%d mixed=%t max_outage=%s",
		observed.samples,
		observed.minReady,
		observed.mixed,
		observed.maxOutage,
	)
	if rolloutErr != nil {
		t.Fatal("provider rollout did not finish:", rolloutErr)
	}
	if !observed.mixed || observed.minReady < 1 || observed.maxOutage > maxRolloutOutage {
		t.Fatalf("provider rollout was not a live rolling update that kept serving: %+v", observed)
	}
	liveEnvUID := kubeValue(
		t,
		ctx,
		kubeconfig,
		"get",
		"executionenvironment",
		attached.Environment.ID,
		"-n",
		namespace,
		"-o",
		"jsonpath={.metadata.uid}",
	)
	liveStatus := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	if liveEnvUID != envUID || liveStatus.PVCUID != before.PVCUID {
		t.Fatal("live upgrade changed environment or workspace identity")
	}
	templatesName := "mecatl-execution-templates"
	assertLifetimeRetained(
		ctx,
		t,
		kubeconfig,
		map[string]corev1.ConfigMap{templatesName: liveLedgers[templatesName]},
		policiesBefore,
	)
	waitSecurityGeneration(ctx, t, kubeconfig, uint64(generation+1))
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2)
	waitUpgradedLeader(t, ctx, kubeconfig, upgrade.provider)
	ledgers := map[string]corev1.ConfigMap{}
	for name := range liveLedgers {
		ledgers[name] = lifetimeConfigMap(ctx, t, kubeconfig, name)
	}
	upgradedManifest := ledgers["mecatl-execution-security-manifest"]
	if upgradedManifest.Data["manifest.json"] == oldManifest {
		t.Fatal("upgrade did not advance the generation-bound client policy")
	}
	if slotUIDs() != slotsBefore {
		t.Fatal("compatible upgrade changed capacity slots")
	}
	policies := lifetimePolicies(ctx, t, kubeconfig)
	if len(policies) < 2 {
		t.Fatal("workload policies missing before uninstall")
	}
	logQualificationStage(t, &stageStarted, "compatible_upgrade", "lazy_executor_replacement")
	upgraded, _ := productionClient(t, ctx, state, kubeconfig)
	waitFileContent(
		t,
		ctx,
		upgraded,
		held,
		"upgrade-sentinel.txt",
		upgradeSentinel,
		"run claim held across the rolling upgrade",
	)
	outdated := func(s executionStatus) bool {
		return s.Outdated && s.OutdatedReason == "ProviderUpgraded" && s.Ready &&
			s.OperationID == ""
	}
	turnBefore := waitExecutionStatus(t, ctx, kubeconfig, turnRef.ID, outdated)
	if turnBefore.PodUID != heldStatus.PodUID || turnBefore.PVCUID != heldStatus.PVCUID ||
		turnBefore.Epoch != heldStatus.Epoch {
		t.Fatal("outdated executor changed before any turn")
	}
	turnToken = aliceFixtureToken(t, ctx, state, kubeconfig)
	waitAgentCatalog(t, ctx, upgradeAgent.addr, turnToken)
	err = upgraded.ReleaseRun(
		ctx,
		kubernetes.RunClaimRequest{
			Environment: hold.Environment, Owner: turnOwner, BindingID: turnSession,
			RunID: hold.RunID, ClaimID: hold.ClaimID, Epoch: hold.Epoch,
			GrantGeneration: hold.GrantGeneration, OperationID: "release-upgrade-hold",
		},
	)
	if err != nil {
		t.Fatal("release the held run:", remoteErrorCode(err))
	}
	turnStarted := time.Now()
	prompt(t, ctx, upgradeAgent.addr, turnSession, turnToken, "read the sentinel after the upgrade")
	if waits, ready := runWaitedReady(t, ctx, kubeconfig, turnStarted); !ready {
		t.Fatalf("the first turn after the upgrade did not wait for the replacement: %+v", waits)
	}
	waitAgentRunReleased(t, ctx, kubeconfig, turnRef.ID)
	turnAfter := waitUpgradeReplaced(
		t,
		ctx,
		kubeconfig,
		turnRef.ID,
		upgrade,
		turnBefore,
		time.Minute,
	)
	if turnAfter.Epoch < turnBefore.Epoch+2 {
		t.Fatalf(
			"turn did not claim the replaced executor: epoch=%d replacement epoch=%d",
			turnAfter.Epoch,
			turnBefore.Epoch+1,
		)
	}
	turnAttached := waitReady(t, ctx, upgraded, turnOwner, turnSession, turnRef)
	turnRun, turnDone := acquireRun(
		t,
		ctx,
		upgraded,
		turnOwner,
		turnSession,
		turnAttached,
		"upgrade-turn-read",
	)
	waitFileContent(
		t,
		ctx,
		upgraded,
		turnRun,
		"upgrade-turn.txt",
		upgradeSentinel,
		"turn on the replaced executor",
	)
	turnDone()
	// Behind the replacement cap; see waitUpgradeSettled for the budget.
	idle := waitUpgradeReplaced(
		t,
		ctx,
		kubeconfig,
		attached.Environment.ID,
		upgrade,
		before,
		15*time.Minute,
	)
	if idle.Epoch != before.Epoch+1 {
		t.Fatalf("idle replacement epoch=%d want %d", idle.Epoch, before.Epoch+1)
	}
	before = idle
	// The reconciler has evaluated it by now.
	isRefused := func(s executionStatus) bool {
		return s.Outdated && s.OutdatedReason == "ReplacementRefused" && s.Ready
	}
	refused := waitExecutionStatus(t, ctx, kubeconfig, newer.Environment.ID, isRefused)
	if refused.PodUID != newerBefore.PodUID || refused.OperationID != "" {
		t.Fatal("executor labelled with a newer provider release was replaced")
	}
	_, err = upgraded.AcquireRun(
		ctx,
		kubernetes.RunClaimRequest{
			Environment: newer.Environment, Owner: newerOwner, BindingID: newerBinding,
			RunID: "upgrade-newer", OperationID: "acquire-upgrade-newer", TTL: time.Minute,
		},
	)
	if remote := remoteError(err); remote == nil || remote.Code != kubernetes.CodeNotReady ||
		remote.Retryable {
		t.Fatal(
			"newer-labelled executor accepted a run or refused it as retryable:",
			remoteErrorCode(err),
		)
	}
	waitUpgradeSettled(
		t,
		ctx,
		kubeconfig,
		attached.Environment.ID,
		quota.Environment.ID,
		turnRef.ID,
		newer.Environment.ID,
	)
	logQualificationStage(
		t,
		&stageStarted,
		"lazy_executor_replacement",
		"uninstall_and_retained_workload",
	)
	if _, err := helmLifetime(ctx, kubeconfig, "uninstall", "mecatl-execution", "--wait", "--timeout=2m"); err != nil {
		t.Fatal("uninstall owned release failed:", err)
	}
	waitResourceAbsent(t, ctx, kubeconfig, "deployment", "mecatl-execution")
	assertLifetimeRetained(ctx, t, kubeconfig, ledgers, policies)
	after := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	if after.PVCUID != before.PVCUID || after.PodUID != before.PodUID || before.PVCUID != kubeValue(t, ctx, kubeconfig, "get", "pvc", "-n", namespace, "-l", "execution.mecatl.dev/environment="+attached.Environment.ID, "-o", "jsonpath={.items[*].metadata.uid}") || before.PodUID != kubeValue(t, ctx, kubeconfig, "get", "pod", pod, "-n", namespace, "-o", "jsonpath={.metadata.uid}") || envUID != kubeValue(t, ctx, kubeconfig, "get", "executionenvironment", attached.Environment.ID, "-n", namespace, "-o", "jsonpath={.metadata.uid}") {
		t.Fatal("uninstall replaced retained runtime identity")
	}
	// Bypass the absent provider only to observe the *same executor*. Positive
	// reachability prevents an all-network-down result masquerading as isolation.
	lifetimeProbe(ctx, t, kubeconfig, pod, fixtureIP+":8080", 0)
	lifetimeProbe(ctx, t, kubeconfig, pod, peerIP+":8080", 42)
	lifetimeProbe(ctx, t, kubeconfig, pod, "10.96.0.1:443", 42)
	lifetimeProbe(ctx, t, kubeconfig, pod, "1.1.1.1:443", 42)
	data := runKubectl(t, ctx, kubeconfig, "exec", "-n", namespace, pod, "--", "cat", "/workspace/helm-sentinel")
	if string(data) != "retained-helm-data\n" {
		t.Fatal("retained workspace data changed during provider absence")
	}
	logQualificationStage(t, &stageStarted, "uninstall_and_retained_workload", "negative_adoption")
	// A changed historical recipe is refused before any resource can be adopted.
	goTemplate := values["templates"].(map[string]any)["go"].(map[string]any)
	oldRevision := goTemplate["default"].(string)
	if _, err := helmLifetime(ctx, kubeconfig, "install", "mecatl-execution", chart, "-f", valuesPath, "--set", "templates.go.revisions."+oldRevision+".execution.maxCommandDuration=4m", "--dry-run=server"); err == nil {
		t.Fatal("incompatible reinstall was accepted")
	}
	// Refusal must happen without adopting another release or bootstrapping a
	// new authority name over this namespace's retained allocations.
	for _, args := range [][]string{
		{"install", "foreign-execution", chart, "-f", valuesPath, "--dry-run=server"},
		{"install", "mecatl-execution", chart, "-f", valuesPath, "--set", "fullnameOverride=missing-history", "--dry-run=server"},
	} {
		if _, err := helmLifetime(ctx, kubeconfig, args...); err == nil {
			t.Fatal("foreign/missing-history reinstall was accepted")
		}
	}
	assertLifetimeRetained(ctx, t, kubeconfig, ledgers, policies)
	logQualificationStage(t, &stageStarted, "negative_adoption", "reinstall_and_reattach")
	if _, err := helmLifetime(ctx, kubeconfig, "install", "mecatl-execution", chart, "-f", valuesPath, "--wait", "--timeout=4m"); err != nil {
		t.Fatal("same-identity Helm reinstall/adoption failed:", err)
	}
	assertLifetimeRetained(ctx, t, kubeconfig, ledgers, policies)
	reattachedClient, _ := productionClient(t, ctx, state, kubeconfig)
	reattached := waitReady(t, ctx, reattachedClient, owner, binding, attached.Environment)
	if reattached.Environment != attached.Environment {
		t.Fatal("reattach changed exact environment revision")
	}
	after = readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	if after.PVCUID != before.PVCUID || after.PodUID != before.PodUID || before.PVCUID != kubeValue(t, ctx, kubeconfig, "get", "pvc", "-n", namespace, "-l", "execution.mecatl.dev/environment="+attached.Environment.ID, "-o", "jsonpath={.items[*].metadata.uid}") || before.PodUID != kubeValue(t, ctx, kubeconfig, "get", "pod", pod, "-n", namespace, "-o", "jsonpath={.metadata.uid}") || envUID != kubeValue(t, ctx, kubeconfig, "get", "executionenvironment", attached.Environment.ID, "-n", namespace, "-o", "jsonpath={.metadata.uid}") {
		t.Fatal("adoption replaced retained runtime identity")
	}
	rc, release = acquireRun(t, ctx, reattachedClient, owner, binding, reattached, "helm-lifetime-read")
	waitFileContent(t, ctx, reattachedClient, rc, "helm-sentinel", "retained-helm-data\n", "same-release Helm adoption")
	waitFileContent(t, ctx, reattachedClient, rc, "helm-sentinel", "retained-helm-data\n", "current run after reattach")
	release()
	if _, err := reattachedClient.EnsureTemplate(ctx, quotaBinding+"-excess", "quota-cas", kindTemplateRevision(t, ctx, reattachedClient, "quota-cas"), owner, "ensure-"+quotaBinding+"-excess"); !isRemoteCode(err, kubernetes.CodeResourceExhausted) {
		t.Fatal("retained capacity did not reject excess allocation:", remoteErrorCode(err))
	}
	logQualificationStage(t, &stageStarted, "reinstall_and_reattach", "stale_authority_restore")

	// The old manifest still has valid key material, windows, and clients. Only
	// its generation is older, so admission refuses it and the provider keeps serving.
	for _, stale := range []map[string]any{
		{"data": map[string]string{"manifest.json": oldManifest}},
		{
			"metadata": map[string]any{"annotations": map[string]string{
				securityGenerationAnnotation: currentGeneration,
			}},
			"data": map[string]string{"manifest.json": oldManifest},
		},
	} {
		patch, err := json.Marshal(stale)
		if err != nil {
			t.Fatal(err)
		}
		out, err := command(
			ctx,
			kubeconfig,
			"patch",
			"configmap/mecatl-execution-security-manifest",
			"-n", namespace,
			"--type=merge",
			"-p", string(patch),
		).CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte("ValidatingAdmissionPolicy")) {
			t.Fatalf("stale security manifest was not refused by admission: %v", err)
		}
	}
	live := lifetimeConfigMap(ctx, t, kubeconfig, upgradedManifest.Name)
	if !reflect.DeepEqual(live.Data, upgradedManifest.Data) {
		t.Fatal("refused stale manifest changed the current policy")
	}
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2)
	restoredClient, _ := productionClient(t, ctx, state, kubeconfig)
	waitReady(t, ctx, restoredClient, owner, binding, attached.Environment)
	logQualificationStage(t, &stageStarted, "stale_authority_restore", "publish_new_revision")

	definitions := goTemplate["revisions"].(map[string]any)
	oldExecution := definitions[oldRevision].(map[string]any)["execution"].(map[string]any)
	newExecution := make(map[string]any, len(oldExecution))
	for key, value := range oldExecution {
		newExecution[key] = value
	}
	newExecution["maxCommandDuration"] = "4m"
	canonicalInput, err := json.Marshal(newExecution)
	if err != nil {
		t.Fatal(err)
	}
	var spec kubeprovider.ProfileSpec
	if err := yaml.Unmarshal(canonicalInput, &spec); err != nil {
		t.Fatal(err)
	}
	newRevision, err := kubeprovider.CanonicalTemplateRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	if newRevision == oldRevision {
		t.Fatal("new recipe did not change revision")
	}
	definitions[newRevision] = map[string]any{"execution": newExecution}
	goTemplate["default"] = newRevision
	writeValues := func() {
		t.Helper()
		content, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(valuesPath, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restoreDefaultChoice = func() error {
		goTemplate["default"] = oldRevision
		delete(definitions[oldRevision].(map[string]any), "deprecated")
		content, err := json.Marshal(values)
		if err != nil {
			return err
		}
		return os.WriteFile(valuesPath, content, 0o600)
	}
	writeValues()
	if err := restore(ctx); err != nil {
		t.Fatal("publish additive execution revision:", err)
	}
	published := func(c *kubeclient.Client) bool {
		_, err := c.ValidateTemplate(ctx, "go", newRevision)
		return err == nil
	}
	waitReplicasConverge(t, ctx, state, kubeconfig, "publish revision", published)
	newClient, _ := productionClient(t, ctx, state, kubeconfig)
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	issuerForward := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	aliceToken := fixtureToken(t, ctx, issuerForward.addr, filepath.Join(state, "pki"), "alice")
	issuerForward.stop()
	agentForward := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agentForward.stop()
	status, publicCatalog := request(t, ctx, "GET", "http://"+agentForward.addr+"/v1/execution-templates", aliceToken, nil)
	if status != 200 || !bytes.Contains(publicCatalog, []byte(newRevision)) || !bytes.Contains(publicCatalog, []byte(oldRevision)) {
		t.Fatal("authenticated public catalog did not publish both retained revisions")
	}
	newSession := createSession(t, ctx, agentForward.addr, aliceToken, newRevision)
	newRef := environmentForBinding(t, ctx, kubeconfig, newSession)
	if newRef == attached.Environment {
		t.Fatal("new public revision reused the old allocation")
	}
	newOwner := kubernetes.Owner{Issuer: owner.Issuer, Subject: "alice"}
	if got := waitReady(t, ctx, newClient, newOwner, newSession, newRef); got.Environment != newRef {
		t.Fatal("new public revision failed to bind")
	}
	oldReady := waitReady(t, ctx, newClient, owner, binding, attached.Environment)
	oldRun, done := acquireRun(t, ctx, newClient, owner, binding, oldReady, "historical-revision-shell")
	waitFileContent(t, ctx, newClient, oldRun, "helm-sentinel", "retained-helm-data\n", "historical template after provider restart")
	shell, err := runCommand(ctx, newClient, oldRun, "go version", 30*time.Second)
	if err != nil || shell.ExitCode != 0 {
		t.Fatal("historical revision lost its bound Shell")
	}
	done()

	// Only new binds are blocked by deprecation; old exact references and the
	// PVC remain readable after another provider restart.
	definitions[oldRevision].(map[string]any)["deprecated"] = true
	writeValues()
	if err := restore(ctx); err != nil {
		t.Fatal("deprecate historical revision:", err)
	}
	deprecated := func(c *kubeclient.Client) bool {
		_, err := c.ValidateTemplate(ctx, "go", oldRevision)
		return isRemoteCode(err, kubernetes.CodeNotFound)
	}
	waitReplicasConverge(t, ctx, state, kubeconfig, "deprecate revision", deprecated)
	deprecatedClient, _ := productionClient(t, ctx, state, kubeconfig)
	waitAgentCatalog(t, ctx, agentForward.addr, aliceToken)
	countsBeforeRejectedBind := map[string]int{}
	identities := func(resource string, args ...string) map[string]string {
		t.Helper()
		query := append([]string{"get", resource, "-n", namespace, "-o", "json"}, args...)
		var listing struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
					UID  string `json:"uid"`
				} `json:"metadata"`
			} `json:"items"`
		}
		if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, query...), &listing); err != nil {
			t.Fatal("decode existing runtime identities:", err)
		}
		result := make(map[string]string, len(listing.Items))
		for _, item := range listing.Items {
			if item.Metadata.UID == "" {
				t.Fatal("existing runtime identity has no UID")
			}
			result[item.Metadata.Name] = item.Metadata.UID
		}
		return result
	}
	beforeIdentities := map[string]map[string]string{
		"executionenvironments.execution.mecatl.dev": identities("executionenvironments.execution.mecatl.dev"),
		"persistentvolumeclaims":                     identities("persistentvolumeclaims"),
		"pods":                                       identities("pods", "-l", "execution.mecatl.dev/environment"),
	}
	for _, resource := range []string{"executionenvironments.execution.mecatl.dev", "persistentvolumeclaims", "pods"} {
		countsBeforeRejectedBind[resource] = resourceCount(t, ctx, kubeconfig, resource)
	}
	if _, err := deprecatedClient.EnsureTemplate(ctx, "deprecated-new-binding", "go", oldRevision, owner, "deprecated-ensure"); remoteErrorCode(err) != string(kubernetes.CodeNotFound) {
		t.Fatal("deprecated revision accepted a new allocation")
	}
	deprecatedRequest, err := json.Marshal(map[string]any{"execution": map[string]any{"template": map[string]string{"id": "go", "revision": oldRevision}}})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := request(t, ctx, "POST", "http://"+agentForward.addr+"/v1/sessions", aliceToken, deprecatedRequest); status != 404 {
		t.Fatalf("deprecated public template bind status=%d", status)
	}
	for resource, before := range countsBeforeRejectedBind {
		if after := resourceCount(t, ctx, kubeconfig, resource); after != before {
			t.Fatalf("list/change/rejected bind changed %s count: %d -> %d", resource, before, after)
		}
	}
	for resource, before := range beforeIdentities {
		args := []string{}
		if resource == "pods" {
			args = []string{"-l", "execution.mecatl.dev/environment"}
		}
		if after := identities(resource, args...); !reflect.DeepEqual(after, before) {
			t.Fatalf("list/change/rejected bind replaced existing %s identity", resource)
		}
	}
	if got := waitReady(t, ctx, deprecatedClient, owner, binding, attached.Environment); got.Environment != attached.Environment {
		t.Fatal("deprecation broke an existing exact reference")
	}
	if uid := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID).PVCUID; uid != before.PVCUID {
		t.Fatal("revision publication/deprecation replaced retained PVC")
	}
	// Exercise revocation only on the disposable allocation of the newly
	// published revision. Make the old revision eligible again as the default,
	// then revoke the active non-default revision across a Helm/provider restart.
	goTemplate["default"] = oldRevision
	delete(definitions[oldRevision].(map[string]any), "deprecated")
	newReady := waitReady(t, ctx, deprecatedClient, newOwner, newSession, newRef)
	claim, err := deprecatedClient.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: newReady.Environment, Owner: newOwner, BindingID: newSession, RunID: "helm-revoked-active", OperationID: "helm-revoked-active", TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal("acquire revocation proof run:", remoteErrorCode(err))
	}
	active := kubernetes.RequestContext{Environment: claim.Environment, Owner: newOwner, BindingID: newSession, RunID: claim.RunID, ClaimID: claim.ClaimID, Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration}
	type commandOutcome struct {
		result tool.CommandResult
		err    error
	}
	commandDone := make(chan commandOutcome, 1)
	go func() {
		result, err := runCommand(
			ctx,
			deprecatedClient,
			active,
			"printf 'running\\n' > revoke-running; sleep 220",
			4*time.Minute,
		)
		commandDone <- commandOutcome{result: result, err: err}
	}()
	newPod := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "execution.mecatl.dev/environment="+newRef.ID, "-o", "jsonpath={.items[0].metadata.name}")
	startDeadline := time.Now().Add(30 * time.Second)
	for {
		marker, err := command(ctx, kubeconfig, "exec", "-n", namespace, newPod, "--", "cat", "/workspace/revoke-running").CombinedOutput()
		if err == nil && string(marker) == "running\n" {
			break
		}
		if time.Now().After(startDeadline) || ctx.Err() != nil {
			t.Fatal("active command did not start before revocation")
		}
		time.Sleep(time.Second)
	}
	newStatus := readExecutionStatus(t, ctx, kubeconfig, newRef.ID)
	definitions[newRevision].(map[string]any)["revoked"] = true
	writeValues()
	if err := restore(ctx); err != nil {
		t.Fatal("revoke actively used revision through Helm:", err)
	}
	revokedClient, _ := productionClient(t, ctx, state, kubeconfig)
	// Revocation retains the Pod finalizer as evidence; require kubelet termination, not deletion.
	waitExecutorTerminal(ctx, t, kubeconfig, newRef.ID, newStatus.PodUID)
	select {
	case out := <-commandDone:
		if out.err == nil && out.result.ExitCode == 0 {
			t.Fatal("revoked active command completed successfully")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("revoked active command was not canceled after executor termination")
	}
	if uid := readExecutionStatus(t, ctx, kubeconfig, newRef.ID).PVCUID; uid != newStatus.PVCUID || uid == "" {
		t.Fatal("revocation changed retained workspace PVC")
	}
	if _, err := revokedClient.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: newRef, Owner: newOwner, BindingID: newSession}, Purpose: kubernetes.PurposeSession}); err == nil {
		t.Fatal("revoked allocation reattached")
	}
	if _, err := revokedClient.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: newRef, Owner: newOwner, BindingID: newSession, RunID: "revoked-new-run", OperationID: "revoked-new-run", TTL: time.Minute}); err == nil {
		t.Fatal("revoked allocation admitted a new run")
	}
	if _, err := revokedClient.Workspace(active).Read(ctx, "revoke-running"); err == nil {
		t.Fatal("revoked allocation admitted file access")
	}
	// The python template has only one published revision. Remove its default and
	// revoke that last revision through the real Helm ConfigMap/provider restart.
	python := values["templates"].(map[string]any)["python"].(map[string]any)
	pythonRevision := python["default"].(string)
	pythonBinding := "helm-sole-revocation"
	pythonAllocation, err := revokedClient.EnsureTemplate(ctx, pythonBinding, "python", pythonRevision, owner, "helm-sole-ensure")
	if err != nil {
		t.Fatal("create retained sole-revision allocation:", err)
	}
	pythonRef := pythonAllocation.Environment
	pythonReady := waitReady(t, ctx, revokedClient, owner, pythonBinding, pythonRef)
	pythonPVC := readExecutionStatus(t, ctx, kubeconfig, pythonReady.Environment.ID).PVCUID
	delete(python, "default")
	python["revisions"].(map[string]any)[pythonRevision].(map[string]any)["revoked"] = true
	writeValues()
	if err := restore(ctx); err != nil {
		t.Fatal("revoke sole revision through Helm:", err)
	}
	soleRevoked := func(c *kubeclient.Client) bool {
		_, err := c.ValidateTemplate(ctx, "python", pythonRevision)
		return isRemoteCode(err, kubernetes.CodeNotFound)
	}
	waitReplicasConverge(t, ctx, state, kubeconfig, "revoke sole revision", soleRevoked)
	soleClient, _ := productionClient(t, ctx, state, kubeconfig)
	if _, err := soleClient.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: pythonRef, Owner: owner, BindingID: pythonBinding}, Purpose: kubernetes.PurposeSession}); err == nil {
		t.Fatal("revoked sole revision reattached")
	}
	if got := readExecutionStatus(t, ctx, kubeconfig, pythonRef.ID).PVCUID; got != pythonPVC || got == "" {
		t.Fatal("sole revision revocation lost retained PVC")
	}
	logQualificationStage(t, &stageStarted, "publish_new_revision", "cleanup")
	// No forced cleanup or finalizer removal: the explicit test-cluster owner
	// controls final disposal.
}

func requireOwnedHelmFixture(t *testing.T, state, kubeconfig string) {
	t.Helper()
	ownership, err := os.ReadFile(filepath.Join(state, "ownership"))
	if err != nil {
		t.Fatal("lifetime test requires fixture ownership record")
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(string(ownership), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			fields[key] = value
		}
	}
	cluster := fields["cluster"]
	if !strings.HasPrefix(cluster, "mecatl-execution-qual-") || fields["context"] != "kind-"+cluster || fields["context"] != os.Getenv("MECATL_KUBE_CONTEXT") || fields["kubeconfig"] != kubeconfig || fields["namespace"] != namespace || fields["profile"] != "production" {
		t.Fatal("lifetime test refuses non-owned cluster/context/namespace")
	}
}

func lifetimeConfigMap(ctx context.Context, t *testing.T, kubeconfig, name string) corev1.ConfigMap {
	t.Helper()
	var cm corev1.ConfigMap
	if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, "get", "configmap", name, "-n", namespace, "-o", "json"), &cm); err != nil {
		t.Fatal("decode nonsecret lifetime ConfigMap")
	}
	if cm.UID == "" || cm.Labels["app.kubernetes.io/managed-by"] != "Helm" || cm.Annotations["meta.helm.sh/release-name"] != "mecatl-execution" || cm.Annotations["meta.helm.sh/release-namespace"] != namespace {
		t.Fatal("refuse foreign lifetime ConfigMap", name)
	}
	return cm
}

func lifetimePolicies(ctx context.Context, t *testing.T, kubeconfig string) map[string]networkingv1.NetworkPolicy {
	t.Helper()
	var list networkingv1.NetworkPolicyList
	if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, "get", "networkpolicy", "-n", namespace, "-o", "json"), &list); err != nil {
		t.Fatal("decode lifetime policies")
	}
	result := map[string]networkingv1.NetworkPolicy{}
	for _, p := range list.Items {
		if p.Name == "mecatl-execution-workload-default-deny" || strings.HasPrefix(p.Name, "mecatl-execution-profile-") {
			result[p.Name] = p
		}
	}
	return result
}

func assertLifetimeRetained(ctx context.Context, t *testing.T, kubeconfig string, cms map[string]corev1.ConfigMap, policies map[string]networkingv1.NetworkPolicy) {
	t.Helper()
	for name, before := range cms {
		after := lifetimeConfigMap(ctx, t, kubeconfig, name)
		if before.UID != after.UID || !reflect.DeepEqual(before.Data, after.Data) {
			t.Fatal("retained ConfigMap identity/data changed", name)
		}
	}
	live := lifetimePolicies(ctx, t, kubeconfig)
	if len(live) != len(policies) {
		t.Fatal("retained policy set changed")
	}
	for name, before := range policies {
		after := live[name]
		if before.UID != after.UID || !reflect.DeepEqual(before.Spec, after.Spec) {
			t.Fatal("retained policy identity/confinement changed", name)
		}
	}
}

func lifetimeProbe(ctx context.Context, t *testing.T, kubeconfig, pod, endpoint string, want int) {
	t.Helper()
	cmd := command(ctx, kubeconfig, "exec", "-n", namespace, pod, "--", "/workspace/helm-probe", endpoint)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	err := cmd.Run()
	if want == 0 && err == nil {
		return
	}
	var exit *exec.ExitError
	if want != 0 && errors.As(err, &exit) && exit.ExitCode() == want {
		return
	}
	t.Fatalf("retained executor network probe did not produce exit %d", want)
}

func quiesceLifetimeProvider(ctx context.Context, kubeconfig string) error {
	cmd := command(ctx, kubeconfig, "get", "deployment/mecatl-execution", "-n", namespace, "--ignore-not-found", "-o", "json")
	var out lifetimeOutput
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("read owned provider deployment: %w", err)
	}
	if out.Len() == 0 {
		return nil
	}
	var deployment struct {
		Metadata struct{ Labels, Annotations map[string]string }
	}
	if err := json.Unmarshal(out.Bytes(), &deployment); err != nil {
		return errors.New("decode owned provider deployment")
	}
	if deployment.Metadata.Labels["app.kubernetes.io/managed-by"] != "Helm" || deployment.Metadata.Annotations["meta.helm.sh/release-name"] != "mecatl-execution" || deployment.Metadata.Annotations["meta.helm.sh/release-namespace"] != namespace {
		return errors.New("refuse to quiesce a foreign provider deployment")
	}
	if err := command(ctx, kubeconfig, "scale", "deployment/mecatl-execution", "-n", namespace, "--replicas=0").Run(); err != nil {
		return fmt.Errorf("quiesce owned provider: %w", err)
	}
	if err := command(ctx, kubeconfig, "wait", "--for=delete", "pod", "-n", namespace, "-l", "app.kubernetes.io/name=mecatl-execution", "--timeout=2m").Run(); err != nil {
		return fmt.Errorf("wait for provider quiescence: %w", err)
	}
	return nil
}

func helmLifetime(ctx context.Context, kubeconfig string, args ...string) ([]byte, error) {
	if helmLifecycleMutation(args) {
		versionArgs := []string{"version", "--template", "{{.Version}}"}
		cmd := fixtureCommand(ctx, "helm", versionArgs...)
		cmd.Env = cleanEnv()
		version, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("detect Helm version: %w", err)
		}
		major, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(string(version)), "v"), ".")
		if major == "4" {
			// Helm 4 defaults chart lifecycle writes to server-side apply. Use
			// client-side mode so reviewed external ConfigMap rotation and the
			// following chart update do not contend for field ownership.
			args = append(args, "--server-side=false")
		}
	}
	full := append([]string{"--kubeconfig", kubeconfig, "--kube-context", os.Getenv("MECATL_KUBE_CONTEXT"), "--namespace", namespace}, args...)
	cmd := fixtureCommand(ctx, "helm", full...)
	cmd.Env = cleanEnv()
	var out, stderr lifetimeOutput
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("Helm %s failed: %w (output suppressed)", args[0], err)
	}
	return out.Bytes(), nil
}

func helmLifecycleMutation(args []string) bool {
	if len(args) == 0 || args[0] != "install" && args[0] != "upgrade" {
		return false
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--dry-run") {
			return false
		}
	}
	return true
}

func TestHelmLifetimeSelectsClientSideWritesOnlyForHelm4(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		args        []string
		wantVersion bool
		wantFlag    bool
	}{
		{name: "Helm 4 upgrade", version: "v4.0.0", args: []string{"upgrade", "mecatl-execution", "chart"}, wantVersion: true, wantFlag: true},
		{name: "Helm 3 install", version: "v3.16.4", args: []string{"install", "mecatl-execution", "chart"}, wantVersion: true},
		{name: "Helm 4 server dry run", version: "v4.0.0", args: []string{"install", "mecatl-execution", "chart", "--dry-run=server"}},
		{name: "Helm 4 read", version: "v4.0.0", args: []string{"get", "values", "mecatl-execution"}},
		{name: "Helm 4 uninstall", version: "v4.0.0", args: []string{"uninstall", "mecatl-execution"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "calls")
			script := fmt.Sprintf("#!/bin/sh\nset -eu\nprintf '%%s\\n' \"$*\" >> %q\nif [ \"$1\" = version ]; then printf '%%s\\n' %q; fi\n", marker, tc.version)
			if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MECATL_EXECUTION_K8S_TOOLBOX", "")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if _, err := helmLifetime(t.Context(), "fixture-kubeconfig", tc.args...); err != nil {
				t.Fatal(err)
			}
			calls, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			got := string(calls)
			if strings.Contains(got, "version --template {{.Version}}") != tc.wantVersion {
				t.Fatalf("version probe mismatch: %q", got)
			}
			if strings.Contains(got, "--server-side=false") != tc.wantFlag {
				t.Fatalf("client-side mode mismatch: %q", got)
			}
		})
	}
}

func TestLifetimeOutputRejectsOversizedArtifacts(t *testing.T) {
	var out lifetimeOutput
	if _, err := io.Copy(&out, strings.NewReader(strings.Repeat("x", 1<<20))); err != nil || out.Len() != 1<<20 {
		t.Fatal("bounded output did not accept its exact limit")
	}
	if _, err := io.Copy(&out, strings.NewReader("overflow")); err == nil || out.Len() != 1<<20 {
		t.Fatal("output exceeded its bound through io.Copy")
	}
}

type lifetimeOutput struct{ buffer bytes.Buffer }

func (b *lifetimeOutput) Len() int      { return b.buffer.Len() }
func (b *lifetimeOutput) Bytes() []byte { return b.buffer.Bytes() }

func (b *lifetimeOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 1<<20 {
		return 0, errors.New("lifetime output exceeds 1 MiB")
	}
	return b.buffer.Write(p)
}

const securityGenerationAnnotation = kubeprovider.SecurityGenerationAnnotation

// maxRolloutOutage bounds a mecak8s catalog outage while the provider rolls. It allows for
// gRPC reconnect backoff on a loaded cluster; minReady is the strict serving check.
const maxRolloutOutage = time.Minute

type rolloutObservation struct {
	samples, minReady int
	mixed             bool
	maxOutage         time.Duration
}

// record adds one sample of serving provider Pods; mixed needs both images Ready at once.
func (o *rolloutObservation) record(serving map[string]string, oldImage, newImage string) {
	if o.samples == 0 || len(serving) < o.minReady {
		o.minReady = len(serving)
	}
	o.samples++
	var old, upgraded bool
	for _, image := range serving {
		old = old || image == oldImage
		upgraded = upgraded || image == newImage
	}
	o.mixed = o.mixed || old && upgraded
}

// monitorProviderRollout samples provider Pods and a mecak8s catalog read, which crosses the
// in-cluster Service, until the returned stop function is called.
func monitorProviderRollout(
	ctx context.Context,
	kubeconfig string,
	agentAddr string,
	token string,
	oldImage string,
	newImage string,
) func() rolloutObservation {
	ctx, cancel := context.WithCancel(ctx)
	var (
		wg        sync.WaitGroup
		observed  rolloutObservation
		maxOutage time.Duration
	)
	wg.Go(func() {
		for {
			if pods, err := providerPods(ctx, kubeconfig); err == nil {
				observed.record(servingProviders(pods), oldImage, newImage)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	wg.Go(func() {
		var failingSince time.Time
		for {
			now := time.Now()
			if catalogReachable(ctx, agentAddr, token) {
				failingSince = time.Time{}
			} else if ctx.Err() == nil {
				if failingSince.IsZero() {
					failingSince = now
				}
				maxOutage = max(maxOutage, now.Sub(failingSince))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	})
	return func() rolloutObservation {
		cancel()
		wg.Wait()
		observed.maxOutage = maxOutage
		return observed
	}
}

func providerPods(ctx context.Context, kubeconfig string) ([]corev1.Pod, error) {
	out, err := command(
		ctx,
		kubeconfig,
		"get",
		"pods",
		"-n",
		namespace,
		"-l",
		"app.kubernetes.io/name=mecatl-execution",
		"-o",
		"json",
	).Output()
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := json.Unmarshal(out, &pods); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// servingProviders maps each Ready, non-terminating provider Pod to its provider image.
func servingProviders(pods []corev1.Pod) map[string]string {
	serving := map[string]string{}
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady {
				ready = condition.Status == corev1.ConditionTrue
			}
		}
		for _, container := range pod.Spec.Containers {
			if ready && container.Name == "provider" {
				serving[pod.Name] = container.Image
			}
		}
	}
	return serving
}

func catalogReachable(ctx context.Context, agentAddr, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	url := "http://" + agentAddr + "/v1/execution-templates"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode == http.StatusOK
}

// rolledOut reports whether exactly two provider Pods exist and both serve image.
func rolledOut(pods []corev1.Pod, image string) bool {
	serving := servingProviders(pods)
	if len(pods) != 2 || len(serving) != 2 {
		return false
	}
	for _, got := range serving {
		if got != image {
			return false
		}
	}
	return true
}

func waitProviderRolledOut(ctx context.Context, kubeconfig, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		if pods, err := providerPods(ctx, kubeconfig); err == nil && rolledOut(pods, want) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("provider did not roll out to %s", want)
		case <-time.After(time.Second):
		}
	}
}

// reconcilerLeaseName is the k8slease object name of kubeprovider.LeaderLeaseID.
func reconcilerLeaseName() string {
	sum := sha256.Sum256([]byte(kubeprovider.LeaderLeaseID))
	return "mecatl-lease-" + hex.EncodeToString(sum[:])[:40]
}

// leaderRuns reports whether holder, a hostname-prefixed identity, is a serving Pod on image.
func leaderRuns(holder string, pods []corev1.Pod, image string) bool {
	for name, got := range servingProviders(pods) {
		if strings.HasPrefix(holder, name+"-") && got == image {
			return true
		}
	}
	return false
}

func waitUpgradedLeader(t *testing.T, ctx context.Context, kubeconfig, image string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		out, err := command(
			ctx,
			kubeconfig,
			"get",
			"lease/"+reconcilerLeaseName(),
			"-n",
			namespace,
			"-o",
			"jsonpath={.spec.holderIdentity}",
		).Output()
		pods, podsErr := providerPods(ctx, kubeconfig)
		if err == nil && podsErr == nil && leaderRuns(strings.TrimSpace(string(out)), pods, image) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("reconciler leadership did not pass to an upgraded provider Pod")
}

// waitReplicasConverge polls each provider replica until it has applied a catalog change.
func waitReplicasConverge(
	t *testing.T,
	ctx context.Context,
	state string,
	kubeconfig string,
	what string,
	converged func(*kubeclient.Client) bool,
) {
	t.Helper()
	replicas, _ := productionReplicaClients(t, ctx, state, kubeconfig)
	deadline := time.Now().Add(90 * time.Second)
	for i, client := range replicas {
		for !converged(client) {
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatalf("provider replica %d did not converge after %s", i, what)
			}
			time.Sleep(time.Second)
		}
	}
}

func TestRolloutObservationRequiresBothReleasesServing(t *testing.T) {
	pod := func(name, image string, ready, terminating bool) corev1.Pod {
		p := corev1.Pod{}
		p.Name = name
		p.Spec.Containers = []corev1.Container{{Name: "provider", Image: image}}
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
		if terminating {
			p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}
		return p
	}
	var o rolloutObservation
	oldA, oldB := pod("old-a", "old", true, false), pod("old-b", "old", true, false)
	stoppingA, startingA := pod("old-a", "old", true, true), pod("new-a", "new", false, false)
	for _, sample := range [][]corev1.Pod{
		{oldA, oldB},
		{oldA, oldB, startingA},
		{stoppingA, oldB, startingA},
	} {
		o.record(servingProviders(sample), "old", "new")
	}
	if o.mixed || o.minReady != 1 || o.samples != 3 {
		t.Fatalf("starting or terminating Pods counted as serving: %+v", o)
	}
	rollout := []corev1.Pod{stoppingA, oldB, pod("new-a", "new", true, false)}
	o.record(servingProviders(rollout), "old", "new")
	if !o.mixed || o.minReady != 1 {
		t.Fatalf("both releases serving was not observed: %+v", o)
	}
	done := []corev1.Pod{pod("new-a", "new", true, false), pod("new-b", "new", true, false)}
	if rolledOut(rollout, "new") || !rolledOut(done, "new") || rolledOut(done, "old") ||
		rolledOut(append(done, stoppingA), "new") {
		t.Fatal("rollout completion misjudged")
	}
	if !leaderRuns("new-b-0a1b2c3d", done, "new") || leaderRuns("old-b-0a1b2c3d", rollout, "new") ||
		leaderRuns("new-a-0a1b2c3d", done, "old") {
		t.Fatal("leader image misjudged")
	}
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func TestReconcilerLeaseNameMatchesElection(t *testing.T) {
	clientset := fake.NewClientset()
	lease := k8slease.New(clientset, namespace, 0, wallClock{})
	_, err := lease.Acquire(t.Context(), kubeprovider.LeaderLeaseID, "pod-0a1b2c3d")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoordinationV1().Leases(namespace).Get(
		t.Context(),
		reconcilerLeaseName(),
		metav1.GetOptions{},
	); err != nil {
		t.Fatal("reconciler Lease is not where the qualification looks:", err)
	}
}
