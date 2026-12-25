package provider

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func TestAcquireRunAndRevokeUseResourceVersionCAS(t *testing.T) {
	now := time.Date(2026, 9, 17, 5, 0, 0, 0, time.UTC)
	env := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "execution.mecatl.dev/v1alpha1",
			"kind":       "ExecutionEnvironment",
			"metadata":   map[string]any{"name": "env", "namespace": "ns", "resourceVersion": "1"},
			"spec": map[string]any{
				"schemaVersion":    int64(3),
				"revision":         "rev",
				"ownerHash":        "owner",
				"clientHash":       hashText("client"),
				"templateID":       "go",
				"templateRevision": testProfiles().defaultRevision["go"],
				"templateDigest":   testProfiles().byName["go"].Digest,
				"desired":          "Active",
			},
			"status": map[string]any{
				"schemaVersion":   int64(3),
				"epoch":           int64(1),
				"grantGeneration": int64(1),
				"fenceState":      fenceHealthy,
				"references": []any{
					map[string]any{
						"bindingID":   "binding",
						"state":       "Published",
						"operationID": "seed",
						"createdAt":   now.Format(time.RFC3339Nano),
					},
				},
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			},
		},
	}
	clients := []*dynamicfake.FakeDynamicClient{
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env),
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env),
	}
	var mu sync.Mutex
	current := env.DeepCopy()
	firstReads := make(chan struct{})
	var reads, conflicts atomic.Int32
	for _, client := range clients {
		client.PrependReactor("get", "executionenvironments", func(k8stesting.Action) (bool, runtime.Object, error) {
			mu.Lock()
			out := current.DeepCopy()
			mu.Unlock()
			if reads.Add(1) == 2 {
				close(firstReads)
			}
			if reads.Load() <= 2 {
				<-firstReads
			}
			return true, out, nil
		})
		client.PrependReactor("update", "executionenvironments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			candidate := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
			mu.Lock()
			defer mu.Unlock()
			if candidate.GetResourceVersion() != current.GetResourceVersion() {
				conflicts.Add(1)
				return true, nil, apierrors.NewConflict(schema.GroupResource{Group: ExecutionEnvironmentGVR.Group, Resource: ExecutionEnvironmentGVR.Resource}, candidate.GetName(), errors.New("resource version changed"))
			}
			rv, _ := strconv.Atoi(current.GetResourceVersion())
			candidate = candidate.DeepCopy()
			candidate.SetResourceVersion(strconv.Itoa(rv + 1))
			current = candidate
			return true, candidate.DeepCopy(), nil
		})
	}
	first := NewStore(clients[0], "ns", testProfiles())
	second := NewStore(clients[1], "ns", testProfiles())
	first.now, second.now = func() time.Time { return now }, func() time.Time { return now }
	ref := kubernetes.EnvironmentRef{ID: "env", Revision: "rev"}
	results := make(chan error, 2)
	go func() {
		_, err := first.AcquireRun(context.Background(), ref, "client", "owner", "binding", "run", "acquire", kubernetes.MinRunTTL)
		results <- err
	}()
	go func() {
		_, err := second.RevokeEnvironment(context.Background(), adminLifecycleRequest{Environment: ref, Client: "client", OwnerHash: "owner", OperationID: "revoke"}, 1)
		results <- err
	}()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("CAS retry did not converge: %v", err)
		}
	}
	if conflicts.Load() == 0 {
		t.Fatal("test did not force a resource-version conflict")
	}
	mu.Lock()
	final := current.DeepCopy()
	mu.Unlock()
	if generation := intNested(final.Object, "status", "grantGeneration"); generation != 2 {
		t.Fatalf("grant generation=%d, want 2", generation)
	}
	if claim, _, _, ok := activeRunFrom(final); ok && generationMatches(final, claim.GrantGeneration) && claim.GrantGeneration != 2 {
		t.Fatalf("stale claim remained current after revoke: %+v", claim)
	}
}
