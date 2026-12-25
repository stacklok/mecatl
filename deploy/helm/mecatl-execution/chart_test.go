package chart_test

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestChartRetainsCRDAndScopesSecretAPI(t *testing.T) {
	crd, err := os.ReadFile("crds/executionenvironment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(crd), "helm.sh/resource-policy: keep") {
		t.Fatal("CRD is not retained on uninstall")
	}
	rbac, err := os.ReadFile("templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	secretRule := "- apiGroups: [\"\"]\n  resources: [\"secrets\"]\n  verbs: [\"create\", \"get\", \"delete\"]\n"
	if strings.Count(string(rbac), "secrets") != 1 || !strings.Contains(string(rbac), secretRule) {
		t.Fatal("provider Secret access must be exactly create, get, and delete")
	}
	leaseRule := "- apiGroups: [\"coordination.k8s.io\"]\n  resources: [\"leases\"]\n" +
		"  verbs: [\"get\", \"list\", \"create\", \"update\", \"delete\"]\n"
	ledgerRule := "(sha256sum $id | trunc 32) | quote }}\n  {{- end }}\n" +
		"  verbs: [\"get\", \"delete\"]\n"
	if !strings.Contains(string(rbac), leaseRule) || !strings.Contains(string(rbac), ledgerRule) {
		t.Fatal("provider must own slot Leases and only read and delete legacy ledgers")
	}
	for _, required := range []string{"kind: ClusterRole", `resources: ["runtimeclasses"]`, `resources: ["storageclasses"]`, "resourceNames:", `verbs: ["get"]`} {
		if !strings.Contains(string(rbac), required) {
			t.Fatalf("profile preflight RBAC missing %q", required)
		}
	}
	if strings.Contains(string(rbac), `resources: ["*"]`) {
		t.Fatal("cluster-scoped profile preflight RBAC must not grant wildcard resources")
	}
	if strings.Contains(string(rbac), "pods/exec") {
		t.Fatal("provider must not be granted Pod exec")
	}
}
func TestChartHasNoDeletionHook(t *testing.T) {
	entries, err := os.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		b, err := os.ReadFile("templates/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "helm.sh/hook") || strings.Contains(string(b), "PersistentVolumeClaim\nmetadata") {
			t.Fatalf("unsafe lifecycle resource in %s", entry.Name())
		}
	}
}

func TestProductionHardeningIsFailClosed(t *testing.T) {
	provider, err := os.ReadFile("templates/provider.yaml")
	if err != nil {
		t.Fatal(err)
	}
	network, err := os.ReadFile("templates/network-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	values, err := os.ReadFile("values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"runAsNonRoot: true",
		"seccompProfile",
		"capabilities: {drop: [\"ALL\"]}",
		"readOnlyRootFilesystem: true",
		"httpGet: {path: /ready",
		"security-manifest-configmap",
		"projected:",
		"maxUnavailable: 0",
	} {
		if !strings.Contains(string(provider), required) {
			t.Fatalf("provider hardening missing %q", required)
		}
	}
	for _, required := range []string{"workload-default-deny", "ingress: []", "egress: []", "ResourceQuota", "LimitRange", "count/executionenvironments.execution.mecatl.dev", "requests.ephemeral-storage", "limits.ephemeral-storage"} {
		if !strings.Contains(string(network), required) {
			t.Fatalf("network/resource hardening missing %q", required)
		}
	}
	if strings.Contains(string(network), "0.0.0.0/0") || !strings.Contains(string(values), `"minimum":2`) {
		t.Fatal("chart permits an unsafe replica or egress default")
	}
}

func TestChartPassesThePolicyRecheckInterval(t *testing.T) {
	provider, err := os.ReadFile("templates/provider.yaml")
	if err != nil {
		t.Fatal(err)
	}
	values, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	arg := "--policy-recheck-interval={{ .Values.provider.policyRecheckInterval }}"
	if !strings.Contains(string(provider), arg) ||
		!strings.Contains(string(values), "\n  policyRecheckInterval: 10s\n") {
		t.Fatal("chart must pass provider.policyRecheckInterval, default 10s")
	}
}

func TestChartRequiresADigestPinnedExecutorImage(t *testing.T) {
	for _, image := range []string{"", "example.invalid/executor:v1"} {
		_, err := renderLifetime(t, nil, "--set-string", "provider.executorImage="+image)
		if err == nil || !strings.Contains(err.Error(), "executorImage") {
			t.Fatalf("%q: render error = %v", image, err)
		}
	}
}

func TestChartExecutorImageChangesNoTemplateRevision(t *testing.T) {
	fresh, err := renderLifetime(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	retained := map[string]map[string]any{}
	for _, obj := range fresh {
		u := &unstructured.Unstructured{Object: obj}
		if u.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
			retained[u.GetKind()+"/"+u.GetName()] = obj
		}
	}
	image := "example.invalid/executor@sha256:" + strings.Repeat("f", 64)
	updated, err := renderLifetime(t, retained, "--set-string", "provider.executorImage="+image)
	if err != nil {
		t.Fatalf("executor image change rejected: %v", err)
	}
	templates := "ConfigMap/test-mecatl-execution-templates"
	if !reflect.DeepEqual(fresh[templates]["data"], updated[templates]["data"]) {
		t.Fatal("executor image changed the template revisions")
	}
	containers, _, _ := unstructured.NestedSlice(
		updated["Deployment/test-mecatl-execution"],
		"spec", "template", "spec", "containers",
	)
	args, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
	if !slices.Contains(args, "--executor-image="+image) {
		t.Fatalf("provider args = %q", args)
	}
}

func TestProviderWatchesTheTemplatesConfigMapThroughTheAPI(t *testing.T) {
	objects, err := renderLifetime(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(
		objects["Deployment/test-mecatl-execution"],
		"spec",
		"template",
		"spec",
	)
	container := spec["containers"].([]any)[0].(map[string]any)
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	if !slices.Contains(args, "--templates-configmap=test-mecatl-execution-templates") {
		t.Fatalf("provider args: %v", args)
	}
	for _, m := range container["volumeMounts"].([]any) {
		if m.(map[string]any)["subPath"] != nil {
			t.Fatalf("provider keeps a subPath mount: %v", m)
		}
	}
	for _, v := range spec["volumes"].([]any) {
		if v.(map[string]any)["configMap"] != nil {
			t.Fatalf("provider still mounts a ConfigMap: %v", v)
		}
	}
	rules, _, _ := unstructured.NestedSlice(objects["Role/test-mecatl-execution"], "rules")
	for _, r := range rules {
		names, _, _ := unstructured.NestedStringSlice(r.(map[string]any), "resourceNames")
		verbs, _, _ := unstructured.NestedStringSlice(r.(map[string]any), "verbs")
		if slices.Contains(names, "test-mecatl-execution-templates") {
			if len(names) != 1 || !slices.Equal(verbs, []string{"get", "list", "watch"}) {
				t.Fatalf("templates ConfigMap RBAC is not read-only: %v", r)
			}
			return
		}
	}
	t.Fatal("provider cannot watch the templates ConfigMap")
}
