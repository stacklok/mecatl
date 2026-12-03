//go:build kind_execution_e2e

package k8s_execution_test

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const workspaceDeleteTemplate = "workspace-delete"

// The workspace-delete recipe omits workspaceRetention to exercise the default
// and allows one environment, so the second round also proves the first
// released its capacity slot.
func TestKindExecutionProductionWorkspaceRetentionDelete(t *testing.T) {
	state, kubeconfig, ctx, cancel := requireProduction(t)
	defer cancel()
	client, _ := productionClient(t, ctx, state, kubeconfig)
	tokenForward := portForward(t, ctx, kubeconfig, "service/oidc-issuer", 8443)
	alice := fixtureToken(t, ctx, tokenForward.addr, filepath.Join(state, "pki"), "alice")
	tokenForward.stop()
	agent := portForward(t, ctx, kubeconfig, "service/mecak8s", 8081)
	defer agent.stop()
	owner := kubernetes.Owner{
		Issuer:  "https://oidc-issuer.execution-qualification.svc.cluster.local:8443",
		Subject: "alice",
	}
	revision := kindTemplateRevision(t, ctx, client, workspaceDeleteTemplate)
	for range 2 {
		session := createSessionTemplate(
			t,
			ctx,
			agent.addr,
			alice,
			workspaceDeleteTemplate,
			revision,
		)
		ref := environmentForBinding(t, ctx, kubeconfig, session)
		waitReady(t, ctx, client, owner, session, ref)
		waitReferenceSet(t, ctx, kubeconfig, ref.ID, session)
		selector := "-l execution.mecatl.dev/environment=" + ref.ID
		status := readExecutionStatus(t, ctx, kubeconfig, ref.ID)
		if status.PodUID == "" || status.PVCUID == "" ||
			resourceCount(t, ctx, kubeconfig, "pod "+selector) != 1 ||
			resourceCount(t, ctx, kubeconfig, "pvc "+selector) != 1 {
			t.Fatalf("environment %q has no executor or workspace", ref.ID)
		}
		url := "http://" + agent.addr + "/v1/sessions/" + session + "/delete"
		code, body := request(t, ctx, http.MethodPost, url, alice, nil)
		if code != http.StatusNoContent {
			t.Fatalf("delete session status=%d body=%s", code, body)
		}
		waitEnvironmentReclaimed(t, ctx, kubeconfig, ref.ID)
	}
}

func waitEnvironmentReclaimed(t *testing.T, ctx context.Context, kubeconfig, id string) {
	t.Helper()
	selector := "-l execution.mecatl.dev/environment=" + id
	deadline := time.Now().Add(4 * time.Minute)
	for {
		environments := resourceCount(
			t,
			ctx,
			kubeconfig,
			"executionenvironment "+id+" --ignore-not-found",
		)
		pods := resourceCount(t, ctx, kubeconfig, "pod "+selector)
		pvcs := resourceCount(t, ctx, kubeconfig, "pvc "+selector)
		secrets := resourceCount(t, ctx, kubeconfig, "secret "+selector)
		if environments+pods+pvcs+secrets == 0 {
			return
		}
		if time.Now().After(deadline) {
			blocked := runKubectl(
				t,
				ctx,
				kubeconfig,
				"get",
				"executionenvironment",
				id,
				"-n",
				namespace,
				"--ignore-not-found",
				"-o",
				`jsonpath={.status.conditions[?(@.type=="ReclaimBlocked")].reason}`,
			)
			t.Fatalf(
				"environment %q not reclaimed: environments=%d pods=%d pvcs=%d secrets=%d "+
					"blocked=%q",
				id,
				environments,
				pods,
				pvcs,
				secrets,
				strings.TrimSpace(string(blocked)),
			)
		}
		time.Sleep(time.Second)
	}
}
