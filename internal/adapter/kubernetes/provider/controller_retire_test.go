package provider

import (
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

type retireFixture struct {
	dynamic  *dynamicfake.FakeDynamicClient
	kube     *kubefake.Clientset
	store    *Store
	profiles *Profiles
	diag     *recordedDiagnostics
	podReady atomic.Bool
	ref      kubernetes.EnvironmentRef
	owner    string
}

// newRetireFixture creates an environment through the store with a
// pending-create reference and reconciles it until its executor is ready.
func newRetireFixture(t *testing.T, profiles *Profiles, ready bool) *retireFixture {
	t.Helper()
	kinds := map[schema.GroupVersionResource]string{
		ExecutionEnvironmentGVR: "ExecutionEnvironmentList",
	}
	f := &retireFixture{
		dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds),
		kube: kubefake.NewSimpleClientset(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: profileAllocationConfigMap("go"), Namespace: "ns"},
			Data:       map[string]string{profileAllocationKey("go"): "[]"},
		}),
		profiles: profiles,
		diag:     &recordedDiagnostics{},
	}
	f.podReady.Store(ready)
	assignUID := func(a ktesting.Action) (bool, runtime.Object, error) {
		a.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).SetUID("env-uid")
		return false, nil, nil
	}
	f.dynamic.PrependReactor("create", "executionenvironments", assignUID)
	f.kube.PrependReactor("create", "*", f.assignRuntimeIdentity)
	f.kube.PrependReactor("delete", "pods", f.terminateWhileFinalized)
	f.store = NewStore(f.dynamic, "ns", profiles).WithKubeClient(f.kube)
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	f.owner = ownerHash(owner)
	alloc, err := f.store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		f.owner,
		owner,
		"binding",
		"go",
		profiles.defaultRevision["go"],
		"fp",
		"create",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	f.ref = alloc.Environment
	f.reconcile(t)
	if ready != conditionTrue(f.env(t), "Ready") {
		t.Fatalf("ready=%v status=%v", ready, f.env(t).Object["status"])
	}
	return f
}

func (f *retireFixture) assignRuntimeIdentity(a ktesting.Action) (bool, runtime.Object, error) {
	switch obj := a.(ktesting.CreateAction).GetObject().(type) {
	case *corev1.PersistentVolumeClaim:
		obj.UID = "pvc-uid"
	case *corev1.Pod:
		obj.UID = "pod-uid"
		if f.podReady.Load() {
			obj.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			}
		}
	case *corev1.Secret:
		obj.UID = types.UID("secret-" + obj.Name)
	}
	return false, nil, nil
}

func (f *retireFixture) terminateWhileFinalized(a ktesting.Action) (bool, runtime.Object, error) {
	pods := corev1.SchemeGroupVersion.WithResource("pods")
	obj, err := f.kube.Tracker().Get(pods, "ns", a.(ktesting.DeleteAction).GetName())
	if err != nil || len(obj.(*corev1.Pod).Finalizers) == 0 {
		return false, nil, nil
	}
	pod := obj.(*corev1.Pod).DeepCopy()
	terminated := &corev1.ContainerStateTerminated{ExitCode: 143}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: "executor", State: corev1.ContainerState{Terminated: terminated}},
		},
	}
	return true, nil, f.kube.Tracker().Update(pods, pod, "ns")
}

func (f *retireFixture) reconciler(t *testing.T) *Reconciler {
	t.Helper()
	r := NewReconciler(f.dynamic, f.kube, "ns", f.profiles).WithDiagnostics(f.diag)
	t.Cleanup(r.queue.ShutDown)
	return r
}

func (f *retireFixture) reconcile(t *testing.T) {
	t.Helper()
	if err := f.reconciler(t).Reconcile(t.Context(), f.ref.ID); err != nil {
		t.Fatal(err)
	}
}

func (f *retireFixture) env(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	got, err := f.dynamic.Resource(ExecutionEnvironmentGVR).Namespace("ns").
		Get(t.Context(), f.ref.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *retireFixture) do(t *testing.T, steps ...string) {
	t.Helper()
	ctx, s, ref := t.Context(), f.store, f.ref
	for _, step := range steps {
		var err error
		switch step {
		case "commit":
			err = s.CommitReference(ctx, ref, "client", f.owner, "binding", "create")
		case "abort":
			err = s.AbortReference(ctx, ref, "client", f.owner, "binding", "create")
		case "prepare":
			err = s.PrepareReferenceDelete(ctx, ref, "client", f.owner, "binding", "delete")
		case "confirm":
			err = s.ConfirmReferenceDelete(ctx, ref, "client", f.owner, "binding", "delete")
		case "cancel":
			err = s.CancelReferenceDelete(ctx, ref, "client", f.owner, "binding", "delete")
		case "release":
			err = s.ReleaseReference(ctx, ref, "client", f.owner, "binding")
		case "fork":
			_, err = s.ReserveSuccessor(ctx, ref, "client", f.owner, "binding", "fork", "fork")
		default:
			t.Fatalf("unknown step %q", step)
		}
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
}

// reconcileUntilDeleted restarts the reconciler every round.
func (f *retireFixture) reconcileUntilDeleted(t *testing.T) []string {
	t.Helper()
	var kinds []string
	for range 16 {
		f.reconcile(t)
		got, err := f.dynamic.Resource(ExecutionEnvironmentGVR).Namespace("ns").
			Get(t.Context(), f.ref.ID, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return kinds
		}
		if err != nil {
			t.Fatal(err)
		}
		op := textNested(got.Object, "status", "lifecycleOperation", "type") + "/" +
			textNested(got.Object, "status", "lifecycleOperation", "phase")
		if len(kinds) == 0 || kinds[len(kinds)-1] != op {
			kinds = append(kinds, op)
		}
	}
	t.Fatalf("environment survived: %v", kinds)
	return nil
}

func (f *retireFixture) requireUntouched(t *testing.T) {
	t.Helper()
	for range 3 {
		f.reconcile(t)
	}
	got := f.env(t)
	if hasLifecycleOperation(got) || !conditionTrue(got, "Ready") ||
		conditionPresent(got, reclaimBlocked) {
		t.Fatalf("environment changed: %v", got.Object["status"])
	}
	if _, err := f.kube.CoreV1().Pods("ns").
		Get(t.Context(), resourceName("executor", f.ref.ID), metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(profileSlots(t, f.kube)) != 1 {
		t.Fatal("capacity slot released")
	}
}

func TestLastReferenceRemovalRetiresAndDeletesWorkspace(t *testing.T) {
	policies := map[string]func(*testing.T) *Profiles{
		"declared": func(*testing.T) *Profiles { return retentionProfiles(WorkspaceDelete) },
		"absent":   absentRetentionProfiles,
	}
	for name, steps := range map[string][]string{
		"session deleted": {"commit", "prepare", "confirm"},
		"create aborted":  {"abort"},
		"released":        {"commit", "release"},
	} {
		for policy, profiles := range policies {
			t.Run(policy+"/"+name, func(t *testing.T) {
				f := newRetireFixture(t, profiles(t), true)
				f.do(t, steps...)
				f.requireRetiredAndDeleted(t)
				admissions := 0
				for _, record := range f.diag.records {
					if strings.HasPrefix(record, "unreferenced environment retirement admitted") {
						admissions++
					}
				}
				if admissions != 1 {
					t.Fatalf("admission records=%v", f.diag.records)
				}
			})
		}
	}
}

func (f *retireFixture) requireRetiredAndDeleted(t *testing.T) {
	t.Helper()
	ops := f.reconcileUntilDeleted(t)
	want := []string{
		"RetireEnvironment/Quiescing",
		"RetireEnvironment/WaitingForTermination",
		"RetireEnvironment/RemovingPodFinalizer",
		"RetireEnvironment/WaitingForPodDeletion",
		"/",
		deleteRetiredEnvironment + "/DeletingPVC",
		deleteRetiredEnvironment + "/ReleasingSlot",
	}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("phases=%v", ops)
	}
	pods, _ := f.kube.CoreV1().Pods("ns").List(t.Context(), metav1.ListOptions{})
	pvcs, _ := f.kube.CoreV1().PersistentVolumeClaims("ns").
		List(t.Context(), metav1.ListOptions{})
	secrets, _ := f.kube.CoreV1().Secrets("ns").List(t.Context(), metav1.ListOptions{})
	slots := profileSlots(t, f.kube)
	if len(pods.Items)+len(pvcs.Items)+len(secrets.Items)+len(slots) != 0 {
		t.Fatalf(
			"pods=%v pvcs=%v secrets=%v slots=%v",
			pods.Items,
			pvcs.Items,
			secrets.Items,
			slots,
		)
	}
}

func TestRecoveredEnvironmentIsRetiredAndDeleted(t *testing.T) {
	f := newRetireFixture(t, retentionProfiles(WorkspaceDelete), true)
	ctx := t.Context()
	if err := f.reconciler(t).setFenceUnknown(ctx, f.env(t), "outcome unknown"); err != nil {
		t.Fatal(err)
	}
	f.do(t, "abort")
	err := f.kube.CoreV1().Pods("ns").
		Delete(ctx, resourceName("executor", f.ref.ID), metav1.DeleteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	env := f.env(t)
	if hasLifecycleOperation(env) || conditionReason(env, reclaimBlocked) != "ExecutorFenced" {
		t.Fatalf("status=%v", env.Object["status"])
	}
	epoch, _ := epochValue(env)
	q := adminLifecycleRequest{
		Environment:    f.ref,
		OwnerHash:      f.owner,
		Client:         "client",
		ExpectedEpoch:  epoch,
		ExpectedPodUID: textNested(env.Object, "status", "pod", "uid"),
		ExpectedPVCUID: textNested(env.Object, "status", "pvc", "uid"),
		OperationID:    "recover",
	}
	if err := f.store.RecoverEnvironment(ctx, q); err != nil {
		t.Fatal(err)
	}
	f.requireRetiredAndDeleted(t)
}

func TestReferencedEnvironmentIsNotRetired(t *testing.T) {
	deleting := retentionProfiles(WorkspaceDelete)
	cases := map[string]struct {
		profiles *Profiles
		steps    []string
	}{
		"pending create":   {deleting, nil},
		"published":        {deleting, []string{"commit"}},
		"pending delete":   {deleting, []string{"commit", "prepare"}},
		"cancelled delete": {deleting, []string{"commit", "prepare", "cancel"}},
		"remaining fork":   {deleting, []string{"commit", "fork", "prepare", "confirm"}},
		"retain revision":  {retentionProfiles(WorkspaceRetain), []string{"abort"}},
		"absent published": {absentRetentionProfiles(t), []string{"commit"}},
		"retain released":  {retentionProfiles(WorkspaceRetain), []string{"commit", "release"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRetireFixture(t, tc.profiles, true)
			f.do(t, tc.steps...)
			f.requireUntouched(t)
		})
	}
}

func TestNeverReadyEnvironmentIsBlockedUntilReady(t *testing.T) {
	f := newRetireFixture(t, retentionProfiles(WorkspaceDelete), false)
	f.do(t, "abort")
	f.reconcile(t)
	got := f.env(t)
	if hasLifecycleOperation(got) || conditionReason(got, reclaimBlocked) != "ExecutorNotReady" {
		t.Fatalf("status=%v", got.Object["status"])
	}
	pods := f.kube.CoreV1().Pods("ns")
	pod, err := pods.Get(t.Context(), resourceName("executor", f.ref.ID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}
	pod.Status.Conditions = []corev1.PodCondition{ready}
	if _, err := pods.UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	got = f.env(t)
	if conditionPresent(got, reclaimBlocked) ||
		textNested(got.Object, "status", "lifecycleOperation", "type") != "RetireEnvironment" {
		t.Fatalf("status=%v", got.Object["status"])
	}
	f.reconcileUntilDeleted(t)
}

func conditionReason(o *unstructured.Unstructured, name string) string {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if ok && text(m, "type") == name && text(m, "status") == "True" {
			return text(m, "reason")
		}
	}
	return ""
}

func unreferencedReconciler(
	t *testing.T,
	profiles *Profiles,
	env *unstructured.Unstructured,
) (*Reconciler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	r := NewReconciler(d, kubefake.NewSimpleClientset(), "ns", profiles)
	t.Cleanup(r.queue.ShutDown)
	return r, d
}

func TestUnreferencedRetirementBlockers(t *testing.T) {
	now := time.Now().UTC()
	revoked := retentionProfiles(WorkspaceDelete)
	revoked.eligibility["go"][revoked.defaultRevision["go"]] = TemplatePolicy{Revoked: true}
	missing := retentionProfiles(WorkspaceDelete)
	delete(missing.revisions, "go")
	missing.retention = nil
	deleting := retentionProfiles(WorkspaceDelete)
	fenced := func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, fenceUnknown, "status", "fenceState")
	}
	retiring := func(o *unstructured.Unstructured) {
		op := map[string]any{"id": "op", "type": "RetireEnvironment", "phase": "Quiescing"}
		_ = unstructured.SetNestedMap(o.Object, op, "status", "lifecycleOperation")
	}
	fencedOperation := func(o *unstructured.Unstructured) {
		retiring(o)
		fenced(o)
	}
	noIdentity := func(o *unstructured.Unstructured) {
		notReady(o)
		for _, field := range []string{"epoch", "pod", "pvc"} {
			unstructured.RemoveNestedField(o.Object, "status", field)
		}
	}
	proof := func(epoch int64, pod, pvc string) func(*unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) {
			notReady(o)
			p := map[string]any{"epoch": epoch, "podUID": pod, "pvcUID": pvc}
			_ = unstructured.SetNestedMap(o.Object, p, "status", "terminationProof")
		}
	}
	cases := map[string]struct {
		profiles *Profiles
		mutate   func(*unstructured.Unstructured)
		blocker  string
	}{
		"revoked":          {revoked, nil, "TemplateRevoked"},
		"revoked retired":  {revoked, retire, "TemplateRevoked"},
		"fenced":           {deleting, fenced, "ExecutorFenced"},
		"operation":        {deleting, retiring, ""},
		"fenced operation": {deleting, fencedOperation, "ExecutorFenced"},
		"never ready":      {deleting, notReady, "ExecutorNotReady"},
		"no identity":      {deleting, noIdentity, "ExecutorNotReady"},
		"earlier proof":    {deleting, proof(3, "pod-uid", "pvc-uid"), "ExecutorNotReady"},
		"other pod proof":  {deleting, proof(4, "old-pod", "pvc-uid"), "ExecutorNotReady"},
		"other pvc proof":  {deleting, proof(4, "pod-uid", "old-pvc"), "ExecutorNotReady"},
		"missing revision": {missing, nil, ""},
		"active claim": {deleting, func(o *unstructured.Unstructured) {
			setLifecycleRunClaim(o, now.Add(time.Minute), 4, 1)
		}, ""},
		"unusable claim": {deleting, func(o *unstructured.Unstructured) {
			setLifecycleRunClaim(o, now.Add(-time.Minute), 4, 2)
		}, "RunClaimUnusable"},
		"being deleted": {deleting, func(o *unstructured.Unstructured) {
			deleted := metav1.Now()
			o.SetDeletionTimestamp(&deleted)
		}, ""},
		"old schema": {deleting, func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, int64(2), "status", "schemaVersion")
		}, ""},
		"retiring request": {deleting, func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, "Retiring", "spec", "desired")
		}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := lifecycleAdminEnvironment(3, []any{})
			if tc.mutate != nil {
				tc.mutate(env)
			}
			r, d := unreferencedReconciler(t, tc.profiles, env)
			r.now = func() time.Time { return now }
			for range 2 {
				if err := r.reconcileUnreferenced(t.Context(), env); err != nil {
					t.Fatal(err)
				}
			}
			got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").
				Get(t.Context(), "env", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if hasLifecycleOperation(got) != hasLifecycleOperation(env) ||
				conditionReason(got, reclaimBlocked) != tc.blocker {
				t.Fatalf("status=%v", got.Object["status"])
			}
		})
	}
}

func retire(o *unstructured.Unstructured) {
	setConditionObject(o, "ExecutorTerminated", true, "TerminalPodProof", "proved")
	setConditionObject(o, "Retired", true, "WorkspaceRetained", "retained")
	notReady(o)
}

func notReady(o *unstructured.Unstructured) {
	setConditionObject(o, "Ready", false, "Reconciled", "waiting")
}

func TestReclaimBlockedFollowsFenceRecovery(t *testing.T) {
	env := lifecycleAdminEnvironment(3, []any{})
	_ = unstructured.SetNestedField(env.Object, fenceUnknown, "status", "fenceState")
	setConditionObject(env, "Ready", false, fenceUnknown, "a command's outcome is unknown")
	profiles := retentionProfiles(WorkspaceDelete)
	r, d := unreferencedReconciler(t, profiles, env)
	store := NewStore(d, "ns", profiles).
		WithKubeClient(kubefake.NewSimpleClientset(terminalExecutor(), retainedPVC()))
	q := adminRequestFixture()
	for _, step := range []struct {
		admin     func() error
		blocker   string
		operation string
	}{
		{nil, "ExecutorFenced", ""},
		{
			func() error { return store.RecoverEnvironment(t.Context(), q) },
			"",
			reconcilerOperationID(env, "RetireEnvironment"),
		},
	} {
		if step.admin != nil {
			if err := step.admin(); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").
			Get(t.Context(), "env", metav1.GetOptions{})
		if err := r.reconcileUnreferenced(t.Context(), got); err != nil {
			t.Fatal(err)
		}
		got, _ = d.Resource(ExecutionEnvironmentGVR).Namespace("ns").
			Get(t.Context(), "env", metav1.GetOptions{})
		if conditionReason(got, reclaimBlocked) != step.blocker ||
			textNested(got.Object, "status", "lifecycleOperation", "id") != step.operation {
			t.Fatalf("want %q, status=%v", step.blocker, got.Object["status"])
		}
	}
}

func TestUnreferencedRetirementRunClaims(t *testing.T) {
	now := time.Now().UTC()
	r, _ := unreferencedReconciler(t, retentionProfiles(WorkspaceDelete), testEnvironment())
	r.now = func() time.Time { return now }
	live := lifecycleAdminEnvironment(3, []any{})
	setLifecycleRunClaim(live, now.Add(90*time.Second), 4, 1)
	if verdict, _ := r.unreferencedRetirement(live, now); verdict.admit || verdict.blocker != "" ||
		verdict.wait != 90*time.Second {
		t.Fatalf("live claim verdict=%+v", verdict)
	}
	expired := lifecycleAdminEnvironment(3, []any{})
	setLifecycleRunClaim(expired, now.Add(-time.Second), 4, 1)
	r, d := unreferencedReconciler(t, retentionProfiles(WorkspaceDelete), expired)
	r.now = func() time.Time { return now }
	if err := r.reconcileUnreferenced(t.Context(), expired); err != nil {
		t.Fatal(err)
	}
	got, _ := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").
		Get(t.Context(), "env", metav1.GetOptions{})
	if textNested(got.Object, "status", "activeRun", "claimID") != "" ||
		textNested(got.Object, "status", "lifecycleOperation", "type") != "RetireEnvironment" ||
		intNested(got.Object, "status", "lifecycleOperation", "expectedEpoch") != 4 ||
		textNested(got.Object, "status", "lifecycleOperation", "expectedPodUID") != "pod-uid" {
		t.Fatalf("status=%v", got.Object["status"])
	}
}

func TestPeerReconcilersConvergeOnOneRetirement(t *testing.T) {
	env := lifecycleAdminEnvironment(3, []any{})
	env.SetResourceVersion("1")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	writes := 0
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
		writes++
		version, _ := strconv.Atoi(cur.GetResourceVersion())
		next.SetResourceVersion(strconv.Itoa(version + 1))
		return true, next, d.Tracker().Update(ExecutionEnvironmentGVR, next, "ns")
	}
	peerClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	peerClient.PrependReactor("*", "*", ktesting.ObjectReaction(d.Tracker()))
	peerClient.PrependReactor("update", "executionenvironments", versionedUpdate)
	diag := &recordedDiagnostics{}
	k := kubefake.NewSimpleClientset()
	profiles := retentionProfiles(WorkspaceDelete)
	peer := NewReconciler(peerClient, k, "ns", profiles).WithDiagnostics(diag)
	r := NewReconciler(d, k, "ns", profiles).WithDiagnostics(diag)
	t.Cleanup(peer.queue.ShutDown)
	t.Cleanup(r.queue.ShutDown)
	interleaved := false
	interleave := func(a ktesting.Action) (bool, runtime.Object, error) {
		if !interleaved {
			interleaved = true
			if err := peer.reconcileUnreferenced(t.Context(), env); err != nil {
				t.Fatal(err)
			}
		}
		return versionedUpdate(a)
	}
	d.PrependReactor("update", "executionenvironments", interleave)
	if err := r.reconcileUnreferenced(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	got, _ := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").
		Get(t.Context(), "env", metav1.GetOptions{})
	id := textNested(got.Object, "status", "lifecycleOperation", "id")
	if !interleaved || writes != 1 || id != reconcilerOperationID(env, "RetireEnvironment") ||
		len(diag.records) != 1 {
		t.Fatalf("interleaved=%v writes=%d id=%q records=%v", interleaved, writes, id, diag.records)
	}
}

func TestReleasedClaimOnUnreferencedEnvironmentEnqueues(t *testing.T) {
	claimed := func(refs []any) *unstructured.Unstructured {
		env := lifecycleAdminEnvironment(3, refs)
		_ = unstructured.SetNestedField(env.Object, "claim", "status", "activeRun", "claimID")
		return env
	}
	refs := []any{map[string]any{"bindingID": "b"}}
	for name, tc := range map[string]struct {
		refs     []any
		outdated bool
		want     int
	}{
		"unreferenced":        {[]any{}, false, 1},
		"referenced":          {refs, false, 0},
		"referenced outdated": {refs, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := unreferencedReconciler(t, testProfiles(), testEnvironment())
			released := lifecycleAdminEnvironment(3, tc.refs)
			if tc.outdated {
				setExecutorOutdated(released, true, "")
			}
			r.enqueueUpdate(claimed(tc.refs), released)
			if r.queue.Len() != tc.want {
				t.Fatalf("queue length=%d", r.queue.Len())
			}
		})
	}
}
