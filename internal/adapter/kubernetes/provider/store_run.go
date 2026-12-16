//nolint:revive // Private store methods implement adapter-only lifecycle interfaces.
package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func boundedRunTTL(ttl time.Duration) (time.Duration, error) {
	if ttl < kubernetes.MinRunTTL || ttl > kubernetes.MaxRunTTL {
		return 0, &kubernetes.Error{Code: kubernetes.CodeInvalidArgument, Message: "run claim ttl is outside the operator bound"}
	}
	return ttl, nil
}

func generationMatches(o *unstructured.Unstructured, generation uint64) bool {
	return generation > 0 && generation <= math.MaxInt64 && intNested(o.Object, "status", "grantGeneration") == int64(generation)
}

func (s *Store) validateRunClaim(
	ctx context.Context,
	client string,
	owner string,
	rc kubernetes.RequestContext,
) (*unstructured.Unstructured, error) {
	o, err := s.currentRunClaim(ctx, client, owner, rc)
	if err != nil {
		return nil, err
	}
	grantedEpoch := intNested(o.Object, "status", "activeRun", "epoch")
	if grantedEpoch != int64(rc.Epoch) { //nolint:gosec // currentRunClaim bounds rc.Epoch.
		return nil, errRunClaimNotCurrent
	}
	refs, err := referenceRecords(o)
	if err != nil {
		return nil, err
	}
	if !publishedReference(refs, rc.BindingID) ||
		textNested(o.Object, "spec", "desired") != activeDesired ||
		!conditionTrue(o, "Ready") ||
		textNested(o.Object, "status", "fenceState") != fenceHealthy {
		return nil, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: "run binding is not ready",
		}
	}
	if err := s.clientPolicyRefusal(ctx, client, o); err != nil {
		return nil, err
	}
	return o, nil
}

// RecheckAuthority reports whether a forwarded call's authority ended: the
// environment, its template, the run claim, or the client's policy. Unlike
// ExecutorRoute it ignores whether a new call could be routed, so reference
// release, readiness, fencing, and lifecycle work leave the call running.
func (s *Store) RecheckAuthority(
	ctx context.Context,
	client string,
	owner string,
	rc kubernetes.RequestContext,
) error {
	o, err := s.currentRunClaim(ctx, client, owner, rc)
	if err != nil {
		return err
	}
	// Replicas started with the revised template file report revocation here.
	if conditionFalseFor(o, "Ready", "InvalidTemplate") {
		return &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: templateRevokedMessage,
		}
	}
	return s.clientPolicyRefusal(ctx, client, o)
}

//nolint:gocyclo // Every durable claim precondition is checked.
func (s *Store) currentRunClaim(
	ctx context.Context,
	client string,
	owner string,
	rc kubernetes.RequestContext,
) (*unstructured.Unstructured, error) {
	if rc.Epoch == 0 || rc.Epoch > math.MaxInt64 || rc.GrantGeneration == 0 || rc.GrantGeneration > math.MaxInt64 {
		return nil, &kubernetes.Error{
			Code:    kubernetes.CodeInvalidArgument,
			Message: "run claim identity is invalid",
		}
	}
	o, err := recheckRead(
		ctx,
		environmentRead(rc.Environment.ID),
		func() (*unstructured.Unstructured, error) {
			return s.resources.Get(ctx, rc.Environment.ID, metav1.GetOptions{})
		},
	)
	if err != nil {
		refusal := &kubernetes.Error{
			Code:    kubernetes.CodeNotFound,
			Message: environmentNotFoundMessage,
		}
		if !apierrors.IsNotFound(err) {
			return nil, &unconfirmedRefusal{refusal}
		}
		return nil, refusal
	}
	if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) {
		return nil, &kubernetes.Error{
			Code:    kubernetes.CodeNotFound,
			Message: environmentNotFoundMessage,
		}
	}
	if err := requireCurrentSchema(o); err != nil {
		return nil, err
	}
	if s.profiles.isRevoked(o) {
		return nil, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: templateRevokedMessage,
		}
	}
	claim, _, expiry, ok := activeRunFrom(o)
	if !ok || !s.now().Before(expiry) || claim.Environment != rc.Environment || claim.BindingID != rc.BindingID || claim.RunID != rc.RunID || claim.ClaimID != rc.ClaimID || claim.Epoch != rc.Epoch || claim.GrantGeneration != rc.GrantGeneration || !generationMatches(o, rc.GrantGeneration) {
		return nil, errRunClaimNotCurrent
	}
	return o, nil
}

type environmentRead string

func conditionFalseFor(o *unstructured.Unstructured, name, reason string) bool {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if ok && text(m, "type") == name {
			return text(m, "status") == "False" && text(m, "reason") == reason
		}
	}
	return false
}

// unconfirmedRefusal is a refusal because authorization state could not be read.
type unconfirmedRefusal struct{ refusal *kubernetes.Error }

func (e *unconfirmedRefusal) Error() string { return e.refusal.Error() }
func (e *unconfirmedRefusal) Unwrap() error { return e.refusal }

func unconfirmed(err error) bool {
	var u *unconfirmedRefusal
	return errors.As(err, &u)
}

func (s *Store) clientPolicyCurrent(
	ctx context.Context,
	client string,
	o *unstructured.Unstructured,
) bool {
	return s.clientPolicyRefusal(ctx, client, o) == nil
}

func (s *Store) clientPolicyRefusal(
	ctx context.Context,
	client string,
	o *unstructured.Unstructured,
) error {
	if s.security == nil {
		return nil
	}
	refusal := &kubernetes.Error{
		Code:    kubernetes.CodeNotReady,
		Message: "client policy is unavailable or revoked",
	}
	chain, _, err := clientCertificates(ctx)
	if err != nil {
		return refusal
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, policy, err := s.security.authorize(checkCtx, chain)
	if errors.Is(err, errAuthorityUnavailable) {
		return &unconfirmedRefusal{refusal}
	}
	if err != nil || id != client || !policy.MayAttestOwner ||
		!slices.Contains(policy.ExecutionTemplates, textNested(o.Object, "spec", "templateID")) {
		return refusal
	}
	return nil
}

func activeRunFrom(o *unstructured.Unstructured) (kubernetes.RunClaim, string, time.Time, bool) {
	m, found, _ := unstructured.NestedMap(o.Object, "status", "activeRun")
	if !found {
		return kubernetes.RunClaim{}, "", time.Time{}, false
	}
	expires, err := time.Parse(time.RFC3339Nano, text(m, "expiresAt"))
	epoch, epochOK := epochValue(o)
	generationValue := intNested(m, "grantGeneration")
	if generationValue <= 0 {
		return kubernetes.RunClaim{}, "", time.Time{}, false
	}
	generation := uint64(generationValue) //nolint:gosec // positivity is checked immediately above.
	claim := kubernetes.RunClaim{Environment: kubernetes.EnvironmentRef{ID: o.GetName(), Revision: textNested(o.Object, "spec", "revision")}, BindingID: text(m, "bindingID"), RunID: text(m, "runID"), ClaimID: text(m, "claimID"), Epoch: epoch, GrantGeneration: generation, ExpiresAt: expires}
	ownerHash, clientHash := textNested(o.Object, "spec", "ownerHash"), textNested(o.Object, "spec", "clientHash")
	return claim, text(m, operationIDField), expires, err == nil && epochOK && generation > 0 && claim.BindingID != "" && claim.RunID != "" && claim.ClaimID != "" &&
		ownerHash != "" && clientHash != "" && text(m, "ownerHash") == ownerHash && text(m, "clientHash") == clientHash
}

//nolint:gocyclo // Run ownership admission keeps every CAS precondition in one auditable transition.
func (s *Store) AcquireRun(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, runID, operationID string, ttl time.Duration) (kubernetes.RunClaim, error) {
	ttl, err := boundedRunTTL(ttl)
	if err != nil {
		return kubernetes.RunClaim{}, err
	}
	var out kubernetes.RunClaim
	replacing := false
	err = s.retryUpdateStatusRaw(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		replacing = false
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		if s.profiles.isRevoked(o) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: templateRevokedMessage}
		}
		if !s.clientPolicyCurrent(ctx, client, o) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "client policy is unavailable or revoked"}
		}
		if textNested(o.Object, "status", "lifecycleOperation", "type") == replaceExecutor &&
			textNested(o.Object, "status", "fenceState") == fenceHealthy &&
			textNested(o.Object, "spec", "desired") == activeDesired {
			replacingRefs, replacingErr := referenceRecords(o)
			if replacingErr != nil {
				return replacingErr
			}
			if !publishedReference(replacingRefs, binding) {
				return &kubernetes.Error{
					Code:    kubernetes.CodeNotFound,
					Message: "published reference not found",
				}
			}
			return errExecutorReplacing
		}
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		refs, parseErr := referenceRecords(o)
		if parseErr != nil {
			return parseErr
		}
		if !publishedReference(refs, binding) {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "published reference not found"}
		}
		if textNested(o.Object, "spec", "desired") != activeDesired || !conditionTrue(o, "Ready") || textNested(o.Object, "status", "fenceState") != fenceHealthy {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "environment is not ready"}
		}
		if current, currentOp, expires, found := activeRunFrom(o); found {
			if current.BindingID == binding && current.RunID == runID && currentOp == operationID {
				if !generationMatches(o, current.GrantGeneration) {
					return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run claim was revoked"}
				}
				out = current
				return nil
			}
			if s.now().Before(expires) {
				return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment has an active run"}
			}
		}
		var upgradeErr error
		replacing, upgradeErr = s.upgradeForRun(ctx, o)
		if replacing || upgradeErr != nil {
			return upgradeErr
		}
		epoch, ok := epochValue(o)
		if !ok || epoch >= math.MaxInt64 {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment epoch is invalid"}
		}
		epoch++
		epochStatus := int64(epoch) //nolint:gosec // the persisted epoch was checked below MaxInt64 before increment.
		claimID, idErr := randomID()
		if idErr != nil {
			return idErr
		}
		expires := s.now().Add(ttl)
		generation := intNested(o.Object, "status", "grantGeneration")
		if generation <= 0 {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "grant generation is invalid"}
		}
		if setErr := unstructured.SetNestedField(o.Object, epochStatus, "status", "epoch"); setErr != nil {
			return setErr
		}
		if setErr := unstructured.SetNestedMap(o.Object, map[string]any{"bindingID": binding, "runID": runID, "claimID": claimID, operationIDField: operationID, "ownerHash": owner, "clientHash": hashText(client), "epoch": epochStatus, "grantGeneration": generation, "expiresAt": expires.Format(time.RFC3339Nano)}, "status", "activeRun"); setErr != nil {
			return setErr
		}
		out = kubernetes.RunClaim{Environment: ref, BindingID: binding, RunID: runID, ClaimID: claimID, Epoch: epoch, GrantGeneration: uint64(generation), ExpiresAt: expires}
		return nil
	})
	if err == nil && replacing {
		return kubernetes.RunClaim{}, errExecutorReplacing
	}
	return out, err
}

func renewFingerprint(ref kubernetes.EnvironmentRef, client, owner string, req kubernetes.RunClaimRequest) string {
	return fingerprint(ref.ID, ref.Revision, client, owner, req.BindingID, req.RunID, req.ClaimID, fmt.Sprint(req.Epoch), fmt.Sprint(req.GrantGeneration), req.TTL.String())
}

func replayRenewReceipt(o *unstructured.Unstructured, operationID, requestFingerprint string, now time.Time, claim kubernetes.RunClaim) (kubernetes.RunClaim, bool, error) {
	receipts, _, err := unstructured.NestedSlice(o.Object, "status", "renewReceipts")
	if err != nil {
		return kubernetes.RunClaim{}, false, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run renewal receipts are invalid"}
	}
	for _, raw := range receipts {
		receipt, ok := raw.(map[string]any)
		if !ok || text(receipt, operationIDField) != operationID {
			continue
		}
		if text(receipt, "fingerprint") != requestFingerprint {
			return kubernetes.RunClaim{}, true, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run renewal operation conflicts"}
		}
		expires, parseErr := time.Parse(time.RFC3339Nano, text(receipt, "expiresAt"))
		if parseErr != nil || !now.Before(expires) {
			return kubernetes.RunClaim{}, true, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run renewal receipt is expired"}
		}
		claim.ExpiresAt = expires
		return claim, true, nil
	}
	return kubernetes.RunClaim{}, false, nil
}

func appendRenewReceipt(o *unstructured.Unstructured, operationID, requestFingerprint string, expires time.Time) error {
	receipts, _, err := unstructured.NestedSlice(o.Object, "status", "renewReceipts")
	if err != nil {
		return err
	}
	receipts = append(receipts, map[string]any{operationIDField: operationID, "fingerprint": requestFingerprint, "expiresAt": expires.Format(time.RFC3339Nano)})
	if len(receipts) > 32 {
		receipts = receipts[len(receipts)-32:]
	}
	return unstructured.SetNestedSlice(o.Object, receipts, "status", "renewReceipts")
}

func (s *Store) RenewRun(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner string, req kubernetes.RunClaimRequest) (kubernetes.RunClaim, error) {
	ttl, err := boundedRunTTL(req.TTL)
	if err != nil {
		return kubernetes.RunClaim{}, err
	}
	requestFingerprint := renewFingerprint(ref, client, owner, req)
	var out kubernetes.RunClaim
	err = s.retryUpdateStatusRaw(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		if s.profiles.isRevoked(o) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: templateRevokedMessage}
		}
		if !s.clientPolicyCurrent(ctx, client, o) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "client policy is unavailable or revoked"}
		}
		cur, _, expiry, ok := activeRunFrom(o)
		if !ok || cur.Environment != ref || cur.BindingID != req.BindingID || cur.RunID != req.RunID || cur.ClaimID != req.ClaimID || cur.Epoch != req.Epoch || cur.GrantGeneration != req.GrantGeneration || !generationMatches(o, req.GrantGeneration) {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run claim mismatch"}
		}
		if replay, found, replayErr := replayRenewReceipt(o, req.OperationID, requestFingerprint, s.now(), cur); found {
			out = replay
			return replayErr
		}
		if !s.now().Before(expiry) {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run claim mismatch"}
		}
		expires := s.now().Add(ttl)
		m, _, _ := unstructured.NestedMap(o.Object, "status", "activeRun")
		m["expiresAt"] = expires.Format(time.RFC3339Nano)
		if setErr := unstructured.SetNestedMap(o.Object, m, "status", "activeRun"); setErr != nil {
			return setErr
		}
		if setErr := appendRenewReceipt(o, req.OperationID, requestFingerprint, expires); setErr != nil {
			return setErr
		}
		cur.ExpiresAt = expires
		out = cur
		return nil
	})
	return out, err
}

func (s *Store) ReleaseRun(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner string, req kubernetes.RunClaimRequest) error {
	return s.retryUpdateStatusRaw(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		cur, _, _, ok := activeRunFrom(o)
		if !ok {
			return nil
		}
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		if cur.Environment != ref || cur.BindingID != req.BindingID || cur.RunID != req.RunID || cur.ClaimID != req.ClaimID || cur.Epoch != req.Epoch || cur.GrantGeneration != req.GrantGeneration || !generationMatches(o, req.GrantGeneration) {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "run claim mismatch"}
		}
		unstructured.RemoveNestedField(o.Object, "status", "activeRun")
		return nil
	})
}

// FenceOutcomeUnknown fences env while pin's Pod is still its executor: a
// replaced or deleted executor was proven terminated first.
func (s *Store) FenceOutcomeUnknown(ctx context.Context, env string, pin ExecutorPin) error {
	err := s.retryUpdateStatusRaw(ctx, env, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, statusField, "pod", "uid") != pin.PodUID {
			return errExecutorPodReplaced
		}
		_ = unstructured.SetNestedField(o.Object, fenceUnknown, statusField, "fenceState")
		setConditionObject(o, "Ready", false, fenceUnknown, "a command's outcome is unknown")
		return nil
	})
	var controlled *kubernetes.Error
	if errors.Is(err, errExecutorPodReplaced) ||
		errors.As(err, &controlled) && controlled.Code == kubernetes.CodeNotFound {
		return nil
	}
	return err
}
