package provider

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func slotLease(profile string, index int, holder string) *coordinationv1.Lease {
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      slotName(profile, index),
			Namespace: "ns",
			Labels:    map[string]string{slotTemplateLabel: profile},
		},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder},
	}
}

func slotLeases(t *testing.T, kube *kubefake.Clientset, profile string) []coordinationv1.Lease {
	t.Helper()
	all, err := kube.CoordinationV1().Leases("ns").List(
		t.Context(),
		metav1.ListOptions{LabelSelector: slotTemplateLabel + "=" + profile},
	)
	if err != nil {
		t.Fatal(err)
	}
	return all.Items
}

func profileSlots(t *testing.T, kube *kubefake.Clientset) []string {
	t.Helper()
	var holders []string
	leases := slotLeases(t, kube, "go")
	for i := range leases {
		holders = append(holders, slotHolder(&leases[i]))
	}
	slices.Sort(holders)
	return holders
}

var (
	leaseResource = coordinationv1.SchemeGroupVersion.WithResource("leases")
	envResource   = ExecutionEnvironmentGVR.Resource
	envGroup      = ExecutionEnvironmentGVR.GroupResource()
)

func environmentClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"},
		objects...,
	)
}

func testSlots(d *dynamicfake.FakeDynamicClient, kube *kubefake.Clientset) capacitySlots {
	return capacitySlots{
		kube:         kube,
		environments: d.Resource(ExecutionEnvironmentGVR).Namespace("ns"),
		namespace:    "ns",
	}
}

func requireExhausted(t *testing.T, err error) {
	t.Helper()
	var exhausted *kubernetes.Error
	if !errors.As(err, &exhausted) || exhausted.Code != kubernetes.CodeResourceExhausted {
		t.Fatalf("want exhausted, got %v", err)
	}
}

func ensureBinding(store *Store, profiles *Profiles, binding, id, revision string) error {
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	if revision == "" {
		revision = profiles.current().defaultRevision[id]
	}
	_, err := store.EnsurePendingOwnedRevision(
		context.Background(),
		"client",
		ownerHash(owner),
		owner,
		binding,
		id,
		revision,
		"fp-"+binding,
		"op-"+binding,
		nil,
	)
	return err
}

func TestSlotReserveIsIdempotentAndReleases(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	slots := testSlots(environmentClient(), kube)
	if err := slots.release(t.Context(), "go", "exec-a"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := slots.reserve(t.Context(), "go", "exec-a", 2); err != nil {
			t.Fatal(err)
		}
	}
	leases := slotLeases(t, kube, "go")
	if len(leases) != 1 || leases[0].Name != "mecatl-exec-go-slot-0" {
		t.Fatalf("leases = %v", leases)
	}
	if err := slots.release(t.Context(), "go", "exec-a"); err != nil {
		t.Fatal(err)
	}
	if got := profileSlots(t, kube); len(got) != 0 {
		t.Fatalf("released slots = %v", got)
	}
}

func TestIndependentTemplateSlots(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	slots := testSlots(environmentClient(), kube)
	for _, id := range []string{"go", "python"} {
		if err := slots.reserve(t.Context(), id, id+"-allocation", 1); err != nil {
			t.Fatal(err)
		}
		leases := slotLeases(t, kube, id)
		if len(leases) != 1 || slotHolder(&leases[0]) != id+"-allocation" {
			t.Fatalf("%s slots = %v", id, leases)
		}
	}
}

func TestSlotReserveCountsLeaselessEnvironments(t *testing.T) {
	env := lifecycleAdminEnvironment(3, []any{})
	kube := kubefake.NewSimpleClientset()
	slots := testSlots(environmentClient(env), kube)
	requireExhausted(t, slots.reserve(t.Context(), "go", "new", 1))
	if got := profileSlots(t, kube); len(got) != 0 {
		t.Fatalf("slots = %v", got)
	}
}

func TestSlotReserveAdmitsLeaselessHolderAtLimit(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	slots := testSlots(environmentClient(lifecycleAdminEnvironment(3, []any{})), kube)
	if err := slots.reserve(t.Context(), "go", "env", 1); err != nil {
		t.Fatal(err)
	}
	if got := profileSlots(t, kube); !slices.Equal(got, []string{"env"}) {
		t.Fatalf("slots = %v", got)
	}
}

func TestSlotOccupancyIgnoresHolderlessLease(t *testing.T) {
	holderless := slotLease("go", 0, "")
	holderless.Spec.HolderIdentity = nil
	env := lifecycleAdminEnvironment(3, []any{})
	kube := kubefake.NewSimpleClientset(holderless)
	slots := testSlots(environmentClient(env), kube)
	if err := slots.reserve(t.Context(), "go", "a", 2); err != nil {
		t.Fatal(err)
	}
	if got := profileSlots(t, kube); !slices.Equal(got, []string{"", "a"}) {
		t.Fatalf("slots = %v", got)
	}
	held := testSlots(environmentClient(env), kubefake.NewSimpleClientset(slotLease("go", 0, "b")))
	requireExhausted(t, held.reserve(t.Context(), "go", "a", 2))
}

func TestSlotShrinkCountsOccupiedSlotsAfterCreate(t *testing.T) {
	kube := kubefake.NewSimpleClientset(slotLease("go", 3, "a"), slotLease("go", 4, "b"))
	slots := testSlots(environmentClient(), kube)
	requireExhausted(t, slots.reserve(t.Context(), "go", "c", 2))
	if err := slots.reserve(t.Context(), "go", "c", 3); err != nil {
		t.Fatal(err)
	}
	var raced atomic.Bool
	kube.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !raced.Swap(true) {
			late := slotLease("go", 9, "late")
			if err := kube.Tracker().Create(leaseResource, late, "ns"); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
	requireExhausted(t, slots.reserve(t.Context(), "go", "d", 4))
	if got := profileSlots(t, kube); !slices.Equal(got, []string{"a", "b", "c", "late"}) {
		t.Fatalf("over-limit reservation kept: %v", got)
	}
}

func TestDuplicateHolderKeepsLowestSlot(t *testing.T) {
	kube := kubefake.NewSimpleClientset(slotLease("go", 0, "other"))
	racer := func(a k8stesting.Action) (bool, runtime.Object, error) {
		lease := a.(k8stesting.CreateAction).GetObject().(*coordinationv1.Lease)
		if lease.Name == slotName("go", 1) {
			err := kube.Tracker().Update(leaseResource, slotLease("go", 0, "exec-a"), "ns")
			if err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	}
	kube.PrependReactor("create", "leases", racer)
	slots := testSlots(environmentClient(), kube)
	if err := slots.reserve(t.Context(), "go", "exec-a", 3); err != nil {
		t.Fatal(err)
	}
	got := slotLeases(t, kube, "go")
	if len(got) != 1 || got[0].Name != slotName("go", 0) || slotHolder(&got[0]) != "exec-a" {
		t.Fatalf("leases = %v", got)
	}
}

func TestCreatedEnvironmentOwnsItsSlot(t *testing.T) {
	d := environmentClient()
	setUID := func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).SetUID("env-uid")
		return false, nil, nil
	}
	d.PrependReactor("create", envResource, setUID)
	kube := kubefake.NewSimpleClientset()
	profiles := testProfiles()
	store := NewStore(d, "ns", profiles).WithKubeClient(kube)
	if err := ensureBinding(store, profiles, "b", "go", ""); err != nil {
		t.Fatal(err)
	}
	leases := slotLeases(t, kube, "go")
	if len(leases) != 1 || len(leases[0].OwnerReferences) != 1 {
		t.Fatalf("leases = %v", leases)
	}
	ref := leases[0].OwnerReferences[0]
	if ref.Kind != executionEnvKind || ref.UID != "env-uid" || ref.Name != slotHolder(&leases[0]) {
		t.Fatalf("owner = %v", ref)
	}
}

func TestDefinitiveEnvironmentCreateFailureReleasesProfileSlot(t *testing.T) {
	d := environmentClient()
	d.PrependReactor("create", envResource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(envGroup, "env", errors.New("policy"))
	})
	kube := kubefake.NewSimpleClientset()
	profiles := testProfiles()
	store := NewStore(d, "ns", profiles).WithKubeClient(kube)
	if ensureBinding(store, profiles, "b", "go", "") == nil {
		t.Fatal("definitive create rejection succeeded")
	}
	if slots := profileSlots(t, kube); len(slots) != 0 {
		t.Fatalf("definitive create rejection leaked slots: %v", slots)
	}
}

func TestAmbiguousEnvironmentCreateFailureRetainsProfileSlot(t *testing.T) {
	d := environmentClient()
	d.PrependReactor("create", envResource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("transport outcome unknown")
	})
	kube := kubefake.NewSimpleClientset()
	profiles := testProfiles()
	store := NewStore(d, "ns", profiles).WithKubeClient(kube)
	if ensureBinding(store, profiles, "b", "go", "") == nil {
		t.Fatal("ambiguous create failure succeeded")
	}
	if slots := profileSlots(t, kube); len(slots) != 1 {
		t.Fatalf("ambiguous create outcome did not retain conservative capacity: %v", slots)
	}
}

func TestCompetingTemplateBindingReleasesLosingReservation(t *testing.T) {
	profiles := testProfiles()
	const other = "python"
	profiles.current().revisions[other] = map[string]resolvedProfile{
		profiles.DefaultRevision("go"): profiles.current().byName["go"],
	}
	catalog := profiles.current()
	catalog.eligibility[other] = map[string]TemplatePolicy{profiles.DefaultRevision("go"): {}}
	profiles.current().byName[other] = profiles.current().byName["go"]
	profiles.current().defaultRevision[other] = profiles.DefaultRevision("go")
	profiles.current().capacityLimit["go"], profiles.current().capacityLimit[other] = 1, 1
	d := environmentClient()
	kube := kubefake.NewSimpleClientset()
	store := NewStore(d, "ns", profiles).WithKubeClient(kube)
	if err := ensureBinding(store, profiles, "shared", "go", ""); err != nil {
		t.Fatal(err)
	}
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	var staleRead atomic.Bool
	staleRead.Store(true)
	shared := allocationName("client", ownerHash(owner), "shared")
	d.PrependReactor("get", envResource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.GetAction).GetName() == shared && staleRead.Swap(false) {
			return true, nil, apierrors.NewNotFound(envGroup, "shared")
		}
		return false, nil, nil
	})
	var conflict *kubernetes.Error
	err := ensureBinding(store, profiles, "shared", other, "")
	if !errors.As(err, &conflict) || conflict.Code != kubernetes.CodeAlreadyExists {
		t.Fatalf("competing template = %v", err)
	}
	if losing := slotLeases(t, kube, other); len(losing) != 0 {
		t.Fatalf("losing reservation: %v", losing)
	}
	if err := ensureBinding(store, profiles, "new", other, ""); err != nil {
		t.Fatalf("released capacity cannot be reused: %v", err)
	}
	if slots := profileSlots(t, kube); len(slots) != 1 {
		t.Fatalf("winning allocation lost: %v", slots)
	}
}

func TestConcurrentProfileReservationsEnforceHardLimit(t *testing.T) {
	d := environmentClient()
	kube := kubefake.NewSimpleClientset()
	profiles := testProfiles()
	profiles.current().capacityLimit["go"] = 1
	profiles.current().revisions["go"]["v1-other-revision"] = profiles.current().byName["go"]
	profiles.current().eligibility["go"]["v1-other-revision"] = TemplatePolicy{}
	results := make(chan error, 2)
	for i, revision := range []string{"", "v1-other-revision"} {
		store := NewStore(d, "ns", profiles).WithKubeClient(kube)
		go func() {
			results <- ensureBinding(store, profiles, "binding-"+strconv.Itoa(i), "go", revision)
		}()
	}
	admitted := 0
	for range 2 {
		if err := <-results; err == nil {
			admitted++
		} else {
			requireExhausted(t, err)
		}
	}
	all, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").List(
		t.Context(),
		metav1.ListOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	slots := profileSlots(t, kube)
	single := len(all.Items) == 1 && slices.Equal(slots, []string{all.Items[0].GetName()})
	if admitted != 1 || !single {
		t.Fatalf("admitted=%d environments=%d slots=%v", admitted, len(all.Items), slots)
	}
}

func TestRetainedDeleteWaitsForSlotReleaseBeforeRemovingCRFinalizer(t *testing.T) {
	env := lifecycleAdminEnvironment(3, []any{})
	setConditionObject(env, "Retired", true, "WorkspaceRetained", "retained")
	setConditionObject(env, "ExecutorTerminated", true, "TerminalPodProof", "proved")
	_ = unstructured.SetNestedMap(env.Object, map[string]any{
		"id": "delete", "type": "DeleteRetiredEnvironment", "phase": "DeletingPVC",
		"expectedPVCUID": "pvc-uid", "createdAt": time.Now().UTC().Format(time.RFC3339Nano),
	}, "status", "lifecycleOperation")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	kube := kubefake.NewSimpleClientset(slotLease("go", 0, env.GetName()))
	var fail atomic.Bool
	fail.Store(true)
	kube.PrependReactor("list", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail.Load() {
			gr := schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}
			return true, nil, apierrors.NewForbidden(gr, "", errors.New("outage"))
		}
		return false, nil, nil
	})
	r := NewReconciler(d, kube, "ns", testProfiles())
	if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
		t.Fatalf("failed to persist deallocation phase: %v", err)
	}
	if err := r.Reconcile(t.Context(), env.GetName()); err == nil {
		t.Fatal("slot outage did not stop deletion")
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(
		t.Context(),
		env.GetName(),
		metav1.GetOptions{},
	)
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

func TestPendingSlotSweep(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	aged := func(lease *coordinationv1.Lease, age time.Duration) *coordinationv1.Lease {
		lease.CreationTimestamp = metav1.NewTime(now.Add(-age))
		return lease
	}
	owned := aged(slotLease("go", 3, "gone"), time.Hour)
	owned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: executionAPIGroup, Kind: executionEnvKind, Name: "gone", UID: "old",
	}}
	foreign := aged(slotLease("go", 0, "foreign"), time.Hour)
	foreign.Name = "foreign-slot-0"
	kube := kubefake.NewSimpleClientset(
		aged(slotLease("go", 0, "env"), time.Hour),
		aged(slotLease("go", 1, "young"), time.Minute),
		aged(slotLease("go", 2, "stale"), slotPendingGrace),
		owned,
		foreign,
		aged(slotLease("dropped", 0, "env"), time.Hour),
		aged(slotLease("dropped", 1, "fresh"), time.Minute),
	)
	env := lifecycleAdminEnvironment(3, []any{})
	if err := testSlots(environmentClient(env), kube).sweep(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	got := profileSlots(t, kube)
	if !slices.Equal(got, []string{"env", "foreign", "gone", "young"}) {
		t.Fatalf("swept slots = %v", got)
	}
	dropped := slotLeases(t, kube, "dropped")
	if len(dropped) != 1 || dropped[0].Name != slotName("dropped", 1) {
		t.Fatalf("slots of a dropped template = %v", dropped)
	}
	adopted, err := kube.CoordinationV1().Leases("ns").Get(
		t.Context(),
		slotName("go", 0),
		metav1.GetOptions{},
	)
	refs := adopted.OwnerReferences
	if err != nil || len(refs) != 1 || refs[0].UID != types.UID("env-uid") {
		t.Fatalf("pending slot not adopted: %v %v", adopted, err)
	}
}

func legacyLedger(raw string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: legacyLedgerName("go"), Namespace: "ns"},
		Data:       map[string]string{legacySlotsKey: raw},
	}
}

func TestLegacyLedgerMigratesWithoutLoss(t *testing.T) {
	kube := kubefake.NewSimpleClientset(
		legacyLedger(`["exec-a","exec-b","exec-c"]`),
		slotLease("go", 1, "exec-a"),
	)
	r := NewReconciler(environmentClient(), kube, "ns", testProfiles())
	t.Cleanup(r.queue.ShutDown)
	for range 2 {
		if err := r.migrateSlotLedgers(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := profileSlots(t, kube)
	if !slices.Equal(got, []string{"exec-a", "exec-b", "exec-c"}) {
		t.Fatalf("migrated slots = %v", got)
	}
	_, err := kube.CoreV1().ConfigMaps("ns").Get(
		t.Context(),
		legacyLedgerName("go"),
		metav1.GetOptions{},
	)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("legacy ledger kept: %v", err)
	}
}

func TestLegacyLedgerMigrationGatesInitialize(t *testing.T) {
	for raw, valid := range map[string]bool{`["exec-a"]`: true, `["a","a"]`: false} {
		t.Run(raw, func(t *testing.T) {
			kube := profileResourceClient()
			if err := kube.Tracker().Add(legacyLedger(raw)); err != nil {
				t.Fatal(err)
			}
			r := NewReconciler(environmentClient(), kube, "ns", testProfiles())
			err := r.Initialize(t.Context())
			if valid {
				if err != nil || !r.Ready() {
					t.Fatalf("valid ledger blocked initialization: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "capacity migration") || r.Ready() {
				t.Fatalf("malformed ledger initialized: %v", err)
			}
			cm, err := kube.CoreV1().ConfigMaps("ns").Get(
				t.Context(),
				legacyLedgerName("go"),
				metav1.GetOptions{},
			)
			if err != nil || cm.Data[legacySlotsKey] != raw {
				t.Fatalf("malformed ledger changed: %v %v", cm, err)
			}
		})
	}
}

func TestMalformedLegacyLedgerBlocksMigration(t *testing.T) {
	for _, raw := range []string{"null", "{}", "[1]", `[""]`, `["Bad-ID"]`, `["a","a"]`} {
		t.Run(raw, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset(legacyLedger(raw))
			r := NewReconciler(environmentClient(), kube, "ns", testProfiles())
			t.Cleanup(r.queue.ShutDown)
			if err := r.migrateSlotLedgers(t.Context()); err == nil {
				t.Fatal("malformed ledger migrated")
			}
			if _, err := kube.CoreV1().ConfigMaps("ns").Get(
				t.Context(),
				legacyLedgerName("go"),
				metav1.GetOptions{},
			); err != nil {
				t.Fatalf("malformed ledger deleted: %v", err)
			}
			if got := profileSlots(t, kube); len(got) != 0 {
				t.Fatalf("slots = %v", got)
			}
		})
	}
}
