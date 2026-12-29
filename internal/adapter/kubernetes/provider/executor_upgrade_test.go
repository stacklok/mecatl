package provider

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

var upgradeRef = kubernetes.EnvironmentRef{ID: "exec-test", Revision: "rev"}

type upgradeFixture struct {
	*certificateFixture
	store *Store
}

// newUpgradeFixture leaves a ready, idle environment whose Pod predates the
// executor image volume; the reconciler starts no replacement until limit rises.
func newUpgradeFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	f := newIdleFixture(t)
	f.outdatePod(t)
	f.reconcile(t)
	return f
}

// newIdleFixture leaves a ready, idle environment with a current executor.
func newIdleFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	f := &upgradeFixture{certificateFixture: newCertificateFixture(t)}
	f.r.upgrades.limit = 0
	terminateOnDelete(f.kube)
	f.store = NewStore(f.dynamic, "ns", f.r.profiles).WithKubeClient(f.kube)
	env := f.get(t)
	spec := env.Object["spec"].(map[string]any)
	spec["ownerHash"], spec["clientHash"] = "owner", hashText("client")
	_ = unstructured.SetNestedField(env.Object, int64(1), "status", "grantGeneration")
	addPublishedReference(env)
	if _, err := f.environments().Update(t.Context(), env, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.reconcile(t)
	return f
}

func (f *upgradeFixture) outdatePod(t *testing.T) {
	t.Helper()
	pod := f.executorPod(t)
	c := &pod.Spec.Containers[0]
	c.Command = []string{"/mecatl-executor", "serve"}
	c.Env = nil
	c.VolumeMounts = withoutExecutorImageMount(c.VolumeMounts)
	pod.Spec.Volumes = pod.Spec.Volumes[:4]
	delete(pod.Labels, providerVersionLabel)
	if _, err := f.podClient().Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *upgradeFixture) acquire(t *testing.T, runID string) (kubernetes.RunClaim, error) {
	t.Helper()
	return f.store.AcquireRun(
		t.Context(),
		upgradeRef,
		"client",
		"owner",
		"binding",
		runID,
		"acquire-"+runID,
		time.Minute,
	)
}

func (f *upgradeFixture) operation(t *testing.T) map[string]any {
	t.Helper()
	op, _, _ := unstructured.NestedMap(f.get(t).Object, "status", "lifecycleOperation")
	return op
}

func (f *upgradeFixture) settle(t *testing.T) {
	t.Helper()
	for range 10 {
		f.reconcile(t)
		if !hasLifecycleOperation(f.get(t)) {
			return
		}
	}
	t.Fatalf("replacement did not finish: %v", f.get(t).Object["status"])
}

// terminateOnDelete keeps a Pod with finalizers as a terminated Pod, as the
// kubelet would, instead of removing it.
func terminateOnDelete(k *kubefake.Clientset) {
	pods := corev1.SchemeGroupVersion.WithResource("pods")
	k.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		obj, err := k.Tracker().Get(pods, "ns", a.(k8stesting.DeleteAction).GetName())
		if err != nil || len(obj.(*corev1.Pod).Finalizers) == 0 {
			return false, nil, nil
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.DeletionTimestamp = new(metav1.Now())
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "executor",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 143},
				},
			}},
		}
		return true, nil, k.Tracker().Update(pods, pod, "ns")
	})
}

func requireExecutorReplacing(t *testing.T, err error) {
	t.Helper()
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeExecutorReplacing ||
		!controlled.Retryable {
		t.Fatalf("err = %v, want retryable executor_replacing", err)
	}
}

func TestPodFromBeforeTheExecutorImageIsOutdatedAndReady(t *testing.T) {
	f := newUpgradeFixture(t)
	env := f.get(t)
	if !conditionTrue(env, "Ready") || !conditionTrue(env, executorOutdated) ||
		hasLifecycleOperation(env) {
		t.Fatalf("status = %v", env.Object["status"])
	}
	if f.executorPod(t).DeletionTimestamp != nil {
		t.Fatal("outdated executor was stopped")
	}
}

func TestAcquireRunReplacesAnIdleOutdatedExecutor(t *testing.T) {
	f := newUpgradeFixture(t)
	before := f.get(t)
	oldPod := textNested(before.Object, "status", "pod", "uid")
	pvcUID := textNested(before.Object, "status", "pvc", "uid")
	epoch := intNested(before.Object, "status", "epoch")
	f.kube.ClearActions()
	peer := NewStore(f.dynamic, "ns", f.r.profiles).WithKubeClient(f.kube)
	for _, s := range []*Store{f.store, peer} {
		_, err := s.AcquireRun(
			t.Context(),
			upgradeRef,
			"client",
			"owner",
			"binding",
			"run",
			"acquire-run",
			time.Minute,
		)
		requireExecutorReplacing(t, err)
	}
	if actions := f.kube.Actions(); len(actions) != 0 {
		t.Fatalf("store touched executor runtime: %s", describeAction(actions[0]))
	}
	env := f.get(t)
	if hasLifecycleOperation(env) || replacementRequestedFor(env) != oldPod {
		t.Fatalf("status = %v", env.Object["status"])
	}
	f.reconcile(t)
	op := f.operation(t)
	if text(op, "type") != replaceExecutor || text(op, "id") != "upgrade/ReplaceExecutor/"+oldPod ||
		text(op, "phase") != "Quiescing" || replacementRequestedFor(f.get(t)) != "" {
		t.Fatalf("requested replacement bypassing the cap: operation = %v", op)
	}
	for _, s := range []*Store{f.store, peer, f.store} {
		_, err := s.AcquireRun(
			t.Context(),
			upgradeRef,
			"client",
			"owner",
			"binding",
			"run",
			"acquire-run",
			time.Minute,
		)
		requireExecutorReplacing(t, err)
		if got := f.operation(t); text(got, "id") != text(op, "id") {
			t.Fatalf("operation changed to %v", got)
		}
	}
	f.settle(t)
	claim, err := f.acquire(t, "run")
	if err != nil {
		t.Fatal(err)
	}
	after := f.get(t)
	newPod := textNested(after.Object, "status", "pod", "uid")
	if newPod == oldPod || newPod != string(f.executorPod(t).UID) ||
		textNested(after.Object, "status", "pvc", "uid") != pvcUID ||
		intNested(after.Object, "status", "lastReplacement", "replacementEpoch") != epoch+1 ||
		claim.Epoch != uint64(epoch+2) || conditionPresent(after, executorOutdated) {
		t.Fatalf("claim = %+v, status = %v", claim, after.Object["status"])
	}
	for _, action := range f.kube.Actions() {
		if action.GetResource().Resource == "persistentvolumeclaims" && action.GetVerb() != "get" &&
			action.GetVerb() != "list" && action.GetVerb() != "watch" {
			t.Fatalf("workspace PVC touched: %s", describeAction(action))
		}
	}
}

func TestLeaderDiscardsARequestOnAStaleOutdatedCondition(t *testing.T) {
	f := newIdleFixture(t)
	f.r.upgrades.limit = defaultUpgradeLimit
	pod := string(f.executorPod(t).UID)
	f.setStatus(t, func(o *unstructured.Unstructured) {
		setExecutorOutdated(o, true, "")
	})
	_, err := f.acquire(t, "run")
	requireExecutorReplacing(t, err)
	if got := replacementRequestedFor(f.get(t)); got != pod {
		t.Fatalf("request = %q, want %q", got, pod)
	}
	f.reconcile(t)
	env := f.get(t)
	if hasLifecycleOperation(env) || conditionPresent(env, executorOutdated) ||
		replacementRequestedFor(env) != "" || string(f.executorPod(t).UID) != pod {
		t.Fatalf("status = %v", env.Object["status"])
	}
	if _, err := f.acquire(t, "run"); err != nil {
		t.Fatalf("AcquireRun after re-validation = %v", err)
	}
}

func TestAcquireRunFailsFastOnAFencedReplacement(t *testing.T) {
	f := newUpgradeFixture(t)
	_, err := f.acquire(t, "run")
	requireExecutorReplacing(t, err)
	env := f.get(t)
	_ = unstructured.SetNestedField(env.Object, fenceUnknown, "status", "fenceState")
	if _, err := f.environments().UpdateStatus(t.Context(), env, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.acquire(t, "run")
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("AcquireRun = %v, want non-retryable NotReady", err)
	}
}

func TestReconcilerReplacesIdleOutdatedExecutorsUnderACap(t *testing.T) {
	f := newUpgradeFixture(t)
	for i, id := range []string{
		"upgrade/ReplaceExecutor/a",
		"upgrade/ReplaceExecutor/b",
		"upgrade/ReplaceExecutor/fenced",
		"admin",
	} {
		peer := testEnvironment()
		peer.SetName("exec-peer-" + string(rune('a'+i)))
		_ = unstructured.SetNestedMap(peer.Object, map[string]any{
			"id": id, "type": replaceExecutor, "phase": "Quiescing",
		}, "status", "lifecycleOperation")
		if strings.HasSuffix(id, "fenced") {
			_ = unstructured.SetNestedField(peer.Object, fenceUnknown, "status", "fenceState")
		}
		_, err := f.environments().Create(t.Context(), peer, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.r.upgrades.limit = 2
	f.reconcile(t)
	if hasLifecycleOperation(f.get(t)) {
		t.Fatal("replacement admitted above the cap")
	}
	f.r.upgrades.limit = 3
	f.reconcile(t)
	oldPod := textNested(f.get(t).Object, "status", "pod", "uid")
	if op := f.operation(t); text(op, "id") != upgradeOperationID(oldPod) {
		t.Fatalf("operation = %v", op)
	}
	if !slices.ContainsFunc(f.diag.records, func(r string) bool {
		return strings.Contains(r, "outdated executor replacement admitted")
	}) {
		t.Fatalf("diagnostics = %q", f.diag.records)
	}
	f.settle(t)
	if conditionPresent(f.get(t), executorOutdated) {
		t.Fatal("replacement left the environment outdated")
	}
}

func TestHeldRejectedUpgradesDoNotConsumeTheCap(t *testing.T) {
	rejected := testProfiles().current().byName["go"].Spec
	rejected.MaxFileBytes = 64 << 20
	for name, tc := range map[string]struct {
		mutate func(*unstructured.Unstructured)
		admit  bool
	}{
		"rejected": {func(e *unstructured.Unstructured) { setTestRecipe(e, rejected) }, true},
		"mismatch": {setSpec("2Gi", recipeField, "storageSize"), false},
		"healthy":  {func(*unstructured.Unstructured) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			for _, suffix := range []string{"a", "b"} {
				peer := testEnvironment()
				peer.SetName("exec-peer-" + suffix)
				_ = unstructured.SetNestedMap(peer.Object, map[string]any{
					"id":    upgradeOperationPrefix + suffix,
					"type":  replaceExecutor,
					"phase": "Quiescing",
				}, "status", "lifecycleOperation")
				_ = unstructured.SetNestedField(peer.Object, fenceHealthy, "status", "fenceState")
				tc.mutate(peer)
				_, err := f.environments().Create(t.Context(), peer, metav1.CreateOptions{})
				if err != nil {
					t.Fatal(err)
				}
			}
			f.r.upgrades.limit = 2
			f.reconcile(t)
			if hasLifecycleOperation(f.get(t)) != tc.admit {
				t.Fatalf("admitted = %v, want %v", !tc.admit, tc.admit)
			}
		})
	}
}

func TestExecutorNewerThanTheProviderIsNotReplaced(t *testing.T) {
	f := newUpgradeFixture(t)
	f.r.buildID = "v1.2.0"
	f.r.upgrades.limit = defaultUpgradeLimit
	pod := f.executorPod(t)
	pod.Labels[providerVersionLabel] = "v1.3.0"
	if _, err := f.podClient().Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	_, err := f.acquire(t, "run")
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("AcquireRun = %v", err)
	}
	env := f.get(t)
	if hasLifecycleOperation(env) || !conditionTrue(env, executorOutdated) ||
		!strings.Contains(conditionMessage(env, executorOutdated), "newer") {
		t.Fatalf("status = %v", env.Object["status"])
	}
	f.r.buildID = "dev+0123456789ab.dirty"
	f.reconcile(t)
	if !hasLifecycleOperation(f.get(t)) {
		t.Fatal("development build kept the version guard")
	}
}

func conditionMessage(o *unstructured.Unstructured, name string) string {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		if m, ok := raw.(map[string]any); ok && text(m, "type") == name {
			return text(m, "message")
		}
	}
	return ""
}

func TestExecutorVersionRefusal(t *testing.T) {
	for _, tc := range []struct {
		provider, pod string
		refused       bool
	}{
		{"v1.2.0", "", false},
		{"v1.2.0", "dev_0123456789ab.dirty", false},
		{"v1.2.0", "1.3.0", false},
		{"v1.2.0", "v1.1.9", false},
		{"v1.2.0", "v1.2.0", false},
		{"v1.2.0", "v1.2.1-rc.1", false},
		{"v1.2.0", "v1.3.0+meta", false},
		{"v1.2.0", "v1.3.0", true},
		{"v1.2.0-rc.1", "v1.2.0", false},
		{"dev", "v9.0.0", false},
		{"dev+0123456789ab.dirty", "v9.0.0", false},
		{"0123456", "", false},
		{"0123456", "dev_0123456789ab", false},
		{"0123456", "v0.0.1", false},
		{"v0.9.0-10-gdef5678", "v0.9.0-4-gabc1234", false},
		{"v0.9.0-4-gabc1234-dirty", "v0.9.0", false},
		{"v0.9.0", "v0.9.0-4-gabc1234", false},
	} {
		got := executorVersionRefusal(tc.provider, tc.pod)
		if (got != "") != tc.refused {
			t.Errorf("provider %q, Pod %q: refusal %q", tc.provider, tc.pod, got)
		}
	}
}

func TestUnsafeOutdatedEnvironmentsAreNotReplaced(t *testing.T) {
	type unsafeCase struct {
		mutate  func(*upgradeFixture, *unstructured.Unstructured)
		refusal string
	}
	for name, tc := range map[string]unsafeCase{
		"revoked": {
			mutate: func(f *upgradeFixture, _ *unstructured.Unstructured) {
				revision := f.r.profiles.DefaultRevision("go")
				f.r.profiles.current().eligibility["go"][revision] = TemplatePolicy{Revoked: true}
			},
			refusal: templateRevokedMessage,
		},
		"retired": {
			mutate: func(_ *upgradeFixture, o *unstructured.Unstructured) {
				setConditionObject(o, "Retired", true, "WorkspaceRetained", "")
			},
			refusal: "environment is not ready",
		},
		"retiring": {
			mutate: func(_ *upgradeFixture, o *unstructured.Unstructured) {
				o.Object["spec"].(map[string]any)["desired"] = "Retiring"
			},
			refusal: "environment is not ready",
		},
		"fenced": {
			mutate: func(_ *upgradeFixture, o *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(o.Object, fenceUnknown, "status", "fenceState")
			},
			refusal: "environment is not ready",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			f.r.upgrades.limit = defaultUpgradeLimit
			env := f.get(t)
			tc.mutate(f, env)
			_, err := f.environments().Update(t.Context(), env, metav1.UpdateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			if op := f.operation(t); op != nil {
				t.Fatalf("reconciler admitted %v", op)
			}
			_, err = f.acquire(t, "run")
			var controlled *kubernetes.Error
			if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
				controlled.Retryable || controlled.Message != tc.refusal {
				t.Fatalf("AcquireRun = %v, want non-retryable %q", err, tc.refusal)
			}
			if op := f.operation(t); op != nil {
				t.Fatalf("AcquireRun admitted %v", op)
			}
		})
	}
}

func TestActiveClaimDefersReplacement(t *testing.T) {
	for name, finish := range map[string]func(*upgradeFixture, time.Time){
		"reconciler after expiry": func(f *upgradeFixture, expired time.Time) {
			f.r.now = func() time.Time { return expired }
			f.reconcile(t)
		},
		"AcquireRun after expiry": func(f *upgradeFixture, expired time.Time) {
			f.store.now = func() time.Time { return expired }
			_, err := f.acquire(t, "next")
			requireExecutorReplacing(t, err)
			f.reconcile(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			f.r.upgrades.limit = defaultUpgradeLimit
			env := f.get(t)
			removeConditionObject(env, executorOutdated)
			_, err := f.environments().UpdateStatus(t.Context(), env, metav1.UpdateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			claim, err := f.acquire(t, "run")
			if err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			if !conditionTrue(f.get(t), executorOutdated) || hasLifecycleOperation(f.get(t)) {
				t.Fatalf("live claim did not defer replacement: %v", f.get(t).Object["status"])
			}
			if replay, err := f.acquire(t, "run"); err != nil || replay.ClaimID != claim.ClaimID {
				t.Fatalf("replay = %+v, %v", replay, err)
			}
			if _, err := f.acquire(t, "other"); err == nil {
				t.Fatal("second run granted beside a live claim")
			}
			rc := kubernetes.RequestContext{
				Environment:     upgradeRef,
				BindingID:       claim.BindingID,
				RunID:           claim.RunID,
				ClaimID:         claim.ClaimID,
				Epoch:           claim.Epoch,
				GrantGeneration: claim.GrantGeneration,
			}
			_, err = f.store.ExecutorRoute(t.Context(), "client", "owner", rc, CapabilityFilesystem)
			if err != nil {
				t.Fatalf("outdated executor stopped serving its run: %v", err)
			}
			finish(f, claim.ExpiresAt.Add(time.Second))
			if op := f.operation(t); text(op, "type") != replaceExecutor {
				t.Fatalf("operation = %v", op)
			}
		})
	}
}

type delayRecorder struct {
	workqueue.TypedRateLimitingInterface[string]
	delays []time.Duration
}

func (q *delayRecorder) AddAfter(_ string, d time.Duration) {
	q.delays = append(q.delays, d)
}

func TestActiveClaimRequeuesReplacementAtItsExpiry(t *testing.T) {
	f := newUpgradeFixture(t)
	f.r.upgrades.limit = defaultUpgradeLimit
	f.setStatus(t, func(o *unstructured.Unstructured) {
		removeConditionObject(o, executorOutdated)
	})
	claim, err := f.acquire(t, "run")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f.r.now = func() time.Time { return now }
	queue := &delayRecorder{TypedRateLimitingInterface: f.r.queue}
	f.r.queue = queue
	f.r.upgrades.backoff.forget(f.env)
	f.reconcile(t)
	if want := claim.ExpiresAt.Sub(now) + time.Second; !slices.Contains(queue.delays, want) {
		t.Fatalf("delays = %v, want %v", queue.delays, want)
	}
	if len(f.r.upgrades.backoff.waits) != 0 {
		t.Fatalf("backoff advanced: %v", f.r.upgrades.backoff.waits)
	}
}

func TestAdministratorReplacesAnOutdatedExecutor(t *testing.T) {
	f := newUpgradeFixture(t)
	env := f.get(t)
	q := upgradeRequest(env)
	q.Environment, q.OwnerHash, q.Client, q.OperationID = upgradeRef, "owner", "client", "admin"
	if err := f.store.ReplaceExecutor(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if op := f.operation(t); text(op, "id") != "admin" {
		t.Fatalf("operation = %v", op)
	}
	f.settle(t)
	if conditionPresent(f.get(t), executorOutdated) || !conditionTrue(f.get(t), "Ready") {
		t.Fatalf("status = %v", f.get(t).Object["status"])
	}
}

func TestAcquireRunReportsReplacingOnlyForAPublishedActiveBinding(t *testing.T) {
	f := newUpgradeFixture(t)
	q := upgradeRequest(f.get(t))
	q.Environment, q.OwnerHash, q.Client, q.OperationID = upgradeRef, "owner", "client", "admin"
	if err := f.store.ReplaceExecutor(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	_, err := f.acquire(t, "run")
	requireExecutorReplacing(t, err)
	_, err = f.store.AcquireRun(
		t.Context(),
		upgradeRef,
		"client",
		"owner",
		"unpublished",
		"run",
		"acquire-run",
		time.Minute,
	)
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotFound ||
		controlled.Retryable {
		t.Fatalf("unpublished binding: AcquireRun = %v, want non-retryable NotFound", err)
	}
	env := f.get(t)
	_ = unstructured.SetNestedField(env.Object, "Retiring", "spec", "desired")
	if _, err := f.environments().Update(t.Context(), env, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.acquire(t, "run")
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("retiring environment: AcquireRun = %v, want non-retryable NotReady", err)
	}
}

func TestRetiringAnOutdatedExecutorClearsTheCondition(t *testing.T) {
	f := newUpgradeFixture(t)
	env := f.get(t)
	_ = setReferenceRecords(env, nil)
	if _, err := f.environments().Update(t.Context(), env, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	q := upgradeRequest(env)
	q.Environment, q.OwnerHash, q.Client, q.OperationID = upgradeRef, "owner", "client", "retire"
	if err := f.store.RetireExact(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	env = f.get(t)
	if !conditionTrue(env, "Retired") || conditionPresent(env, executorOutdated) {
		t.Fatalf("status = %v", env.Object["status"])
	}
}

func TestCompletedReplacementReceiptIsNotReportedAsReplacing(t *testing.T) {
	f := newUpgradeFixture(t)
	f.r.upgrades.limit = defaultUpgradeLimit
	env := f.get(t)
	q := upgradeRequest(env)
	_ = unstructured.SetNestedMap(env.Object, map[string]any{
		operationIDField: q.OperationID,
		"previousPodUID": q.ExpectedPodUID,
		"pvcUID":         q.ExpectedPVCUID,
		"previousEpoch":  int64(q.ExpectedEpoch),
	}, "status", "lastReplacement")
	_, err := f.environments().UpdateStatus(t.Context(), env, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	_, err = f.acquire(t, "run")
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("AcquireRun = %v", err)
	}
	if hasLifecycleOperation(f.get(t)) || slices.ContainsFunc(f.diag.records, func(r string) bool {
		return strings.Contains(r, "replacement admitted")
	}) {
		t.Fatalf("status = %v, diagnostics = %q", f.get(t).Object["status"], f.diag.records)
	}
}

func TestUpgradeBackoffDoublesToACapAndResets(t *testing.T) {
	b := &upgradeBackoff{waits: map[string]int{}}
	base := 15 * time.Second
	for i, ceiling := range []time.Duration{
		base, 2 * base, 4 * base, 8 * base, 16 * base, maxUpgradeRetry, maxUpgradeRetry,
	} {
		if got := b.next("a", base); got < ceiling/2 || got > ceiling {
			t.Fatalf("retry %d = %v, want within [%v, %v]", i, got, ceiling/2, ceiling)
		}
	}
	if got := b.next("b", base); got > base {
		t.Fatalf("another environment's first retry = %v", got)
	}
	b.forget("a")
	if got := b.next("a", base); got > base {
		t.Fatalf("retry after forget = %v", got)
	}
}

func (f *upgradeFixture) attach(t *testing.T) (Allocation, error) {
	t.Helper()
	return f.store.Attach(t.Context(), upgradeRef, "client", "owner", "binding")
}

func TestAttachReportsOnlyExecutorReplacement(t *testing.T) {
	f := newUpgradeFixture(t)
	if a, err := f.attach(t); err != nil || !a.Ready {
		t.Fatalf("outdated idle executor: Attach = %+v, %v", a, err)
	}
	_, err := f.acquire(t, "run")
	requireExecutorReplacing(t, err)
	for range 10 {
		if !hasLifecycleOperation(f.get(t)) {
			break
		}
		_, err := f.attach(t)
		requireExecutorReplacing(t, err)
		f.reconcile(t)
	}
	if a, err := f.attach(t); err != nil || !a.Ready {
		t.Fatalf("after replacement: Attach = %+v, %v", a, err)
	}

	env := f.get(t)
	setConditionObject(env, "Ready", false, "ExecutorUnavailable", "executor Pod unavailable")
	_, err = f.environments().UpdateStatus(t.Context(), env, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.attach(t)
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("not ready without replacement: Attach = %v", err)
	}
}

func TestAttachDuringAdministratorReplacementReportsReplacing(t *testing.T) {
	f := newUpgradeFixture(t)
	q := upgradeRequest(f.get(t))
	q.Environment, q.OwnerHash, q.Client, q.OperationID = upgradeRef, "owner", "client", "admin"
	if err := f.store.ReplaceExecutor(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	_, err := f.attach(t)
	requireExecutorReplacing(t, err)
	env := f.get(t)
	_ = unstructured.SetNestedField(env.Object, fenceUnknown, "status", "fenceState")
	if _, err := f.environments().UpdateStatus(t.Context(), env, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.attach(t)
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotReady ||
		controlled.Retryable {
		t.Fatalf("fenced replacement: Attach = %v, want non-retryable NotReady", err)
	}
}

func TestAttachDuringReplacementFailsFastForUnattachedBinding(t *testing.T) {
	f := newUpgradeFixture(t)
	q := upgradeRequest(f.get(t))
	q.Environment, q.OwnerHash, q.Client, q.OperationID = upgradeRef, "owner", "client", "admin"
	if err := f.store.ReplaceExecutor(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	_, err := f.attach(t)
	requireExecutorReplacing(t, err)
	_, err = f.store.Attach(t.Context(), upgradeRef, "client", "owner", "unattached")
	var controlled *kubernetes.Error
	if !errors.As(err, &controlled) || controlled.Code != kubernetes.CodeNotFound ||
		controlled.Retryable {
		t.Fatalf("unattached binding: Attach = %v, want non-retryable NotFound", err)
	}
}
