package executioncontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
)

func profileSlots(t *testing.T, kube *kubefake.Clientset) []string {
	t.Helper()
	cm, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), profileAllocationConfigMap("go"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var slots []string
	if err := executionenv.DecodeStrict([]byte(cm.Data[profileAllocationKey("go")]), &slots); err != nil {
		t.Fatal(err)
	}
	return slots
}

func TestProfileSlotsRejectMalformedAuthorityWithoutMutation(t *testing.T) {
	for _, raw := range []string{"null", "{}", `"exec-existing"`, "true", "1", "[", "[null]", "[1]", "[{}]", `[""]`, `["Bad-ID"]`, `["../exec"]`, `["exec-existing","exec-existing"]`, `["` + strings.Repeat("a", 254) + `"]`} {
		for _, operation := range []string{"reserve", "release"} {
			t.Run(operation+"/"+raw, func(t *testing.T) {
				original := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns", ResourceVersion: "7"}, Data: map[string]string{profileAllocationKey("go"): raw}}
				kube := kubefake.NewSimpleClientset(original.DeepCopy())
				client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
				store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
				var err error
				if operation == "reserve" {
					err = store.reserveProfileSlot(t.Context(), "go", "exec-existing", 20)
				} else {
					err = releaseProfileSlot(t.Context(), kube, "ns", "go", "exec-existing")
				}
				var authorityErr *executionenv.Error
				if !errors.As(err, &authorityErr) || authorityErr.Code != executionenv.CodeNotReady {
					t.Fatalf("malformed authority accepted: %v", err)
				}
				if len(client.Actions()) != 0 {
					t.Fatal("malformed ledger reached allocation reconciliation")
				}
				for _, action := range kube.Actions() {
					if action.GetVerb() != "get" {
						t.Fatalf("malformed authority mutated: %v", action)
					}
				}
				got, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), original.Name, metav1.GetOptions{})
				if err != nil || !reflect.DeepEqual(got, original) {
					t.Fatalf("authority changed: got %v, error %v", got, err)
				}
			})
		}
	}
}

func TestProfileSlotsEmptyAndValidAuthority(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): "[]"}})
	store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
	if err := releaseProfileSlot(t.Context(), kube, "ns", "go", "exec-existing"); err != nil {
		t.Fatal(err)
	}
	for _, action := range kube.Actions() {
		if action.GetVerb() != "get" {
			t.Fatalf("empty release mutated authority: %v", action)
		}
	}
	for range 2 {
		if err := store.reserveProfileSlot(t.Context(), "go", "exec-existing", 20); err != nil {
			t.Fatal(err)
		}
	}
	if got := profileSlots(t, kube); !reflect.DeepEqual(got, []string{"exec-existing"}) {
		t.Fatalf("reservation = %v", got)
	}
	if err := releaseProfileSlot(t.Context(), kube, "ns", "go", "exec-existing"); err != nil {
		t.Fatal(err)
	}
	cm, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), profileAllocationConfigMap("go"), metav1.GetOptions{})
	if err != nil || cm.Data[profileAllocationKey("go")] != "[]" {
		t.Fatalf("released authority = %v, %v", cm, err)
	}
}

func TestDefinitiveEnvironmentCreateFailureReleasesProfileSlot(t *testing.T) {
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	dynamicClient.PrependReactor("create", "executionenvironments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: ExecutionEnvironmentGVR.Group, Resource: ExecutionEnvironmentGVR.Resource}, "env", errors.New("policy"))
	})
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): "[]"}})
	store := NewStore(dynamicClient, "ns", testProfiles()).WithKubeClient(kube)
	owner := executionenv.Owner{Issuer: "issuer", Subject: "subject"}
	_, err := store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"binding",
		"go",
		testProfiles().defaultRevision["go"],
		"fp",
		"op",
		nil,
	)
	if err == nil {
		t.Fatal("definitive create rejection succeeded")
	}
	if slots := profileSlots(t, kube); len(slots) != 0 {
		t.Fatalf("definitive create rejection leaked slots: %v", slots)
	}
}

func TestAmbiguousEnvironmentCreateFailureRetainsProfileSlot(t *testing.T) {
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	dynamicClient.PrependReactor("create", "executionenvironments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("transport outcome unknown")
	})
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): "[]"}})
	store := NewStore(dynamicClient, "ns", testProfiles()).WithKubeClient(kube)
	owner := executionenv.Owner{Issuer: "issuer", Subject: "subject"}
	_, err := store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"binding",
		"go",
		testProfiles().defaultRevision["go"],
		"fp",
		"op",
		nil,
	)
	if err == nil {
		t.Fatal("ambiguous create failure succeeded")
	}
	if slots := profileSlots(t, kube); len(slots) != 1 {
		t.Fatalf("ambiguous create outcome did not retain conservative capacity: %v", slots)
	}
}

func TestCompetingTemplateBindingReleasesLosingReservation(t *testing.T) {
	profiles := testProfiles()
	const other = "python"
	profiles.revisions[other] = map[string]resolvedProfile{profiles.defaultRevision["go"]: profiles.byName["go"]}
	profiles.eligibility[other] = map[string]TemplatePolicy{profiles.defaultRevision["go"]: {}}
	profiles.byName[other] = profiles.byName["go"]
	profiles.defaultRevision[other] = profiles.defaultRevision["go"]
	for _, id := range []string{"go", other} {
		p := profiles.byName[id]
		profiles.capacityLimit[id] = 1
		profiles.byName[id] = p
		profiles.revisions[id][profiles.defaultRevision[id]] = p
	}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): "[]"}}, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap(other), Namespace: "ns"}, Data: map[string]string{profileAllocationKey(other): "[]"}})
	store := NewStore(dynamicClient, "ns", profiles).WithKubeClient(kube)
	owner := executionenv.Owner{Issuer: "issuer", Subject: "subject"}
	bind := func(binding, id string) error {
		_, err := store.EnsurePendingOwnedRevision(
			t.Context(),
			"client",
			ownerHash(owner),
			owner,
			binding,
			id,
			profiles.defaultRevision[id],
			"fp",
			"op",
			nil,
		)
		return err
	}
	if err := bind("shared", "go"); err != nil {
		t.Fatal(err)
	}
	// Simulate the competing request observing absence before the winner published.
	var staleRead atomic.Bool
	staleRead.Store(true)
	dynamicClient.PrependReactor("get", "executionenvironments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == allocationName("client", ownerHash(owner), "shared") && staleRead.Swap(false) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: ExecutionEnvironmentGVR.Group, Resource: ExecutionEnvironmentGVR.Resource}, "shared")
		}
		return false, nil, nil
	})
	var conflict *executionenv.Error
	if err := bind("shared", other); !errors.As(err, &conflict) || conflict.Code != executionenv.CodeAlreadyExists {
		t.Fatalf("competing template = %v", err)
	}
	cm, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), profileAllocationConfigMap(other), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var losing []string
	if err := executionenv.DecodeStrict([]byte(cm.Data[profileAllocationKey(other)]), &losing); err != nil || len(losing) != 0 {
		t.Fatalf("losing reservation: %v, %v", losing, err)
	}
	if err := bind("new", other); err != nil {
		t.Fatalf("released capacity cannot be reused: %v", err)
	}
	if slots := profileSlots(t, kube); len(slots) != 1 {
		t.Fatalf("winning allocation lost: %v", slots)
	}
}

func TestRetainedDeleteWaitsForSlotReleaseBeforeRemovingCRFinalizer(t *testing.T) {
	env := lifecycleAdminEnvironment(3, []any{})
	setConditionObject(env, "Retired", true, "WorkspaceRetained", "retained")
	setConditionObject(env, "ExecutorTerminated", true, "TerminalPodProof", "proved")
	_ = unstructured.SetNestedMap(env.Object, map[string]any{"id": "delete", "type": "DeleteRetiredEnvironment", "phase": "DeletingPVC", "expectedPVCUID": "pvc-uid", "createdAt": time.Now().UTC().Format(time.RFC3339Nano)}, "status", "lifecycleOperation")
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	allocationID := env.GetName()
	raw := `["` + allocationID + `"]`
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): raw}})
	var fail atomic.Bool
	fail.Store(true)
	kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, profileAllocationConfigMap("go"), errors.New("outage"))
		}
		return false, nil, nil
	})
	r := NewReconciler(dynamicClient, kube, "ns", testProfiles())
	if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
		t.Fatalf("failed to persist deallocation phase: %v", err)
	}
	if err := r.Reconcile(t.Context(), env.GetName()); err == nil {
		t.Fatal("slot authority outage did not stop deletion")
	}
	got, err := dynamicClient.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(t.Context(), env.GetName(), metav1.GetOptions{})
	if err != nil || !contains(got.GetFinalizers(), environmentFinalizer) {
		t.Fatalf("CR was not retained for retry: finalizers=%v err=%v", got.GetFinalizers(), err)
	}
	fail.Store(false)
	if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
		t.Fatal(err)
	}
	if slots := profileSlots(t, kube); len(slots) != 0 {
		t.Fatalf("retry did not release slot: %v", slots)
	}
}

func TestMissingTemplateLedgerNeverBootstraps(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	kube := kubefake.NewSimpleClientset()
	store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
	var unavailable *executionenv.Error
	if err := store.reserveProfileSlot(t.Context(), "go", "pending", 1000); !errors.As(err, &unavailable) || unavailable.Code != executionenv.CodeNotReady {
		t.Fatalf("missing ledger reservation: %v", err)
	}
	if err := releaseProfileSlot(t.Context(), kube, "ns", "go", "pending"); !errors.As(err, &unavailable) || unavailable.Code != executionenv.CodeNotReady {
		t.Fatalf("missing ledger release: %v", err)
	}
	cms, err := kube.CoreV1().ConfigMaps("ns").List(t.Context(), metav1.ListOptions{})
	if err != nil || len(cms.Items) != 0 {
		t.Fatalf("missing ledger was recreated: %v %v", cms, err)
	}
}

func TestSlotLedgerRejectsKubernetesDataOverflow(t *testing.T) {
	slots := make([]string, 21845)
	for i := range slots {
		slots[i] = fmt.Sprintf("exec-%040x", i)
	}
	body, err := json.Marshal(slots)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) >= 1<<20 {
		t.Fatalf("fixture already exceeds ConfigMap limit: %d", len(body))
	}
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): string(body)}})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
	// Use an ID near the Kubernetes limit to exercise the byte check, not an arbitrary slot cap.
	var exhausted *executionenv.Error
	if err := store.reserveProfileSlot(t.Context(), "go", fmt.Sprintf("exec-%040x", 999999), 50000); !errors.As(err, &exhausted) || exhausted.Code != executionenv.CodeResourceExhausted {
		t.Fatalf("oversized ledger admission: %v", err)
	}
	cm, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), profileAllocationConfigMap("go"), metav1.GetOptions{})
	if err != nil || cm.Data[profileAllocationKey("go")] != string(body) {
		t.Fatalf("overflow modified retained authority: %v", err)
	}
}

func TestIndependentTemplateLedgers(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	kube := kubefake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): "[]"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("python"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("python"): "[]"}},
	)
	store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
	if err := store.reserveProfileSlot(t.Context(), "go", "go-allocation", 1); err != nil {
		t.Fatal(err)
	}
	if err := store.reserveProfileSlot(t.Context(), "python", "python-allocation", 1); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"go": "go-allocation", "python": "python-allocation"} {
		cm, err := kube.CoreV1().ConfigMaps("ns").Get(t.Context(), profileAllocationConfigMap(id), metav1.GetOptions{})
		if err != nil || cm.Data[profileAllocationKey(id)] != `["`+want+`"]` {
			t.Fatalf("%s ledger: %v %v", id, cm, err)
		}
	}
}

func TestSlotPolicyGrowAndShrinkRetainsAuthority(t *testing.T) {
	slots := make([]string, 1000)
	for i := range slots {
		slots[i] = fmt.Sprintf("exec-%040x", i)
	}
	raw, err := json.Marshal(slots)
	if err != nil {
		t.Fatal(err)
	}
	kube := kubefake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"}, Data: map[string]string{profileAllocationKey("go"): string(raw)}})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	store := NewStore(client, "ns", testProfiles()).WithKubeClient(kube)
	if err := store.reserveProfileSlot(t.Context(), "go", slots[0], 1); err != nil {
		t.Fatalf("idempotent retry after shrink: %v", err)
	}
	for _, limit := range []int{1000, 1} {
		var exhausted *executionenv.Error
		if err := store.reserveProfileSlot(t.Context(), "go", "extra", limit); !errors.As(err, &exhausted) || exhausted.Code != executionenv.CodeResourceExhausted {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
	if err := store.reserveProfileSlot(t.Context(), "go", "extra", 1001); err != nil {
		t.Fatalf("quota increase from 1000 to 1001: %v", err)
	}
	if len(profileSlots(t, kube)) != 1001 {
		t.Fatal("increased quota did not preserve prior reservations")
	}
}

func TestConcurrentProfileReservationsEnforceHardLimit(t *testing.T) {
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	ledger := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns", ResourceVersion: "1"}, Data: map[string]string{profileAllocationKey("go"): "[]"}}
	kubes := []*kubefake.Clientset{kubefake.NewSimpleClientset(ledger), kubefake.NewSimpleClientset(ledger)}
	var mu sync.Mutex
	current := ledger.DeepCopy()
	barrier := make(chan struct{})
	var reads atomic.Int32
	for _, kube := range kubes {
		kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			mu.Lock()
			out := current.DeepCopy()
			mu.Unlock()
			if reads.Add(1) == 2 {
				close(barrier)
			}
			if reads.Load() <= 2 {
				<-barrier
			}
			return true, out, nil
		})
		kube.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
			candidate := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
			mu.Lock()
			defer mu.Unlock()
			if candidate.ResourceVersion != current.ResourceVersion {
				return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, candidate.Name, errors.New("resource version changed"))
			}
			rv, _ := strconv.Atoi(current.ResourceVersion)
			current = candidate.DeepCopy()
			current.ResourceVersion = strconv.Itoa(rv + 1)
			return true, current.DeepCopy(), nil
		})
	}
	profiles := testProfiles()
	profile := profiles.byName["go"]
	profiles.capacityLimit["go"] = 1
	profiles.revisions["go"][profiles.defaultRevision["go"]] = profile
	newer := profile
	profiles.revisions["go"]["v1-other-revision"] = newer
	profiles.eligibility["go"]["v1-other-revision"] = TemplatePolicy{}
	stores := []*Store{
		NewStore(dynamicClient, "ns", profiles).WithKubeClient(kubes[0]),
		NewStore(dynamicClient, "ns", profiles).WithKubeClient(kubes[1]),
	}
	results := make(chan error, 2)
	owner := executionenv.Owner{Issuer: "issuer", Subject: "subject"}
	for i := range stores {
		go func(i int) {
			revision := profiles.defaultRevision["go"]
			if i == 1 {
				revision = "v1-other-revision"
			}
			_, err := stores[i].EnsurePendingOwnedRevision(
				context.Background(),
				"client",
				ownerHash(owner),
				owner,
				"binding-"+strconv.Itoa(i),
				"go",
				revision,
				"fp-"+strconv.Itoa(i),
				"op-"+strconv.Itoa(i),
				nil,
			)
			results <- err
		}(i)
	}
	admitted, exhausted := 0, 0
	for range 2 {
		err := <-results
		var controlled *executionenv.Error
		if err == nil {
			admitted++
		} else if errors.As(err, &controlled) && controlled.Code == executionenv.CodeResourceExhausted {
			exhausted++
		} else {
			t.Fatalf("unexpected result: %v", err)
		}
	}
	if admitted != 1 || exhausted != 1 {
		t.Fatalf("admitted=%d exhausted=%d", admitted, exhausted)
	}
	var slots []string
	if err := executionenv.DecodeStrict([]byte(current.Data[profileAllocationKey("go")]), &slots); err != nil || len(slots) != 1 {
		t.Fatalf("cross-revision capacity ledger leaked: %v, %v", slots, err)
	}
	all, err := dynamicClient.Resource(ExecutionEnvironmentGVR).Namespace("ns").List(t.Context(), metav1.ListOptions{})
	if err != nil || len(all.Items) != 1 || slots[0] != all.Items[0].GetName() {
		t.Fatalf("cross-revision ledger disagrees with CR: %v, %v", slots, err)
	}
}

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
	ref := executionenv.EnvironmentRef{ID: "env", Revision: "rev"}
	results := make(chan error, 2)
	go func() {
		_, err := first.AcquireRun(context.Background(), ref, "client", "owner", "binding", "run", "acquire", executionenv.MinRunTTL)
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
