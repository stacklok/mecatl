package executioncontroller

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stacklok/mecatl/engine/port"
)

// reconcilerOperationID is deterministic per incarnation and kind so retries
// and peer replicas converge on one operation.
func reconcilerOperationID(env *unstructured.Unstructured, kind string) string {
	return "reconciler/" + kind + "/" + string(env.GetUID())
}

// reclaimRetiredWorkspace admits DeleteRetiredEnvironment for a retired,
// unreferenced environment whose revision sets workspaceRetention: Delete.
func (r *Reconciler) reclaimRetiredWorkspace(
	ctx context.Context,
	env *unstructured.Unstructured,
) error {
	if !retiredWorkspaceReclaimable(env) || r.profiles.retainsWorkspace(env) {
		return nil
	}
	q := adminLifecycleRequest{
		ExpectedPVCUID: textNested(env.Object, statusField, "pvc", "uid"),
		OperationID:    reconcilerOperationID(env, deleteRetiredEnvironment),
	}
	admitted := false
	err := r.updateStatus(ctx, env, func(o *unstructured.Unstructured) error {
		admitted = false
		if o.GetUID() == env.GetUID() && ownsRetiredDeletion(o, q) {
			return nil
		}
		if o.GetUID() != env.GetUID() || !runtimeObservationMatches(o, env) {
			return lifecycleConflict()
		}
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		if !retiredWorkspaceReclaimable(o) || r.profiles.retainsWorkspace(o) {
			return nil
		}
		admitted = true
		return admitRetiredDeletion(o, q, r.now())
	})
	if err == nil && admitted {
		r.diagnostics.Log(ctx, port.LevelInfo, "retired workspace deletion admitted",
			"environment", env.GetName(), "operationID", q.OperationID)
	}
	return err
}

func ownsRetiredDeletion(o *unstructured.Unstructured, q adminLifecycleRequest) bool {
	op, _, _ := unstructured.NestedMap(o.Object, statusField, "lifecycleOperation")
	return text(op, "id") == q.OperationID && text(op, "type") == deleteRetiredEnvironment &&
		text(op, "expectedPVCUID") == q.ExpectedPVCUID &&
		textNested(o.Object, statusField, "pvc", "uid") == q.ExpectedPVCUID
}

func retiredWorkspaceReclaimable(o *unstructured.Unstructured) bool {
	refs, err := referenceRecords(o)
	return err == nil && len(refs) == 0 &&
		o.GetUID() != "" && o.GetDeletionTimestamp() == nil &&
		conditionTrue(o, "Retired") && conditionTrue(o, "ExecutorTerminated") &&
		textNested(o.Object, statusField, "fenceState") == fenceHealthy &&
		textNested(o.Object, statusField, "activeRun", "claimID") == "" &&
		textNested(o.Object, statusField, "pvc", "uid") != "" &&
		!hasLifecycleOperation(o)
}

func hasLifecycleOperation(o *unstructured.Unstructured) bool {
	_, found, _ := unstructured.NestedFieldNoCopy(o.Object, statusField, "lifecycleOperation")
	return found
}
