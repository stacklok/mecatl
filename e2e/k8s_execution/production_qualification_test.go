//go:build kind_execution_e2e

package k8s_execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
)

func requireProduction(t *testing.T) (string, string, context.Context, context.CancelFunc) {
	t.Helper()
	if os.Getenv("MECATL_EXECUTION_QUAL_PROFILE") != "production" {
		t.Skip("production qualification profile only")
	}
	state := os.Getenv("MECATL_EXECUTION_QUAL_STATE")
	if state == "" {
		t.Fatal("MECATL_EXECUTION_QUAL_STATE is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	return state, filepath.Join(state, "kubeconfig"), ctx, cancel
}

func productionClient(t *testing.T, ctx context.Context, state, kubeconfig string) (*kubeclient.Client, *forward) {
	t.Helper()
	return productionClientAs(t, ctx, state, kubeconfig, "mecak8s")
}

// productionClientAs connects with the named fixture client identity. Intents are
// client-scoped, so a test that must hold a synthetic intent open uses an identity
// other than mecak8s: the deployed mecak8s reconciler confirms its client's
// pending deletes whose binding has no durable session.
func productionClientAs(t *testing.T, ctx context.Context, state, kubeconfig, identity string) (*kubeclient.Client, *forward) {
	t.Helper()
	f := portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	tlsConfig := loadTLS(t, filepath.Join(state, "pki"), identity, "mecatl-execution.execution-qualification.svc.cluster.local")
	client, err := kubeclient.New(f.addr, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	waitProviderRPCReady(t, ctx, client, f.addr, tlsConfig)
	t.Cleanup(func() { client.Close() })
	return client, f
}

func productionReplicaClients(t *testing.T, ctx context.Context, state, kubeconfig string) ([2]*kubeclient.Client, [2]string) {
	t.Helper()
	pods := liveProviderPods(t, ctx, kubeconfig)
	if pods.Items[0].UID == "" || pods.Items[1].UID == "" || pods.Items[0].UID == pods.Items[1].UID {
		t.Fatal("provider replica Pod UIDs are missing or identical")
	}
	var clients [2]*kubeclient.Client
	var podUIDs [2]string
	for i := range clients {
		forward := portForward(t, ctx, kubeconfig, "pod/"+pods.Items[i].Name, 8443)
		client, err := kubeclient.New(forward.addr, loadTLS(t, filepath.Join(state, "pki"), "mecak8s", "mecatl-execution.execution-qualification.svc.cluster.local"))
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = client
		podUIDs[i] = string(pods.Items[i].UID)
		t.Cleanup(func() { client.Close() })
	}
	return clients, podUIDs
}

// liveProviderPods waits out replicas still terminating from a prior rollout.
func liveProviderPods(t *testing.T, ctx context.Context, kubeconfig string) corev1.PodList {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var pods, live corev1.PodList
		raw := runKubectl(
			t,
			ctx,
			kubeconfig,
			"get", "pods",
			"-n", namespace,
			"-l", "app.kubernetes.io/name=mecatl-execution",
			"-o", "json",
		)
		err := json.Unmarshal(raw, &pods)
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp == nil {
				live.Items = append(live.Items, pod)
			}
		}
		if err == nil && len(live.Items) == 2 {
			return live
		}
		if time.Now().After(deadline) {
			t.Fatalf(
				"decode two provider replicas: pods=%d live=%d err=%v",
				len(pods.Items),
				len(live.Items),
				err,
			)
		}
		time.Sleep(time.Second)
	}
}

func createProductionEnvironment(t *testing.T, ctx context.Context, c *kubeclient.Client, suffix string) (kubernetes.Owner, string, kubernetes.AttachEnvironmentResponse) {
	t.Helper()
	owner := kubernetes.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: "production-" + suffix}
	binding := fmt.Sprintf("production-%s-%d", suffix, time.Now().UnixNano())
	op := "ensure-" + binding
	ensured, err := c.EnsureTemplate(ctx, binding, "go", kindTemplateRevision(t, ctx, c, "go"), owner, op)
	if err != nil {
		t.Fatalf("ensure production environment: %v", err)
	}
	if err := c.CommitReference(ctx, kubernetes.ReferenceRequest{Environment: ensured.Environment, Owner: owner, BindingID: binding, OperationID: op}); err != nil {
		t.Fatalf("commit production reference: %v", err)
	}
	return owner, binding, waitReady(t, ctx, c, owner, binding, ensured.Environment)
}

func TestKindExecutionProductionNetworkPolicyEnforced(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClient(t, ctx, state, kubeconfig)
	owner, binding, attached := createProductionEnvironment(t, ctx, client, "network")
	rc, release := acquireRunWithTTL(t, ctx, client, owner, binding, attached, fmt.Sprintf("network-%d", time.Now().UnixNano()), kubernetes.MaxRunTTL)
	defer release()

	assertProductionExecutorPod(t, ctx, kubeconfig, attached.Environment.ID)
	probeSource := []byte("package main\nimport (\"net\";\"os\";\"time\")\nfunc main(){c,e:=net.DialTimeout(\"tcp\",os.Args[1],2*time.Second);if e!=nil{os.Exit(42)};c.Close()}\n")
	if _, err := client.Workspace(rc).CreateFile(ctx, "network_probe.go", probeSource); err != nil {
		t.Fatalf("install network probe in owned workspace: %v", err)
	}
	build := "go build -o network-probe network_probe.go"
	built, err := runCommand(ctx, client, rc, build, 2*time.Minute)
	if err != nil || built.ExitCode != 0 {
		t.Fatalf("build network probe: exit=%d err=%v", built.ExitCode, err)
	}
	fixtureIP := kubeValue(t, ctx, kubeconfig, "get", "pod/network-fixture", "-n", namespace, "-o", "jsonpath={.status.podIP}")
	if out := runOwnedProbe(t, ctx, client, rc, fixtureIP+":8080"); out.ExitCode != 0 {
		t.Fatal("profile-specific package endpoint was not reachable")
	}
	providerIP := kubeValue(t, ctx, kubeconfig, "get", "service/mecatl-execution", "-n", namespace, "-o", "jsonpath={.spec.clusterIP}")
	peerIP := kubeValue(t, ctx, kubeconfig, "get", "pod/network-intruder", "-n", namespace, "-o", "jsonpath={.status.podIP}")
	for name, endpoint := range map[string]string{
		"provider": providerIP + ":8443", "api": "10.96.0.1:443", "peer": peerIP + ":8080",
		"dns": "10.96.0.10:53", "metadata": "169.254.169.254:80", "internet": "1.1.1.1:443",
	} {
		out := runOwnedProbe(t, ctx, client, rc, endpoint)
		if out.ExitCode != 42 {
			t.Fatalf("default-denied executor probe %s exit=%d, want 42", name, out.ExitCode)
		}
	}

	out, err := command(ctx, kubeconfig, "exec", "-n", namespace, "pod/network-intruder", "--", "/ko-app/netprobe", "-target", providerIP+":8443", "-timeout", "2s").CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("unrelated pod denial exit proof=%q err=%v, want 42", strings.TrimSpace(string(out)), err)
	}
	executorIP := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace,
		"-l", "execution.mecatl.dev/environment="+attached.Environment.ID,
		"-o", "jsonpath={.items[0].status.podIP}")
	server := net.JoinHostPort(executorIP, strconv.Itoa(kubernetes.ExecutorServerPort))
	out, err = command(ctx, kubeconfig, "exec", "-n", namespace, "pod/network-intruder", "--",
		"/ko-app/netprobe", "-target", server, "-timeout", "2s").CombinedOutput()
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("unrelated pod reached the executor server: %q err=%v", out, err)
	}
	if code := probeFromProvider(t, ctx, kubeconfig, server); code != "0" {
		t.Fatalf("provider could not reach the executor server: exit %s", code)
	}
	if got := resourceCount(t, ctx, kubeconfig, "pods -l app.kubernetes.io/name=mecatl-execution"); got != 2 {
		t.Fatalf("ready provider replicas=%d, want 2", got)
	}
}

// probeFromProvider dials target from a provider Pod's network namespace
// through an ephemeral container, and returns the probe's exit code.
func probeFromProvider(t *testing.T, ctx context.Context, kubeconfig, target string) string {
	t.Helper()
	provider := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace,
		"-l", "app.kubernetes.io/name=mecatl-execution",
		"--field-selector=status.phase=Running",
		"-o", "jsonpath={.items[0].metadata.name}")
	image := kubeValue(t, ctx, kubeconfig, "get", "pod/network-intruder", "-n", namespace,
		"-o", "jsonpath={.spec.containers[0].image}")
	name := fmt.Sprintf("server-probe-%d", time.Now().UnixNano())
	runKubectl(t, ctx, kubeconfig, "debug", "-n", namespace, "pod/"+provider,
		"--profile=restricted", "--image="+image, "--container="+name, "--attach=false",
		"--", "/ko-app/netprobe", "-target", target, "-timeout", "2s")
	exitCode := fmt.Sprintf("jsonpath={.status.ephemeralContainerStatuses"+
		"[?(@.name==%q)].state.terminated.exitCode}", name)
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); {
		if code := kubeValue(t, ctx, kubeconfig, "get", "pod/"+provider, "-n", namespace,
			"-o", exitCode); code != "" {
			return code
		}
		time.Sleep(time.Second)
	}
	t.Fatal("provider probe container did not finish")
	return ""
}

func TestKindExecutionProductionExecutorServerRestartsInPlace(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClient(t, ctx, state, kubeconfig)
	owner, binding, attached := createProductionEnvironment(t, ctx, client, "restart")
	runID := fmt.Sprintf("restart-%d", time.Now().UnixNano())
	rc, release := acquireRunWithTTL(
		t,
		ctx,
		client,
		owner,
		binding,
		attached,
		runID,
		kubernetes.MaxRunTTL,
	)
	release = cleanupOnce(release)
	defer release()
	files := client.Workspace(rc)
	if _, err := files.CreateFile(ctx, "restart-sentinel.txt", []byte("kept\n")); err != nil {
		t.Fatal(err)
	}
	assertRestartShell(ctx, t, client, rc, "before restart")
	id := attached.Environment.ID
	before := readExecutionStatus(t, ctx, kubeconfig, id)
	pod := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace,
		"-l", "execution.mecatl.dev/environment="+id, "-o", "jsonpath={.items[0].metadata.name}")
	// PID 1 only receives signals it handles; the Go runtime crashes on SIGABRT.
	runKubectl(t, ctx, kubeconfig, "exec", "-n", namespace, pod, "--",
		"/bin/sh", "-c", "kill -ABRT 1")
	restarted := "jsonpath={.status.containerStatuses[0].restartCount}/" +
		"{.status.containerStatuses[0].lastState.terminated.exitCode}/" +
		"{.status.containerStatuses[0].ready}"
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		got := kubeValue(t, ctx, kubeconfig, "get", "pod/"+pod, "-n", namespace, "-o", restarted)
		restarts, rest, _ := strings.Cut(got, "/")
		exit, ready, _ := strings.Cut(rest, "/")
		if restarts == "1" && exit != "" && exit != "0" && ready == "true" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("executor server did not restart in place: restarts/exit/ready=%s", got)
		}
	}
	ready := func(s executionStatus) bool { return s.Ready }
	after := waitExecutionStatus(t, ctx, kubeconfig, id, ready)
	if after.PodUID != before.PodUID || after.PVCUID != before.PVCUID ||
		after.Epoch != before.Epoch || after.FenceState != before.FenceState {
		t.Fatalf("server restart replaced the executor: before=%+v after=%+v", before, after)
	}
	got, err := files.Read(ctx, "restart-sentinel.txt")
	if err != nil || string(got) != "kept\n" {
		t.Fatalf("workspace changed across the server restart: %q err=%v", got, err)
	}
	assertRestartShell(ctx, t, client, rc, "same run after restart")
	release()
	reattached := waitReady(t, ctx, client, owner, binding, attached.Environment)
	if reattached.Environment != attached.Environment {
		t.Fatalf("reattach changed the environment: %+v", reattached.Environment)
	}
	fresh, releaseFresh := acquireRun(t, ctx, client, owner, binding, reattached, runID+"-reattach")
	defer releaseFresh()
	got, err = client.Workspace(fresh).Read(ctx, "restart-sentinel.txt")
	if err != nil || string(got) != "kept\n" {
		t.Fatalf("reattached run lost the workspace: %q err=%v", got, err)
	}
	assertRestartShell(ctx, t, client, fresh, "reattached run")
}

func assertRestartShell(
	ctx context.Context,
	t *testing.T,
	client *kubeclient.Client,
	rc kubernetes.RequestContext,
	phase string,
) {
	t.Helper()
	out, err := runCommand(ctx, client, rc, "cat restart-sentinel.txt", 30*time.Second)
	if err != nil || out.ExitCode != 0 || out.Stdout != "kept\n" {
		t.Fatalf("%s Shell: exit=%d stdout=%q err=%v", phase, out.ExitCode, out.Stdout, err)
	}
}

func runOwnedProbe(
	t *testing.T,
	ctx context.Context,
	c *kubeclient.Client,
	rc kubernetes.RequestContext,
	endpoint string,
) tool.CommandResult {
	t.Helper()
	out, err := runCommand(ctx, c, rc, "./network-probe "+endpoint, 15*time.Second)
	if err != nil {
		t.Fatalf("network probe RPC failed: %v", err)
	}
	return out
}

func assertProductionExecutorPod(t *testing.T, ctx context.Context, kubeconfig, environmentID string) {
	t.Helper()
	var pods corev1.PodList
	raw := runKubectl(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "execution.mecatl.dev/environment="+environmentID, "-o", "json")
	if err := json.Unmarshal(raw, &pods); err != nil || len(pods.Items) != 1 {
		t.Fatal("decode exact executor pod")
	}
	pod := pods.Items[0]
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "qualification-runc" {
		t.Fatal("executor does not use the qualified RuntimeClass")
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("executor received a service-account token")
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatal("executor container shape drifted")
	}
	c := pod.Spec.Containers[0]
	if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation || c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatal("executor capability confinement drifted")
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		request, requestOK := c.Resources.Requests[name]
		limit, limitOK := c.Resources.Limits[name]
		if !requestOK || !limitOK || request.IsZero() || limit.IsZero() {
			t.Fatalf("executor resource %s is unbounded", name)
		}
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == "tmp" && volume.EmptyDir != nil && volume.EmptyDir.SizeLimit != nil && !volume.EmptyDir.SizeLimit.IsZero() {
			return
		}
	}
	t.Fatal("executor /tmp is unbounded")
}

func TestKindExecutionProductionSecurityRotation(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	stageStarted := time.Now()
	t.Log("stage=initial_provision starting")
	// Rotate a separate task-owned server Secret, leaving cert-manager's issued
	// Secret under issuer control for the subsequent automatic-renewal proof.
	applySecurityCandidate(t, ctx, kubeconfig, filepath.Join(state, "pki"), filepath.Join(state, "pki", "manifest.json"), "initial")
	setRotationServerSource(t, ctx, kubeconfig, "execution-security-rotation")
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 2*time.Minute)
		defer done()
		setRotationServerSource(t, cleanupCtx, kubeconfig, "execution-security")
	})
	oldClient, forward := productionClient(t, ctx, state, kubeconfig)
	owner, binding, attached := createProductionEnvironment(t, ctx, oldClient, "rotation")
	oldClaim, err := oldClient.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, RunID: "rotation-old-grant", OperationID: "acquire-rotation-old-grant", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	oldRun := kubernetes.RequestContext{Environment: oldClaim.Environment, Owner: owner, BindingID: binding, RunID: oldClaim.RunID, ClaimID: oldClaim.ClaimID, Epoch: oldClaim.Epoch, GrantGeneration: oldClaim.GrantGeneration}
	sentinel := []byte("old-authority\n")
	_, err = oldClient.Workspace(oldRun).CreateFile(ctx, "rotation-sentinel.txt", sentinel)
	if err != nil {
		t.Fatal(err)
	}

	rotationDir := filepath.Join(state, fmt.Sprintf("rotation-%d", time.Now().UnixNano()))
	generator := exec.CommandContext(ctx, "go", "run", "-tags", "kind_execution_e2e", "./e2e/k8s_execution/fixture/rotation", filepath.Join(state, "pki"), rotationDir)
	generator.Dir = repoRoot(t)
	generator.Env = cleanEnv()
	if out, err := generator.CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic rotation material: %v: %s", err, out)
	}
	logQualificationStage(t, &stageStarted, "initial_provision", "invalid_and_recovery")
	stepStarted := time.Now()
	restored := false
	t.Cleanup(func() {
		if restored {
			return
		}
		cleanupStarted := time.Now()
		t.Log("stage=rotation_cleanup starting")
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		restoreFixtureSecurity(t, cleanupCtx, kubeconfig, rotationDir, "rotation_cleanup")
		t.Logf("stage=rotation_cleanup elapsed=%s", time.Since(cleanupStarted).Round(time.Millisecond))
	})

	// Admission refuses a changed policy at the current generation, so both
	// replicas keep authorizing the existing gRPC connection.
	invalid := filepath.Join(rotationDir, "invalid-same-generation.json")
	out, err := patchSecurityManifest(ctx, kubeconfig, invalid)
	if err == nil || !bytes.Contains(out, []byte("ValidatingAdmissionPolicy")) {
		t.Fatalf("same-generation changed policy was not refused by admission: %v", err)
	}
	logQualificationStep(t, &stepStarted, "invalid_and_recovery", "apply_invalid")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2, "invalid_and_recovery")
	logQualificationStep(t, &stepStarted, "invalid_and_recovery", "wait_ready_after_refusal")
	if _, err := oldClient.Workspace(oldRun).Read(ctx, "rotation-sentinel.txt"); err != nil {
		t.Fatalf("refused policy interrupted an existing gRPC connection: %v", err)
	}
	applySecurityCandidate(t, ctx, kubeconfig, filepath.Join(state, "pki"), filepath.Join(state, "pki", "manifest.json"), "initial")
	logQualificationStep(t, &stepStarted, "invalid_and_recovery", "deny_and_apply_recovery")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2, "invalid_and_recovery")
	logQualificationStep(t, &stepStarted, "invalid_and_recovery", "wait_ready")
	recovered, err := oldClient.RenewRun(ctx, kubernetes.RunClaimRequest{Environment: oldRun.Environment, Owner: owner, BindingID: binding, RunID: oldRun.RunID, ClaimID: oldRun.ClaimID, Epoch: oldRun.Epoch, GrantGeneration: oldRun.GrantGeneration, OperationID: "renew-rotation-recovered-grant", TTL: time.Minute})
	if isRemoteCode(err, kubernetes.CodeConflict) {
		recovered, err = oldClient.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, RunID: "rotation-recovered-grant", OperationID: "acquire-rotation-recovered-grant", TTL: time.Minute})
	}
	if err != nil {
		t.Fatalf("establish fresh claim after authority recovery: code=%s", remoteErrorCode(err))
	}
	recoveredRun := kubernetes.RequestContext{Environment: recovered.Environment, Owner: owner, BindingID: binding, RunID: recovered.RunID, ClaimID: recovered.ClaimID, Epoch: recovered.Epoch, GrantGeneration: recovered.GrantGeneration}
	waitFileContent(t, ctx, oldClient, recoveredRun, "rotation-sentinel.txt", "old-authority\n", "valid authority recovery")
	if err := oldClient.ReleaseRun(ctx, kubernetes.RunClaimRequest{Environment: recovered.Environment, Owner: owner, BindingID: binding, RunID: recovered.RunID, ClaimID: recovered.ClaimID, Epoch: recovered.Epoch, GrantGeneration: recovered.GrantGeneration, OperationID: "rotation-release-recovered"}); err != nil {
		t.Fatalf("release recovery-phase claim: code=%s", remoteErrorCode(err))
	}
	logQualificationStep(t, &stepStarted, "invalid_and_recovery", "recovery_rpc")
	logQualificationStage(t, &stageStarted, "invalid_and_recovery", "bridge_authority")
	stepStarted = time.Now()

	// Generation 2 publishes the same client policy while overlapping client
	// trust roots. Existing and new-CA connections must both use durable claims.
	applySecurityCandidate(t, ctx, kubeconfig, rotationDir, filepath.Join(rotationDir, "bridge.json"), "bridge")
	logQualificationStep(t, &stepStarted, "bridge_authority", "apply_bridge")
	waitSecurityGeneration(ctx, t, kubeconfig, 2)
	logQualificationStep(t, &stepStarted, "bridge_authority", "wait_ledger")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2, "bridge_authority")
	logQualificationStep(t, &stepStarted, "bridge_authority", "wait_ready")
	newTLS, err := kubeclient.LoadTLSConfig(kubeclient.TLSFiles{CA: filepath.Join(rotationDir, "client-roots.pem"), Cert: filepath.Join(rotationDir, "mecak8s-new.crt"), Key: filepath.Join(rotationDir, "mecak8s-new.key")})
	if err != nil {
		t.Fatal(err)
	}
	newTLS.ServerName = "mecatl-execution.execution-qualification.svc.cluster.local"
	newClient, err := kubeclient.New(forward.addr, newTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer newClient.Close()
	newAttached := waitReady(t, ctx, newClient, owner, binding, attached.Environment)
	if _, err := newClient.RenewRun(ctx, kubernetes.RunClaimRequest{Environment: recoveredRun.Environment, Owner: owner, BindingID: binding, RunID: recoveredRun.RunID, ClaimID: recoveredRun.ClaimID, Epoch: recoveredRun.Epoch, GrantGeneration: recoveredRun.GrantGeneration, OperationID: "rotation-renew-released-phase-claim", TTL: time.Minute}); !isRemoteCode(err, kubernetes.CodeConflict) {
		t.Fatalf("released recovery-phase claim renewal code=%s, want conflict", remoteErrorCode(err))
	}
	renewed, err := newClient.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: newAttached.Environment, Owner: owner, BindingID: binding, RunID: "rotation-k2-grant", OperationID: "rotation-acquire-k2", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire bridge-authority claim: code=%s", remoteErrorCode(err))
	}
	newRun := kubernetes.RequestContext{Environment: renewed.Environment, Owner: owner, BindingID: binding, RunID: renewed.RunID, ClaimID: renewed.ClaimID, Epoch: renewed.Epoch, GrantGeneration: renewed.GrantGeneration}
	waitFileContent(t, ctx, newClient, newRun, "rotation-sentinel.txt", "old-authority\n", "bridge authority")
	if err := newClient.ReleaseRun(ctx, kubernetes.RunClaimRequest{Environment: renewed.Environment, Owner: owner, BindingID: binding, RunID: renewed.RunID, ClaimID: renewed.ClaimID, Epoch: renewed.Epoch, GrantGeneration: renewed.GrantGeneration, OperationID: "rotation-release-k2-bridge"}); err != nil {
		t.Fatalf("release bridge-phase claim: code=%s", remoteErrorCode(err))
	}
	logQualificationStep(t, &stepStarted, "bridge_authority", "rpc_proof")
	logQualificationStage(t, &stageStarted, "bridge_authority", "final_authority")
	stepStarted = time.Now()

	// Generation 3 switches server TLS and removes the old client CA.
	// Authorization is checked on every RPC, so the established old-client
	// HTTP/2 connection is denied rather than passing until reconnect.
	applySecurityCandidate(t, ctx, kubeconfig, rotationDir, filepath.Join(rotationDir, "final.json"), "final")
	logQualificationStep(t, &stepStarted, "final_authority", "apply_final")
	waitSecurityGeneration(ctx, t, kubeconfig, 3)
	logQualificationStep(t, &stepStarted, "final_authority", "wait_ledger")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2, "final_authority")
	logQualificationStep(t, &stepStarted, "final_authority", "wait_ready")
	finalAttached := waitReady(t, ctx, newClient, owner, binding, attached.Environment)
	finalRequest := kubernetes.RunClaimRequest{Environment: finalAttached.Environment, Owner: owner, BindingID: binding, RunID: "rotation-final-grant", OperationID: "rotation-acquire-final", TTL: time.Minute}
	finalClaim, err := acquireCurrentAuthorityRun(ctx, finalRequest, newClient.AcquireRun, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire final-authority claim: errorCode=%s retryable=%t",
			remoteErrorCode(err), remoteRetryable(err))
	}
	finalRun := kubernetes.RequestContext{Environment: finalClaim.Environment, Owner: owner, BindingID: binding, RunID: finalClaim.RunID, ClaimID: finalClaim.ClaimID, Epoch: finalClaim.Epoch, GrantGeneration: finalClaim.GrantGeneration}
	waitFileContent(t, ctx, newClient, finalRun, "rotation-sentinel.txt", "old-authority\n", "final authority")
	// Both fixture certificates attest the same URI. Only the CA differs; the
	// current claim below has just succeeded and has not been released.
	_, err = oldClient.Workspace(finalRun).Read(ctx, "rotation-sentinel.txt")
	if !isRemoteCode(err, kubernetes.CodeUnauthenticated) {
		t.Fatalf("removed client CA rejection: errorCode=%s retryable=%t",
			remoteErrorCode(err), remoteRetryable(err))
	}
	waitFileContent(t, ctx, newClient, finalRun, "rotation-sentinel.txt", "old-authority\n", "final run after CA rotation")
	freshClient, err := kubeclient.New(forward.addr, newTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer freshClient.Close()
	if _, err := freshClient.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: attached.Environment, Owner: owner, BindingID: binding}, Purpose: kubernetes.PurposeSession}); err != nil {
		t.Fatalf("fresh new-CA client failed after TLS switch: %v", err)
	}

	if err := newClient.ReleaseRun(ctx, kubernetes.RunClaimRequest{Environment: finalClaim.Environment, Owner: owner, BindingID: binding, RunID: finalClaim.RunID, ClaimID: finalClaim.ClaimID, Epoch: finalClaim.Epoch, GrantGeneration: finalClaim.GrantGeneration, OperationID: "rotation-release-final"}); err != nil {
		t.Fatal(err)
	}
	logQualificationStep(t, &stepStarted, "final_authority", "rpc_proof")
	logQualificationStage(t, &stageStarted, "final_authority", "provider_restart")
	generation, err := newClient.RevokeEnvironment(ctx, attached.Environment, owner, newAttached.GrantGeneration, "rotation-revoke-replay")
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := freshClient.RevokeEnvironment(ctx, attached.Environment, owner, newAttached.GrantGeneration, "rotation-revoke-replay")
	if err != nil || replayed != generation {
		t.Fatalf("durable revoke receipt replay generation=%d want=%d err=%v", replayed, generation, err)
	}
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecatl-execution", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecatl-execution", "-n", namespace, "--timeout=240s")
	postRestartForward := portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	postRestartClient, err := kubeclient.New(postRestartForward.addr, newTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer postRestartClient.Close()
	postRestartAttached := waitReady(t, ctx, postRestartClient, owner, binding, attached.Environment)
	if postRestartAttached.GrantGeneration != generation || generation != newAttached.GrantGeneration+1 {
		t.Fatalf("persisted revocation generation=%d want=%d", postRestartAttached.GrantGeneration, generation)
	}
	replayed, err = postRestartClient.RevokeEnvironment(ctx, attached.Environment, owner, newAttached.GrantGeneration, "rotation-revoke-replay")
	if err != nil || replayed != generation {
		t.Fatalf("post-restart revoke receipt generation=%d want=%d code=%s", replayed, generation, remoteErrorCode(err))
	}
	currentRun, releaseCurrent := acquireRun(t, ctx, postRestartClient, owner, binding, postRestartAttached, "rotation-post-restart")
	if currentRun.GrantGeneration != generation {
		t.Fatalf("post-restart claim generation=%d want=%d", currentRun.GrantGeneration, generation)
	}
	// Only the revocation generation is stale; the durable active run is current.
	// Successful reads bracket this non-secret reference probe on the same connection.
	stale := currentRun
	stale.GrantGeneration = newAttached.GrantGeneration
	waitFileContent(t, ctx, postRestartClient, currentRun, "rotation-sentinel.txt", "old-authority\n", "post-restart revocation positive control")
	_, err = postRestartClient.Workspace(stale).Read(ctx, "rotation-sentinel.txt")
	if !isRemoteCode(err, kubernetes.CodeUnauthenticated) {
		t.Fatalf("revoked claim generation rejection: code=%s, want unauthenticated",
			remoteErrorCode(err))
	}
	waitFileContent(t, ctx, postRestartClient, currentRun, "rotation-sentinel.txt", "old-authority\n", "post-restart revocation positive control after probe")
	releaseCurrent()
	logQualificationStage(t, &stageStarted, "provider_restart", "fixture_restore")
	// Restore fixture client compatibility through a higher generation; this is
	// another forward rotation, never a high-water-mark rollback.
	restoreFixtureSecurity(t, ctx, kubeconfig, rotationDir, "fixture_restore")
	restored = true
	logQualificationStage(t, &stageStarted, "fixture_restore", "scoped_administrator")
	qualifyDistinctAdministrator(t, ctx, state, kubeconfig, "rotated")
	logQualificationStage(t, &stageStarted, "scoped_administrator", "cleanup")
}

func acquireCurrentAuthorityRun(ctx context.Context, req kubernetes.RunClaimRequest, acquire func(context.Context, kubernetes.RunClaimRequest) (kubernetes.RunClaim, error), retryDelay time.Duration) (kubernetes.RunClaim, error) {
	const maxAttempts = 8

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return kubernetes.RunClaim{}, err
		}
		claim, err := acquire(ctx, req)
		if err == nil {
			return claim, nil
		}
		if !isRetryableAuthorityConvergence(err) {
			return kubernetes.RunClaim{}, err
		}
		lastErr = err
		if attempt == maxAttempts {
			break
		}
		if retryDelay <= 0 {
			continue
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return kubernetes.RunClaim{}, ctx.Err()
		case <-timer.C:
		}
	}
	return kubernetes.RunClaim{}, fmt.Errorf("final-authority acquire did not converge after %d attempts: %w", maxAttempts, lastErr)
}

func isRetryableAuthorityConvergence(err error) bool {
	return isRemoteCode(err, kubernetes.CodeNotReady) && remoteRetryable(err)
}

func remoteRetryable(err error) bool {
	remote := remoteError(err)
	return remote != nil && remote.Retryable
}

func TestAcquireCurrentAuthorityRunRetriesOnlyRetryableNotReady(t *testing.T) {
	req := kubernetes.RunClaimRequest{Environment: kubernetes.EnvironmentRef{ID: "environment", Revision: "revision"}, Owner: kubernetes.Owner{Issuer: "issuer", Subject: "subject"}, BindingID: "binding", RunID: "run", OperationID: "same-operation", TTL: time.Minute}
	success := kubernetes.RunClaim{Environment: req.Environment, BindingID: req.BindingID, RunID: req.RunID, ClaimID: "claim"}

	for _, tc := range []struct {
		name      string
		errs      []error
		wantCalls int
		wantErr   bool
	}{
		{name: "retryable not ready", errs: []error{&kubernetes.Error{Code: kubernetes.CodeNotReady, Retryable: true}}, wantCalls: 2},
		{name: "not ready without retryability", errs: []error{&kubernetes.Error{Code: kubernetes.CodeNotReady}}, wantCalls: 1, wantErr: true},
		{name: "retryable unauthenticated", errs: []error{&kubernetes.Error{Code: kubernetes.CodeUnauthenticated, Retryable: true}}, wantCalls: 1, wantErr: true},
		{name: "permission denied", errs: []error{&kubernetes.Error{Code: kubernetes.CodePermissionDenied}}, wantCalls: 1, wantErr: true},
		{name: "internal", errs: []error{&kubernetes.Error{Code: kubernetes.CodeInternal}}, wantCalls: 1, wantErr: true},
		{name: "malformed error", errs: []error{errors.New("unexpected failure")}, wantCalls: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			claim, err := acquireCurrentAuthorityRun(t.Context(), req, func(_ context.Context, got kubernetes.RunClaimRequest) (kubernetes.RunClaim, error) {
				calls++
				if got != req {
					t.Fatalf("retry request changed: got %+v want %+v", got, req)
				}
				if calls <= len(tc.errs) {
					return kubernetes.RunClaim{}, tc.errs[calls-1]
				}
				return success, nil
			}, 0)
			if calls != tc.wantCalls {
				t.Fatalf("calls=%d want=%d", calls, tc.wantCalls)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected terminal error")
				}
				return
			}
			if err != nil || claim != success {
				t.Fatalf("claim=%+v err=%v, want %+v", claim, err, success)
			}
		})
	}
}

func TestAcquireCurrentAuthorityRunStopsAtBoundAndHonorsContext(t *testing.T) {
	req := kubernetes.RunClaimRequest{OperationID: "same-operation"}
	t.Run("bound", func(t *testing.T) {
		calls := 0
		_, err := acquireCurrentAuthorityRun(t.Context(), req, func(context.Context, kubernetes.RunClaimRequest) (kubernetes.RunClaim, error) {
			calls++
			return kubernetes.RunClaim{}, &kubernetes.Error{Code: kubernetes.CodeNotReady, Retryable: true}
		}, 0)
		if calls != 8 || !isRemoteCode(err, kubernetes.CodeNotReady) {
			t.Fatalf("calls=%d code=%s, want 8/not_ready", calls, remoteErrorCode(err))
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		_, err := acquireCurrentAuthorityRun(ctx, req, func(context.Context, kubernetes.RunClaimRequest) (kubernetes.RunClaim, error) {
			calls++
			return kubernetes.RunClaim{}, nil
		}, 0)
		if calls != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("calls=%d err=%v, want 0/context canceled", calls, err)
		}
	})
}

func waitFileContent(t *testing.T, ctx context.Context, client *kubeclient.Client, rc kubernetes.RequestContext, path, want, proof string) {
	t.Helper()
	if err := readCurrentAuthorityContent(ctx, func(ctx context.Context) ([]byte, error) {
		return client.Workspace(rc).Read(ctx, path)
	}, want, 500*time.Millisecond); err != nil {
		t.Fatalf("%s did not authorize preserved data: errorCode=%s retryable=%t",
			proof, remoteErrorCode(err), remoteRetryable(err))
	}
}

func readCurrentAuthorityContent(
	ctx context.Context,
	read func(context.Context) ([]byte, error),
	want string,
	delay time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	const maxAttempts = 60
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		got, err := read(ctx)
		if err == nil {
			if string(got) != want {
				return errors.New("authority read returned unexpected content")
			}
			return nil
		}
		if !isRetryableAuthorityConvergence(err) || attempt == maxAttempts-1 {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func TestReadCurrentAuthorityContentRetriesOnlyPreDispatchLag(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		content   string
		wantCalls int
		wantErr   bool
	}{
		{"success", nil, "sentinel", 1, false},
		{"authority lag", &kubernetes.Error{Code: kubernetes.CodeNotReady, Retryable: true}, "", 2, false},
		{"wrong content", nil, "wrong", 1, true},
		{"store not ready", &kubernetes.Error{Code: kubernetes.CodeNotReady}, "", 1, true},
		{"expired client", &kubernetes.Error{Code: kubernetes.CodeUnauthenticated, Retryable: true}, "", 1, true},
		{"revoked key", &kubernetes.Error{Code: kubernetes.CodePermissionDenied}, "", 1, true},
		{"unknown error", errors.New("not_ready"), "", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := readCurrentAuthorityContent(t.Context(), func(context.Context) ([]byte, error) {
				calls++
				if calls == 1 {
					return []byte(tc.content), tc.err
				}
				return []byte("sentinel"), nil
			}, "sentinel", 0)
			if calls != tc.wantCalls || (err != nil) != tc.wantErr {
				t.Fatalf("calls=%d error=%t", calls, err != nil)
			}
		})
	}
}

func TestReadCurrentAuthorityContentBoundAndCancellation(t *testing.T) {
	t.Run("persistent lag", func(t *testing.T) {
		calls := 0
		err := readCurrentAuthorityContent(t.Context(), func(context.Context) ([]byte, error) {
			calls++
			return nil, &kubernetes.Error{Code: kubernetes.CodeNotReady, Retryable: true}
		}, "sentinel", 0)
		if calls != 60 || !isRetryableAuthorityConvergence(err) {
			t.Fatalf("calls=%d errorCode=%s", calls, remoteErrorCode(err))
		}
	})
	for _, cancelInCall := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if !cancelInCall {
			cancel()
		}
		calls := 0
		err := readCurrentAuthorityContent(ctx, func(ctx context.Context) ([]byte, error) {
			calls++
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("read has no bounded deadline")
			}
			cancel()
			return nil, &kubernetes.Error{Code: kubernetes.CodeNotReady, Retryable: true}
		}, "sentinel", time.Hour)
		cancel()
		wantCalls := 0
		if cancelInCall {
			wantCalls = 1
		}
		if !errors.Is(err, context.Canceled) || calls != wantCalls {
			t.Fatalf("calls=%d cancelled=%t", calls, errors.Is(err, context.Canceled))
		}
	}
}

func setRotationServerSource(t *testing.T, ctx context.Context, kubeconfig, secret string) {
	t.Helper()
	if secret != "execution-security" && secret != "execution-security-rotation" {
		t.Fatal("unexpected rotation Secret")
	}
	patch := `[{"op":"test","path":"/spec/template/spec/volumes/0/name","value":"security"},` +
		`{"op":"replace","path":"/spec/template/spec/volumes/0/projected/sources/0/secret/name",` +
		`"value":"` + secret + `"}]`
	runKubectl(t, ctx, kubeconfig, "patch", "deployment/mecatl-execution", "-n", namespace, "--type=json", "-p", patch)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecatl-execution", "-n", namespace, "--timeout=240s")
}

func applySecurityCandidate(t *testing.T, ctx context.Context, kubeconfig, materialDir, manifest, mode string) {
	t.Helper()
	pki := filepath.Join(os.Getenv("MECATL_EXECUTION_QUAL_STATE"), "pki")
	cert := filepath.Join(pki, "provider.crt")
	key := filepath.Join(pki, "provider.key")
	trust := filepath.Join(pki, "ca.crt")
	switch mode {
	case "initial":
	case "bridge":
		trust = filepath.Join(materialDir, "bridge-clients.pem")
	case "final":
		cert = filepath.Join(materialDir, "provider-new.crt")
		key = filepath.Join(materialDir, "provider-new.key")
		trust = filepath.Join(materialDir, "final-clients.pem")
	case "restore":
		cert = filepath.Join(materialDir, "provider-new.crt")
		key = filepath.Join(materialDir, "provider-new.key")
		trust = filepath.Join(materialDir, "bridge-clients.pem")
	default:
		t.Fatalf("unknown security candidate mode %q", mode)
	}
	server := runKubectl(t, ctx, kubeconfig, "create", "secret", "generic", "execution-security-rotation", "-n", namespace,
		"--from-file=tls.crt="+cert, "--from-file=tls.key="+key, "--dry-run=client", "-o", "yaml")
	applyKubectlInput(t, ctx, kubeconfig, server)
	roots := runKubectl(t, ctx, kubeconfig, "create", "secret", "generic", "execution-trust", "-n", namespace,
		"--from-file=clients.pem="+trust, "--dry-run=client", "-o", "yaml")
	applyKubectlInput(t, ctx, kubeconfig, roots)
	if out, err := patchSecurityManifest(ctx, kubeconfig, manifest); err != nil {
		t.Fatalf("apply synthetic client policy: %v: %s", err, out)
	}
}

// patchSecurityManifest writes a manifest file and its generation annotation, as
// the chart renders them.
func patchSecurityManifest(ctx context.Context, kubeconfig, manifest string) ([]byte, error) {
	manifestData, err := os.ReadFile(manifest)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Generation uint64 `json:"generation"`
	}
	if err := json.Unmarshal(manifestData, &parsed); err != nil {
		return nil, err
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{
			securityGenerationAnnotation: strconv.FormatUint(parsed.Generation, 10),
		}},
		"data": map[string]string{"manifest.json": string(manifestData)},
	})
	if err != nil {
		return nil, err
	}
	return command(
		ctx,
		kubeconfig,
		"patch",
		"configmap/mecatl-execution-security-manifest",
		"-n", namespace,
		"--type=merge",
		"--field-manager=helm",
		"-p", string(patch),
	).CombinedOutput()
}

func restoreFixtureSecurity(t *testing.T, ctx context.Context, kubeconfig, rotationDir, stage string) {
	t.Helper()
	stepStarted := time.Now()
	applySecurityCandidate(t, ctx, kubeconfig, rotationDir, filepath.Join(rotationDir, "restore-fixture-clients.json"), "restore")
	logQualificationStep(t, &stepStarted, stage, "apply_restore")
	waitSecurityGeneration(ctx, t, kubeconfig, 4)
	logQualificationStep(t, &stepStarted, stage, "wait_ledger")
	waitProviderReadyReplicas(t, ctx, kubeconfig, 2, stage)
	logQualificationStep(t, &stepStarted, stage, "wait_ready")

	setRotationServerSource(t, ctx, kubeconfig, "execution-security")
	logQualificationStep(t, &stepStarted, stage, "issuer_owned_server_restored")
	pki := filepath.Join(os.Getenv("MECATL_EXECUTION_QUAL_STATE"), "pki")
	roots, err := os.ReadFile(filepath.Join(rotationDir, "client-roots.pem"))
	if err != nil {
		t.Fatal("read synthetic provider trust bundle")
	}
	if err := os.WriteFile(filepath.Join(pki, "provider-roots.pem"), roots, 0o600); err != nil {
		t.Fatal("publish synthetic provider trust bundle")
	}
}

func applyKubectlInput(t *testing.T, ctx context.Context, kubeconfig string, input []byte) {
	t.Helper()
	cmd := command(ctx, kubeconfig, "apply", "-f", "-")
	cmd.Stdin = bytes.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kubectl apply synthetic fixture: %v: %s", err, out)
	}
}

// PodReady can still describe the prior generation. Observe the manifest first;
// the pinned replica's RPC barrier then proves local convergence.
func waitSecurityGeneration(ctx context.Context, t *testing.T, kubeconfig string, want uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		cm := lifetimeConfigMap(ctx, t, kubeconfig, "mecatl-execution-security-manifest")
		generation, err := strconv.ParseUint(cm.Annotations[securityGenerationAnnotation], 10, 64)
		if err != nil || generation > want {
			t.Fatal("unexpected security manifest generation")
		}
		if generation == want {
			return
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			t.Fatalf("security manifest did not reach generation %d", want)
		case <-timer.C:
		}
	}
}

func waitProviderReadyReplicas(t *testing.T, ctx context.Context, kubeconfig string, want int, stage ...string) {
	t.Helper()
	started := time.Now()
	lastReady := -1
	deadline := started.Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var pods corev1.PodList
		raw := runKubectl(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "app.kubernetes.io/name=mecatl-execution", "-o", "json")
		if json.Unmarshal(raw, &pods) == nil {
			ready := 0
			for _, pod := range pods.Items {
				for _, condition := range pod.Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
						ready++
					}
				}
			}
			if len(stage) > 0 && ready != lastReady {
				t.Logf("stage=%s step=provider_ready_progress ready=%d want=%d elapsed=%s", stage[0], ready, want, time.Since(started).Round(time.Millisecond))
				lastReady = ready
			}
			if ready == want {
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("provider Ready replicas did not converge to %d", want)
}

func TestKindExecutionProductionReplicaLifecycle(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	replicas, replicaUIDs := productionReplicaClients(t, ctx, state, kubeconfig)
	client := replicas[0]
	owner, binding, attached := createProductionEnvironment(t, ctx, client, "lifecycle")
	first := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	if first.SpecSchema != 3 || first.StatusSchema != 3 || first.PodUID == "" || first.PVCUID == "" {
		t.Fatal("schema-v3 exact runtime identities were not persisted")
	}
	runKubectl(t, ctx, kubeconfig, "patch", "executionenvironment", attached.Environment.ID, "-n", namespace, "--type=merge", "--dry-run=server", "-p", `{"spec":{"schemaVersion":3}}`)
	for _, tc := range []struct {
		name, patch, want string
	}{
		{"old", `{"spec":{"schemaVersion":2}}`, "Unsupported value"},
		{"omitted", `{"spec":{"schemaVersion":null}}`, "Required value"},
	} {
		t.Run("schema-version-"+tc.name, func(t *testing.T) {
			out, err := command(ctx, kubeconfig, "patch", "executionenvironment", attached.Environment.ID, "-n", namespace, "--type=merge", "--dry-run=server", "-p", tc.patch).CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte("schemaVersion")) || !bytes.Contains(out, []byte(tc.want)) {
				t.Fatalf("server dry-run schema rejection err=%v output=%s, want schemaVersion %q", err, out, tc.want)
			}
		})
	}

	type acquireResult struct {
		claim kubernetes.RunClaim
		err   error
	}
	startAcquire := make(chan struct{})
	acquired := make(chan acquireResult, 2)
	for i := range replicas {
		i := i
		go func() {
			<-startAcquire
			claim, err := replicas[i].AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, RunID: fmt.Sprintf("run-%d", i), OperationID: fmt.Sprintf("acquire-%d", i), TTL: time.Minute})
			acquired <- acquireResult{claim: claim, err: err}
		}()
	}
	close(startAcquire)
	var claim1 kubernetes.RunClaim
	conflicts := 0
	for range replicas {
		result := <-acquired
		if result.err == nil {
			claim1 = result.claim
		} else if isRemoteCode(result.err, kubernetes.CodeConflict) {
			conflicts++
		} else {
			t.Fatalf("cross-replica run acquisition returned unexpected error: %v", result.err)
		}
	}
	if claim1.ClaimID == "" || conflicts != 1 {
		t.Fatalf("cross-replica run acquisition pod_uids=%v winner=%t conflicts=%d, want one each", replicaUIDs, claim1.ClaimID != "", conflicts)
	}
	statusWithClaim := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	if statusWithClaim.ActiveGrantGeneration != claim1.GrantGeneration {
		t.Fatal("CRD pruned activeRun.grantGeneration")
	}
	if _, err := client.RenewRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, RunID: claim1.RunID, ClaimID: "stale", Epoch: claim1.Epoch, GrantGeneration: claim1.GrantGeneration, OperationID: "renew-stale", TTL: time.Minute}); err == nil {
		t.Fatal("stale renewal unexpectedly succeeded")
	}
	rc := kubernetes.RequestContext{Environment: claim1.Environment, Owner: owner, BindingID: binding, RunID: claim1.RunID, ClaimID: claim1.ClaimID, Epoch: claim1.Epoch, GrantGeneration: claim1.GrantGeneration}
	_, err := client.Workspace(rc).CreateFile(ctx, "lifecycle-proof.txt", []byte("preserved\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ReleaseRun(ctx, kubernetes.RunClaimRequest{Environment: claim1.Environment, Owner: owner, BindingID: binding, RunID: claim1.RunID, ClaimID: claim1.ClaimID, Epoch: claim1.Epoch, GrantGeneration: claim1.GrantGeneration, OperationID: "release-a"}); err != nil {
		t.Fatal(err)
	}

	current := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	stale, wrong, exact := replacementProofRequests(attached.Environment, owner, first, current)
	if err := client.ReplaceExecutor(ctx, stale); err == nil {
		t.Fatal("stale-epoch replacement unexpectedly succeeded")
	}
	if err := client.ReplaceExecutor(ctx, wrong); err == nil {
		t.Fatal("wrong Pod UID replacement unexpectedly succeeded")
	}
	if got := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID).PodUID; got != first.PodUID {
		t.Fatal("wrong-UID replacement changed executor")
	}
	if err := client.ReplaceExecutor(ctx, exact); err != nil {
		t.Fatalf("replace exact executor: %v", err)
	}
	second := waitExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID, func(s executionStatus) bool { return s.Ready && s.PodUID != "" && s.PodUID != first.PodUID })
	if second.PVCUID != first.PVCUID || second.Epoch <= first.Epoch {
		t.Fatal("replacement did not preserve exact PVC and advance epoch")
	}
	reattached := waitReady(t, ctx, client, owner, binding, attached.Environment)
	rc2, release2 := acquireRun(t, ctx, client, owner, binding, reattached, "verify-replacement")
	proof, err := client.Workspace(rc2).Read(ctx, "lifecycle-proof.txt")
	if err != nil || string(proof) != "preserved\n" {
		t.Fatal("replacement lost PVC data")
	}
	release2()

	revokeResults := make(chan struct {
		generation uint64
		err        error
	}, 2)
	startRevoke := make(chan struct{})
	for i := range replicas {
		i := i
		go func() {
			<-startRevoke
			generation, err := replicas[i].RevokeEnvironment(ctx, attached.Environment, owner, reattached.GrantGeneration, "revoke-lifecycle")
			revokeResults <- struct {
				generation uint64
				err        error
			}{generation: generation, err: err}
		}()
	}
	close(startRevoke)
	var newGeneration uint64
	for range replicas {
		result := <-revokeResults
		if result.err != nil || result.generation <= reattached.GrantGeneration {
			t.Fatalf("cross-replica revoke failed: generation=%d err=%v", result.generation, result.err)
		}
		if newGeneration != 0 && result.generation != newGeneration {
			t.Fatalf("cross-replica revoke replay diverged: got=%d want=%d", result.generation, newGeneration)
		}
		newGeneration = result.generation
	}
	if _, err := client.Workspace(rc2).Read(ctx, "lifecycle-proof.txt"); err == nil {
		t.Fatal("revoked run claim remained usable")
	}
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecatl-execution", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecatl-execution", "-n", namespace, "--timeout=240s")
	client, _ = productionClient(t, ctx, state, kubeconfig)
	if refreshed := waitReady(t, ctx, client, owner, binding, attached.Environment); refreshed.GrantGeneration != newGeneration {
		t.Fatal("revocation generation was not durable across provider restart")
	}

	refReq := kubernetes.ReferenceRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, OperationID: "delete-ref-lifecycle"}
	if err := client.PrepareReferenceDelete(ctx, refReq); err != nil {
		t.Fatal(err)
	}
	if err := client.ConfirmReferenceDelete(ctx, refReq); err != nil {
		t.Fatal(err)
	}
	retireStatus := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	retire := kubernetes.RetireEnvironmentRequest{Environment: attached.Environment, Owner: owner, ExpectedEpoch: retireStatus.Epoch, ExpectedPodUID: retireStatus.PodUID, ExpectedPVCUID: retireStatus.PVCUID, OperationID: "retire-lifecycle"}
	if err := client.RetireEnvironment(ctx, retire); err != nil {
		t.Fatalf("retire exact environment: %v", err)
	}
	retired := waitExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID, func(s executionStatus) bool { return s.Retired && s.ExecutorTerminated })
	if resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+attached.Environment.ID) != 1 || resourceCount(t, ctx, kubeconfig, "pods -l execution.mecatl.dev/environment="+attached.Environment.ID) != 0 {
		t.Fatal("retirement did not stop executor while retaining PVC")
	}
	if err := client.DeleteRetiredEnvironment(ctx, attached.Environment, owner, retired.PVCUID, "delete-retired-lifecycle"); err != nil {
		t.Fatalf("delete retired environment: %v", err)
	}
	waitResourceAbsent(t, ctx, kubeconfig, "executionenvironment", attached.Environment.ID)
	if resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+attached.Environment.ID) != 0 {
		t.Fatal("explicit retired deletion retained its owned synthetic PVC")
	}
}

type executionStatus struct {
	SpecSchema, StatusSchema           int
	Epoch                              uint64
	PodUID, PVCUID                     string
	FenceState                         string
	ActiveGrantGeneration              uint64
	Ready, Retired, ExecutorTerminated bool
	ReadyReason                        string
	Outdated                           bool
	OutdatedReason                     string
	OperationType, OperationID         string
}

func replacementProofRequests(ref kubernetes.EnvironmentRef, owner kubernetes.Owner, staleStatus, current executionStatus) (kubernetes.RetireEnvironmentRequest, kubernetes.RetireEnvironmentRequest, kubernetes.RetireEnvironmentRequest) {
	stale := kubernetes.RetireEnvironmentRequest{Environment: ref, Owner: owner, ExpectedEpoch: staleStatus.Epoch, ExpectedPodUID: staleStatus.PodUID, ExpectedPVCUID: staleStatus.PVCUID, OperationID: "replace-stale-epoch"}
	wrong := kubernetes.RetireEnvironmentRequest{Environment: ref, Owner: owner, ExpectedEpoch: current.Epoch, ExpectedPodUID: "wrong-pod-uid", ExpectedPVCUID: current.PVCUID, OperationID: "replace-wrong"}
	exact := wrong
	exact.ExpectedPodUID = current.PodUID
	exact.OperationID = "replace-exact"
	return stale, wrong, exact
}

func readExecutionStatus(t *testing.T, ctx context.Context, kubeconfig, name string) executionStatus {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, "get", "executionenvironment", name, "-n", namespace, "-o", "json"), &object); err != nil {
		t.Fatal(err)
	}
	nested := func(path ...string) any {
		var v any = object
		for _, p := range path {
			m, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = m[p]
		}
		return v
	}
	number := func(path ...string) uint64 {
		if v, ok := nested(path...).(float64); ok {
			return uint64(v)
		}
		return 0
	}
	text := func(path ...string) string { v, _ := nested(path...).(string); return v }
	condition := func(kind string) bool {
		items, _ := nested("status", "conditions").([]any)
		for _, item := range items {
			m, _ := item.(map[string]any)
			if m["type"] == kind && m["status"] == "True" {
				return true
			}
		}
		return false
	}
	conditionReason := func(kind string) string {
		items, _ := nested("status", "conditions").([]any)
		for _, item := range items {
			m, _ := item.(map[string]any)
			if m["type"] == kind {
				reason, _ := m["reason"].(string)
				return reason
			}
		}
		return ""
	}
	return executionStatus{
		SpecSchema:            int(number("spec", "schemaVersion")),
		StatusSchema:          int(number("status", "schemaVersion")),
		Epoch:                 number("status", "epoch"),
		PodUID:                text("status", "pod", "uid"),
		PVCUID:                text("status", "pvc", "uid"),
		FenceState:            text("status", "fenceState"),
		ActiveGrantGeneration: number("status", "activeRun", "grantGeneration"),
		Ready:                 condition("Ready"),
		Retired:               condition("Retired"),
		ExecutorTerminated:    condition("ExecutorTerminated"),
		ReadyReason:           conditionReason("Ready"),
		Outdated:              condition("ExecutorOutdated"),
		OutdatedReason:        conditionReason("ExecutorOutdated"),
		OperationType:         text("status", "lifecycleOperation", "type"),
		OperationID:           text("status", "lifecycleOperation", "id"),
	}
}

func waitExecutionStatus(t *testing.T, ctx context.Context, kubeconfig, name string, accept func(executionStatus) bool) executionStatus {
	t.Helper()
	return waitExecutionStatusWithin(t, ctx, kubeconfig, name, 4*time.Minute, accept)
}

func waitExecutionStatusWithin(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	name string,
	within time.Duration,
	accept func(executionStatus) bool,
) executionStatus {
	t.Helper()
	deadline := time.Now().Add(within)
	var last executionStatus
	for time.Now().Before(deadline) {
		last = readExecutionStatus(t, ctx, kubeconfig, name)
		if accept(last) {
			return last
		}
		time.Sleep(time.Second)
	}
	t.Fatalf(
		"execution status did not reach required lifecycle state: "+
			"environment=%q ready=%t ready_reason=%q fence_state=%q outdated=%q operation=%q",
		name,
		last.Ready,
		last.ReadyReason,
		last.FenceState,
		last.OutdatedReason,
		last.OperationType,
	)
	return executionStatus{}
}

// waitWorkspaceFileOrCommandError waits until a running command has created path.
func waitWorkspaceFileOrCommandError(
	t *testing.T,
	ctx context.Context,
	kubeconfig string,
	environmentID string,
	path string,
	commandDone <-chan error,
) {
	t.Helper()
	deadline := time.NewTimer(4 * time.Minute)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	selector := "execution.mecatl.dev/environment=" + environmentID
	for {
		select {
		case err := <-commandDone:
			t.Fatalf("command ended before it was observed running: code=%s", remoteErrorCode(err))
		case <-ticker.C:
			pod := kubeValue(t, ctx, kubeconfig, "get", "pod", "-n", namespace, "-l", selector,
				"-o", "jsonpath={.items[0].metadata.name}")
			check := command(ctx, kubeconfig, "exec", "-n", namespace, pod, "--",
				"cat", "/workspace/"+path)
			if pod != "" && check.Run() == nil {
				return
			}
		case <-deadline.C:
			t.Fatal("command was not observed running before the deadline")
		case <-ctx.Done():
			t.Fatal("command observation context ended")
		}
	}
}

func waitResourceAbsent(t *testing.T, ctx context.Context, kubeconfig, resource, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		cmd := command(ctx, kubeconfig, "get", resource, name, "-n", namespace, "-o", "name")
		if err := cmd.Run(); err != nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("owned synthetic resource was not deleted")
}

func kubeValue(t *testing.T, ctx context.Context, kubeconfig string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(string(runKubectl(t, ctx, kubeconfig, args...)))
}

func waitExecutorTerminal(ctx context.Context, t *testing.T, kubeconfig, environmentID, podUID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var pods corev1.PodList
		raw := runKubectl(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "execution.mecatl.dev/environment="+environmentID, "-o", "json")
		if json.Unmarshal(raw, &pods) == nil && len(pods.Items) == 1 && executorTerminalProof(&pods.Items[0], podUID) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("test-owned executor did not produce terminal kubelet evidence")
}

func TestKindExecutionProductionQuotaSaturation(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	replicas, replicaUIDs := productionReplicaClients(t, ctx, state, kubeconfig)
	client := replicas[0]

	// First prove the provider's profile-wide CAS authority under concurrent
	// requests. Exactly one distinct allocation may consume quota-cas's sole slot.
	type ensureResult struct {
		owner   kubernetes.Owner
		binding string
		out     kubernetes.EnsureEnvironmentResponse
		err     error
	}
	quotaCASRevision := kindTemplateRevision(t, ctx, client, "quota-cas")
	start := make(chan struct{})
	results := make(chan ensureResult, 2)
	for i := 0; i < 2; i++ {
		i := i
		go func() {
			<-start
			owner := kubernetes.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: fmt.Sprintf("quota-cas-%d", i)}
			binding := fmt.Sprintf("quota-cas-%d-%d", i, time.Now().UnixNano())
			out, err := replicas[i].EnsureTemplate(ctx, binding, "quota-cas", quotaCASRevision, owner, "ensure-"+binding)
			results <- ensureResult{owner: owner, binding: binding, out: out, err: err}
		}()
	}
	close(start)
	var accepted *ensureResult
	denied := 0
	for range 2 {
		result := <-results
		if result.err == nil {
			copy := result
			accepted = &copy
		} else if isRemoteCode(result.err, kubernetes.CodeResourceExhausted) {
			denied++
		} else {
			t.Fatalf("quota CAS returned unexpected error: %v", result.err)
		}
	}
	if accepted == nil || denied != 1 {
		t.Fatalf("quota CAS pod_uids=%v accepted=%v resource_exhausted=%d, want one each", replicaUIDs, accepted != nil, denied)
	}
	if err := client.CommitReference(ctx, kubernetes.ReferenceRequest{Environment: accepted.out.Environment, Owner: accepted.owner, BindingID: accepted.binding, OperationID: "ensure-" + accepted.binding}); err != nil {
		t.Fatal(err)
	}
	waitReady(t, ctx, client, accepted.owner, accepted.binding, accepted.out.Environment)

	// Then exercise Kubernetes admission itself. Tighten only the fixture-owned
	// namespace's PVC count to one additional claim and restore the known chart
	// value before converging and explicitly deleting these synthetic allocations.
	pvcBaseline := resourceCount(t, ctx, kubeconfig, "pvc")
	runKubectl(t, ctx, kubeconfig, "patch", "resourcequota/mecatl-execution", "-n", namespace, "--type=merge", "-p", fmt.Sprintf(`{"spec":{"hard":{"persistentvolumeclaims":"%d"}}}`, pvcBaseline+1))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		_ = command(cleanupCtx, kubeconfig, "patch", "resourcequota/mecatl-execution", "-n", namespace, "--type=merge", "-p", `{"spec":{"hard":{"persistentvolumeclaims":"100"}}}`).Run()
	})

	allocations := make([]ensureResult, 0, 2)
	quotaKubeRevision := kindTemplateRevision(t, ctx, client, "quota-kube")
	for i := 0; i < 2; i++ {
		owner := kubernetes.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: fmt.Sprintf("quota-kube-%d", i)}
		binding := fmt.Sprintf("quota-kube-%d-%d", i, time.Now().UnixNano())
		out, err := client.EnsureTemplate(ctx, binding, "quota-kube", quotaKubeRevision, owner, "ensure-"+binding)
		if err != nil {
			t.Fatalf("create quota admission candidate: %v", err)
		}
		allocations = append(allocations, ensureResult{owner: owner, binding: binding, out: out})
	}
	deadline := time.Now().Add(2 * time.Minute)
	var blocked ensureResult
	for time.Now().Before(deadline) {
		for _, allocation := range allocations {
			status := readExecutionStatus(t, ctx, kubeconfig, allocation.out.Environment.ID)
			if !status.Ready && status.ReadyReason == "PVCUnavailable" && resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+allocation.out.Environment.ID) == 0 {
				blocked = allocation
			}
		}
		if blocked.binding != "" {
			break
		}
		time.Sleep(time.Second)
	}
	if blocked.binding == "" {
		t.Fatal("Kubernetes PVC quota did not leave one allocation NotReady with reason PVCUnavailable")
	}
	if resourceCount(t, ctx, kubeconfig, "pvc") != pvcBaseline+1 {
		t.Fatal("PVC quota admitted more than one additional workspace")
	}
	runKubectl(t, ctx, kubeconfig, "patch", "resourcequota/mecatl-execution", "-n", namespace, "--type=merge", "-p", `{"spec":{"hard":{"persistentvolumeclaims":"100"}}}`)
	waitExecutionStatus(t, ctx, kubeconfig, blocked.out.Environment.ID, func(s executionStatus) bool { return s.Ready })

	all := append(allocations, *accepted)
	for _, allocation := range all {
		if err := client.CommitReference(ctx, kubernetes.ReferenceRequest{Environment: allocation.out.Environment, Owner: allocation.owner, BindingID: allocation.binding, OperationID: "ensure-" + allocation.binding}); err != nil {
			t.Fatal(err)
		}
		waitReady(t, ctx, client, allocation.owner, allocation.binding, allocation.out.Environment)
		retireSyntheticEnvironment(t, ctx, client, kubeconfig, allocation.owner, allocation.binding, allocation.out.Environment)
	}
}

func retireSyntheticEnvironment(t *testing.T, ctx context.Context, client *kubeclient.Client, kubeconfig string, owner kubernetes.Owner, binding string, ref kubernetes.EnvironmentRef) {
	t.Helper()
	deleteRef := kubernetes.ReferenceRequest{Environment: ref, Owner: owner, BindingID: binding, OperationID: "delete-ref-" + binding}
	if err := client.PrepareReferenceDelete(ctx, deleteRef); err != nil {
		t.Fatal(err)
	}
	if err := client.ConfirmReferenceDelete(ctx, deleteRef); err != nil {
		t.Fatal(err)
	}
	status := readExecutionStatus(t, ctx, kubeconfig, ref.ID)
	request := kubernetes.RetireEnvironmentRequest{Environment: ref, Owner: owner, ExpectedEpoch: status.Epoch, ExpectedPodUID: status.PodUID, ExpectedPVCUID: status.PVCUID, OperationID: "retire-" + binding}
	if err := client.RetireEnvironment(ctx, request); err != nil {
		t.Fatal(err)
	}
	retired := waitExecutionStatus(t, ctx, kubeconfig, ref.ID, func(s executionStatus) bool { return s.Retired && s.ExecutorTerminated })
	if err := client.DeleteRetiredEnvironment(ctx, ref, owner, retired.PVCUID, "delete-retired-"+binding); err != nil {
		t.Fatal(err)
	}
	waitResourceAbsent(t, ctx, kubeconfig, "executionenvironment", ref.ID)
}

func TestKindExecutionProductionPendingDeleteOutageRecovery(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClientAs(t, ctx, state, kubeconfig, "qualification")
	owner, binding, attached := createProductionEnvironment(t, ctx, client, "pending-delete")
	// Keep the client-side reference reconciler offline while proving that a
	// pending deletion survives the provider's own outage. Otherwise it may
	// legitimately complete the synthetic (session-less) intent first.
	runKubectl(t, ctx, kubeconfig, "scale", "deployment/mecak8s", "-n", namespace, "--replicas=0")
	runKubectl(t, ctx, kubeconfig, "wait", "--for=delete", "pod", "-n", namespace, "-l", "app.kubernetes.io/name=mecak8s", "--timeout=2m")
	t.Cleanup(func() {
		restoreCtx, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		runKubectl(t, restoreCtx, kubeconfig, "scale", "deployment/mecak8s", "-n", namespace, "--replicas=1")
		runKubectl(t, restoreCtx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	})
	request := kubernetes.ReferenceRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, OperationID: "pending-delete-outage"}
	if err := client.PrepareReferenceDelete(ctx, request); err != nil {
		t.Fatal(err)
	}
	if got := executionReferences(t, ctx, kubeconfig, attached.Environment.ID)[binding]; got != string(kubernetes.ReferencePendingDelete) {
		t.Fatalf("prepared reference state=%q", got)
	}
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecatl-execution", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecatl-execution", "-n", namespace, "--timeout=240s")
	client, _ = productionClientAs(t, ctx, state, kubeconfig, "qualification")
	intents, err := client.ListReferenceIntents(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, intent := range intents {
		if intent.Environment == attached.Environment && intent.BindingID == binding && intent.State == kubernetes.ReferencePendingDelete && intent.OperationID == request.OperationID {
			found = true
		}
	}
	if !found {
		exact, exactErr := client.FindReferenceIntent(ctx, owner, attached.Environment, binding)
		t.Fatalf("pending-delete intent was not durable across provider outage: listed=%d exact_code=%s exact_state=%q exact_operation_match=%t", len(intents), remoteErrorCode(exactErr), exact.State, exact.OperationID == request.OperationID)
	}
	intruderTLS := loadTLS(t, filepath.Join(state, "pki"), "intruder", "mecatl-execution.execution-qualification.svc.cluster.local")
	forward := portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	intruder, err := kubeclient.New(forward.addr, intruderTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer intruder.Close()
	private, err := intruder.ListReferenceIntents(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(private) != 0 {
		t.Fatal("pending reference intent crossed the mTLS client privacy boundary")
	}
	if err := client.ConfirmReferenceDelete(ctx, request); err != nil {
		t.Fatal(err)
	}
	waitReferenceSet(t, ctx, kubeconfig, attached.Environment.ID)
	if resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+attached.Environment.ID) != 1 {
		t.Fatal("pending-delete recovery removed retained storage")
	}
	status := readExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID)
	retire := kubernetes.RetireEnvironmentRequest{Environment: attached.Environment, Owner: owner, ExpectedEpoch: status.Epoch, ExpectedPodUID: status.PodUID, ExpectedPVCUID: status.PVCUID, OperationID: "retire-pending-delete"}
	if err := client.RetireEnvironment(ctx, retire); err != nil {
		t.Fatal(err)
	}
	retired := waitExecutionStatus(t, ctx, kubeconfig, attached.Environment.ID, func(s executionStatus) bool { return s.Retired && s.ExecutorTerminated })
	if err := client.DeleteRetiredEnvironment(ctx, attached.Environment, owner, retired.PVCUID, "delete-pending-delete"); err != nil {
		t.Fatal(err)
	}
}

func createSessionAfterProviderReload(t *testing.T, ctx context.Context, addr, token string) string {
	t.Helper()
	body := []byte(`{"limits":{"max_turns":16,"max_tool_calls":24,"max_consecutive_failures":3}}`)
	deadline := time.Now().Add(90 * time.Second)
	for {
		status, response := request(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions", token, body)
		if status == http.StatusCreated {
			var out struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(response, &out); err != nil || out.SessionID == "" {
				t.Fatal("create session returned no id")
			}
			return out.SessionID
		}
		if status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("create after provider reload status=%d", status)
		}
		select {
		case <-ctx.Done():
			t.Fatal("provider reload did not converge")
		case <-time.After(2 * time.Second):
		}
	}
}

func TestKindExecutionProductionClearForkLifecycle(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	stageStarted := time.Now()
	applyMockScript(t, ctx, kubeconfig, "mock-script.json")
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	t.Log("stage=scripted_source starting")
	provider, _ := productionClient(t, ctx, state, kubeconfig)

	tokenForward := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	alice := fixtureToken(t, ctx, tokenForward.addr, filepath.Join(state, "pki"), "alice")
	bob := fixtureToken(t, ctx, tokenForward.addr, filepath.Join(state, "pki"), "bob")
	tokenForward.stop()
	agent := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agent.stop()

	stepStarted := time.Now()
	source := createSessionAfterProviderReload(t, ctx, agent.addr, alice)
	logQualificationStep(t, &stepStarted, "scripted_source", "create_session")
	body := prompt(t, ctx, agent.addr, source, alice, "run the scripted remote qualification")
	logQualificationStep(t, &stepStarted, "scripted_source", "prompt_stream")
	assertMockJourney(t, body)
	logQualificationStage(t, &stageStarted, "scripted_source", "source_ready")
	owner := kubernetes.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: "alice"}
	allocation := kubernetes.EnsureEnvironmentResponse{Environment: environmentForBinding(t, ctx, kubeconfig, source)}
	attached := waitReady(t, ctx, provider, owner, source, allocation.Environment)
	before := readExecutionStatus(t, ctx, kubeconfig, allocation.Environment.ID)
	logQualificationStage(t, &stageStarted, "source_ready", "publish_successors")

	forkID := successorSession(t, ctx, agent.addr, source, alice, "fork")
	clearID := successorSession(t, ctx, agent.addr, source, alice, "clear")
	if forkID == source || clearID == source || forkID == clearID {
		t.Fatal("Clear/Fork did not publish distinct session identities")
	}
	if got := getSession(t, ctx, agent.addr, forkID, bob); got != http.StatusNotFound {
		t.Fatalf("unknown owner observed fork: status=%d", got)
	}
	if got := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); got < 1 {
		t.Fatal("successor publication lost its source environment")
	}
	waitReferenceSet(t, ctx, kubeconfig, allocation.Environment.ID, source, forkID, clearID)
	logQualificationStage(t, &stageStarted, "publish_successors", "run_exclusion")
	after := readExecutionStatus(t, ctx, kubeconfig, allocation.Environment.ID)
	if after.PVCUID != before.PVCUID || after.PodUID != before.PodUID || after.Epoch != before.Epoch {
		t.Fatal("Clear/Fork changed the exact remote execution identity")
	}
	for _, binding := range []string{forkID, clearID} {
		if _, err := provider.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: allocation.Environment, Owner: owner, BindingID: binding}, Purpose: kubernetes.PurposeSession}); err != nil {
			t.Fatalf("successor %s did not attach to source environment: %v", binding, err)
		}
	}

	claim, err := provider.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: source, RunID: "source-blocker", OperationID: "source-blocker-acquire", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.AcquireRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: clearID, RunID: "clear-overlap", OperationID: "clear-overlap-acquire", TTL: time.Minute}); err == nil || !isRemoteCode(err, kubernetes.CodeConflict) {
		t.Fatalf("second session admitted an overlapping run: %v", err)
	}
	if err := provider.ReleaseRun(ctx, kubernetes.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: source, RunID: claim.RunID, ClaimID: claim.ClaimID, Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration, OperationID: "source-blocker-release"}); err != nil {
		t.Fatal(err)
	}
	clearAttached := waitReady(t, ctx, provider, owner, clearID, allocation.Environment)
	_, release := acquireRun(t, ctx, provider, owner, clearID, clearAttached, "clear-after-release")
	release()
	logQualificationStage(t, &stageStarted, "run_exclusion", "delete_references")

	for _, id := range []string{forkID, clearID, source} {
		status, body := request(t, ctx, http.MethodPost, "http://"+agent.addr+"/v1/sessions/"+id+"/delete", alice, nil)
		if status != http.StatusNoContent {
			t.Fatalf("delete session %s status=%d body=%s", id, status, body)
		}
	}
	waitReferenceSet(t, ctx, kubeconfig, allocation.Environment.ID)
	final := readExecutionStatus(t, ctx, kubeconfig, allocation.Environment.ID)
	if final.PVCUID != before.PVCUID || resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+allocation.Environment.ID) != 1 {
		t.Fatal("session deletion removed or replaced the retained workspace")
	}
	logQualificationStage(t, &stageStarted, "delete_references", "complete")
}

func environmentForBinding(t *testing.T, ctx context.Context, kubeconfig, binding string) kubernetes.EnvironmentRef {
	t.Helper()
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Revision string `json:"revision"`
			} `json:"spec"`
			Status struct {
				References []struct {
					BindingID string `json:"bindingID"`
				} `json:"references"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, "get", "executionenvironments", "-n", namespace, "-o", "json"), &list); err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		for _, ref := range item.Status.References {
			if ref.BindingID == binding && item.Metadata.Name != "" && item.Spec.Revision != "" {
				return kubernetes.EnvironmentRef{ID: item.Metadata.Name, Revision: item.Spec.Revision}
			}
		}
	}
	t.Fatalf("no exact execution environment owns binding %s", binding)
	return kubernetes.EnvironmentRef{}
}

func successorSession(t *testing.T, ctx context.Context, addr, source, token, operation string) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		status, body := request(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions/"+source+"/"+operation, token, []byte(`{}`))
		if status == http.StatusCreated {
			var out struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(body, &out) != nil || out.SessionID == "" {
				t.Fatalf("%s session returned no identity", operation)
			}
			return out.SessionID
		}
		if status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("%s session status=%d", operation, status)
		}
		select {
		case <-ctx.Done():
			t.Fatal("successor admission did not converge")
		case <-time.After(2 * time.Second):
		}
	}
}

func waitReferenceSet(t *testing.T, ctx context.Context, kubeconfig, environmentID string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		got := executionReferences(t, ctx, kubeconfig, environmentID)
		if len(got) == len(want) {
			matched := true
			for _, binding := range want {
				if got[binding] != string(kubernetes.ReferencePublished) {
					matched = false
				}
			}
			if matched {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("environment references did not converge to published set %v", want)
}

func executionReferences(t *testing.T, ctx context.Context, kubeconfig, environmentID string) map[string]string {
	t.Helper()
	var object struct {
		Status struct {
			References []struct {
				BindingID string `json:"bindingID"`
				State     string `json:"state"`
			} `json:"references"`
		} `json:"status"`
	}
	if err := json.Unmarshal(runKubectl(t, ctx, kubeconfig, "get", "executionenvironment", environmentID, "-n", namespace, "-o", "json"), &object); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(object.Status.References))
	for _, ref := range object.Status.References {
		out[ref.BindingID] = ref.State
	}
	return out
}

func TestKindExecutionProductionFailureArtifactBoundary(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	output := filepath.Join(state, fmt.Sprintf("artifact-boundary-%d.jsonl", time.Now().UnixNano()))
	cmd := exec.CommandContext(ctx, "sh", "../../deploy/mecatl-execution-kind/collect-failure.sh", kubeconfig, os.Getenv("MECATL_KUBE_CONTEXT"), output)
	cmd.Env = cleanEnv()
	if err := cmd.Run(); err != nil {
		t.Fatal("bounded failure collector failed")
	}
	artifact, err := os.ReadFile(output)
	if err != nil {
		t.Fatal("sanitized failure artifact unavailable")
	}
	if len(artifact) > 1<<20 {
		t.Fatal("sanitized failure artifact exceeds one MiB")
	}
	for _, forbidden := range []string{"kubeconfig", "BEGIN PRIVATE KEY", "Bearer ", "ownerSubject", "clientHash", "Secret/data"} {
		if strings.Contains(string(artifact), forbidden) {
			t.Fatalf("sanitized failure artifact contains forbidden class %q", forbidden)
		}
	}
}
