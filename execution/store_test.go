package execution_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/execution"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/executor/fake"
)

// storeProfiles loads one "coding" revision the way the provider binary does.
func storeProfiles(t *testing.T) (*kubeprovider.Profiles, string) {
	t.Helper()
	spec := kubeprovider.ProfileSpec{
		Image:                   "example.test/executor@sha256:" + strings.Repeat("a", 64),
		StorageClass:            "standard",
		StorageSize:             "1Gi",
		CPURequest:              "100m",
		MemoryRequest:           "128Mi",
		CPULimit:                "1",
		MemoryLimit:             "1Gi",
		EphemeralStorageRequest: "256Mi",
		EphemeralStorageLimit:   "1Gi",
		TmpSizeLimit:            "128Mi",
		RuntimeClassName:        "gvisor",
		MaxFileBytes:            1 << 20,
		MaxCommandBytes:         1 << 20,
		MaxCommandDuration:      time.Minute,
	}
	revision, err := kubeprovider.CanonicalTemplateRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	body, err := yaml.Marshal(kubeprovider.TemplatesFile{
		Templates: map[string]kubeprovider.TemplateDefinition{templateID: {
			Default:         revision,
			MaxEnvironments: 10,
			Revisions: map[string]kubeprovider.TemplateRevision{
				revision: {Execution: spec},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "templates.yaml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	profiles, err := kubeprovider.LoadTemplates(path)
	if err != nil {
		t.Fatal(err)
	}
	return profiles, revision
}

func environment(t *testing.T, d dynamic.Interface, id string) *unstructured.Unstructured {
	t.Helper()
	env, err := d.Resource(kubeprovider.ExecutionEnvironmentGVR).
		Namespace("ns").
		Get(t.Context(), id, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func referenceState(t *testing.T, d dynamic.Interface, id string) string {
	t.Helper()
	refs, _, _ := unstructured.NestedSlice(environment(t, d, id).Object, "status", "references")
	if len(refs) != 1 {
		t.Fatalf("references = %v", refs)
	}
	state, _ := refs[0].(map[string]any)["state"].(string)
	return state
}

// markReady does what the reconciler does once the executor Pod is serving.
func markReady(t *testing.T, d dynamic.Interface, id string) {
	t.Helper()
	env := environment(t, d, id)
	status := map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		"pod":        map[string]any{"name": "executor", "uid": "pod-uid"},
		"serverCertificate": map[string]any{
			"secretName":  "executor-tls",
			"fingerprint": strings.Repeat("b", 64),
			"podUID":      "pod-uid",
		},
	}
	for field, value := range status {
		if err := unstructured.SetNestedField(env.Object, value, "status", field); err != nil {
			t.Fatal(err)
		}
	}
	_, err := d.Resource(kubeprovider.ExecutionEnvironmentGVR).
		Namespace("ns").
		UpdateStatus(t.Context(), env, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

// serveStore serves the provider over the real Store and a fake cluster.
func serveStore(t *testing.T) (dynamic.Interface, *execution.Client, string) {
	t.Helper()
	d := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			kubeprovider.ExecutionEnvironmentGVR: "ExecutionEnvironmentList",
		},
	)
	profiles, revision := storeProfiles(t)
	executor := fake.NewClient(t, fake.Executor{
		Files:    memfs.NewWorkspace("/workspace"),
		Commands: fake.NewRunner(),
	})
	srv := fixture.ServeProvider(
		t,
		kubeprovider.NewStore(d, "ns", profiles),
		fixture.Options{Executor: executor},
	)
	t.Cleanup(srv.Stop)
	return d, connect(t, srv), revision
}

func ensureStoreTemplate(
	t *testing.T,
	client *execution.Client,
	revision string,
) execution.EnsureEnvironmentResponse {
	t.Helper()
	ensured, err := client.EnsureTemplate(
		t.Context(),
		"binding",
		templateID,
		revision,
		hostOwner,
		"op-ensure",
		execution.CapabilityFilesystem,
		execution.CapabilityForegroundCommand,
	)
	if err != nil {
		t.Fatal(err)
	}
	return ensured
}

func TestHostLifecycleAgainstProviderStore(t *testing.T) {
	d, client, revision := serveStore(t)
	ensureTemplate := func() execution.EnsureEnvironmentResponse {
		return ensureStoreTemplate(t, client, revision)
	}
	ensured := ensureTemplate()
	id := ensured.Environment.ID
	if ensured.Ready || referenceState(t, d, id) != "PendingCreate" {
		t.Fatalf("first ensure = %+v, reference %q", ensured, referenceState(t, d, id))
	}
	markReady(t, d, id)
	if again := ensureTemplate(); !again.Ready || again.Environment != ensured.Environment {
		t.Fatalf("ensure once ready = %+v", again)
	}
	ref := execution.ReferenceRequest{
		Environment: ensured.Environment,
		Owner:       hostOwner,
		BindingID:   "binding",
		OperationID: "op-ensure",
	}
	_, err := client.AcquireRun(t.Context(), claimRequest(ref, "early"))
	if refusalCode(err) != execution.CodeNotFound {
		t.Fatalf("acquire before commit = %v", err)
	}
	for range 2 {
		if err := client.CommitReference(t.Context(), ref); err != nil {
			t.Fatal(err)
		}
	}
	if state := referenceState(t, d, id); state != "Published" {
		t.Fatalf("reference after commit = %q", state)
	}

	h := startRun(t, client, ref, "run")
	_, err = h.env.Workspace().CreateFile(t.Context(), "kept.txt", []byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := client.RenewRun(t.Context(), h.claim)
	if err != nil {
		t.Fatal(err)
	}
	h.accept(renewed)
	if data, err := h.env.Workspace().Read(t.Context(), "kept.txt"); err != nil ||
		string(data) != "kept" {
		t.Fatalf("read after renew = %q, %v", data, err)
	}
	if err := client.ReleaseRun(t.Context(), h.claim); err != nil {
		t.Fatal(err)
	}
	if _, err := h.env.Workspace().Read(t.Context(), "kept.txt"); err == nil {
		t.Fatal("read after release succeeded")
	}
	if _, err := client.RenewRun(t.Context(), h.claim); err == nil {
		t.Fatal("renewed a released run")
	}
	next := startRun(t, client, ref, "run-2")
	if err := client.ReleaseRun(t.Context(), next.claim); err != nil {
		t.Fatal(err)
	}
}

func TestHostReleasedReferenceAgainstProviderStore(t *testing.T) {
	d, client, revision := serveStore(t)
	ensured := ensureStoreTemplate(t, client, revision)
	id := ensured.Environment.ID
	markReady(t, d, id)
	ref := execution.ReferenceRequest{
		Environment: ensured.Environment,
		Owner:       hostOwner,
		BindingID:   "binding",
		OperationID: "op-ensure",
	}
	if err := client.ReleaseReference(t.Context(), ref); refusalCode(err) != execution.CodeConflict {
		t.Fatalf("release of a pending reference = %v", err)
	}
	if err := client.CommitReference(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	otherOwner, otherRevision := ref, ref
	otherOwner.Owner = execution.Owner{Issuer: "issuer", Subject: "bob"}
	otherRevision.Environment.Revision = "other"
	for _, stranger := range []execution.ReferenceRequest{otherOwner, otherRevision} {
		if err := client.ReleaseReference(t.Context(), stranger); refusalCode(err) != execution.CodeNotFound {
			t.Fatalf("release of %+v = %v", stranger, err)
		}
	}
	refs, _, _ := unstructured.NestedSlice(environment(t, d, id).Object, "status", "references")
	if len(refs) != 1 {
		t.Fatalf("references after foreign releases = %v", refs)
	}
	h := startRun(t, client, ref, "run")
	for range 2 {
		if err := client.ReleaseReference(t.Context(), ref); err != nil {
			t.Fatalf("release during a run = %v", err)
		}
	}
	refs, _, _ = unstructured.NestedSlice(environment(t, d, id).Object, "status", "references")
	if len(refs) != 0 {
		t.Fatalf("references after release = %v", refs)
	}
	_, err := client.Attach(t.Context(), attachRequest(ref))
	if refusalCode(err) != execution.CodeNotFound {
		t.Fatalf("attach after release = %v", err)
	}
	if err := client.ReleaseRun(t.Context(), h.claim); err != nil {
		t.Fatal(err)
	}
	gone := ref
	gone.Environment.ID = "missing"
	if err := client.ReleaseReference(t.Context(), gone); refusalCode(err) != execution.CodeNotFound {
		t.Fatalf("release on a missing environment = %v", err)
	}
}
