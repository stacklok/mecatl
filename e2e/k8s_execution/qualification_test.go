//go:build kind_execution_e2e

package k8s_execution_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	tuiClient "github.com/stacklok/mecatl/cmd/mecatui/client"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/environment/executionclient"
	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	"github.com/stacklok/mecatl/environment/executionclient/executorclient"
)

const namespace = "execution-qualification"

func TestKindExecutionQualification(t *testing.T) {
	state := os.Getenv("MECATL_EXECUTION_QUAL_STATE")
	if state == "" || os.Getenv("MECATL_KUBE_CONTEXT") == "" {
		t.Fatal("MECATL_EXECUTION_QUAL_STATE and MECATL_KUBE_CONTEXT are required; run task e2e:k8s:execution")
	}
	kubeconfig := filepath.Join(state, "kubeconfig")
	pki := filepath.Join(state, "pki")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	stageStarted := time.Now()
	t.Log("stage=mock_rollout starting")
	applyMockScript(t, ctx, kubeconfig, "mock-script.json")
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	logQualificationStage(t, &stageStarted, "mock_rollout", "direct_environment")

	baseline := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev")
	providerForward := portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	providerTLS := loadTLS(t, pki, "mecak8s", "mecatl-execution.execution-qualification.svc.cluster.local")
	providerClient, err := executionclient.New(providerForward.addr, providerTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer providerClient.Close()
	templateRevision := kindTemplateRevision(t, ctx, providerClient, "go")
	if _, err = providerClient.ValidateTemplate(ctx, "go", templateRevision); err != nil {
		t.Fatalf("validate template: %v", err)
	}
	if got := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); got != baseline {
		t.Fatalf("profile validation changed environment count from %d to %d", baseline, got)
	}

	owner := executionenv.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: "alice"}
	binding := fmt.Sprintf("direct-binding-%d", time.Now().UnixNano())
	operationID := fmt.Sprintf("direct-ensure-%d", time.Now().UnixNano())
	first, err := providerClient.EnsureTemplate(ctx, binding, "go", templateRevision, owner, operationID)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := providerClient.CommitReference(ctx, executionenv.ReferenceRequest{Environment: first.Environment, Owner: owner, BindingID: binding, OperationID: operationID}); err != nil {
		t.Fatalf("commit reference: %v", err)
	}
	if first.Environment.ID == "" || first.Environment.Revision == "" {
		t.Fatal("ensure returned an empty exact environment reference")
	}
	ready := waitReady(t, ctx, providerClient, owner, binding, first.Environment)
	if os.Getenv("MECATL_EXECUTION_QUAL_PROFILE") == "production" {
		assertProductionExecutorPod(t, ctx, kubeconfig, first.Environment.ID)
	}
	if ready.Environment != first.Environment {
		t.Fatalf("ready reference drifted: got %+v want %+v", ready.Environment, first.Environment)
	}
	second, err := providerClient.EnsureTemplate(ctx, binding, "go", templateRevision, owner, operationID)
	if err != nil {
		t.Fatalf("repeat ensure: %v", err)
	}
	if second.Environment != first.Environment {
		t.Fatalf("repeat ensure changed identity: got %+v want %+v", second.Environment, first.Environment)
	}
	if got := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); got != baseline+1 {
		t.Fatalf("repeat ensure left %d environments, want baseline + 1 (%d)", got, baseline+1)
	}
	if got := resourceCount(t, ctx, kubeconfig, "pods -l execution.mecatl.dev/environment="+first.Environment.ID); got != 1 {
		t.Fatalf("executor pods = %d, want 1", got)
	}
	if got := resourceCount(t, ctx, kubeconfig, "pvc -l execution.mecatl.dev/environment="+first.Environment.ID); got != 1 {
		t.Fatalf("workspace PVCs = %d, want 1", got)
	}
	logQualificationStage(t, &stageStarted, "direct_environment", "authorization_preflight")

	intruderTLS := loadTLS(t, pki, "intruder", "mecatl-execution.execution-qualification.svc.cluster.local")
	intruder, err := executionclient.New(providerForward.addr, intruderTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer intruder.Close()
	if inventory, err := intruder.ListExecutionTemplates(ctx); err != nil || len(inventory.GetItems()) != 0 {
		t.Fatalf("ungranted mTLS client saw execution templates: count=%d err=%v", len(inventory.GetItems()), err)
	}
	_, err = intruder.Attach(ctx, executionenv.AttachEnvironmentRequest{Context: executionenv.RequestContext{Environment: first.Environment, Owner: owner, BindingID: binding}, Purpose: executionenv.PurposeSession})
	if err == nil || (!isRemoteCode(err, executionenv.CodePermissionDenied) && !isRemoteCode(err, executionenv.CodeNotFound)) {
		t.Fatalf("different client attach error = %v, want an existence-hiding denial", err)
	}
	rc, releaseIntruderTarget := acquireRun(
		t,
		ctx,
		providerClient,
		owner,
		binding,
		ready,
		"intruder-target",
	)
	for name, call := range map[string]func() error{
		"command": func() error {
			_, err := runCommand(ctx, intruder, rc, "true", 30*time.Second)
			return err
		},
		"file read": func() error {
			_, err := intruder.Workspace(rc).Read(ctx, "not-owned")
			return err
		},
		"file create": func() error {
			_, err := intruder.Workspace(rc).CreateFile(ctx, "not-owned", []byte("x\n"))
			return err
		},
		"environment retire": func() error {
			return intruder.RetireEnvironment(ctx, executionenv.RetireEnvironmentRequest{Environment: rc.Environment, Owner: rc.Owner, ExpectedEpoch: rc.Epoch, ExpectedPodUID: "wrong-pod", ExpectedPVCUID: "wrong-pvc", OperationID: "unauthorized-retire"})
		},
	} {
		err := call()
		denied := isRemoteCode(err, executionenv.CodePermissionDenied) ||
			isRemoteCode(err, executionenv.CodeUnauthenticated) ||
			name != "environment retire" && isRemoteCode(err, executionenv.CodeNotFound)
		if err == nil || !denied {
			t.Fatalf("different client %s error = %v, want an existence-hiding denial", name, err)
		}
	}
	releaseIntruderTarget()
	providerForward.stop()
	providerClient.Close()
	unreachable, err := executionclient.New(providerForward.addr, providerTLS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unreachable.ValidateTemplate(ctx, "go", templateRevision); err == nil {
		t.Fatal("provider endpoint loss unexpectedly fell back")
	}
	unreachable.Close()
	providerForward = portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	providerTLS = loadTLS(t, pki, "mecak8s", "mecatl-execution.execution-qualification.svc.cluster.local")
	providerClient, err = executionclient.New(providerForward.addr, providerTLS)
	if err != nil {
		t.Fatal(err)
	}
	waitProviderRPCReady(t, ctx, providerClient, providerForward.addr, providerTLS)
	defer providerClient.Close()

	tokenForward := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	alice := fixtureToken(t, ctx, tokenForward.addr, pki, "alice")
	bob := fixtureToken(t, ctx, tokenForward.addr, pki, "bob")
	tokenForward.stop()
	agentForward := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	catalogStatus, catalogBody := request(t, ctx, http.MethodGet, "http://"+agentForward.addr+"/v1/execution-templates", alice, nil)
	if catalogStatus != http.StatusOK {
		t.Fatalf("authenticated template catalog status=%d", catalogStatus)
	}
	var catalog struct {
		Items []struct {
			Template struct {
				ID       string `json:"id"`
				Revision string `json:"revision"`
			} `json:"template"`
		} `json:"items"`
	}
	if err := json.Unmarshal(catalogBody, &catalog); err != nil {
		t.Fatal(err)
	}
	approved := false
	for _, item := range catalog.Items {
		if item.Template.ID == "go" && item.Template.Revision == templateRevision {
			approved = true
		}
	}
	if !approved {
		t.Fatalf("authenticated catalog omitted approved go revision %s", templateRevision)
	}
	if status, body := request(t, ctx, http.MethodGet, "http://"+agentForward.addr+"/v1/execution-templates", bob, nil); status != http.StatusOK || !bytes.Contains(body, []byte(`"items":[]`)) {
		t.Fatalf("unapproved owner catalog status=%d; expected empty inventory", status)
	}
	if status, _ := request(t, ctx, http.MethodPost, "http://"+agentForward.addr+"/v1/sessions", bob, []byte(`{"mode":"default"}`)); status == http.StatusCreated || status/100 != 4 {
		t.Fatalf("unapproved owner default template bind status=%d", status)
	}
	beforeNoFS := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev")
	status, noFSBody := request(t, ctx, http.MethodPost, "http://"+agentForward.addr+"/v1/sessions", alice, []byte(`{"execution":{"none":{}},"mode":"default"}`))
	if status != http.StatusCreated {
		t.Fatalf("create no-fs session status=%d body=%s", status, noFSBody)
	}
	if afterNoFS := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); afterNoFS != beforeNoFS {
		t.Fatalf("no-fs session allocated execution resources: before=%d after=%d", beforeNoFS, afterNoFS)
	}
	for name, payload := range map[string]string{
		"legacy-profile":     `{"profile":"go","mode":"default"}`,
		"malformed-template": `{"execution":{"template":{"id":"go"}},"mode":"default"}`,
		"unknown-template":   `{"execution":{"template":{"id":"unapproved","revision":"` + templateRevision + `"}},"mode":"default"}`,
		"stale-revision":     `{"execution":{"template":{"id":"go","revision":"v1-` + strings.Repeat("0", 64) + `"}},"mode":"default"}`,
	} {
		status, _ := request(t, ctx, http.MethodPost, "http://"+agentForward.addr+"/v1/sessions", alice, []byte(payload))
		if status == http.StatusCreated || status/100 != 4 {
			t.Fatalf("%s unsafe create status=%d", name, status)
		}
	}
	if got := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); got != beforeNoFS {
		t.Fatal("rejected template selection allocated an environment")
	}
	logQualificationStage(t, &stageStarted, "authorization_preflight", "scripted_prompt")
	stepStarted := time.Now()
	sessionID := createSession(t, ctx, agentForward.addr, alice, templateRevision)
	logQualificationStep(t, &stepStarted, "scripted_prompt", "create_session")
	body := prompt(t, ctx, agentForward.addr, sessionID, alice, "run the scripted remote qualification")
	logQualificationStep(t, &stepStarted, "scripted_prompt", "prompt_stream")
	if err := os.WriteFile(filepath.Join(state, "mock-journey.sse"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	assertMockJourney(t, body)
	logQualificationStage(t, &stageStarted, "scripted_prompt", "independent_verification")
	stepStarted = time.Now()
	lookup := environmentForBinding(t, ctx, kubeconfig, sessionID)
	attached := waitReady(t, ctx, providerClient, owner, sessionID, lookup)
	waitAgentRunReleased(t, ctx, kubeconfig, lookup.ID)
	rc, releaseVerification := acquireRun(t, ctx, providerClient, owner, sessionID, attached, fmt.Sprintf("independent-verify-%d", time.Now().UnixNano()))
	proof, err := providerClient.Workspace(rc).Read(ctx, "proof.txt")
	if err != nil || string(proof) != "beta\n" {
		t.Fatalf("independent file proof failed: err=%v", err)
	}
	logQualificationStep(t, &stepStarted, "independent_verification", "attach_and_read")
	verification, err := runCommand(ctx, providerClient, rc, "go test ./...", 2*time.Minute)
	if err != nil || verification.ExitCode != 0 {
		t.Fatalf("independent go test proof failed: err=%v exit=%d", err, verification.ExitCode)
	}
	logQualificationStep(t, &stepStarted, "independent_verification", "go_test")
	releaseVerification()
	qualifyRemoteFileTools(t, ctx, providerClient, owner, sessionID, lookup)
	secondSession := createSession(t, ctx, agentForward.addr, alice, templateRevision)
	secondLookup := environmentForBinding(t, ctx, kubeconfig, secondSession)
	if secondLookup == lookup {
		t.Fatal("two sessions selected the same template allocation")
	}
	secondReady := waitReady(t, ctx, providerClient, owner, secondSession, secondLookup)
	if firstPVC, secondPVC := readExecutionStatus(t, ctx, kubeconfig, lookup.ID).PVCUID, readExecutionStatus(t, ctx, kubeconfig, secondLookup.ID).PVCUID; firstPVC == "" || secondPVC == "" || firstPVC == secondPVC {
		t.Fatalf("sessions share a PVC or lack a PVC: first=%q second=%q", firstPVC, secondPVC)
	}
	secondRun, releaseSecond := acquireRun(t, ctx, providerClient, owner, secondSession, secondReady, "second-session-sentinel")
	secondFiles := providerClient.Workspace(secondRun)
	_, err = secondFiles.CreateFile(ctx, "second-sentinel", []byte("isolated-second\n"))
	if err != nil {
		t.Fatal("write second session sentinel:", err)
	}
	if content, err := secondFiles.Read(ctx, "proof.txt"); err == nil || len(content) != 0 {
		t.Fatal("second session read first session's sentinel")
	}
	releaseSecond()
	firstReady := waitReady(t, ctx, providerClient, owner, sessionID, lookup)
	firstRun, releaseFirst := acquireRun(t, ctx, providerClient, owner, sessionID, firstReady, "first-session-isolation")
	firstFiles := providerClient.Workspace(firstRun)
	content, err := firstFiles.Read(ctx, "proof.txt")
	if err != nil || string(content) != "beta\n" {
		t.Fatal("first session lost its sentinel")
	}
	if content, err := firstFiles.Read(ctx, "second-sentinel"); err == nil || len(content) != 0 {
		t.Fatal("first session read second session's sentinel")
	}
	releaseFirst()
	if status := getSession(t, ctx, agentForward.addr, sessionID, bob); status != http.StatusNotFound {
		t.Fatalf("different OIDC owner read status = %d, want 404", status)
	}
	agentForward.stop()
	logQualificationStep(t, &stepStarted, "independent_verification", "file_tools_and_owner")
	logQualificationStage(t, &stageStarted, "independent_verification", "provider_restart")

	applyReattachScript(t, ctx, kubeconfig, state)
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecatl-execution", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecatl-execution", "-n", namespace, "--timeout=180s")
	providerForward = portForward(t, ctx, kubeconfig, "service/mecatl-execution", 8443)
	providerTLS = loadTLS(t, pki, "mecak8s", "mecatl-execution.execution-qualification.svc.cluster.local")
	providerClient, err = executionclient.New(providerForward.addr, providerTLS)
	if err != nil {
		t.Fatal(err)
	}
	waitProviderRPCReady(t, ctx, providerClient, providerForward.addr, providerTLS)
	defer providerClient.Close()
	if refreshed := waitReady(t, ctx, providerClient, owner, sessionID, lookup); refreshed.Environment != lookup {
		t.Fatal("provider did not reattach the exact environment after restart")
	}
	logQualificationStage(t, &stageStarted, "provider_restart", "agent_restart")
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	logQualificationStage(t, &stageStarted, "agent_restart", "reattach_prompt")
	agentForward = portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agentForward.stop()
	body = promptEventually(t, ctx, agentForward.addr, sessionID, alice, "verify exact reattachment after both deployments restarted")
	for _, marker := range []string{"reattach-read", "reattach-shell", "beta", "REMOTE_EXECUTION_REATTACH_COMPLETE", "ok"} {
		if !bytes.Contains(body, []byte(marker)) {
			t.Fatalf("reattach SSE omitted %q", marker)
		}
	}
	if bytes.Contains(body, []byte(`"is_error":true`)) {
		t.Fatal("reattached remote operation contained an error result")
	}
	if got := resourceCount(t, ctx, kubeconfig, "executionenvironments.execution.mecatl.dev"); got != baseline+3 {
		t.Fatalf("post-restart environments = %d, want baseline + direct + two sessions (%d)", got, baseline+3)
	}
	logQualificationStage(t, &stageStarted, "reattach_prompt", "complete")
}

func TestKindExecutionDerivativeUtility(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClient(t, ctx, state, kubeconfig)
	tokenForward := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	alice := fixtureToken(t, ctx, tokenForward.addr, filepath.Join(state, "pki"), "alice")
	tokenForward.stop()
	agentForward := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agentForward.stop()
	owner := executionenv.Owner{Issuer: "https://oidc-issuer.execution-qualification.svc.cluster.local:8443", Subject: "alice"}
	for _, tc := range []struct {
		id      string
		present bool
	}{{"go", false}, {"operator-utility", true}} {
		revision := kindTemplateRevision(t, ctx, client, tc.id)
		sessionID := createSessionTemplate(t, ctx, agentForward.addr, alice, tc.id, revision)
		ref := environmentForBinding(t, ctx, kubeconfig, sessionID)
		ready := waitReady(t, ctx, client, owner, sessionID, ref)
		rc, release := acquireRun(t, ctx, client, owner, sessionID, ready, "operator-utility-"+tc.id)
		utility := "/usr/local/bin/mecatl-operator-utility"
		result, err := runCommand(ctx, client, rc, utility, 30*time.Second)
		release()
		if err != nil {
			t.Fatalf("%s bound Shell: %v", tc.id, err)
		}
		if tc.present {
			if result.ExitCode != 0 || result.Stdout != "mecatl-operator-utility-v1\n" {
				t.Fatalf("derivative utility not executed through bound Shell: exit=%d output=%q",
					result.ExitCode, result.Stdout)
			}
		} else if result.ExitCode == 0 ||
			strings.Contains(result.Stdout, "mecatl-operator-utility-v1") {
			t.Fatal("unique utility is present in supported base image")
		}
	}
	t.Run("incompatible_protocol", func(t *testing.T) {
		revision := kindTemplateRevision(t, ctx, client, "incompatible-derivative")
		sessionID := createSessionTemplate(t, ctx, agentForward.addr, alice, "incompatible-derivative", revision)
		ref := environmentForBinding(t, ctx, kubeconfig, sessionID)
		ready := waitReady(t, ctx, client, owner, sessionID, ref)
		before := readExecutionStatus(t, ctx, kubeconfig, ref.ID)
		if before.PVCUID == "" {
			t.Fatal("negative control has no retained workspace")
		}
		pod := kubeValue(t, ctx, kubeconfig, "get", "pods", "-n", namespace, "-l", "execution.mecatl.dev/environment="+ref.ID, "-o", "jsonpath={.items[0].metadata.name}")
		// Seed independently of the intentionally misconfigured executor.
		runKubectl(t, ctx, kubeconfig, "exec", "-n", namespace, pod, "--", "/bin/sh", "-c", "printf 'retained-negative-control\\n' > /workspace/qualification-sentinel")
		claim, err := client.AcquireRun(ctx, executionenv.RunClaimRequest{Environment: ready.Environment, Owner: owner, BindingID: sessionID, RunID: "incompatible-qualification", OperationID: "incompatible-qualification", TTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		rc := executionenv.RequestContext{Environment: claim.Environment, Owner: owner, BindingID: sessionID, RunID: claim.RunID, ClaimID: claim.ClaimID, Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration}
		corrupt := "/usr/local/bin/mecatl-operator-utility && " +
			"printf 'corrupted\\n' > qualification-sentinel"
		_, err = runCommand(ctx, client, rc, corrupt, 30*time.Second)
		if grpcstatus.Code(err) != codes.Unimplemented ||
			errors.Is(err, executorclient.ErrOutcomeUnknown) {
			t.Fatalf("executor without Commands: err=%v, want unimplemented and not started", err)
		}
		read, err := client.Workspace(rc).Read(ctx, "qualification-sentinel")
		if err != nil || string(read) != "retained-negative-control\n" {
			t.Fatalf("Files service lost the retained workspace: %s", remoteErrorCode(err))
		}
		after := readExecutionStatus(t, ctx, kubeconfig, ref.ID)
		if after.PVCUID != before.PVCUID || after.PodUID != before.PodUID {
			t.Fatal("negative qualification did not retain the exact workspace")
		}
		if uid := kubeValue(t, ctx, kubeconfig, "get", "pvc", "-n", namespace, "-l", "execution.mecatl.dev/environment="+ref.ID, "-o", "jsonpath={.items[0].metadata.uid}"); uid != before.PVCUID {
			t.Fatal("negative qualification replaced or deleted the retained PVC")
		}
		out, err := command(ctx, kubeconfig, "exec", "-n", namespace, pod, "--", "cat", "/workspace/qualification-sentinel").CombinedOutput()
		if err != nil || string(out) != "retained-negative-control\n" {
			t.Fatal("incompatible derivative corrupted retained workspace")
		}
	})
}

// The shipped TUI transport and selection client runs against the authenticated
// mock-model fixture; the interactive terminal itself is covered by UI tests.
func TestKindExecutionTUIClientMockJourney(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	requireOwnedHelmFixture(t, state, kubeconfig)
	applyMockScript(t, ctx, kubeconfig, "mock-script.json")
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	issuer := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	token := fixtureToken(t, ctx, issuer.addr, filepath.Join(state, "pki"), "alice")
	issuer.stop()
	grpcForward := portForward(t, ctx, kubeconfig, "service/mecak8s", 8080)
	httpForward := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer httpForward.stop()
	wire, err := tuiClient.NewClient(tuiClient.DialConfig{
		Server:    grpcForward.addr,
		AuthToken: token,
	})
	if err != nil {
		t.Fatal("dial TUI transport:", err)
	}
	inventory, err := wire.ListExecutionTemplates(ctx)
	if err != nil {
		t.Fatal("discover authenticated TUI catalog:", err)
	}
	var selected tuiClient.ExecutionTemplate
	for _, item := range inventory.Items {
		if item.ID == "go" && item.Revision == os.Getenv("MECATL_EXECUTION_TEMPLATE_REVISION") {
			selected = item
		}
	}
	bothCapabilities := []string{"filesystem", "foreground-command"}
	if selected.ID == "" || !slices.Equal(selected.Capabilities, bothCapabilities) {
		t.Fatal("TUI catalog omitted the exact eligible filesystem and Shell template")
	}
	sessionID, caps, _, err := wire.CreateSessionWithExecution(ctx, 0, tuiClient.ModelSelection{}, tuiClient.ExecutionChoice{TemplateID: selected.ID, Revision: selected.Revision})
	if err != nil || sessionID == "" || !slices.Equal(caps.Execution, bothCapabilities) {
		t.Fatal("TUI client did not bind exact execution with files and Shell:", err)
	}
	ref := environmentForBinding(t, ctx, kubeconfig, sessionID)
	assertMockJourney(t, prompt(t, ctx, httpForward.addr, sessionID, token, "run the scripted remote qualification"))
	pvcUID := readExecutionStatus(t, ctx, kubeconfig, ref.ID).PVCUID
	if err := wire.Close(); err != nil {
		t.Fatal("close TUI transport:", err)
	}
	grpcForward.stop()
	httpForward.stop()
	applyReattachScript(t, ctx, kubeconfig, state)
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
	grpcForward = portForward(t, ctx, kubeconfig, "service/mecak8s", 8080)
	defer grpcForward.stop()
	httpForward = portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer httpForward.stop()
	wire, err = tuiClient.NewClient(tuiClient.DialConfig{
		Server:    grpcForward.addr,
		AuthToken: token,
	})
	if err != nil {
		t.Fatal("reconnect TUI transport:", err)
	}
	defer wire.Close()
	snapshot, err := wire.GetSession(ctx, sessionID)
	if err != nil || !slices.Equal(snapshot.Capabilities.Execution, bothCapabilities) {
		t.Fatal("TUI reconnect lost bound capabilities:", err)
	}
	if got := environmentForBinding(t, ctx, kubeconfig, sessionID); got != ref || readExecutionStatus(t, ctx, kubeconfig, ref.ID).PVCUID != pvcUID || pvcUID == "" {
		t.Fatal("TUI reconnect replaced exact environment or workspace PVC")
	}
	reconnected := promptEventually(t, ctx, httpForward.addr, sessionID, token, "verify exact reattachment after restart")
	for _, marker := range []string{"reattach-read", "reattach-shell", "beta", "REMOTE_EXECUTION_REATTACH_COMPLETE"} {
		if !bytes.Contains(reconnected, []byte(marker)) {
			t.Fatalf("TUI client reconnected session missing %s", marker)
		}
	}
	applyMockScript(t, ctx, kubeconfig, "mock-script.json")
	runKubectl(t, ctx, kubeconfig, "rollout", "restart", "deployment/mecak8s", "-n", namespace)
	runKubectl(t, ctx, kubeconfig, "rollout", "status", "deployment/mecak8s", "-n", namespace, "--timeout=240s")
}

func logQualificationStage(t *testing.T, started *time.Time, completed, next string) {
	t.Helper()
	t.Logf("stage=%s elapsed=%s next=%s", completed, time.Since(*started).Round(time.Millisecond), next)
	*started = time.Now()
}

func logQualificationStep(t *testing.T, started *time.Time, stage, step string) {
	t.Helper()
	t.Logf("stage=%s step=%s elapsed=%s", stage, step, time.Since(*started).Round(time.Millisecond))
	*started = time.Now()
}

func assertMockJourney(t *testing.T, body []byte) {
	t.Helper()
	expected := map[string]struct {
		name string
		key  string
		want string
	}{
		"write-proof": {"Write", "path", "proof.txt"}, "read-before-edit": {"Read", "path", "proof.txt"},
		"edit-proof": {"Edit", "path", "proof.txt"}, "copy-proof": {"Copy", "destination", "copy.txt"},
		"move-proof": {"Move", "destination", "moved.txt"}, "glob-proof": {"Glob", "pattern", "*.txt"},
		"grep-proof": {"Grep", "pattern", "beta"}, "write-mod": {"Write", "path", "go.mod"},
		"write-test": {"Write", "path", "remote_test.go"}, "shell-go-test": {"Shell", "command", "go test ./..."},
		"remove-moved": {"Remove", "path", "moved.txt"}, "read-final": {"Read", "path", "proof.txt"},
	}
	calls := map[string]string{}
	results := map[string]*mecatlv1.ToolResult{}
	stop := ""
	for _, line := range bytes.Split(body, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		var ev mecatlv1.Event
		if err := json.Unmarshal(bytes.TrimPrefix(line, []byte("data: ")), &ev); err != nil {
			t.Fatalf("decode harness SSE event: %v", err)
		}
		if ev.ToolCall != nil {
			want, ok := expected[ev.ToolCall.Id]
			if !ok {
				t.Fatalf("unexpected tool call id %q", ev.ToolCall.Id)
			}
			if ev.ToolCall.Name != want.name {
				t.Fatalf("tool call %s name=%s want=%s", ev.ToolCall.Id, ev.ToolCall.Name, want.name)
			}
			var args map[string]json.RawMessage
			var got string
			if json.Unmarshal([]byte(ev.ToolCall.Args), &args) != nil || json.Unmarshal(args[want.key], &got) != nil || got != want.want {
				t.Fatalf("tool call %s did not carry expected structured argument", ev.ToolCall.Id)
			}
			calls[ev.ToolCall.Id] = ev.ToolCall.Name
		}
		if ev.ToolResult != nil {
			results[ev.ToolResult.CallId] = ev.ToolResult
		}
		if ev.Result != nil {
			stop = ev.Result.Stop
		}
	}
	for id := range expected {
		if calls[id] == "" {
			t.Fatalf("missing structured tool call %s (%s)", id, mockSSEStatus(body))
		}
		result := results[id]
		if result == nil || result.IsError {
			t.Fatalf("tool call %s has no correlated successful result", id)
		}
	}
	if result := results["shell-go-test"]; !strings.Contains(result.Content, "[exit code: 0]") {
		t.Fatal("model-issued exact go test did not return exit code 0")
	}
	if result := results["read-final"]; !strings.Contains(result.Content, "beta") {
		t.Fatal("final Read result did not contain persisted proof")
	}
	if stop != "end_turn" {
		t.Fatalf("mock harness stop=%q, want end_turn", stop)
	}
}

func mockSSEStatus(body []byte) string {
	var names []string
	errorClasses := map[string]int{}
	stop := "missing"
	for _, line := range bytes.Split(body, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		var ev mecatlv1.Event
		if json.Unmarshal(bytes.TrimPrefix(line, []byte("data: ")), &ev) != nil {
			continue
		}
		if ev.ToolCall != nil {
			names = append(names, ev.ToolCall.Name)
		}
		if ev.ToolResult != nil && ev.ToolResult.IsError {
			errorClasses[classifyMockToolError(ev.ToolResult.Content)]++
		}
		if ev.Result != nil {
			stop = ev.Result.Stop
		}
	}
	return fmt.Sprintf("tools=%s error_classes=%v stop=%s", strings.Join(names, ","), errorClasses, stop)
}

func classifyMockToolError(content string) string {
	content = strings.ToLower(content)
	for _, class := range []string{"grant", "permission", "owner", "stale", "unavailable", "not found", "version", "placement", "environment", "connection", "timeout", "binding", "argument", "request", "profile", "reference", "invalid", "read before", "already exists"} {
		if strings.Contains(content, class) {
			return strings.ReplaceAll(class, " ", "_")
		}
	}
	return "other_redacted"
}

func acquireRun(t *testing.T, ctx context.Context, c *executionclient.Client, owner executionenv.Owner, binding string, attached executionenv.AttachEnvironmentResponse, runID string) (executionenv.RequestContext, func()) {
	return acquireRunWithTTL(t, ctx, c, owner, binding, attached, runID, time.Minute)
}

func acquireRunWithTTL(t *testing.T, ctx context.Context, c *executionclient.Client, owner executionenv.Owner, binding string, attached executionenv.AttachEnvironmentResponse, runID string, ttl time.Duration) (executionenv.RequestContext, func()) {
	t.Helper()
	operationID := "acquire-" + runID
	claim, err := c.AcquireRun(ctx, executionenv.RunClaimRequest{Environment: attached.Environment, Owner: owner, BindingID: binding, RunID: runID, OperationID: operationID, TTL: ttl})
	if err != nil {
		t.Fatalf("acquire run: %v", err)
	}
	rc := executionenv.RequestContext{Environment: claim.Environment, Owner: owner, BindingID: binding, RunID: claim.RunID, ClaimID: claim.ClaimID, Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration}
	release := func() {
		err := c.ReleaseRun(context.WithoutCancel(ctx), executionenv.RunClaimRequest{Environment: claim.Environment, Owner: owner, BindingID: binding, RunID: claim.RunID, ClaimID: claim.ClaimID, Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration, OperationID: "release-" + runID})
		if err != nil {
			t.Errorf("release run: %v", err)
		}
	}
	return rc, release
}

func waitReady(t *testing.T, ctx context.Context, c *executionclient.Client, owner executionenv.Owner, binding string, ref executionenv.EnvironmentRef) executionenv.AttachEnvironmentResponse {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	lastCode := "none"
	lastReady := false
	for time.Now().Before(deadline) {
		out, err := c.Attach(ctx, executionenv.AttachEnvironmentRequest{Context: executionenv.RequestContext{Environment: ref, Owner: owner, BindingID: binding}, Purpose: executionenv.PurposeSession})
		lastCode, lastReady = remoteErrorCode(err), out.Ready
		if err == nil && out.Ready {
			return out
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("execution environment %q did not become ready: last_code=%s last_ready=%t", ref.ID, lastCode, lastReady)
	return executionenv.AttachEnvironmentResponse{}
}

// waitAgentRunReleased waits until the agent's run claim on name is released or
// expired. The agent releases it only after its turn's event stream has ended,
// so a caller that reads that stream to completion can otherwise race the
// release and see AcquireRun conflict with "environment has an active run".
func waitAgentRunReleased(t *testing.T, ctx context.Context, kubeconfig, name string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		expires := strings.TrimSpace(string(runKubectl(t, ctx, kubeconfig, "get", "executionenvironment", name, "-n", namespace, "-o", "jsonpath={.status.activeRun.expiresAt}")))
		if expires == "" {
			return
		}
		if at, err := time.Parse(time.RFC3339Nano, expires); err == nil && time.Now().After(at) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent run claim on %q was not released: expires_at=%s", name, expires)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
func remoteError(err error) *executionenv.Error {
	if refusal := executionclient.Refusal(err); refusal != nil {
		return refusal
	}
	var remote *executionenv.Error
	if errors.As(err, &remote) {
		return remote
	}
	return nil
}

func isRemoteCode(err error, code executionenv.ErrorCode) bool {
	remote := remoteError(err)
	return remote != nil && remote.Code == code
}

func remoteErrorCode(err error) string {
	if err == nil {
		return "none"
	}
	if remote := remoteError(err); remote != nil && remote.Code.Valid() {
		return string(remote.Code)
	}
	return "transport"
}

func runCommand(
	ctx context.Context,
	c *executionclient.Client,
	rc executionenv.RequestContext,
	command string,
	timeout time.Duration,
) (tool.CommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.Commands(rc).Run(ctx, command)
}

func kindTemplateRevision(t *testing.T, ctx context.Context, client *executionclient.Client, id string) string {
	t.Helper()
	if id == "go" {
		if revision := os.Getenv("MECATL_EXECUTION_TEMPLATE_REVISION"); revision != "" {
			return revision
		}
	}
	inventory, err := client.ListExecutionTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var selected string
	for _, item := range inventory.GetItems() {
		if item.GetTemplate().GetId() != id {
			continue
		}
		if selected != "" {
			t.Fatalf("multiple %s template revisions: set MECATL_EXECUTION_TEMPLATE_REVISION to the deployed default", id)
		}
		selected = item.GetTemplate().GetRevision()
	}
	if selected == "" {
		t.Fatalf("no authorized %s execution template", id)
	}
	return selected
}

func waitProviderRPCReady(t *testing.T, ctx context.Context, c *executionclient.Client, addr string, cfg *tls.Config) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, lastErr = c.ListExecutionTemplates(attemptCtx)
		cancel()
		if lastErr == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("provider RPC did not become ready: code=%s tls=%s", remoteErrorCode(lastErr), classifyTLSFailure(addr, cfg))
}

func classifyTLSFailure(addr string, cfg *tls.Config) string {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, cfg.Clone())
	if err == nil {
		_ = conn.Close()
		return "ok"
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return "unknown-ca"
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		if invalid.Reason == x509.Expired {
			return "expired"
		}
		return "bad-certificate"
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return "bad-certificate"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "dial-refused"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "dial-timeout"
	}
	return "handshake-failed"
}

func loadTLS(t *testing.T, dir, name, serverName string) *tls.Config {
	t.Helper()
	if os.Getenv("MECATL_EXECUTION_LIVE_CLUSTER") != "" {
		return loadLiveIssuedTLS(t, dir, name, serverName)
	}
	ca := filepath.Join(dir, "provider-roots.pem")
	if _, err := os.Stat(ca); errors.Is(err, os.ErrNotExist) {
		ca = filepath.Join(dir, "ca.crt")
	} else if err != nil {
		t.Fatal("inspect synthetic provider trust bundle")
	}
	cfg, err := executionclient.LoadTLSConfig(executionclient.TLSFiles{CA: ca, Cert: filepath.Join(dir, name+".crt"), Key: filepath.Join(dir, name+".key")})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ServerName = serverName
	return cfg
}

type forward struct {
	addr       string
	cmd        *exec.Cmd
	pidFile    string
	processArg string
	stopOnce   sync.Once
}

func (f *forward) stop() {
	if f == nil {
		return
	}
	f.stopOnce.Do(func() {
		if f.cmd == nil || f.cmd.Process == nil {
			return
		}
		if f.pidFile != "" {
			if pid, err := os.ReadFile(f.pidFile); err == nil {
				// toolbox run wraps podman exec; signaling its host process does not
				// terminate kubectl inside the SRE toolbox or its live tunnel.
				stop := fixtureCommand(context.Background(), "sh", "-c", `pid=$1; expected=$2; args=$(tr '\000' ' ' </proc/"$pid"/cmdline 2>/dev/null) || exit 0; case "$args" in *"$expected"*) kill -TERM "$pid" ;; esac`, "sh", strings.TrimSpace(string(pid)), f.processArg)
				_ = stop.Run()
			}
		}
		_ = f.cmd.Process.Signal(os.Interrupt)
		_, _ = f.cmd.Process.Wait()
	})
}
func portForward(t *testing.T, ctx context.Context, kubeconfig, target string, remote int) *forward {
	t.Helper()
	local := freePort(t)
	args := []string{"--kubeconfig", kubeconfig, "--context", os.Getenv("MECATL_KUBE_CONTEXT"), "port-forward", "-n", namespace, target, fmt.Sprintf("%d:%d", local, remote)}
	cmd := fixtureCommand(ctx, "kubectl", args...)
	f := &forward{addr: fmt.Sprintf("127.0.0.1:%d", local)}
	if os.Getenv("MECATL_EXECUTION_K8S_TOOLBOX") == "sre" {
		pidFile, err := os.CreateTemp(os.Getenv("MECATL_EXECUTION_QUAL_STATE"), "port-forward-*.pid")
		if err != nil {
			t.Fatal(err)
		}
		f.pidFile = pidFile.Name()
		_ = pidFile.Close()
		f.processArg = strings.Join(args, " ")
		cmd = fixtureCommand(ctx, "sh", append([]string{"-c", `printf '%s' "$$" >"$1"; shift; exec "$@"`, "sh", f.pidFile, "kubectl"}, args...)...)
	}
	cmd.Env = cleanEnv()
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.cmd = cmd
	t.Cleanup(f.stop)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", f.addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return f
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("port-forward %s did not start: %s", target, stderr.String())
	return nil
}
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func cleanEnv() []string {
	return []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "TOOLBOX_PATH=" + os.Getenv("TOOLBOX_PATH"), "XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR"), "DBUS_SESSION_BUS_ADDRESS=" + os.Getenv("DBUS_SESSION_BUS_ADDRESS")}
}
func fixtureCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	if os.Getenv("MECATL_EXECUTION_K8S_TOOLBOX") == "sre" {
		return exec.CommandContext(ctx, "toolbox", append([]string{"run", "-c", "sre", binary}, args...)...)
	}
	return exec.CommandContext(ctx, binary, args...)
}
func command(ctx context.Context, kubeconfig string, args ...string) *exec.Cmd {
	contextName := os.Getenv("MECATL_KUBE_CONTEXT")
	fullArgs := append([]string{"--kubeconfig", kubeconfig, "--context", contextName}, args...)
	cmd := fixtureCommand(ctx, "kubectl", fullArgs...)
	cmd.Env = cleanEnv()
	cmd.WaitDelay = time.Second
	return cmd
}
func runKubectl(t *testing.T, ctx context.Context, kubeconfig string, args ...string) []byte {
	t.Helper()
	out, err := command(ctx, kubeconfig, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %s failed: %v: %s", args[0], err, out)
	}
	return out
}
func resourceCount(t *testing.T, ctx context.Context, kubeconfig, spec string) int {
	t.Helper()
	args := append([]string{"get"}, strings.Fields(spec)...)
	args = append(args, "-n", namespace, "-o", "name")
	out := runKubectl(t, ctx, kubeconfig, args...)
	if len(bytes.TrimSpace(out)) == 0 {
		return 0
	}
	return len(bytes.Split(bytes.TrimSpace(out), []byte{'\n'}))
}

func fixtureToken(t *testing.T, ctx context.Context, addr, pki, sub string) string {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(pki, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("fixture CA invalid")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: "oidc-issuer.execution-qualification.svc.cluster.local"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+"/token?sub="+sub, nil)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		IDToken string `json:"id_token"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out) != nil || out.IDToken == "" {
		t.Fatal("fixture token issuance failed")
	}
	return out.IDToken
}
func createSessionTemplate(t *testing.T, ctx context.Context, addr, token, id, revision string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"execution": map[string]any{"template": map[string]string{"id": id, "revision": revision}}})
	if err != nil {
		t.Fatal(err)
	}
	status, response := request(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions", token, body)
	if status != http.StatusCreated {
		t.Fatalf("create %s session status=%d", id, status)
	}
	var out struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(response, &out) != nil || out.SessionID == "" {
		t.Fatal("create session returned no id")
	}
	return out.SessionID
}

func createSession(t *testing.T, ctx context.Context, addr, token string, templateRevision ...string) string {
	t.Helper()
	// No mode: sessions start in the deployment default (the fixture selects yolo).
	body := map[string]any{"limits": map[string]int{"max_turns": 16, "max_tool_calls": 24, "max_consecutive_failures": 3}}
	if len(templateRevision) > 0 {
		body["execution"] = map[string]any{"template": map[string]string{"id": "go", "revision": templateRevision[0]}}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	status, response := request(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions", token, encoded)
	if status != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", status, response)
	}
	var out struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(response, &out) != nil || out.SessionID == "" {
		t.Fatal("create session returned no id")
	}
	return out.SessionID
}
func prompt(t *testing.T, ctx context.Context, addr, id, token, text string) []byte {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"text": text})
	status, body := requestWithPromptTiming(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions/"+id+"/prompt", token, raw, &promptTiming{logf: t.Logf, calls: make(map[string]time.Time), indices: make(map[string]int)})
	if status/100 != 2 {
		t.Fatalf("prompt status=%d body=%s", status, body)
	}
	return body
}
func promptEventually(t *testing.T, ctx context.Context, addr, id, token, text string) []byte {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"text": text})
	deadline := time.Now().Add(90 * time.Second)
	for {
		status, body := request(t, ctx, http.MethodPost, "http://"+addr+"/v1/sessions/"+id+"/prompt", token, raw)
		if status/100 == 2 {
			return body
		}
		if status != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("reattach prompt status=%d body=%s", status, body)
		}
		time.Sleep(time.Second)
	}
}
func getSession(t *testing.T, ctx context.Context, addr, id, token string) int {
	t.Helper()
	status, _ := request(t, ctx, http.MethodGet, "http://"+addr+"/v1/sessions/"+id, token, nil)
	return status
}
func request(t *testing.T, ctx context.Context, method, url, token string, body []byte) (int, []byte) {
	t.Helper()
	return requestWithPromptTiming(t, ctx, method, url, token, body, nil)
}

func requestWithPromptTiming(t *testing.T, ctx context.Context, method, url, token string, body []byte, timing *promptTiming) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "text/event-stream")
	if timing != nil {
		timing.started = time.Now()
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if timing != nil && resp.StatusCode/100 == 2 {
		reader = io.TeeReader(reader, timing)
	}
	raw, err := io.ReadAll(io.LimitReader(reader, 2<<20))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// promptTiming observes complete SSE lines as they arrive; no event text, tool
// arguments, result content, session IDs, or credentials enter the test log.
type promptTiming struct {
	logf        func(string, ...any)
	started     time.Time
	turnStarted time.Time
	pending     []byte
	calls       map[string]time.Time
	indices     map[string]int
	callCount   int
}

func (p *promptTiming) Write(data []byte) (int, error) {
	length := len(data)
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		if end < 0 {
			p.pending = append(p.pending, data...)
			break
		}
		p.pending = append(p.pending, data[:end]...)
		p.observeLine()
		p.pending = p.pending[:0]
		data = data[end+1:]
	}
	return length, nil
}

func (p *promptTiming) observeLine() {
	if !bytes.HasPrefix(p.pending, []byte("data: ")) {
		return
	}
	var event struct {
		Type     string `json:"type"`
		Turn     int32  `json:"turn"`
		ToolCall *struct {
			Id string `json:"id"`
		} `json:"tool_call"`
		ToolResult *struct {
			CallId string `json:"call_id"`
		} `json:"tool_result"`
	}
	if json.Unmarshal(p.pending[len("data: "):], &event) != nil {
		return
	}
	now := time.Now()
	switch event.Type {
	case "turn.start":
		p.turnStarted = now
		p.logf("stage=prompt_timing event=turn_start turn=%d since_prompt=%s", event.Turn, now.Sub(p.started).Round(time.Millisecond))
	case "turn.end":
		if !p.turnStarted.IsZero() {
			p.logf("stage=prompt_timing event=turn_end turn=%d elapsed=%s", event.Turn, now.Sub(p.turnStarted).Round(time.Millisecond))
		}
	case "tool.call":
		if event.ToolCall != nil {
			p.callCount++
			p.calls[event.ToolCall.Id] = now
			p.indices[event.ToolCall.Id] = p.callCount
		}
	case "tool.result":
		if event.ToolResult != nil {
			if started, ok := p.calls[event.ToolResult.CallId]; ok {
				p.logf("stage=prompt_timing event=tool_result turn=%d tool_index=%d elapsed=%s", event.Turn, p.indices[event.ToolResult.CallId], now.Sub(started).Round(time.Millisecond))
				delete(p.calls, event.ToolResult.CallId)
				delete(p.indices, event.ToolResult.CallId)
			}
		}
	}
}

func TestPromptTiming_TracksStreamBoundariesWithoutLoggingPayloads(t *testing.T) {
	var log bytes.Buffer
	p := &promptTiming{
		logf:    func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) },
		started: time.Now(), calls: make(map[string]time.Time), indices: make(map[string]int),
	}
	first := "data: {\"type\":\"turn.start\",\"turn\":1,\"text\":\"secret-marker\"}\n" +
		"data: {\"type\":\"tool.call\",\"turn\":1,\"tool_call\":{\"id\":\"secret-marker\",\"args\":\"secret-marker\"}}\n" +
		"data: {\"type\":\"tool.result.available\",\"turn\":1,\"tool_result\":{\"call_id\":\"secret-marker\"}}\n" +
		"data: {\"type\":\"tool.res"
	second := "ult\",\"turn\":1,\"tool_result\":{\"call_id\":\"secret-marker\",\"content\":\"secret-marker\"}}\n" +
		"data: {\"type\":\"turn.end\",\"turn\":1}\n"
	for _, chunk := range []string{first, second} {
		if n, err := p.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("timing observer wrote %d/%d bytes: %v", n, len(chunk), err)
		}
	}
	output := log.String()
	for _, marker := range []string{"event=turn_start turn=1", "event=turn_end turn=1 elapsed=", "event=tool_result turn=1 tool_index=1 elapsed="} {
		if !strings.Contains(output, marker) {
			t.Fatalf("timing log missing %q: %s", marker, output)
		}
	}
	if strings.Count(output, "event=tool_result") != 1 || strings.Contains(output, "secret-marker") || len(p.calls) != 0 {
		t.Fatalf("timing observer emitted payload or failed to correlate canonical result: %s", output)
	}
}

func applyReattachScript(t *testing.T, ctx context.Context, kubeconfig, state string) {
	t.Helper()
	root := filepath.Clean(filepath.Join(state, "..", "..", ".."))
	_ = root
	applyMockScript(t, ctx, kubeconfig, "mock-script-reattach.json")
}
func applyMockScript(t *testing.T, ctx context.Context, kubeconfig, filename string) {
	t.Helper()
	source := filepath.Join(repoRoot(t), "deploy", "mecatl-execution-kind", filename)
	cmd := command(ctx, kubeconfig, "create", "configmap", "execution-mock", "-n", namespace, "--from-file=mock-script.json="+source, "--dry-run=client", "-o", "yaml")
	rendered, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	apply := command(ctx, kubeconfig, "apply", "-f", "-")
	apply.Stdin = bytes.NewReader(rendered)
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("update mock script: %v: %s", err, out)
	}
}
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}
