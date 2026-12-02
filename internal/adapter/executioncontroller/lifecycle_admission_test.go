package executioncontroller

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stacklok/mecatl/internal/executionenv"
)

// Reconciler callers carry only the status identity and an operation ID.
func reconcilerLifecycleRequest() adminLifecycleRequest {
	return adminLifecycleRequest{
		ExpectedEpoch:  4,
		ExpectedPodUID: "pod-uid",
		ExpectedPVCUID: "pvc-uid",
		OperationID:    "env-uid",
	}
}

func addPublishedReference(o *unstructured.Unstructured) {
	_ = setReferenceRecords(o, []referenceRecord{{
		BindingID:   "binding",
		State:       executionenv.ReferencePublished,
		OperationID: "bind",
		CreatedAt:   time.Now(),
	}})
}

func requireAdmissionCode(t *testing.T, name string, err error, code executionenv.ErrorCode) {
	t.Helper()
	var controlled *executionenv.Error
	if !errors.As(err, &controlled) || controlled.Code != code {
		t.Fatalf("%s: err=%v, want %s", name, err, code)
	}
}

func TestAdmitLifecycleWithoutAdministratorSubject(t *testing.T) {
	now := time.Now().UTC()
	q := reconcilerLifecycleRequest()
	env := lifecycleAdminEnvironment(3, []any{})
	_ = unstructured.SetNestedField(env.Object, "someone-else", "spec", "clientHash")
	if err := admitLifecycle(env, q, "RetireEnvironment", true, now, "reconciler"); err != nil {
		t.Fatal(err)
	}
	op, _, _ := unstructured.NestedMap(env.Object, "status", "lifecycleOperation")
	if text(op, "id") != q.OperationID || text(op, "type") != "RetireEnvironment" ||
		text(op, "phase") != "Quiescing" || intNested(op, "expectedEpoch") != 4 {
		t.Fatalf("operation=%v", op)
	}
	conditions, _, _ := unstructured.NestedSlice(env.Object, "status", "conditions")
	ready := conditions[0].(map[string]any)
	if !conditionFalseFor(env, "Ready", "Quiescing") || text(ready, "message") != "reconciler" {
		t.Fatalf("ready=%v", ready)
	}
	recorded := env.DeepCopy()
	if err := admitLifecycle(env, q, "RetireEnvironment", true, now, "replay"); err != nil ||
		!reflect.DeepEqual(recorded.Object, env.Object) {
		t.Fatalf("replay err=%v changed status", err)
	}
	other := q
	other.OperationID = "other"
	err := admitLifecycle(env, other, "RetireEnvironment", true, now, "reconciler")
	requireAdmissionCode(t, "concurrent operation", err, executionenv.CodeConflict)
	referenced := lifecycleAdminEnvironment(3, []any{})
	addPublishedReference(referenced)
	if err := admitLifecycle(referenced, q, "ReplaceExecutor", false, now, "replace"); err != nil {
		t.Fatalf("replacement with references: %v", err)
	}
}

func TestAdmitLifecycleRejectsUnsafeEnvironments(t *testing.T) {
	now := time.Now().UTC()
	cases := map[string]struct {
		mutate func(*unstructured.Unstructured, *adminLifecycleRequest)
		code   executionenv.ErrorCode
	}{
		"missing identity": {func(_ *unstructured.Unstructured, q *adminLifecycleRequest) {
			q.ExpectedPodUID = ""
		}, executionenv.CodeInvalidArgument},
		"stale epoch": {func(_ *unstructured.Unstructured, q *adminLifecycleRequest) {
			q.ExpectedEpoch = 3
		}, executionenv.CodeConflict},
		"stale pvc": {func(_ *unstructured.Unstructured, q *adminLifecycleRequest) {
			q.ExpectedPVCUID = "old"
		}, executionenv.CodeConflict},
		"fenced": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			_ = unstructured.SetNestedField(o.Object, "FenceUnknown", "status", "fenceState")
		}, executionenv.CodeConflict},
		"live run": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			_ = unstructured.SetNestedField(o.Object, "claim", "status", "activeRun", "claimID")
		}, executionenv.CodeConflict},
		"never ready": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			setConditionObject(o, "Ready", false, "Provisioning", "pending")
		}, executionenv.CodeConflict},
		"referenced": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			addPublishedReference(o)
		}, executionenv.CodeConflict},
		"invalid references": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			unstructured.RemoveNestedField(o.Object, "status", "references")
		}, executionenv.CodeConflict},
		"retired by other": {func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			setConditionObject(o, "Retired", true, "WorkspaceRetained", "retained")
		}, executionenv.CodeConflict},
	}
	for name, tc := range cases {
		env := lifecycleAdminEnvironment(3, []any{})
		q := reconcilerLifecycleRequest()
		tc.mutate(env, &q)
		before := env.DeepCopy()
		err := admitLifecycle(env, q, "RetireEnvironment", true, now, "reconciler")
		requireAdmissionCode(t, name, err, tc.code)
		if textNested(env.Object, "status", "lifecycleOperation", "id") != "" ||
			!reflect.DeepEqual(before.Object, env.Object) {
			t.Fatalf("%s: rejected admission mutated status", name)
		}
	}
}

func TestAdmitRetiredDeletionWithoutAdministratorSubject(t *testing.T) {
	now := time.Now().UTC()
	q := reconcilerLifecycleRequest()
	retired := func() *unstructured.Unstructured {
		env := lifecycleAdminEnvironment(3, []any{})
		setConditionObject(env, "Retired", true, "WorkspaceRetained", "retained")
		setConditionObject(env, "ExecutorTerminated", true, "TerminalPodProof", "proved")
		setConditionObject(env, "Ready", false, "Retained", "retained")
		return env
	}
	env := retired()
	if err := admitRetiredDeletion(env, q, now); err != nil {
		t.Fatal(err)
	}
	recorded := env.DeepCopy()
	if err := admitRetiredDeletion(env, q, now.Add(time.Second)); err != nil ||
		!reflect.DeepEqual(recorded.Object, env.Object) {
		t.Fatalf("replay err=%v changed status", err)
	}
	op, _, _ := unstructured.NestedMap(env.Object, "status", "lifecycleOperation")
	if text(op, "type") != deleteRetiredEnvironment || text(op, "phase") != "DeletingPVC" ||
		text(op, "expectedPVCUID") != q.ExpectedPVCUID {
		t.Fatalf("operation=%v", op)
	}
	other := q
	other.OperationID = "other"
	requireAdmissionCode(
		t,
		"concurrent operation",
		admitRetiredDeletion(env, other, now),
		executionenv.CodeConflict,
	)
	cases := map[string]func(*unstructured.Unstructured, *adminLifecycleRequest){
		"missing pvc uid": func(_ *unstructured.Unstructured, q *adminLifecycleRequest) {
			q.ExpectedPVCUID = ""
		},
		"stale pvc": func(_ *unstructured.Unstructured, q *adminLifecycleRequest) {
			q.ExpectedPVCUID = "old"
		},
		"not retired": func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			setConditionObject(o, "Retired", false, "Active", "active")
		},
		"not terminated": func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			setConditionObject(o, "ExecutorTerminated", false, "Running", "running")
		},
		"referenced": func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			addPublishedReference(o)
		},
		"live run": func(o *unstructured.Unstructured, _ *adminLifecycleRequest) {
			_ = unstructured.SetNestedField(o.Object, "claim", "status", "activeRun", "claimID")
		},
	}
	for name, mutate := range cases {
		env := retired()
		q := reconcilerLifecycleRequest()
		mutate(env, &q)
		want := executionenv.CodeConflict
		if q.ExpectedPVCUID == "" {
			want = executionenv.CodeInvalidArgument
		}
		requireAdmissionCode(t, name, admitRetiredDeletion(env, q, now), want)
		if textNested(env.Object, "status", "lifecycleOperation", "id") != "" {
			t.Fatalf("%s: rejected deletion recorded an operation", name)
		}
	}
}
