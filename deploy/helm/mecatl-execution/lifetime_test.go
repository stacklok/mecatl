package chart_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

const goFixtureRevision = "v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d"

// Exercise Helm's actual lookup/render path, with a loopback API containing only
// synthetic nonsecret objects. No ambient kubeconfig or cluster is consulted.
// New revisions may be published without losing immutable historical recipes.
func TestChartRejectsLegacyProfileValues(t *testing.T) {
	if _, err := renderLifetime(t, nil, "--set", "profiles.go.image=legacy"); err == nil || !strings.Contains(err.Error(), "additional properties 'profiles' not allowed") {
		t.Fatalf("legacy profile-shaped chart values were accepted: %v", err)
	}
}

func TestChartRequiresExplicitNamespaceBudgets(t *testing.T) {
	if _, err := renderLifetime(t, nil, "--set", "resourceGovernance.persistentVolumeClaims="); err == nil || !strings.Contains(err.Error(), "persistentVolumeClaims") {
		t.Fatalf("missing operator-owned PVC budget accepted: %v", err)
	}
	if _, err := renderLifetime(t, nil, "--set", "resourceGovernance.pods=null"); err == nil || !strings.Contains(err.Error(), "pods") {
		t.Fatalf("absent operator-owned pod budget accepted: %v", err)
	}
	objects, err := renderLifetime(t, nil, "--set-string", "resourceGovernance.persistentVolumeClaims=1000", "--set-string", "resourceGovernance.executionEnvironments=1000")
	if err != nil {
		t.Fatal(err)
	}
	hard := objects["ResourceQuota/test-mecatl-execution"]["spec"].(map[string]any)["hard"].(map[string]any)
	if hard["persistentvolumeclaims"] != "1000" || hard["count/executionenvironments.execution.mecatl.dev"] != "1000" {
		t.Fatalf("explicit budgets not preserved: %v", hard)
	}
}

func TestChartOmitsNamespaceGovernanceWhenDisabled(t *testing.T) {
	objects, err := renderLifetime(t, nil, "--set-json", `resourceGovernance={"enabled":false,"pods":null,`+
		`"persistentVolumeClaims":null,"executionEnvironments":null,`+
		`"requestsCPU":null,"requestsMemory":null,"requestsStorage":null,"requestsEphemeralStorage":null,`+
		`"limitsCPU":null,"limitsMemory":null,"limitsEphemeralStorage":null}`)
	if err != nil {
		t.Fatalf("disabled governance without budgets rejected: %v", err)
	}
	for key := range objects {
		if strings.HasPrefix(key, "ResourceQuota/") || strings.HasPrefix(key, "LimitRange/") {
			t.Fatalf("disabled governance rendered %s", key)
		}
	}
	if _, ok := objects["Deployment/test-mecatl-execution"]; !ok {
		t.Fatal("disabled governance dropped the provider Deployment")
	}
}

func TestChartPolicyIncreasePreservesRecipesAndLedgers(t *testing.T) {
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
	retained["ConfigMap/test-mecatl-execution-security-authority"]["data"] = map[string]any{"state.json": `{"generation":1}`}
	ledger := "ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"
	retained[ledger]["data"] = map[string]any{"slots.json": `["exec-existing"]`}
	updated, err := renderLifetime(t, retained, "--set", "templates.go.maxEnvironments=1000")
	if err != nil {
		t.Fatalf("ID-wide capacity increase rejected: %v", err)
	}
	if !reflect.DeepEqual(retained[ledger]["data"], updated[ledger]["data"]) || retained["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)["lifetime.json"] != updated["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)["lifetime.json"] {
		t.Fatal("quota increase changed retained recipe or allocation authority")
	}
	if _, err := renderLifetime(t, retained, "--set", "templates.go.maxEnvironments=1"); err != nil {
		t.Fatalf("shrink below use must not invalidate existing allocations: %v", err)
	}
	retained["ConfigMap/mecatl-execution-profile-allocations"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "mecatl-execution-profile-allocations", "namespace": "ns"}, "data": map[string]any{"profile-go": `["exec-existing"]`}}
	if _, err := renderLifetime(t, retained); err == nil || !strings.Contains(err.Error(), "legacy shared capacity ledger") {
		t.Fatalf("shared ledger accepted without migration: %v", err)
	}
}

func TestChartTemplateRevisionLifetime(t *testing.T) {
	spec := provider.ProfileSpec{Image: "example.invalid/workload@sha256:" + strings.Repeat("a", 64), StorageClass: "standard", StorageSize: "1Gi", CPURequest: "50m", MemoryRequest: "64Mi", CPULimit: "1", MemoryLimit: "512Mi", EphemeralStorageRequest: "64Mi", EphemeralStorageLimit: "1Gi", TmpSizeLimit: "256Mi", RuntimeClassName: "runc", MaxFileBytes: 1024, MaxCommandBytes: 1024, MaxCommandDuration: 5 * time.Minute}
	spec.Capabilities = []string{"filesystem", "foreground-command"}
	revisionOf := func(s provider.ProfileSpec) string {
		t.Helper()
		body, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(append([]byte("mecatl/execution-template/v1\x00"), body...))
		return "v1-" + hex.EncodeToString(sum[:])
	}
	execution := func(s provider.ProfileSpec) map[string]any {
		return map[string]any{"image": s.Image, "storageClass": s.StorageClass, "storageSize": s.StorageSize, "cpuRequest": s.CPURequest, "memoryRequest": s.MemoryRequest, "cpuLimit": s.CPULimit, "memoryLimit": s.MemoryLimit, "ephemeralStorageRequest": s.EphemeralStorageRequest, "ephemeralStorageLimit": s.EphemeralStorageLimit, "tmpSizeLimit": s.TmpSizeLimit, "runtimeClassName": s.RuntimeClassName, "maxFileBytes": s.MaxFileBytes, "maxCommandBytes": s.MaxCommandBytes, "maxCommandDuration": "5m"}
	}
	old := revisionOf(spec)
	oldDefinition := map[string]any{"execution": execution(spec)}
	values := func(revisions map[string]any, def string) string {
		t.Helper()
		content, err := json.Marshal(map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": map[string]any{"go": map[string]any{"maxEnvironments": 20, "default": def, "revisions": revisions}}})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "templates-values.json")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	initial := values(map[string]any{old: oldDefinition}, old)
	fresh, err := renderLifetimeWithFile(t, nil, initial)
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
	retained["ConfigMap/test-mecatl-execution-security-authority"]["data"] = map[string]any{"state.json": `{"generation":1}`}
	retained["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": `["alloc"]`}
	spec.Image = "example.invalid/workload@sha256:" + strings.Repeat("b", 64)
	newRevision := revisionOf(spec)
	additive := values(map[string]any{old: oldDefinition, newRevision: map[string]any{"execution": execution(spec)}}, newRevision)
	if _, err := renderLifetimeWithFile(t, retained, additive); err != nil {
		t.Fatalf("additive revision rejected: %v", err)
	}
	for _, tc := range []struct{ name, file string }{
		{"dropped revision", values(map[string]any{newRevision: map[string]any{"execution": execution(spec)}}, newRevision)},
		{"modified historical execution", values(map[string]any{old: map[string]any{"execution": execution(spec)}, newRevision: map[string]any{"execution": execution(spec)}}, newRevision)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := renderLifetimeWithFile(t, retained, tc.file); err == nil || !strings.Contains(err.Error(), "retained execution template definition") {
				t.Fatalf("invalid revision history was accepted: %v", err)
			}
		})
	}
	oldDefinition["display"] = map[string]any{"name": "Renamed"}
	oldDefinition["deprecated"] = true
	oldDefinition["workspaceRetention"] = "Delete"
	policy := values(map[string]any{old: oldDefinition, newRevision: map[string]any{"execution": execution(spec)}}, newRevision)
	rendered, err := renderLifetimeWithFile(t, retained, policy)
	if err != nil {
		t.Fatalf("display/policy update rejected: %v", err)
	}
	published, _, _ := unstructured.NestedString(
		rendered["ConfigMap/test-mecatl-execution-templates"],
		"data",
		"templates.yaml",
	)
	if !strings.Contains(published, "workspaceRetention: Delete") {
		t.Fatal("retained revision lost its workspaceRetention update")
	}
	// The schema bounds namespaces, and the Helm guard bounds flattened keys.
	metadata := map[string]any{"execution": execution(spec), "display": map[string]any{"extensions": map[string]any{"example.com/catalog": map[string]any{"schema_version": "1", strings.Repeat("x", 240): "opaque"}}}}
	if _, err := renderLifetimeWithFile(t, retained, values(map[string]any{old: oldDefinition, newRevision: metadata}, newRevision)); err == nil || !strings.Contains(err.Error(), "metadata key exceeds 253") {
		t.Fatalf("oversized flattened metadata key accepted: %v", err)
	}
	retainedOnly := map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": map[string]any{"go": map[string]any{"maxEnvironments": 20, "default": newRevision, "revisions": map[string]any{old: oldDefinition, newRevision: map[string]any{"execution": execution(spec)}}}, "retained": map[string]any{"maxEnvironments": 20, "revisions": map[string]any{old: map[string]any{"execution": execution(spec), "revoked": true}}}}}
	retainedFile := filepath.Join(t.TempDir(), "retained.json")
	body, err := json.Marshal(retainedOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(retainedFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderLifetimeWithFile(t, retained, retainedFile); err != nil {
		t.Fatalf("retained-only ID rejected: %v", err)
	}
	retainedOnly["templates"].(map[string]any)["retained"].(map[string]any)["revisions"].(map[string]any)[old].(map[string]any)["revoked"] = false
	body, err = json.Marshal(retainedOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(retainedFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderLifetimeWithFile(t, retained, retainedFile); err == nil || !strings.Contains(err.Error(), "selectable revisions but no default") {
		t.Fatalf("unselected eligible revision accepted: %v", err)
	}
	retained["ConfigMap/test-mecatl-execution-security-authority"]["data"] = map[string]any{"state.json": `{"generation":1}`}
	retained["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": `["alloc"]`}
	addPolicy := []string{"--set-json", `networkPolicy.workloadProfiles.python={"egress":[{"cidr":"10.10.0.0/16","ports":[{"port":443}]}]}`}
	base, err := os.ReadFile(initial)
	if err != nil {
		t.Fatal(err)
	}
	var withNewID map[string]any
	if err := json.Unmarshal(base, &withNewID); err != nil {
		t.Fatal(err)
	}
	// The new ID uses the original immutable recipe, not the modified go revision.
	withNewID["templates"].(map[string]any)["python"] = map[string]any{"maxEnvironments": 20, "default": old, "revisions": map[string]any{old: map[string]any{"execution": oldDefinition["execution"]}}}
	additiveValues := filepath.Join(t.TempDir(), "new-id.json")
	encodedNewID, err := json.Marshal(withNewID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(additiveValues, encodedNewID, 0o600); err != nil {
		t.Fatal(err)
	}
	pythonHash := sha256.Sum256([]byte("python"))
	policyName := "NetworkPolicy/test-mecatl-execution-profile-" + hex.EncodeToString(pythonHash[:8])
	if rendered, err := renderLifetimeWithFile(t, retained, additiveValues, addPolicy...); err != nil || rendered[policyName] == nil {
		t.Fatalf("new ID policy not rendered: %v", err)
	}
	retained["Pod/foreign-template-label"] = map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "foreign-template-label", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/template-id": hex.EncodeToString(pythonHash[:8])}}}
	if _, err := renderLifetimeWithFile(t, retained, additiveValues, addPolicy...); err == nil || !strings.Contains(err.Error(), "matches a retained workload Pod") {
		t.Fatalf("new policy matched retained pod: %v", err)
	}
}

func TestChartPrunesUnusedRevisionWhileWorkspacesSurvive(t *testing.T) {
	spec := provider.ProfileSpec{Image: "example.invalid/workload@sha256:" + strings.Repeat("a", 64), StorageClass: "standard", StorageSize: "1Gi", CPURequest: "50m", MemoryRequest: "64Mi", CPULimit: "1", MemoryLimit: "512Mi", EphemeralStorageRequest: "64Mi", EphemeralStorageLimit: "1Gi", TmpSizeLimit: "256Mi", RuntimeClassName: "runc", MaxFileBytes: 1024, MaxCommandBytes: 1024, MaxCommandDuration: 5 * time.Minute}
	spec.Capabilities = []string{"filesystem", "foreground-command"}
	revisions := map[string]any{}
	var first, last, next string
	for i := 1; i <= 33; i++ {
		spec.Image = fmt.Sprintf("example.invalid/workload@sha256:%064x", i)
		body, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(append([]byte("mecatl/execution-template/v1\x00"), body...))
		revision := "v1-" + hex.EncodeToString(sum[:])
		definition := map[string]any{"execution": map[string]any{
			"image": spec.Image, "storageClass": spec.StorageClass, "storageSize": spec.StorageSize,
			"cpuRequest": spec.CPURequest, "memoryRequest": spec.MemoryRequest, "cpuLimit": spec.CPULimit, "memoryLimit": spec.MemoryLimit,
			"ephemeralStorageRequest": spec.EphemeralStorageRequest, "ephemeralStorageLimit": spec.EphemeralStorageLimit,
			"tmpSizeLimit": spec.TmpSizeLimit, "runtimeClassName": spec.RuntimeClassName,
			"maxFileBytes": spec.MaxFileBytes, "maxCommandBytes": spec.MaxCommandBytes,
			"maxCommandDuration": "5m",
		}}
		if i == 1 {
			first = revision
		}
		if i == 32 {
			last = revision
		}
		if i == 33 {
			next = revision
		} else {
			revisions[revision] = definition
		}
	}
	values := func(definitions map[string]any, selected string) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": map[string]any{"go": map[string]any{"maxEnvironments": 20, "default": selected, "revisions": definitions}}})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "values.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	fresh, err := renderLifetimeWithFile(t, nil, values(revisions, last))
	if err != nil {
		t.Fatal(err)
	}
	retained := map[string]map[string]any{}
	for _, object := range fresh {
		u := &unstructured.Unstructured{Object: object}
		if u.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
			retained[u.GetKind()+"/"+u.GetName()] = object
		}
	}
	retained["ConfigMap/test-mecatl-execution-security-authority"]["data"] = map[string]any{"state.json": `{"generation":1}`}
	retained["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": "[]"}
	retained["Deployment/test-mecatl-execution"] = map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "test-mecatl-execution", "namespace": "ns", "generation": int64(2), "labels": map[string]any{"app.kubernetes.io/managed-by": "Helm"}, "annotations": map[string]any{"meta.helm.sh/release-name": "test", "meta.helm.sh/release-namespace": "ns"}}, "spec": map[string]any{"replicas": int64(0)}, "status": map[string]any{"observedGeneration": int64(2), "replicas": int64(0)}}
	updated := make(map[string]any, len(revisions))
	for k, v := range revisions {
		if k != first {
			updated[k] = v
		}
	}
	// The next definition is published alongside unchanged surviving history.
	updated[next] = map[string]any{"execution": map[string]any{"image": spec.Image, "storageClass": spec.StorageClass, "storageSize": spec.StorageSize, "cpuRequest": spec.CPURequest, "memoryRequest": spec.MemoryRequest, "cpuLimit": spec.CPULimit, "memoryLimit": spec.MemoryLimit, "ephemeralStorageRequest": spec.EphemeralStorageRequest, "ephemeralStorageLimit": spec.EphemeralStorageLimit, "tmpSizeLimit": spec.TmpSizeLimit, "runtimeClassName": spec.RuntimeClassName, "maxFileBytes": spec.MaxFileBytes, "maxCommandBytes": spec.MaxCommandBytes, "maxCommandDuration": "5m"}}
	file := values(updated, next)
	optIn := []string{"--set-json", "maintenance.pruneRevisions.go=[\"" + first + "\"]"}
	if _, err := renderLifetimeWithFile(t, retained, file); err == nil || !strings.Contains(err.Error(), "retained execution template definition") {
		t.Fatalf("implicit prune accepted: %v", err)
	}
	pruned, err := renderLifetimeWithFile(t, retained, file, optIn...)
	if err != nil {
		t.Fatalf("unused revision could not be pruned: %v", err)
	}
	currentFile := values(revisions, last)
	ledgerKey := "ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"
	for _, raw := range []string{"null", "{}", `"alloc"`, "true", "1", "[", "[null]", "[1]", "[{}]", `[""]`, `["Bad-ID"]`, `["../alloc"]`, `["alloc","alloc"]`, `["` + strings.Repeat("a", 254) + `"]`} {
		for _, prune := range []bool{false, true} {
			t.Run(fmt.Sprintf("invalid ledger/%s/prune=%t", raw, prune), func(t *testing.T) {
				objects := map[string]map[string]any{}
				for key, obj := range retained {
					objects[key] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
				}
				objects[ledgerKey]["data"] = map[string]any{"slots.json": raw}
				input := currentFile
				var flags []string
				if prune {
					input, flags = file, optIn
				}
				rendered, err := renderLifetimeWithFile(t, objects, input, flags...)
				want := "retained capacity ledger"
				if raw == "[" {
					want = "mustFromJson"
				}
				if err == nil || len(rendered) != 0 || !strings.Contains(err.Error(), want) {
					t.Fatalf("malformed ledger rendered or pruned: %v, %v", rendered, err)
				}
				if objects[ledgerKey]["data"].(map[string]any)["slots.json"] != raw {
					t.Fatal("malformed ledger was rewritten")
				}
			})
		}
	}
	if pruned[ledgerKey]["data"].(map[string]any)["slots.json"] != "[]" {
		t.Fatal("pruning changed the empty capacity ledger")
	}
	for _, kind := range []string{"Pod", "PersistentVolumeClaim"} {
		for _, labelPresent := range []bool{false, true} {
			for _, hint := range []string{"ordinary", "owner", "template-id", "allocation-uid", "revision"} {
				t.Run(fmt.Sprintf("identity/%s/empty-label=%t/%s", kind, labelPresent, hint), func(t *testing.T) {
					objects := map[string]map[string]any{}
					for key, obj := range retained {
						objects[key] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
					}
					labels := map[string]any{"app": "ordinary-workspace"}
					if labelPresent {
						labels["execution.mecatl.dev/environment"] = ""
					}
					metadata := map[string]any{"name": "workspace", "namespace": "ns", "labels": labels}
					switch hint {
					case "ordinary":
						metadata["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "ordinary", "uid": "ordinary-uid"}}
					case "owner":
						metadata["ownerReferences"] = []any{map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "name": "allocation", "uid": "allocation-uid"}}
					default:
						labels["execution.mecatl.dev/"+hint] = "allocation-evidence"
					}
					objects[kind+"/workspace"] = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": metadata}
					rendered, err := renderLifetimeWithFile(t, objects, file, optIn...)
					if hint == "ordinary" && !labelPresent {
						if err != nil || !reflect.DeepEqual(rendered[ledgerKey]["data"], retained[ledgerKey]["data"]) {
							t.Fatalf("ordinary resource prevented pruning or changed capacity: %v", err)
						}
					} else if err == nil || len(rendered) != 0 || !strings.Contains(err.Error(), "without an environment label") {
						t.Fatalf("unidentified execution resource allowed pruning: %v", err)
					}
				})
			}
		}
	}
	// A surviving environment from another ID does not consume this history slot.
	unrelated := make(map[string]map[string]any, len(retained)+2)
	for key, obj := range retained {
		unrelated[key] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
	}
	unrelated["ExecutionEnvironment/python-workspace"] = map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "python-workspace", "namespace": "ns", "uid": "python-uid"}, "spec": map[string]any{"templateID": "python", "templateRevision": last, "revision": "allocation-revision"}}
	unrelated["PersistentVolumeClaim/python-workspace"] = map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "python-workspace", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "python-workspace", "execution.mecatl.dev/allocation-uid": "python-uid", "execution.mecatl.dev/revision": "allocation-revision"}}}
	unrelated["Pod/python-executor"] = map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "python-executor", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "python-workspace", "execution.mecatl.dev/template-id": fmt.Sprintf("%x", sha256.Sum256([]byte("python")))[:16]}, "ownerReferences": []any{map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "name": "python-workspace", "uid": "python-uid"}}}}
	if _, err := renderLifetimeWithFile(t, unrelated, file, optIn...); err != nil {
		t.Fatalf("unrelated retained workspace prevented pruning: %v", err)
	}
	podOwner := unrelated["Pod/python-executor"]["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)
	podOwner["uid"] = "foreign-uid"
	if _, err := renderLifetimeWithFile(t, unrelated, file, optIn...); err == nil || !strings.Contains(err.Error(), "cannot verify Pod") {
		t.Fatalf("unverifiable executor bypassed pruning guard: %v", err)
	}
	podOwner["uid"] = "python-uid"
	unrelated["PersistentVolumeClaim/python-workspace"]["metadata"].(map[string]any)["labels"].(map[string]any)["execution.mecatl.dev/allocation-uid"] = "foreign-uid"
	if _, err := renderLifetimeWithFile(t, unrelated, file, optIn...); err == nil || !strings.Contains(err.Error(), "cannot verify PVC") {
		t.Fatalf("unverifiable workspace bypassed pruning guard: %v", err)
	}
	// A retained reference to the removed revision must block even with an intact ledger.
	referenced := make(map[string]map[string]any, len(retained)+1)
	for key, obj := range retained {
		referenced[key] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
	}
	referenced["ExecutionEnvironment/referenced"] = map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "referenced", "namespace": "ns"}, "spec": map[string]any{"templateID": "go", "templateRevision": first}}
	referenced["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": `["referenced"]`}
	if _, err := renderLifetimeWithFile(t, referenced, file, optIn...); err == nil || !strings.Contains(err.Error(), "no retained allocation") {
		t.Fatalf("referenced revision was pruned: %v", err)
	}
	referenced["ExecutionEnvironment/referenced"]["spec"].(map[string]any)["templateRevision"] = last
	if _, err := renderLifetimeWithFile(t, referenced, file, optIn...); err != nil {
		t.Fatalf("surviving revision of affected ID prevented pruning: %v", err)
	}
	var history struct {
		Definitions map[string]map[string]json.RawMessage `json:"definitions"`
	}
	prunedData := pruned["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)
	if err := json.Unmarshal([]byte(prunedData["lifetime.json"].(string)), &history); err != nil {
		t.Fatal("decode rendered durable history:", err)
	}
	if _, exists := history.Definitions["go"][first]; exists {
		t.Fatal("pruned revision remains in rendered durable history")
	}
	if len(history.Definitions["go"]) != 32 || len(history.Definitions["go"][next]) == 0 {
		t.Fatal("pruning did not publish the next revision with surviving history")
	}
	prunedRetained := make(map[string]map[string]any, len(retained))
	for k, obj := range retained {
		prunedRetained[k] = obj
	}
	prunedRetained["ConfigMap/test-mecatl-execution-templates"] = pruned["ConfigMap/test-mecatl-execution-templates"]
	if _, err := renderLifetimeWithFile(t, prunedRetained, file); err != nil {
		t.Fatalf("upgrade after pruning still requires one-time consent: %v", err)
	}
	emptyLedger := map[string]map[string]any{}
	for k, obj := range retained {
		emptyLedger[k] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
	}
	emptyLedger["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{}
	if _, err := renderLifetimeWithFile(t, emptyLedger, file, optIn...); err == nil || !strings.Contains(err.Error(), "missing slots.json") {
		t.Fatalf("missing ID ledger entry was accepted: %v", err)
	}
	for _, tc := range []struct {
		name, want string
		change     func(map[string]map[string]any)
	}{
		{"pending reservation", "resolution of pending or orphan reservations", func(m map[string]map[string]any) {
			m["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": `["pending"]`}
		}},
		{"missing affected ledger", "missing slots.json", func(m map[string]map[string]any) {
			m["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"unknown": "[]"}
		}},
		{"missing ledger", "recover it", func(m map[string]map[string]any) {
			delete(m, "ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf")
		}},
		{"missing templates", "trusted retained lifetime.json history", func(m map[string]map[string]any) { delete(m, "ConfigMap/test-mecatl-execution-templates") }},
		{"missing authority", "bootstrap is forbidden", func(m map[string]map[string]any) { delete(m, "ConfigMap/test-mecatl-execution-security-authority") }},
		{"missing executor account", "ServiceAccount", func(m map[string]map[string]any) { delete(m, "ServiceAccount/test-mecatl-execution-executor") }},
		{"missing retained network policy", "existing workload NetworkPolicies", func(m map[string]map[string]any) {
			delete(m, "NetworkPolicy/test-mecatl-execution-workload-default-deny")
		}},
		{"retained CR", "ambiguous execution environment", func(m map[string]map[string]any) {
			m["ExecutionEnvironment/existing"] = map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "existing", "namespace": "ns"}}
		}},
		{"orphan PVC", "cannot identify orphan", func(m map[string]map[string]any) {
			m["PersistentVolumeClaim/workspace"] = map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "workspace", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "missing"}}}
		}},
		{"orphan pod", "cannot identify orphan", func(m map[string]map[string]any) {
			m["Pod/orphan"] = map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "orphan", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "missing"}}}
		}},
		{"missing deployment", "observed, scaled-to-zero", func(m map[string]map[string]any) { delete(m, "Deployment/test-mecatl-execution") }},
		{"stale deployment", "observed, scaled-to-zero", func(m map[string]map[string]any) {
			m["Deployment/test-mecatl-execution"]["status"].(map[string]any)["observedGeneration"] = int64(1)
		}},
		{"ready provider replica", "observed, scaled-to-zero", func(m map[string]map[string]any) {
			m["Deployment/test-mecatl-execution"]["status"].(map[string]any)["readyReplicas"] = int64(1)
		}},
		{"active deployment", "quiesce the execution provider", func(m map[string]map[string]any) {
			m["Deployment/test-mecatl-execution"]["spec"].(map[string]any)["replicas"] = int64(1)
		}},
		{"drifting ledger ownership", "foreign or ambiguous", func(m map[string]map[string]any) {
			m["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["metadata"].(map[string]any)["annotations"].(map[string]any)["meta.helm.sh/release-name"] = "foreign"
		}},
		{"missing history", "missing lifetime.json history", func(m map[string]map[string]any) {
			delete(m["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any), "lifetime.json")
		}},
		{"corrupt history", "incompatible", func(m map[string]map[string]any) {
			m["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)["lifetime.json"] = `{broken`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := map[string]map[string]any{}
			for k, obj := range retained {
				objects[k] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
			}
			tc.change(objects)
			if _, err := renderLifetimeWithFile(t, objects, file, optIn...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("prune error=%v, want %q", err, tc.want)
			}
		})
	}
	wrong := []string{"--set-json", "maintenance.pruneRevisions.go=[\"" + last + "\"]"}
	if _, err := renderLifetimeWithFile(t, retained, file, wrong...); err == nil || !strings.Contains(err.Error(), "retained execution template definition") {
		t.Fatalf("wrong opt-in accepted: %v", err)
	}
	if _, err := renderLifetimeWithFile(t, retained, values(revisions, last), optIn...); err == nil || !strings.Contains(err.Error(), "must name exactly") {
		t.Fatalf("stale opt-in accepted: %v", err)
	}
	modified := make(map[string]any, len(updated))
	for revision, definition := range updated {
		modified[revision] = definition
	}
	changed := make(map[string]any)
	for field, value := range revisions[last].(map[string]any)["execution"].(map[string]any) {
		changed[field] = value
	}
	changed["image"] = "example.invalid/changed@sha256:" + strings.Repeat("a", 64)
	modified[last] = map[string]any{"execution": changed}
	if _, err := renderLifetimeWithFile(t, retained, values(modified, next), optIn...); err == nil || !strings.Contains(err.Error(), "retained execution template definition") {
		t.Fatalf("modified surviving history accepted: %v", err)
	}
}

func TestChartBoundsRenderedTemplateConfigMap(t *testing.T) {
	execution := map[string]any{"image": "example.invalid/workload@sha256:" + strings.Repeat("a", 64), "storageClass": "standard", "storageSize": "1Gi", "cpuRequest": "50m", "memoryRequest": "64Mi", "cpuLimit": "1", "memoryLimit": "512Mi", "ephemeralStorageRequest": "64Mi", "ephemeralStorageLimit": "1Gi", "tmpSizeLimit": "256Mi", "runtimeClassName": "runc", "maxFileBytes": 1024, "maxCommandBytes": 1024, "maxCommandDuration": "5m"}
	extensions := map[string]any{}
	for i := range 8 {
		fields := map[string]any{"schema_version": "1"}
		for j := range 15 {
			fields[fmt.Sprintf("field%02d", j)] = strings.Repeat("x", 256)
		}
		extensions[fmt.Sprintf("example.com/meta%d", i)] = fields
	}
	values := func(count int) string {
		t.Helper()
		templates := map[string]any{}
		for _, id := range []string{"go", "python"} {
			revisions := map[string]any{}
			for i := range count / 2 {
				revisions[fmt.Sprintf("v1-%064x", i+1)] = map[string]any{"execution": execution, "display": map[string]any{"extensions": extensions}}
			}
			templates[id] = map[string]any{"maxEnvironments": 1000, "default": fmt.Sprintf("v1-%064x", 1), "revisions": revisions}
		}
		body, err := json.Marshal(map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": templates})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "values.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	objects, err := renderLifetimeWithFile(t, nil, values(24))
	if err != nil {
		t.Fatalf("valid near-limit metadata rejected: %v", err)
	}
	data := objects["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)
	dataBytes := len(data["templates.yaml"].(string)) + len(data["lifetime.json"].(string))
	if dataBytes < 700000 || dataBytes > 1<<20 {
		t.Fatalf("positive fixture size %d outside near-limit range", dataBytes)
	}
	if _, err := renderLifetimeWithFile(t, nil, values(64)); err == nil || !strings.Contains(err.Error(), "exceeds Kubernetes 1 MiB limit") {
		t.Fatalf("64 x 8 x 15 x 256 metadata witness accepted: %v", err)
	}
}

func TestChartAcceptsSixtyFiveHistoricalRevisionsWithinConfigMap(t *testing.T) {
	spec := map[string]any{"image": "example.invalid/workload@sha256:" + strings.Repeat("a", 64), "storageClass": "standard", "storageSize": "1Gi", "cpuRequest": "50m", "memoryRequest": "64Mi", "cpuLimit": "1", "memoryLimit": "512Mi", "ephemeralStorageRequest": "64Mi", "ephemeralStorageLimit": "1Gi", "tmpSizeLimit": "256Mi", "runtimeClassName": "runc", "maxFileBytes": 1024, "maxCommandBytes": 1024, "maxCommandDuration": "5m"}
	revisions := map[string]any{}
	for i := range 65 {
		key := fmt.Sprintf("v1-%064x", i+1)
		revisions[key] = map[string]any{"execution": spec, "deprecated": i != 64}
	}
	values := map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": map[string]any{"go": map[string]any{"default": fmt.Sprintf("v1-%064x", 65), "maxEnvironments": 1000, "revisions": revisions}}}
	body, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderLifetimeWithFile(t, nil, path); err != nil {
		t.Fatalf("65 historical definitions rejected by chart: %v", err)
	}
}

func TestChartRejectsOversizedAggregateInventory(t *testing.T) {
	templates := map[string]any{}
	for group, id := range []string{"go", "python", "ruby"} {
		revisions := map[string]any{}
		count := 32
		if group == 2 {
			count = 1
		}
		for i := range count {
			revisions[fmt.Sprintf("v1-%064x", group*32+i)] = map[string]any{"execution": map[string]any{
				"image": "example.invalid/workload@sha256:" + strings.Repeat("a", 64), "storageClass": "standard", "storageSize": "1Gi",
				"cpuRequest": "50m", "memoryRequest": "64Mi", "cpuLimit": "1", "memoryLimit": "512Mi",
				"ephemeralStorageRequest": "64Mi", "ephemeralStorageLimit": "1Gi", "tmpSizeLimit": "256Mi", "runtimeClassName": "runc",
				"maxFileBytes": 1024, "maxCommandBytes": 1024, "maxCommandDuration": "5m",
			}}
		}
		templates[id] = map[string]any{"maxEnvironments": 20, "default": fmt.Sprintf("v1-%064x", group*32), "revisions": revisions}
	}
	data, err := json.Marshal(map[string]any{"provider": map[string]any{"clientIngressSelectors": []any{map[string]any{"namespaceLabels": map[string]string{"kubernetes.io/metadata.name": "ns"}, "podLabels": map[string]string{"app.kubernetes.io/name": "mecak8s"}}}, "apiServerCIDRs": []string{"172.16.0.0/12"}, "dnsCIDRs": []string{"10.96.0.10/32"}}, "templates": templates})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := renderLifetimeWithFile(t, nil, file); err == nil || !strings.Contains(err.Error(), "inventory exceeds 64 selectable revisions") {
		t.Fatalf("oversized inventory accepted before provider startup: %v", err)
	}
}

func TestChartRetainedLifetime(t *testing.T) {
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
	if len(retained) != 14 {
		t.Fatalf(
			"retained resources=%d, want eleven ConfigMaps, two workload policies, "+
				"and executor ServiceAccount",
			len(retained),
		)
	}
	authority := "ConfigMap/test-mecatl-execution-security-authority"
	capacity := "ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"
	retained[authority]["data"] = map[string]any{"state.json": `{"generation":7,"digest":"synthetic"}`}
	retained[capacity]["data"] = map[string]any{"slots.json": `["allocation-uid"]`}
	retained["ExecutionEnvironment/exec-test"] = map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "exec-test", "namespace": "ns"}}
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse-upgrade-%t", upgrade), func(t *testing.T) {
			var args []string
			if upgrade {
				args = append(args, "--is-upgrade")
			}
			rendered, err := renderLifetime(t, retained, args...)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{authority, capacity} {
				if !reflect.DeepEqual(rendered[key]["data"], retained[key]["data"]) {
					t.Fatalf("%s data was reset", key)
				}
			}
			for key, obj := range retained {
				if strings.HasPrefix(key, "NetworkPolicy/") && !reflect.DeepEqual(rendered[key]["spec"], obj["spec"]) {
					t.Fatalf("%s changed confinement", key)
				}
			}
		})
	}
	tests := []struct {
		name   string
		mutate func(map[string]map[string]any)
		args   []string
		want   string
	}{
		{name: "active provider deployment", mutate: func(m map[string]map[string]any) {
			m["Deployment/test-mecatl-execution"] = map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "test-mecatl-execution", "namespace": "ns"}, "spec": map[string]any{"replicas": 2}}
		}, want: "quiesce the execution provider"},
		{name: "provider pod still terminating", mutate: func(m map[string]map[string]any) {
			m["Pod/provider"] = map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "provider", "namespace": "ns", "deletionTimestamp": "2026-09-21T00:00:00Z", "labels": map[string]any{"app.kubernetes.io/name": "test-mecatl-execution"}}}
		}, want: "wait for all execution provider Pods"},
		{name: "reserved capacity without CR", mutate: func(m map[string]map[string]any) {
			delete(m, "ExecutionEnvironment/exec-test")
			delete(m, authority)
		}, want: "bootstrap is forbidden"},
		{name: "surviving pod without CR", mutate: func(m map[string]map[string]any) {
			delete(m, "ExecutionEnvironment/exec-test")
			delete(m, authority)
			delete(m, capacity)
			m["Pod/executor"] = map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "executor", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "exec-test"}}}
		}, want: "bootstrap is forbidden"},
		{name: "surviving PVC without CR", mutate: func(m map[string]map[string]any) {
			delete(m, "ExecutionEnvironment/exec-test")
			delete(m, authority)
			delete(m, capacity)
			m["PersistentVolumeClaim/workspace"] = map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "workspace", "namespace": "ns", "labels": map[string]any{"execution.mecatl.dev/environment": "exec-test"}}}
		}, want: "bootstrap is forbidden"},
		{name: "missing lifetime configuration", mutate: func(m map[string]map[string]any) {
			delete(m["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any), "lifetime.json")
		}, want: "missing lifetime.json history"},
		{name: "missing authority", mutate: func(m map[string]map[string]any) { delete(m, authority) }, want: "bootstrap is forbidden"},
		{name: "empty authority", mutate: func(m map[string]map[string]any) { m[authority]["data"] = map[string]any{} }, want: "bootstrap is forbidden"},
		{name: "missing state", mutate: func(m map[string]map[string]any) { m[authority]["data"] = map[string]any{"other": "value"} }, want: "state.json"},
		{name: "missing capacity", mutate: func(m map[string]map[string]any) { delete(m, capacity) }, want: "bootstrap is forbidden"},
		{name: "missing executor ServiceAccount", mutate: func(m map[string]map[string]any) {
			delete(m, "ServiceAccount/test-mecatl-execution-executor")
		}, want: "ServiceAccount test-mecatl-execution-executor with token automount disabled"},
		{name: "executor ServiceAccount token enabled", mutate: func(m map[string]map[string]any) {
			m["ServiceAccount/test-mecatl-execution-executor"]["automountServiceAccountToken"] = true
		}, want: "ServiceAccount test-mecatl-execution-executor with token automount disabled"},
		{name: "executor ServiceAccount inherited pulls", mutate: func(m map[string]map[string]any) {
			m["ServiceAccount/test-mecatl-execution-executor"]["imagePullSecrets"] = []any{map[string]any{"name": "injected"}}
		}, want: "ServiceAccount test-mecatl-execution-executor with token automount disabled"},
		{name: "missing deny", mutate: func(m map[string]map[string]any) {
			delete(m, "NetworkPolicy/test-mecatl-execution-workload-default-deny")
		}, want: "existing workload NetworkPolicies"},
		{name: "foreign release", mutate: func(m map[string]map[string]any) {
			u := &unstructured.Unstructured{Object: m[capacity]}
			a := u.GetAnnotations()
			a["meta.helm.sh/release-name"] = "foreign"
			u.SetAnnotations(a)
		}, want: "foreign or ambiguous"},
		{name: "foreign namespace", mutate: func(m map[string]map[string]any) {
			u := &unstructured.Unstructured{Object: m[authority]}
			a := u.GetAnnotations()
			a["meta.helm.sh/release-namespace"] = "foreign"
			u.SetAnnotations(a)
		}, want: "foreign or ambiguous"},
		{name: "unmanaged", mutate: func(m map[string]map[string]any) {
			u := &unstructured.Unstructured{Object: m[authority]}
			u.SetLabels(nil)
		}, want: "foreign or ambiguous"},
		{name: "removed profile policy", args: []string{"--set-json", "networkPolicy.workloadProfiles={}"}, want: "configuration is incompatible"},
		{name: "changed egress", args: []string{"--set", "networkPolicy.workloadProfiles.go.egress[0].cidr=10.3.0.0/16"}, want: "configuration is incompatible"},
		{name: "changed profile", args: []string{"--set", "templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.maxFileBytes=30"}, want: "retained execution template definition"},
		{name: "changed profile scheduling", args: []string{"--set", "templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.nodeSelector.pool=workers"}, want: "retained execution template definition"},
		{name: "changed profile tolerations", args: []string{"--set", "templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations[0].key=dedicated", "--set", "templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations[0].operator=Exists"}, want: "retained execution template definition"},
		{name: "changed profile pulls", args: []string{"--set-json", `templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets=["registry"]`}, want: "retained execution template definition"},
		{name: "changed fullname", args: []string{"--set", "fullnameOverride=other"}, want: "ServiceAccount other-executor with token automount disabled"},
		{name: "missing profiles with orphan policies", mutate: func(m map[string]map[string]any) {
			delete(m, "ExecutionEnvironment/exec-test")
			delete(m, "ConfigMap/test-mecatl-execution-templates")
			delete(m, capacity)
		}, want: "authority/capacity bootstrap is forbidden"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make(map[string]map[string]any, len(retained))
			for key, obj := range retained {
				objects[key] = (&unstructured.Unstructured{Object: obj}).DeepCopy().Object
			}
			if tt.mutate != nil {
				tt.mutate(objects)
			}
			_, err := renderLifetime(t, objects, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("render error=%v, want %q", err, tt.want)
			}
		})
	}
	if _, err := renderLifetime(t, retained, "--set-json", `provider.imagePullSecrets=["registry"]`); err != nil {
		t.Fatalf("provider-only pull Secret rotation must not change retained workload identity: %v", err)
	}
}

func TestChartPullIdentity(t *testing.T) {
	for _, tc := range []struct{ name, provider, profile string }{
		{name: "omitted"},
		{name: "configured", provider: `["registry-one","registry.two"]`, profile: `["workload-one","workload.two"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			if tc.provider != "" {
				args = []string{"--set-json", "provider.imagePullSecrets=" + tc.provider, "--set-json", "templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets=" + tc.profile}
			}
			objects, err := renderLifetime(t, nil, args...)
			if err != nil {
				t.Fatal(err)
			}
			account := objects["ServiceAccount/test-mecatl-execution-executor"]
			if account == nil || account["automountServiceAccountToken"] != false || account["imagePullSecrets"] != nil {
				t.Fatalf("executor account must be tokenless without pull Secrets: %v", account)
			}
			for _, object := range objects {
				if object["kind"] != "RoleBinding" && object["kind"] != "ClusterRoleBinding" {
					continue
				}
				binding := &unstructured.Unstructured{Object: object}
				subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
				for _, subject := range subjects {
					if subject.(map[string]any)["name"] == "test-mecatl-execution-executor" {
						t.Fatalf("executor got RBAC: %v", binding.Object)
					}
				}
			}
			deployment := &unstructured.Unstructured{Object: objects["Deployment/test-mecatl-execution"]}
			providerAccount, _, _ := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "serviceAccountName")
			if providerAccount != "test-mecatl-execution" {
				t.Fatalf("provider account: %s", providerAccount)
			}
			providerPull, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "imagePullSecrets")
			want := 0
			if tc.provider != "" {
				want = 2
			}
			if len(providerPull) != want {
				t.Fatalf("provider pull: %v", providerPull)
			}
			if want == 2 && (providerPull[0].(map[string]any)["name"] != "registry-one" || providerPull[1].(map[string]any)["name"] != "registry.two") {
				t.Fatalf("provider pull order: %v", providerPull)
			}
			profileCM := &unstructured.Unstructured{Object: objects["ConfigMap/test-mecatl-execution-templates"]}
			content, _, _ := unstructured.NestedString(profileCM.Object, "data", "templates.yaml")
			var decoded map[string]any
			if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(content), 4096).Decode(&decoded); err != nil {
				t.Fatal(err)
			}
			profile := decoded["templates"].(map[string]any)["go"].(map[string]any)["revisions"].(map[string]any)[goFixtureRevision].(map[string]any)["execution"].(map[string]any)
			if want == 0 && profile["imagePullSecrets"] != nil || want == 2 && !reflect.DeepEqual(profile["imagePullSecrets"], []any{"workload-one", "workload.two"}) {
				t.Fatalf("profile pull: %v", profile)
			}
		})
	}
	for _, release := range []string{"other", "test"} {
		objects, err := renderLifetime(t, nil, "--set", "fullnameOverride="+release+"-provider")
		if err != nil {
			t.Fatal(err)
		}
		deployment := &unstructured.Unstructured{Object: objects["Deployment/"+release+"-provider"]}
		containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
		args := containers[0].(map[string]any)["args"].([]any)
		if objects["ServiceAccount/"+release+"-provider-executor"] == nil || !strings.Contains(fmt.Sprint(args), "--executor-service-account="+release+"-provider-executor") {
			t.Fatalf("release account not wired: %v", args)
		}
	}
	longPrefix := strings.Repeat("a", 53)
	first, err := renderLifetime(t, nil, "--set", "fullnameOverride="+longPrefix+"-first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := renderLifetime(t, nil, "--set", "fullnameOverride="+longPrefix+"-second")
	if err != nil {
		t.Fatal(err)
	}
	for name := range first {
		if strings.HasPrefix(name, "ServiceAccount/") && strings.HasSuffix(name, "-executor") && second[name] != nil {
			t.Fatalf("long release names share executor account %s", name)
		}
	}
}

func TestChartRejectsInvalidPullSecrets(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"provider.imagePullSecrets", `[""]`}, {"provider.imagePullSecrets", `["reg","reg"]`},
		{"provider.imagePullSecrets", `["REG"]`}, {"provider.imagePullSecrets", `["` + strings.Repeat("a", 64) + `"]`},
		{"provider.imagePullSecrets", `["a","b","c","d","e","f","g","h","i"]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets", `["ns/reg"]`}, {"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets", `["a","a"]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets", `["a","b","c","d","e","f","g","h","i"]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecret", `["reg"]`},
	} {
		if _, err := renderLifetime(t, nil, "--set-json", tc.key+"="+tc.value); err == nil {
			t.Fatalf("invalid chart value accepted: %s=%s", tc.key, tc.value)
		}
	}
	if _, err := renderLifetime(t, nil, "--set-json", `provider.imagePullSecrets=["a","b","c","d","e","f","g","h"]`, "--set-json", `templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.imagePullSecrets=["a","b","c","d","e","f","g","h"]`); err != nil {
		t.Fatal(err)
	}
}

func TestChartSchedulingSchema(t *testing.T) {
	objects, err := renderLifetime(t, nil,
		"--set-json", `templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.nodeSelector={"node.kubernetes.io/instance-type":"worker"}`,
		"--set-json", `templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations=[{"key":"dedicated","operator":"Equal","value":"build","effect":"NoSchedule"}]`)
	if err != nil {
		t.Fatal(err)
	}
	profileCM := &unstructured.Unstructured{Object: objects["ConfigMap/test-mecatl-execution-templates"]}
	content, _, _ := unstructured.NestedString(profileCM.Object, "data", "templates.yaml")
	var decoded map[string]any
	if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(content), 4096).Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	profile := decoded["templates"].(map[string]any)["go"].(map[string]any)["revisions"].(map[string]any)[goFixtureRevision].(map[string]any)["execution"].(map[string]any)
	if !reflect.DeepEqual(profile["nodeSelector"], map[string]any{"node.kubernetes.io/instance-type": "worker"}) || !reflect.DeepEqual(profile["tolerations"], []any{map[string]any{"key": "dedicated", "operator": "Equal", "value": "build", "effect": "NoSchedule"}}) {
		t.Fatalf("rendered profile scheduling: %v", profile)
	}
	for _, tc := range []struct{ key, value string }{
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.nodeSelector", `{}`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"key":"dedicated"}]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"key":"dedicated","operator":"Exists"},{"key":"dedicated","operator":"Exists"}]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.nodeSelector", `{"bad/key/again":"worker"}`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"operator":"Exists","value":"build"}]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"key":"dedicated","operator":"Exists","effect":"NoSchedule","tolerationSeconds":1}]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"key":"dedicated","operator":"Exists","effect":"NoExecute","tolerationSeconds":86401}]`},
		{"templates.go.revisions.v1-3ec82c4f18bd7756f1247626978221e5543b03967d4a5cd3364386ce288aee8d.execution.tolerations", `[{"key":"dedicated","operator":"Exists","unknown":true}]`},
	} {
		if _, err := renderLifetime(t, nil, "--set-json", tc.key+"="+tc.value); err == nil {
			t.Fatalf("invalid scheduling accepted: %s=%s", tc.key, tc.value)
		}
	}
}

func TestChartTemplateCapabilities(t *testing.T) {
	key := "templates.go.revisions." + goFixtureRevision + ".execution.capabilities"
	objects, err := renderLifetime(t, nil, "--set-json", key+`=["foreground-command","filesystem"]`)
	if err != nil {
		t.Fatal(err)
	}
	cm := objects["ConfigMap/test-mecatl-execution-templates"]
	content, _, _ := unstructured.NestedString(cm, "data", "templates.yaml")
	path := filepath.Join(t.TempDir(), "templates.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// Order does not change the revision, so the published key stays valid.
	if _, err := provider.LoadTemplates(path); err != nil {
		t.Fatal(err)
	}
	invalid := []string{
		`[]`, `["filesystem"]`, `["filesystem","shell"]`, `["filesystem","filesystem"]`,
	}
	for _, value := range invalid {
		if _, err := renderLifetime(t, nil, "--set-json", key+"="+value); err == nil {
			t.Fatalf("invalid capabilities accepted: %s", value)
		}
	}
}

func TestChartSecuritySources(t *testing.T) {
	const sources = `[{"name":"server-tls","items":[{"key":"tls.crt","path":"tls.crt"},{"key":"tls.key","path":"tls.key"}]},{"name":"client-roots","items":[{"key":"ca.crt","path":"clients.pem"}]}]`
	const manifest = `{"version":1,"generation":1,"tls":{"certificateFile":"tls.crt","privateKeyFile":"tls.key","clientCAFile":"clients.pem"},"clients":[{"uri":"spiffe://mecatl.test/client/mecak8s","mayAttestOwner":true}]}`
	render := func(src, m string, extra ...string) (map[string]map[string]any, error) {
		args := []string{"--set", "provider.securitySecretName=", "--set-json", "provider.securitySources=" + src, "--set-literal", "provider.securityManifest=" + m}
		return renderLifetime(t, nil, append(args, extra...)...)
	}
	objects, err := render(sources, manifest)
	if err != nil {
		t.Fatal(err)
	}
	deployment := &unstructured.Unstructured{Object: objects["Deployment/test-mecatl-execution"]}
	volumes, _, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		t.Fatal(err)
	}
	var projected []any
	for _, v := range volumes {
		if volume := v.(map[string]any); volume["name"] == "security" {
			projected = volume["projected"].(map[string]any)["sources"].([]any)
		}
	}
	if len(projected) != 3 {
		t.Fatalf("manifest and two TLS Secrets: %v", projected)
	}
	for i, name := range []string{"server-tls", "client-roots"} {
		secret := projected[i+1].(map[string]any)["secret"].(map[string]any)
		if secret["name"] != name {
			t.Fatalf("TLS projection: %v", secret)
		}
	}
	if strings.Contains(objects["ConfigMap/test-mecatl-execution-templates"]["data"].(map[string]any)["lifetime.json"].(string), "securitySecretName") {
		t.Fatal("TLS Secret name frozen into retained allocations")
	}
	invalid := []struct{ name, src, manifest string }{
		{"legacy signing references", sources, strings.Replace(manifest, `"clients":`, `"keys":[{"file":"signing.pem"}],"clients":`, 1)},
		{"duplicate destination", strings.Replace(sources, `"path":"tls.key"`, `"path":"tls.crt"`, 1), manifest},
		{"reserved manifest", strings.Replace(sources, `"path":"tls.key"`, `"path":"manifest.json"`, 1), manifest},
		{"unmapped certificate", sources, strings.Replace(manifest, `"tls.crt"`, `"missing.crt"`, 1)},
		{"unmapped CA", sources, strings.Replace(manifest, `"clients.pem"`, `"missing.pem"`, 1)},
		{"empty clients", sources, strings.Replace(manifest, `[{"uri":"spiffe://mecatl.test/client/mecak8s","mayAttestOwner":true}]`, `null`, 1)},
		{"absolute path", strings.Replace(sources, `"path":"tls.key"`, `"path":"/tls.key"`, 1), manifest},
		{"duplicate source", strings.Replace(sources, `"client-roots"`, `"server-tls"`, 1), manifest},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := render(tc.src, tc.manifest); err == nil {
				t.Fatal("invalid TLS projection accepted")
			}
		})
	}
	retained := map[string]map[string]any{}
	for _, obj := range objects {
		u := &unstructured.Unstructured{Object: obj}
		if u.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
			retained[u.GetKind()+"/"+u.GetName()] = obj
		}
	}
	retained["ConfigMap/test-mecatl-execution-security-authority"]["data"] = map[string]any{"state.json": `{"generation":1,"digest":"synthetic"}`}
	retained["ConfigMap/mecatl-exec-alloc-4cd0e21a9a0795a14ec9aa5f0e7d1abf"]["data"] = map[string]any{"slots.json": `["allocation-uid"]`}
	retained["ExecutionEnvironment/exec-test"] = map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "exec-test", "namespace": "ns"}}
	rotated := strings.Replace(manifest, `"generation":1`, `"generation":2`, 1)
	rotated = strings.Replace(rotated, `"tls.crt"`, `"next.crt"`, 1)
	staged := strings.Replace(sources, `{"key":"tls.crt","path":"tls.crt"}`, `{"key":"tls.crt","path":"tls.crt"},{"key":"next.crt","path":"next.crt"}`, 1)
	if _, err := renderLifetime(t, retained, "--set", "provider.securitySecretName=", "--set-json", "provider.securitySources="+staged, "--set-literal", "provider.securityManifest="+rotated); err != nil {
		t.Fatalf("TLS renewal should not alter retained allocations: %v", err)
	}
}

func TestChartExecutorClientCertificateAndTrust(t *testing.T) {
	objects, err := renderLifetime(t, nil,
		"--set", "provider.executorClientTLS.certificateKey=client.crt",
		"--set", "provider.executorClientTLS.privateKeyKey=client.key",
		"--set", "provider.executorClientTLS.caSecretName=platform-roots",
		"--set", "provider.executorClientTLS.caKey=roots.pem")
	if err != nil {
		t.Fatal(err)
	}
	trust := objects["ConfigMap/test-mecatl-execution-executor-trust"]
	wantTrust := map[string]any{"client-uri": "spiffe://mecatl.test/provider/executor-client"}
	annotations := (&unstructured.Unstructured{Object: trust}).GetAnnotations()
	if trust == nil || !reflect.DeepEqual(trust["data"], wantTrust) ||
		annotations["helm.sh/resource-policy"] != "keep" {
		t.Fatalf("executor trust ConfigMap: %v", trust)
	}
	deployment := objects["Deployment/test-mecatl-execution"]
	spec, _, _ := unstructured.NestedMap(deployment, "spec", "template", "spec")
	container := spec["containers"].([]any)[0].(map[string]any)
	args := toStrings(container["args"].([]any))
	keepalive := kubernetes.DefaultExecutorKeepalive()
	for _, want := range []string{
		"--executor-client-tls-directory=/etc/mecatl-execution/executor-client",
		"--executor-client-uri=spiffe://mecatl.test/provider/executor-client",
		"--executor-ca-secret=platform-roots",
		"--executor-ca-key=roots.pem",
		"--executor-trust-configmap=test-mecatl-execution-executor-trust",
		"--executor-keepalive-interval=" + keepalive.Interval.String(),
		"--executor-keepalive-timeout=" + keepalive.Timeout.String(),
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("provider args missing %q: %v", want, args)
		}
	}
	mount := namedEntry(container["volumeMounts"].([]any), "executor-client")
	if mount == nil || mount["mountPath"] != "/etc/mecatl-execution/executor-client" ||
		mount["readOnly"] != true || mount["subPath"] != nil {
		t.Fatalf("client certificate mount: %v", mount)
	}
	volume := namedEntry(spec["volumes"].([]any), "executor-client")
	wantSources := []any{map[string]any{"secret": map[string]any{
		"name": "synthetic-executor-client",
		"items": []any{
			map[string]any{"key": "client.crt", "path": "tls.crt"},
			map[string]any{"key": "client.key", "path": "tls.key"},
		},
	}}}
	if volume == nil ||
		!reflect.DeepEqual(volume["projected"].(map[string]any)["sources"], wantSources) {
		t.Fatalf("client certificate projection: %v", volume)
	}
}

func TestChartConfinesProviderSecretWrites(t *testing.T) {
	objects, err := renderLifetime(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	const name = "ns-test-mecatl-execution-provider-secrets"
	policy := objects["ValidatingAdmissionPolicy/"+name]
	rules, _, _ := unstructured.NestedSlice(policy, "spec", "matchConstraints", "resourceRules")
	wantRules := []any{map[string]any{
		"apiGroups":   []any{""},
		"apiVersions": []any{"v1"},
		"operations":  []any{"CREATE", "DELETE"},
		"resources":   []any{"secrets"},
	}}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("policy rules: %v", rules)
	}
	conditions, _, _ := unstructured.NestedSlice(policy, "spec", "matchConditions")
	wantUser := "request.userInfo.username == " +
		"'system:serviceaccount:ns:test-mecatl-execution'"
	if len(conditions) != 1 || conditions[0].(map[string]any)["expression"] != wantUser {
		t.Fatalf("policy does not match only the provider: %v", conditions)
	}
	binding := objects["ValidatingAdmissionPolicyBinding/"+name]
	actions, _, _ := unstructured.NestedStringSlice(binding, "spec", "validationActions")
	namespace, _, _ := unstructured.NestedString(binding,
		"spec", "matchResources", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")
	policyName, _, _ := unstructured.NestedString(binding, "spec", "policyName")
	if !slices.Equal(actions, []string{"Deny"}) || namespace != "ns" || policyName != name {
		t.Fatalf("policy binding: %v", binding)
	}
}

func TestChartRejectsInvalidExecutorClientTLS(t *testing.T) {
	schemaErr := func(key, value string) string {
		return fmt.Sprintf("at '/provider/executorClientTLS/%s': '%s' does not match pattern",
			key, value)
	}
	userinfoURI := "spiffe://user@mecatl.test/provider"
	sharedKeys := "must not name a Secret holding provider keys"
	sources := executorCASources(`{"key":"tls.key","path":"tls.key"}`,
		`{"key":"ca.crt","path":"clients.pem"}`)
	rootsWithKey := executorCASources("", `{"key":"ca.crt","path":"clients.pem"},`+
		`{"key":"tls.key","path":"tls.key"}`)
	rootsWithChain := append(executorCASources(`{"key":"tls.key","path":"tls.key"}`,
		`{"key":"ca.crt","path":"clients.pem"},{"key":"chain.pem","path":"chain.pem"}`),
		"--set", "provider.executorClientTLS.caSecretName=client-roots")
	for _, tc := range []struct {
		name, key, value, wantErr string
		extra                     []string
	}{
		{"missing URI", "uri", "", schemaErr("uri", ""), nil},
		{"URI with userinfo", "uri", userinfoURI, schemaErr("uri", userinfoURI), nil},
		{"missing client Secret", "secretName", "", schemaErr("secretName", ""), nil},
		{"missing CA Secret", "caSecretName", "", schemaErr("caSecretName", ""), nil},
		{"CA from the client Secret", "caSecretName", "synthetic-executor-client", sharedKeys, nil},
		{"CA from the security Secret", "caSecretName", "synthetic", sharedKeys, nil},
		{"CA from a security source", "caSecretName", "server-tls", sharedKeys, sources},
		{"CA from roots that also project a key", "caSecretName", "client-roots", sharedKeys, rootsWithKey},
		{"CA from roots that also project a chain", "caKey", "ca.crt", sharedKeys, rootsWithChain},
		{"CA from roots under another key", "caKey", "roots.pem", sharedKeys,
			append(sources, "--set", "provider.executorClientTLS.caSecretName=client-roots")},
		{"CA key path traversal", "caKey", "../ca.crt", schemaErr("caKey", "../ca.crt"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := "provider.executorClientTLS." + tc.key + "=" + tc.value
			_, err := renderLifetime(t, nil, append([]string{"--set", set}, tc.extra...)...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("render error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestChartAcceptsKeyFreeClientRootsAsExecutorCA(t *testing.T) {
	args := append(executorCASources(`{"key":"tls.key","path":"tls.key"}`,
		`{"key":"ca.crt","path":"clients.pem"}`),
		"--set", "provider.executorClientTLS.caSecretName=client-roots")
	objects, err := renderLifetime(t, nil, args...)
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(objects["Deployment/test-mecatl-execution"],
		"spec", "template", "spec")
	container := spec["containers"].([]any)[0].(map[string]any)
	if !slices.Contains(toStrings(container["args"].([]any)), "--executor-ca-secret=client-roots") {
		t.Fatalf("provider args: %v", container["args"])
	}
}

func executorCASources(serverExtra, roots string) []string {
	server := `{"key":"tls.crt","path":"tls.crt"}`
	if serverExtra != "" {
		server += "," + serverExtra
	}
	return []string{
		"--set", "provider.securitySecretName=",
		"--set-json", `provider.securitySources=[` +
			`{"name":"server-tls","items":[` + server + `]},` +
			`{"name":"client-roots","items":[` + roots + `]}]`,
	}
}

func TestChartExecutorKeepaliveMatchesTheProviderBounds(t *testing.T) {
	lo, hi := kubernetes.MinExecutorKeepalive, kubernetes.MaxExecutorKeepalive
	secs := func(d time.Duration) string { return fmt.Sprintf("%ds", d/time.Second) }
	mins := func(d time.Duration) string { return fmt.Sprintf("%dm", d/time.Minute) }
	for value, ok := range map[string]bool{
		secs(lo): true, secs(hi): true, mins(time.Minute): true, mins(hi): true,
		secs(lo - time.Second): false, secs(hi + time.Second): false,
		mins(hi + time.Minute): false, "500ms": false, "1m30s": false,
	} {
		t.Run(value, func(t *testing.T) {
			_, err := renderLifetime(t, nil, "--set", "provider.executorKeepalive.interval="+value)
			if (err == nil) != ok {
				t.Fatalf("render error = %v, want accepted %t", err, ok)
			}
		})
	}
}

func namedEntry(entries []any, name string) map[string]any {
	for _, e := range entries {
		if entry := e.(map[string]any); entry["name"] == name {
			return entry
		}
	}
	return nil
}

func toStrings(values []any) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i], _ = v.(string)
	}
	return out
}

func renderLifetime(t *testing.T, objects map[string]map[string]any, extra ...string) (map[string]map[string]any, error) {
	t.Helper()
	values := filepath.Join(t.TempDir(), "templates.yaml")
	cmd := exec.Command("go", "run", "../../execution-templates", "../../mecatl-execution-kind/template-recipes.yaml", "example.invalid/workload@sha256:"+strings.Repeat("a", 64), "example.invalid/derivative@sha256:"+strings.Repeat("b", 64), "example.invalid/incompatible@sha256:"+strings.Repeat("c", 64), values)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render canonical fixture templates: %v: %s", err, out)
	}
	return renderLifetimeWithFile(t, objects, "../../mecatl-execution-kind/execution-values.yaml", append([]string{"-f", values}, extra...)...)
}

func renderLifetimeWithFile(t *testing.T, objects map[string]map[string]any, values string, extra ...string) (map[string]map[string]any, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for real chart rendering")
	}
	resources := map[string][]map[string]any{}
	for gv, kinds := range map[string][]string{
		"v1":                            {"ConfigMap", "Pod", "PersistentVolumeClaim", "ResourceQuota", "LimitRange", "ServiceAccount", "Service"},
		"execution.mecatl.dev/v1alpha1": {"ExecutionEnvironment"},
		"networking.k8s.io/v1":          {"NetworkPolicy"},
		"apps/v1":                       {"Deployment"},
		"policy/v1":                     {"PodDisruptionBudget"},
		"rbac.authorization.k8s.io/v1":  {"Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"},
		"admissionregistration.k8s.io/v1": {
			"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding",
		},
	} {
		for _, kind := range kinds {
			plural := strings.ToLower(kind) + "s"
			if strings.HasSuffix(kind, "Policy") {
				plural = strings.TrimSuffix(strings.ToLower(kind), "y") + "ies"
			}
			namespaced := !strings.HasPrefix(kind, "Cluster") &&
				!strings.HasPrefix(kind, "ValidatingAdmission")
			resources[gv] = append(resources[gv],
				map[string]any{"name": plural, "kind": kind, "namespaced": namespaced})
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("render attempted mutation: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.URL.Path {
		case "/version":
			response = map[string]any{"major": "1", "minor": "35", "gitVersion": "v1.35.0"}
		case "/api":
			response = map[string]any{"kind": "APIVersions", "apiVersion": "v1", "versions": []string{"v1"}}
		case "/apis":
			groups := []any{}
			for _, group := range []string{
				"execution.mecatl.dev", "networking.k8s.io", "apps", "policy",
				"rbac.authorization.k8s.io", "admissionregistration.k8s.io",
			} {
				version := "v1"
				if group == "execution.mecatl.dev" {
					version = "v1alpha1"
				}
				gv := map[string]any{"groupVersion": group + "/" + version, "version": version}
				groups = append(groups, map[string]any{"name": group, "versions": []any{gv}, "preferredVersion": gv})
			}
			response = map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": groups}
		default:
			for gv, rs := range resources {
				prefix := "/apis/" + gv
				if gv == "v1" {
					prefix = "/api/v1"
				}
				if r.URL.Path == prefix {
					response = map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": gv, "resources": rs}
					break
				}
				for _, resource := range rs {
					base := prefix + "/namespaces/ns/" + resource["name"].(string)
					if r.URL.Path == base {
						items := []any{}
						for _, obj := range objects {
							if obj["kind"] == resource["kind"] {
								items = append(items, obj)
							}
						}
						response = map[string]any{"kind": resource["kind"].(string) + "List", "apiVersion": gv, "items": items}
					} else if strings.HasPrefix(r.URL.Path, base+"/") {
						if obj := objects[resource["kind"].(string)+"/"+strings.TrimPrefix(r.URL.Path, base+"/")]; obj != nil {
							response = obj
						}
					}
				}
			}
		}
		if response == nil {
			w.WriteHeader(http.StatusNotFound)
			response = map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404}
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	config := filepath.Join(dir, "kubeconfig")
	body := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: offline\n  cluster:\n    server: %s\ncontexts:\n- name: offline\n  context:\n    cluster: offline\n    namespace: ns\ncurrent-context: offline\n", server.URL)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	args := []string{
		"template", "test", ".",
		"--dry-run=server", "--disable-openapi-validation",
		"--kubeconfig", config, "--kube-context", "offline", "--namespace", "ns",
		"-f", values,
		"--set-string", "provider.image=example.invalid/provider@sha256:" + strings.Repeat("a", 64),
		"--set-string", "provider.executorImage=example.invalid/executor@sha256:" +
			strings.Repeat("e", 64),
		"--set", "provider.securitySecretName=synthetic",
		"--set", "provider.executorClientTLS.secretName=synthetic-executor-client",
		"--set", "provider.executorClientTLS.uri=spiffe://mecatl.test/provider/executor-client",
		"--set", "provider.executorClientTLS.caSecretName=synthetic-executor-ca",
		"--set-literal", `provider.securityManifest={"version":1,"generation":1,` +
			`"tls":{"certificateFile":"tls.crt","privateKeyFile":"tls.key",` +
			`"clientCAFile":"clients.pem"},` +
			`"clients":[{"uri":"spiffe://mecatl.test/client/test","mayAttestOwner":true}]}`,
		"--set-json", `networkPolicy.workloadProfiles={"go":{"egress":` +
			`[{"cidr":"10.2.0.0/16","ports":[{"port":8080}]}]}}`,
		"--set-json", `resourceGovernance={"enabled":true,"pods":"30",` +
			`"persistentVolumeClaims":"25","executionEnvironments":"25",` +
			`"requestsCPU":"5","requestsMemory":"8Gi","requestsStorage":"30Gi",` +
			`"requestsEphemeralStorage":"8Gi",` +
			`"limitsCPU":"25","limitsMemory":"30Gi","limitsEphemeralStorage":"30Gi"}`,
	}
	cmd := exec.CommandContext(ctx, "helm", append(args, extra...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "KUBECONFIG=" + config}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("helm rendering: %w: %s", err, stderr.String())
	}
	result := map[string]map[string]any{}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var obj map[string]any
		err := decoder.Decode(&obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		result[u.GetKind()+"/"+u.GetName()] = obj
	}
	return result, nil
}

func TestChartTemplateWorkspaceRetention(t *testing.T) {
	key := "templates.go.revisions." + goFixtureRevision + ".workspaceRetention"
	for _, value := range []string{"Retain", "Delete"} {
		objects, err := renderLifetime(t, nil, "--set-string", key+"="+value)
		if err != nil {
			t.Fatal(err)
		}
		cm := objects["ConfigMap/test-mecatl-execution-templates"]
		content, _, _ := unstructured.NestedString(cm, "data", "templates.yaml")
		path := filepath.Join(t.TempDir(), "templates.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		profiles, err := provider.LoadTemplates(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(content, "workspaceRetention: "+value) ||
			profiles.DefaultRevision("go") != goFixtureRevision {
			t.Fatalf("workspaceRetention %s not published under the same revision", value)
		}
	}
	for _, value := range []string{"delete", "Orphan", ""} {
		if _, err := renderLifetime(t, nil, "--set-string", key+"="+value); err == nil {
			t.Fatalf("invalid workspaceRetention accepted: %q", value)
		}
	}
}
