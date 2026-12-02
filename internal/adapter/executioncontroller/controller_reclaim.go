package executioncontroller

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stacklok/mecatl/engine/port"
)

// reconcilerOperationID is deterministic per incarnation and kind so retries
// and peer replicas converge on one operation.
func reconcilerOperationID(env *unstructured.Unstructured, kind string) string {
	return "reconciler/" + kind + "/" + string(env.GetUID())
}

// reclaimRetiredWorkspace admits DeleteRetiredEnvironment for a retired,
// unreferenced environment whose revision uses workspaceRetention: Delete.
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

const (
	reclaimBlocked    = "ReclaimBlocked"
	autoRetireMessage = "last reference removed; retiring the executor, then its workspace"
)

var reclaimBlockers = map[string]string{
	"TemplateRevoked": "template revision is revoked or mismatched; " +
		"an administrator retires it and deletes its workspace",
	"ExecutorFenced":   "executor state is fenced; retirement follows an administrator's recovery",
	"ExecutorNotReady": "executor is not ready; retirement waits until it is ready or has terminated",
	"RunClaimUnusable": "an expired run claim from an earlier epoch or grant generation remains",
}

// unreferencedRetirement is the reconciler's verdict for an environment.
type unreferencedRetirement struct {
	admit   bool
	wait    time.Duration
	blocker string
}

// reconcileUnreferenced admits RetireEnvironment for a healthy, idle,
// unreferenced environment whose revision uses workspaceRetention: Delete, and
// otherwise maintains ReclaimBlocked.
func (r *Reconciler) reconcileUnreferenced(
	ctx context.Context,
	observed *unstructured.Unstructured,
) error {
	candidate := r.profiles.declaresWorkspaceDelete(observed) && unreferenced(observed) &&
		(!hasLifecycleOperation(observed) || isFenced(observed))
	if !candidate && !conditionPresent(observed, reclaimBlocked) {
		return nil
	}
	var verdict unreferencedRetirement
	var q adminLifecycleRequest
	_, err := r.updateStoredStatus(ctx, observed, func(o *unstructured.Unstructured) error {
		verdict = unreferencedRetirement{}
		if o.GetUID() != observed.GetUID() || requireCurrentSchema(o) != nil {
			return nil
		}
		now := r.now()
		verdict, q = r.unreferencedRetirement(o, now)
		if !verdict.admit {
			setReclaimBlocked(o, verdict.blocker)
			return nil
		}
		removeConditionObject(o, reclaimBlocked)
		return admitLifecycle(o, q, "RetireEnvironment", true, now, autoRetireMessage)
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if verdict.wait > 0 {
		r.queue.AddAfter(observed.GetName(), verdict.wait)
	}
	if verdict.admit {
		r.diagnostics.Log(
			ctx,
			port.LevelInfo,
			"unreferenced environment retirement admitted",
			"environment",
			observed.GetName(),
			"operationID",
			q.OperationID,
		)
	}
	return nil
}

func (r *Reconciler) unreferencedRetirement(
	o *unstructured.Unstructured,
	now time.Time,
) (unreferencedRetirement, adminLifecycleRequest) {
	var q adminLifecycleRequest
	if !r.profiles.declaresWorkspaceDelete(o) || !unreferenced(o) ||
		o.GetDeletionTimestamp() != nil ||
		textNested(o.Object, "spec", "desired") != activeDesired {
		return unreferencedRetirement{}, q
	}
	switch {
	case hasLifecycleOperation(o) && isFenced(o):
		return unreferencedRetirement{blocker: "ExecutorFenced"}, q
	case hasLifecycleOperation(o):
		return unreferencedRetirement{}, q
	case r.profiles.isRevoked(o):
		return unreferencedRetirement{blocker: "TemplateRevoked"}, q
	case isFenced(o):
		return unreferencedRetirement{blocker: "ExecutorFenced"}, q
	case conditionTrue(o, "Retired"):
		return unreferencedRetirement{}, q
	}
	epoch, _ := epochValue(o)
	q = adminLifecycleRequest{
		ExpectedEpoch:  epoch,
		ExpectedPodUID: textNested(o.Object, statusField, "pod", "uid"),
		ExpectedPVCUID: textNested(o.Object, statusField, "pvc", "uid"),
		OperationID:    reconcilerOperationID(o, "RetireEnvironment"),
	}
	identityErr := exactLifecycleIdentity(q)
	// Recovered executors stay unready; exact termination proof admits them.
	if !conditionTrue(o, "Ready") &&
		(identityErr != nil || !exactTerminationProofMatches(o, q)) {
		return unreferencedRetirement{blocker: "ExecutorNotReady"}, q
	}
	if o.GetUID() == "" || identityErr != nil {
		return unreferencedRetirement{}, q
	}
	if textNested(o.Object, statusField, "activeRun", "claimID") != "" {
		if _, _, expiry, ok := activeRunFrom(o); ok && now.Before(expiry) {
			return unreferencedRetirement{wait: expiry.Sub(now)}, q
		}
		if !expiredLifecycleClaimMatches(o, q, now) {
			return unreferencedRetirement{blocker: "RunClaimUnusable"}, q
		}
	}
	return unreferencedRetirement{admit: true}, q
}

func isFenced(o *unstructured.Unstructured) bool {
	return textNested(o.Object, statusField, "fenceState") != fenceHealthy
}

func unreferenced(o *unstructured.Unstructured) bool {
	refs, err := referenceRecords(o)
	return err == nil && len(refs) == 0
}

func setReclaimBlocked(o *unstructured.Unstructured, blocker string) {
	if blocker == "" {
		removeConditionObject(o, reclaimBlocked)
		return
	}
	setConditionObject(o, reclaimBlocked, true, blocker, reclaimBlockers[blocker])
}

func conditionPresent(o *unstructured.Unstructured, name string) bool {
	conds, _, _ := unstructured.NestedSlice(o.Object, statusField, "conditions")
	for _, raw := range conds {
		if m, ok := raw.(map[string]any); ok && text(m, "type") == name {
			return true
		}
	}
	return false
}

func removeConditionObject(o *unstructured.Unstructured, name string) {
	if !conditionPresent(o, name) {
		return
	}
	conds, _, _ := unstructured.NestedSlice(o.Object, statusField, "conditions")
	kept := make([]any, 0, len(conds))
	for _, raw := range conds {
		if m, ok := raw.(map[string]any); !ok || text(m, "type") != name {
			kept = append(kept, raw)
		}
	}
	_ = unstructured.SetNestedSlice(o.Object, kept, statusField, "conditions")
}
