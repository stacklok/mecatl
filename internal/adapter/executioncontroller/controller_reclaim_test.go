package executioncontroller

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/internal/executionenv"
)

func retentionProfiles(policy WorkspaceRetention) *Profiles {
	p := testProfiles()
	p.retention = map[string]map[string]WorkspaceRetention{
		"go": {p.defaultRevision["go"]: policy},
	}
	return p
}

func absentRetentionProfiles(t *testing.T) *Profiles {
	t.Helper()
	p := testProfiles()
	revision := p.defaultRevision["go"]
	entries := map[string]TemplateRevision{revision: {Execution: p.byName["go"].Spec}}
	loaded, _ := templateFixture(t, entries, revision)
	p.retention = loaded.retention
	return p
}

func retiredEnvironment() *unstructured.Unstructured {
	env := lifecycleAdminEnvironment(3, []any{})
	_ = unstructured.SetNestedMap(
		env.Object,
		terminationProof(adminRequestFixture(), terminalExecutor()),
		"status",
		"terminationProof",
	)
	setConditionObject(env, "ExecutorTerminated", true, "TerminalPodProof", "proved")
	setConditionObject(env, "Retired", true, "WorkspaceRetained", "retained")
	setConditionObject(env, "Ready", false, "Retained", "retained")
	return env
}

func slotLedger() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"},
		Data:       map[string]string{profileAllocationKey("go"): `["env"]`},
	}
}

func getEnv(
	t *testing.T,
	d *dynamicfake.FakeDynamicClient,
) (*unstructured.Unstructured, error) {
	t.Helper()
	res := d.Resource(ExecutionEnvironmentGVR).Namespace("ns")
	return res.Get(t.Context(), "env", metav1.GetOptions{})
}

func reconcileUntilGone(
	t *testing.T,
	d *dynamicfake.FakeDynamicClient,
	next func() *Reconciler,
	rounds int,
) []string {
	t.Helper()
	var phases []string
	for range rounds {
		if err := next().Reconcile(t.Context(), "env"); err != nil {
			t.Fatal(err)
		}
		cur, err := getEnv(t, d)
		if apierrors.IsNotFound(err) {
			return phases
		}
		if err != nil {
			t.Fatal(err)
		}
		phases = append(phases, textNested(cur.Object, "status", "lifecycleOperation", "phase"))
	}
	t.Fatalf("environment survived %d reconciles: phases=%v", rounds, phases)
	return nil
}

func requireReclaimed(t *testing.T, d *dynamicfake.FakeDynamicClient, k *kubefake.Clientset) {
	t.Helper()
	if _, err := getEnv(t, d); !apierrors.IsNotFound(err) {
		t.Fatalf("custom resource survived: %v", err)
	}
	pvcs, _ := k.CoreV1().PersistentVolumeClaims("ns").List(t.Context(), metav1.ListOptions{})
	secrets, _ := k.CoreV1().Secrets("ns").List(t.Context(), metav1.ListOptions{})
	slots := profileSlots(t, k)
	if len(pvcs.Items) != 0 || len(secrets.Items) != 0 || len(slots) != 0 {
		t.Fatalf("pvcs=%d secrets=%d slots=%v", len(pvcs.Items), len(secrets.Items), slots)
	}
}

func TestAdministratorRetiredDeleteRevisionIsReclaimed(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		requireAdministratorRetiredReclaimed(t, retentionProfiles(WorkspaceDelete))
	})
	t.Run("absent", func(t *testing.T) {
		requireAdministratorRetiredReclaimed(t, absentRetentionProfiles(t))
	})
}

func requireAdministratorRetiredReclaimed(t *testing.T, profiles *Profiles) {
	t.Helper()
	env := lifecycleAdminEnvironment(3, []any{})
	pod, pvc := terminalExecutor(), retainedPVC()
	pod.Name, pvc.Name = resourceName("executor", "env"), resourceName("workspace", "env")
	pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = pvc.Name
	_ = unstructured.SetNestedField(env.Object, pod.Name, "status", "pod", "name")
	_ = unstructured.SetNestedField(env.Object, pvc.Name, "status", "pvc", "name")
	pin := serverCertificateStatus("pod-uid")
	_ = unstructured.SetNestedMap(env.Object, pin, "status", serverCertificateField)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      text(pin, "secretName"),
		Namespace: "ns",
		Labels: map[string]string{
			"execution.mecatl.dev/environment":    "env",
			"execution.mecatl.dev/allocation-uid": "env-uid",
			executorTLSLabel:                      "true",
		},
	}}
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset(pod, pvc, secret, slotLedger())
	k.PrependReactor("delete", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		obj, err := k.Tracker().Get(
			corev1.SchemeGroupVersion.WithResource("pods"),
			"ns",
			a.(ktesting.DeleteAction).GetName(),
		)
		if err != nil {
			return true, nil, err
		}
		return len(obj.(*corev1.Pod).Finalizers) != 0, nil, nil
	})
	store := NewStore(d, "ns", profiles).WithKubeClient(k)
	if err := store.RetireExact(t.Context(), adminRequestFixture()); err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(d, k, "ns", profiles)
	t.Cleanup(r.queue.ShutDown)
	phases := reconcileUntilGone(t, d, func() *Reconciler { return r }, 12)
	if !contains(phases, "DeletingPVC") || !contains(phases, "ReleasingSlot") {
		t.Fatalf("retained deletion phases not reached: %v", phases)
	}
	requireReclaimed(t, d, k)
}

func TestRetiredEnvironmentReclaimSkips(t *testing.T) {
	setStatus := func(value any, path ...string) func(*unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, value, append([]string{"status"}, path...)...)
		}
	}
	reference := map[string]any{
		"bindingID":      "binding",
		"state":          string(executionenv.ReferencePublished),
		operationIDField: "bind",
		"createdAt":      time.Now().UTC().Format(time.RFC3339Nano),
	}
	revoked := retentionProfiles(WorkspaceDelete)
	revoked.eligibility["go"][revoked.defaultRevision["go"]] = TemplatePolicy{Revoked: true}
	missing := retentionProfiles(WorkspaceDelete)
	delete(missing.revisions, "go")
	deleting := retentionProfiles(WorkspaceDelete)
	cases := map[string]struct {
		profiles *Profiles
		mutate   func(*unstructured.Unstructured)
	}{
		"retain":     {retentionProfiles(WorkspaceRetain), nil},
		"referenced": {deleting, setStatus([]any{reference}, "references")},
		"absent referenced": {
			absentRetentionProfiles(t),
			setStatus([]any{reference}, "references"),
		},
		"invalid refs": {deleting, func(o *unstructured.Unstructured) {
			unstructured.RemoveNestedField(o.Object, "status", "references")
		}},
		"active claim": {deleting, setStatus("claim", "activeRun", "claimID")},
		"not terminated": {deleting, func(o *unstructured.Unstructured) {
			setConditionObject(o, "ExecutorTerminated", false, "Pending", "pending")
		}},
		"fenced":           {deleting, setStatus(fenceUnknown, "fenceState")},
		"no uid":           {deleting, func(o *unstructured.Unstructured) { o.SetUID("") }},
		"no pvc uid":       {deleting, setStatus("", "pvc", "uid")},
		"revoked":          {revoked, nil},
		"missing revision": {missing, nil},
		"old schema": {deleting, func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, int64(2), "spec", "schemaVersion")
			_ = unstructured.SetNestedField(o.Object, int64(2), "status", "schemaVersion")
		}},
		"being deleted": {deleting, func(o *unstructured.Unstructured) {
			now := metav1.Now()
			o.SetDeletionTimestamp(&now)
		}},
		"lifecycle in progress": {deleting, setStatus(map[string]any{
			"id":             "admin-replace",
			"type":           "ReplaceExecutor",
			"phase":          "Quiescing",
			"expectedEpoch":  int64(4),
			"expectedPodUID": "pod-uid",
			"expectedPVCUID": "pvc-uid",
			"createdAt":      time.Now().UTC().Format(time.RFC3339Nano),
		}, "lifecycleOperation")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := retiredEnvironment()
			if tc.mutate != nil {
				tc.mutate(env)
			}
			d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
			k := kubefake.NewSimpleClientset(retainedPVC(), slotLedger())
			r := NewReconciler(d, k, "ns", tc.profiles)
			t.Cleanup(r.queue.ShutDown)
			for range 2 {
				_ = r.Reconcile(t.Context(), "env")
			}
			got, err := getEnv(t, d)
			if err != nil {
				t.Fatal(err)
			}
			kind := textNested(got.Object, "status", "lifecycleOperation", "type")
			if kind == deleteRetiredEnvironment {
				t.Fatalf("deletion admitted: %v", got.Object["status"])
			}
			for _, a := range k.Actions() {
				if a.GetVerb() == "delete" && a.GetResource().Resource == "persistentvolumeclaims" {
					t.Fatal("workspace PVC deleted")
				}
			}
			if len(profileSlots(t, k)) != 1 {
				t.Fatal("capacity slot released")
			}
		})
	}
}

func TestReclaimRechecksStoredEnvironment(t *testing.T) {
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	operation := func(id, kind, pvcUID string) func(*unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) {
			if id == "" {
				id = reconcilerOperationID(o, deleteRetiredEnvironment)
			}
			op := map[string]any{
				"id":             id,
				"type":           kind,
				"phase":          "DeletingPVC",
				"expectedPVCUID": pvcUID,
				"createdAt":      createdAt,
			}
			_ = unstructured.SetNestedMap(o.Object, op, "status", "lifecycleOperation")
		}
	}
	newPVC := func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, "other-pvc", "status", "pvc", "uid")
	}
	conflict, schema := executionenv.CodeConflict, executionenv.CodeNotReady
	cases := map[string]struct {
		mutate func(*unstructured.Unstructured)
		code   executionenv.ErrorCode
	}{
		"referenced": {addPublishedReference, ""},
		"new pvc":    {newPVC, conflict},
		"fenced": {func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, fenceUnknown, "status", "fenceState")
		}, ""},
		"claimed": {func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, "claim", "status", "activeRun", "claimID")
		}, ""},
		"being deleted": {func(o *unstructured.Unstructured) {
			now := metav1.Now()
			o.SetDeletionTimestamp(&now)
		}, ""},
		"old schema": {func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, int64(2), "status", "schemaVersion")
		}, schema},
		"recreated": {func(o *unstructured.Unstructured) { o.SetUID("other-uid") }, conflict},
		"admin deletion": {
			operation("admin-operation", deleteRetiredEnvironment, "pvc-uid"),
			conflict,
		},
		"converged": {operation("", deleteRetiredEnvironment, "pvc-uid"), ""},
		"own id other type": {
			operation("", "ReplaceExecutor", "pvc-uid"),
			conflict,
		},
		"own id other pvc": {
			operation("", deleteRetiredEnvironment, "other-pvc"),
			conflict,
		},
		"own id new pvc": {func(o *unstructured.Unstructured) {
			operation("", deleteRetiredEnvironment, "pvc-uid")(o)
			newPVC(o)
		}, conflict},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			observed := retiredEnvironment()
			stored := observed.DeepCopy()
			tc.mutate(stored)
			want := stored.Object["status"].(map[string]any)["lifecycleOperation"]
			d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), stored)
			k := kubefake.NewSimpleClientset()
			r := NewReconciler(d, k, "ns", retentionProfiles(WorkspaceDelete))
			t.Cleanup(r.queue.ShutDown)
			err := r.reclaimRetiredWorkspace(t.Context(), observed)
			if tc.code == "" && err != nil {
				t.Fatalf("err=%v, want nil", err)
			}
			if tc.code != "" {
				requireAdmissionCode(t, name, err, tc.code)
			}
			got, err := getEnv(t, d)
			if err != nil {
				t.Fatal(err)
			}
			op := got.Object["status"].(map[string]any)["lifecycleOperation"]
			if !reflect.DeepEqual(op, want) {
				t.Fatalf("lifecycle operation=%v", op)
			}
		})
	}
}

func TestPeerReconcilersConvergeOnOneReclaim(t *testing.T) {
	env := retiredEnvironment()
	env.SetResourceVersion("1")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	admissions := 0
	versionedUpdate := func(a ktesting.Action) (bool, runtime.Object, error) {
		obj, err := d.Tracker().Get(ExecutionEnvironmentGVR, "ns", "env")
		if err != nil {
			return true, nil, err
		}
		cur := obj.(*unstructured.Unstructured)
		next := a.(ktesting.UpdateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		if next.GetResourceVersion() != cur.GetResourceVersion() {
			return true, nil, apierrors.NewConflict(
				ExecutionEnvironmentGVR.GroupResource(),
				"env",
				errors.New("stale update"),
			)
		}
		if !hasLifecycleOperation(cur) && hasLifecycleOperation(next) {
			admissions++
		}
		version, _ := strconv.Atoi(cur.GetResourceVersion())
		next.SetResourceVersion(strconv.Itoa(version + 1))
		return true, next, d.Tracker().Update(ExecutionEnvironmentGVR, next, "ns")
	}
	peerClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	peerClient.PrependReactor("*", "*", ktesting.ObjectReaction(d.Tracker()))
	peerClient.PrependReactor("update", "executionenvironments", versionedUpdate)
	k := kubefake.NewSimpleClientset(retainedPVC(), slotLedger())
	peerDiag, diag := &recordedDiagnostics{}, &recordedDiagnostics{}
	peer := NewReconciler(peerClient, k, "ns", retentionProfiles(WorkspaceDelete)).
		WithDiagnostics(peerDiag)
	r := NewReconciler(d, k, "ns", retentionProfiles(WorkspaceDelete)).WithDiagnostics(diag)
	t.Cleanup(peer.queue.ShutDown)
	t.Cleanup(r.queue.ShutDown)
	interleaved := false
	interleave := func(a ktesting.Action) (bool, runtime.Object, error) {
		if !interleaved && a.GetSubresource() == "status" {
			interleaved = true
			if err := peer.Reconcile(t.Context(), "env"); err != nil {
				t.Fatal(err)
			}
		}
		return versionedUpdate(a)
	}
	d.PrependReactor("update", "executionenvironments", interleave)
	if err := r.Reconcile(t.Context(), "env"); err != nil {
		t.Fatal(err)
	}
	got, err := getEnv(t, d)
	if err != nil {
		t.Fatal(err)
	}
	want := reconcilerOperationID(env, deleteRetiredEnvironment)
	if !interleaved || admissions != 1 ||
		textNested(got.Object, "status", "lifecycleOperation", "id") != want {
		t.Fatalf("interleaved=%v admissions=%d", interleaved, admissions)
	}
	turn := 0
	reconcileUntilGone(t, d, func() *Reconciler {
		turn++
		return []*Reconciler{peer, r}[turn%2]
	}, 8)
	if admissions != 1 {
		t.Fatalf("admissions=%d", admissions)
	}
	requireReclaimed(t, d, k)
	if peerLogs, logs := admittedLogs(peerDiag), admittedLogs(diag); peerLogs != 1 || logs != 0 {
		t.Fatalf("admission logs: peer=%d r=%d", peerLogs, logs)
	}
}

func admittedLogs(d *recordedDiagnostics) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, record := range d.records {
		if strings.HasPrefix(record, "retired workspace deletion admitted") {
			n++
		}
	}
	return n
}

func TestReclaimResumesAfterRestart(t *testing.T) {
	stages := []string{
		"admitted",
		"pvc deleted",
		"releasing slot",
		"slot released",
		"finalizer removed",
	}
	for stage, name := range stages {
		t.Run(name, func(t *testing.T) {
			d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), retiredEnvironment())
			k := kubefake.NewSimpleClientset(retainedPVC(), slotLedger())
			fresh := func() *Reconciler {
				r := NewReconciler(d, k, "ns", retentionProfiles(WorkspaceDelete))
				t.Cleanup(r.queue.ShutDown)
				return r
			}
			if err := fresh().Reconcile(t.Context(), "env"); err != nil {
				t.Fatal(err)
			}
			env, err := getEnv(t, d)
			if err != nil {
				t.Fatal(err)
			}
			id := textNested(env.Object, "status", "lifecycleOperation", "id")
			if id != reconcilerOperationID(env, deleteRetiredEnvironment) {
				t.Fatalf("operation id=%q", id)
			}
			pvcs := k.CoreV1().PersistentVolumeClaims("ns")
			if stage >= 1 {
				err := pvcs.Delete(t.Context(), "workspace", metav1.DeleteOptions{})
				if err != nil {
					t.Fatal(err)
				}
			}
			if stage >= 2 {
				phase := []string{"status", "lifecycleOperation", "phase"}
				_ = unstructured.SetNestedField(env.Object, "ReleasingSlot", phase...)
			}
			if stage >= 3 {
				if err := releaseProfileSlot(t.Context(), k, "ns", "go", "env"); err != nil {
					t.Fatal(err)
				}
			}
			if stage >= 4 {
				env.SetFinalizers(nil)
			}
			if err := d.Tracker().Update(ExecutionEnvironmentGVR, env, "ns"); err != nil {
				t.Fatal(err)
			}
			reconcileUntilGone(t, d, fresh, 6)
			requireReclaimed(t, d, k)
		})
	}
}

func TestRetiredReclaimInputsEnqueue(t *testing.T) {
	retiring := retiredEnvironment()
	_ = unstructured.SetNestedMap(retiring.Object, map[string]any{
		"id": "retire", "type": "RetireEnvironment", "phase": "WaitingForPodDeletion",
	}, "status", "lifecycleOperation")
	referenced := retiredEnvironment()
	refs := []any{map[string]any{"bindingID": "b"}}
	_ = unstructured.SetNestedSlice(referenced.Object, refs, "status", "references")
	for name, old := range map[string]*unstructured.Unstructured{
		"retirement finished": retiring,
		"last reference gone": referenced,
	} {
		t.Run(name, func(t *testing.T) {
			r := NewReconciler(
				dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
				kubefake.NewSimpleClientset(),
				"ns",
				testProfiles(),
			)
			t.Cleanup(r.queue.ShutDown)
			r.enqueueUpdate(old, retiredEnvironment())
			if r.queue.Len() != 1 {
				t.Fatalf("queue length=%d", r.queue.Len())
			}
		})
	}
}

func TestReconcilerOperationIDFitsSchema(t *testing.T) {
	env := retiredEnvironment()
	env.SetUID("0f8fad5b-d9cb-469f-a165-70867728950e")
	retire := reconcilerOperationID(env, "RetireEnvironment")
	remove := reconcilerOperationID(env, deleteRetiredEnvironment)
	if retire == remove || !validOperationID(retire) || !validOperationID(remove) {
		t.Fatalf("retire=%q delete=%q", retire, remove)
	}
	other := env.DeepCopy()
	other.SetUID("other")
	if reconcilerOperationID(other, deleteRetiredEnvironment) == remove {
		t.Fatal("operation id ignores incarnation")
	}
}
