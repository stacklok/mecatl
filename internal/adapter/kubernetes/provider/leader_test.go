package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/k8slease"
)

const (
	testLeaseTTL       = 2 * time.Second
	newerExecutorImage = "registry.test/mecatl-executor@sha256:" +
		"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

type electionCluster struct {
	dynamic    *dynamicfake.FakeDynamicClient
	kube       *kubefake.Clientset
	leases     *kubefake.Clientset
	diag       *recordedDiagnostics
	env        string
	podCreates atomic.Int32
}

func newElectionCluster(t *testing.T) *electionCluster {
	t.Helper()
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	spec := env.Object["spec"].(map[string]any)
	spec["ownerHash"], spec["clientHash"] = "owner", hashText("client")
	_ = unstructured.SetNestedField(env.Object, int64(1), "status", "grantGeneration")
	addPublishedReference(env)
	c := &electionCluster{
		dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env),
		kube:    profileResourceClient(),
		leases:  kubefake.NewClientset(),
		diag:    &recordedDiagnostics{},
		env:     env.GetName(),
	}
	c.kube.PrependReactor("create", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		switch obj := a.(k8stesting.CreateAction).GetObject().(type) {
		case *corev1.PersistentVolumeClaim:
			obj.UID = "pvc-1"
		case *corev1.Pod:
			obj.UID = types.UID(fmt.Sprintf("pod-%d", c.podCreates.Add(1)))
			obj.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			}
		}
		return false, nil, nil
	})
	terminateOnDelete(c.kube)
	return c
}

func (c *electionCluster) replica(profiles *Profiles, identity, build string) *Reconciler {
	r := NewReconciler(c.dynamic, c.kube, "ns", profiles).
		WithDiagnostics(c.diag).
		WithLeaderElection(k8slease.New(c.leases, "ns", testLeaseTTL, wallclock.Clock{}), identity)
	r.election.retry, r.election.margin = testLeaseTTL/10, testLeaseTTL/3
	if build != "" {
		r.buildID = build
	}
	return r
}

func (*electionCluster) acquire(t *testing.T, s *Store) error {
	t.Helper()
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
	return err
}

// start runs r until the returned stop, or the test, ends it.
func (*electionCluster) start(t *testing.T, r *Reconciler) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var err error
	go func() {
		err = r.Run(ctx)
		close(done)
	}()
	stop = func() error {
		cancel()
		<-done
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func (c *electionCluster) state(t *testing.T) (*unstructured.Unstructured, *corev1.Pod) {
	t.Helper()
	env, err := c.dynamic.Resource(ExecutionEnvironmentGVR).Namespace("ns").
		Get(t.Context(), c.env, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := c.kube.CoreV1().Pods("ns").
		Get(t.Context(), resourceName("executor", c.env), metav1.GetOptions{})
	if err != nil {
		return env, nil
	}
	return env, pod
}

func (c *electionCluster) leaderLease(t *testing.T) *coordinationv1.Lease {
	t.Helper()
	leases, err := c.leases.CoordinationV1().Leases("ns").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range leases.Items {
		if leases.Items[i].Annotations["mecatl.stacklok.com/session-id"] == string(LeaderLeaseID) {
			return &leases.Items[i]
		}
	}
	return nil
}

func (c *electionCluster) holder(t *testing.T) string {
	t.Helper()
	if lease := c.leaderLease(t); lease != nil {
		return derefString(lease.Spec.HolderIdentity)
	}
	return ""
}

// handLease moves the leader lease to holder without waiting for it to expire.
func (c *electionCluster) handLease(t *testing.T, holder string) {
	t.Helper()
	lease := c.leaderLease(t).DeepCopy()
	lease.Spec.HolderIdentity = &holder
	leases := c.leases.CoordinationV1().Leases("ns")
	if _, err := leases.Update(t.Context(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func executorImageOf(pod *corev1.Pod) string {
	for _, volume := range pod.Spec.Volumes {
		if isExecutorImageVolume(volume) {
			return volume.Image.Reference
		}
	}
	return ""
}

func waitUntil(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func settledOn(c *electionCluster, t *testing.T, image string) func() bool {
	return func() bool {
		env, pod := c.state(t)
		return pod != nil && executorImageOf(pod) == image &&
			textNested(env.Object, statusField, "pod", "uid") == string(pod.UID) &&
			conditionTrue(env, "Ready") && !conditionPresent(env, executorOutdated) &&
			!hasLifecycleOperation(env)
	}
}

// A rollout: the old release leads, the new release waits without touching
// the old executors, then takes over once the old leader stops and replaces them.
func TestLeaderHandoverMidRolloutWithMixedReleases(t *testing.T) {
	c := newElectionCluster(t)
	stopOld := c.start(t, c.replica(testProfiles(), "old", "v1.0.0"))
	waitUntil(t, "old release to settle", settledOn(c, t, testExecutorImage))
	if got := c.holder(t); got != "old" {
		t.Fatalf("leader = %q", got)
	}
	_, oldPod := c.state(t)

	next := c.replica(testProfiles().WithExecutorImage(newerExecutorImage), "new", "v1.1.0")
	next.upgrades.limit = 0
	c.start(t, next)
	time.Sleep(3 * testLeaseTTL / 2)
	env, pod := c.state(t)
	if pod.UID != oldPod.UID || executorImageOf(pod) != testExecutorImage ||
		conditionPresent(env, executorOutdated) || hasLifecycleOperation(env) ||
		c.holder(t) != "old" {
		t.Fatalf("follower acted while the old release led: holder=%q status=%v",
			c.holder(t), env.Object["status"])
	}

	if err := stopOld(); err != nil {
		t.Fatal(err)
	}
	stopped := time.Now()
	waitUntil(t, "new release to lead", func() bool { return c.holder(t) == "new" })
	if waited := time.Since(stopped); waited >= testLeaseTTL {
		t.Fatalf("takeover waited %v; the old leader did not release its lease", waited)
	}
	waitUntil(t, "new release to mark the old executor", func() bool {
		env, _ := c.state(t)
		return conditionTrue(env, executorOutdated)
	})
	if env, _ = c.state(t); hasLifecycleOperation(env) {
		t.Fatalf("replacement started without a request: %v", env.Object["status"])
	}

	oldStore := NewStore(c.dynamic, "ns", testProfiles()).WithKubeClient(c.kube)
	requireExecutorReplacing(t, c.acquire(t, oldStore))
	waitUntil(t, "new release to replace the executor", settledOn(c, t, newerExecutorImage))
	if err := c.acquire(t, oldStore); err != nil {
		t.Fatalf("old release's Store refused the new executor: %v", err)
	}
	env, _ = c.state(t)
	if textNested(env.Object, statusField, "lastReplacement", "previousPodUID") !=
		string(oldPod.UID) || c.podCreates.Load() != 2 {
		t.Fatalf("pod creates = %d, status = %v", c.podCreates.Load(), env.Object["status"])
	}
}

func TestShutdownReleasesTheLeaseOnlyAfterInFlightWork(t *testing.T) {
	c := newElectionCluster(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	c.kube.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		once.Do(func() { close(entered); <-unblock })
		return false, nil, nil
	})
	stop := c.start(t, c.replica(testProfiles(), "leader", ""))
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("leader never reconciled")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	time.Sleep(testLeaseTTL / 10)
	successor := k8slease.New(c.leases, "ns", testLeaseTTL, wallclock.Clock{})
	_, err := successor.Acquire(t.Context(), LeaderLeaseID, "successor")
	if !errors.Is(err, port.ErrLeaseHeld) {
		t.Fatalf("lease released during in-flight work: %v", err)
	}
	select {
	case <-stopped:
		t.Fatal("Run returned during in-flight work")
	default:
	}
	release()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	lease := c.leaderLease(t)
	if derefString(lease.Spec.HolderIdentity) != "" || len(lease.Labels) != 0 ||
		!strings.HasPrefix(lease.Name, "mecatl-lease-") {
		t.Fatalf("lease = %+v", lease)
	}
	if _, err := successor.Acquire(t.Context(), LeaderLeaseID, "successor"); err != nil {
		t.Fatalf("released lease not acquirable: %v", err)
	}
}

type flakyLease struct {
	port.SessionLease
	fail atomic.Bool
}

func (l *flakyLease) Renew(ctx context.Context, in port.Lease) (port.Lease, error) {
	if l.fail.Load() {
		return port.Lease{}, errors.New("api unavailable")
	}
	return l.SessionLease.Renew(ctx, in)
}

type leaseClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *leaseClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *leaseClock) set(now time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

func TestLeaderStepsDownBeforeItsLeaseExpires(t *testing.T) {
	kube := kubefake.NewClientset()
	clock := &leaseClock{now: time.Now().Truncate(time.Second)}
	lease := &flakyLease{
		SessionLease: k8slease.New(kube, "ns", DefaultLeaderLeaseDuration, clock),
	}
	r := NewReconciler(environmentClient(), kube, "ns", testProfiles()).
		WithLeaderElection(lease, "leader")
	t.Cleanup(r.queue.ShutDown)
	e := r.election
	e.now = clock.Now
	ctx := t.Context()
	held, err := e.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	clock.set(clock.Now().Add(leaderRetryPeriod))
	held, _ = e.renew(ctx, held)
	if !held.Expiry.Equal(clock.Now().Add(DefaultLeaderLeaseDuration)) {
		t.Fatalf("renewal did not extend the lease: %v", held.Expiry)
	}

	lease.fail.Store(true)
	clock.set(held.Expiry.Add(-leaderDrainMargin - time.Nanosecond))
	if _, ok := e.renew(ctx, held); !ok {
		t.Fatal("a failed renewal ahead of the deadline ended leadership")
	}
	clock.set(held.Expiry.Add(-leaderDrainMargin))
	if _, ok := e.renew(ctx, held); ok {
		t.Fatal("leader kept its term at the renew deadline")
	}
	successor := k8slease.New(kube, "ns", DefaultLeaderLeaseDuration, clock)
	_, err = successor.Acquire(ctx, LeaderLeaseID, "successor")
	if !errors.Is(err, port.ErrLeaseHeld) {
		t.Fatalf("lease lapsed before the step-down drained: %v", err)
	}
	clock.set(held.Expiry)
	if _, err := successor.Acquire(ctx, LeaderLeaseID, "successor"); err != nil {
		t.Fatal(err)
	}
	lease.fail.Store(false)
	clock.set(clock.Now().Add(leaderRetryPeriod))
	if _, ok := e.renew(ctx, held); ok {
		t.Fatal("leader renewed a lease another replica holds")
	}
}

func TestLeadershipReturningToAnOlderReplicaRevalidates(t *testing.T) {
	c := newElectionCluster(t)
	c.start(t, c.replica(testProfiles(), "old", "dev"))
	waitUntil(t, "old release to settle", settledOn(c, t, testExecutorImage))
	next := c.replica(testProfiles().WithExecutorImage(newerExecutorImage), "new", "dev")
	next.upgrades.limit = 0
	stopNext := c.start(t, next)
	c.handLease(t, "new")
	waitUntil(t, "new leader to mark the executor", func() bool {
		env, _ := c.state(t)
		return conditionTrue(env, executorOutdated)
	})
	if err := stopNext(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "old leader to clear the stale condition", settledOn(c, t, testExecutorImage))
	if c.holder(t) != "old" || c.podCreates.Load() != 1 {
		t.Fatalf("holder = %q, pod creates = %d", c.holder(t), c.podCreates.Load())
	}
}

func TestEndedTermLeavesQueuedWorkForTheNextLeader(t *testing.T) {
	f := newIdleFixture(t)
	ended := newLeaderTerm(t.Context())
	ended.stop()
	f.kube.ClearActions()
	f.dynamic.ClearActions()
	f.r.queue.Add(f.env)
	if f.r.process(ended) || f.r.queue.Len() != 1 ||
		len(f.kube.Actions())+len(f.dynamic.Actions()) != 0 {
		t.Fatalf("ended term reconciled: queue=%d", f.r.queue.Len())
	}
	live := newLeaderTerm(t.Context())
	defer live.stop()
	if !f.r.process(live) || f.r.queue.Len() != 0 || len(f.dynamic.Actions()) == 0 {
		t.Fatalf("live term did not reconcile: queue=%d", f.r.queue.Len())
	}
}

func TestReplicaWithoutTheLeaseLeavesExecutorsAlone(t *testing.T) {
	c := newElectionCluster(t)
	other := k8slease.New(c.leases, "ns", time.Hour, wallclock.Clock{})
	if _, err := other.Acquire(t.Context(), LeaderLeaseID, "elsewhere"); err != nil {
		t.Fatal(err)
	}
	before, _ := c.state(t)
	r := c.replica(testProfiles(), "follower", "")
	c.start(t, r)
	waitUntil(t, "readiness", r.Ready)
	time.Sleep(testLeaseTTL)
	env, pod := c.state(t)
	if pod != nil || env.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatalf("follower reconciled: pod=%v status=%v", pod, env.Object["status"])
	}
}
