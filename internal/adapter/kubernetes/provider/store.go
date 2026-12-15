//nolint:revive // Private store methods implement adapter-only lifecycle interfaces.
package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/buildinfo"
)

// ExecutionEnvironmentGVR identifies the private execution-environment CRD.
var ExecutionEnvironmentGVR = schema.GroupVersionResource{Group: "execution.mecatl.dev", Version: "v1alpha1", Resource: "executionenvironments"}

const (
	maxReferences              = 64
	environmentNotFoundMessage = "environment not found"
	currentSchemaVersion       = int64(3)
	transitioningMessage       = "environment is transitioning"
	templateRevokedMessage     = "execution template revoked or missing"
	operationIDField           = "operationID"
	activeDesired              = "Active"
)

// Store persists authorization and fencing state in ExecutionEnvironment status.
type Store struct {
	resources dynamic.ResourceInterface
	profiles  *Profiles
	kube      clientset.Interface
	security  *SecurityManager
	namespace string
	now       func() time.Time
	buildID   string
}

// NewStore constructs a namespace-scoped execution state store.
func NewStore(client dynamic.Interface, namespace string, profiles *Profiles) *Store {
	return &Store{
		resources: client.Resource(ExecutionEnvironmentGVR).Namespace(namespace),
		profiles:  profiles,
		namespace: namespace,
		now:       func() time.Time { return time.Now().UTC() },
		buildID:   buildinfo.BuildID,
	}
}

// WithKubeClient enables provider-owned executor and retained-volume lifecycle operations.
func (s *Store) WithKubeClient(kube clientset.Interface) *Store {
	s.kube = kube
	return s
}

// WithSecurityManager fences active work when its client loses current policy authority.
func (s *Store) WithSecurityManager(security *SecurityManager) *Store {
	s.security = security
	return s
}

// EnsurePendingOwnedRevision binds an exact eligible definition and admits the
// requested capabilities against it. Repeated requests for the final binding ID
// must supply the same revision, fingerprint, and admitted capability set.
func (s *Store) EnsurePendingOwnedRevision(
	ctx context.Context,
	client string,
	expectedOwnerHash string,
	owner kubernetes.Owner,
	binding string,
	id string,
	revision string,
	fp string,
	operationID string,
	capabilities []string,
) (Allocation, error) {
	if owner.Issuer == "" || owner.Subject == "" || ownerHash(owner) != expectedOwnerHash {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeInvalidArgument, Message: "owner attestation is invalid"}
	}
	return s.ensurePending(
		ctx,
		client,
		expectedOwnerHash,
		owner,
		binding,
		id,
		revision,
		fp,
		operationID,
		capabilities,
	)
}

//nolint:gocyclo // The full admission transition is intentionally audited in one method.
func (s *Store) ensurePending(
	ctx context.Context,
	client string,
	owner string,
	attested kubernetes.Owner,
	binding string,
	profile string,
	templateRevision string,
	fp string,
	operationID string,
	requested []string,
) (Allocation, error) {
	name := allocationName(client, owner, binding)
	cur, err := s.resources.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if err := allocationIdentityMatches(cur, client, owner, binding, profile, templateRevision, fp); err != nil {
			return Allocation{}, err
		}
		existing, ok := s.profiles.forEnvironment(cur)
		if !ok {
			return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "execution template not found"}
		}
		admitted, admitErr := admitCapabilities(requested, existing.Spec.Capabilities)
		if admitErr != nil {
			return Allocation{}, admitErr
		}
		if err := s.profiles.admittedCapabilitiesMatch(cur, admitted); err != nil {
			return Allocation{}, err
		}
		if err := s.initializeStatus(ctx, cur, client, owner, binding, profile, templateRevision, fp, operationID); err != nil {
			return Allocation{}, err
		}
		cur, err = s.resources.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Allocation{}, err
		}
		if !referenceOperationMatches(cur, binding, operationID) {
			return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference operation conflicts with existing environment"}
		}
		return s.allocationFromRevision(cur, client, owner, binding, profile, templateRevision, fp)
	}
	if !apierrors.IsNotFound(err) {
		return Allocation{}, fmt.Errorf("get execution environment: %w", err)
	}
	p, ok := s.profiles.selectRevision(profile, templateRevision)
	if !ok {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "execution template not found"}
	}
	admitted, err := admitCapabilities(requested, p.Spec.Capabilities)
	if err != nil {
		return Allocation{}, err
	}
	revision, err := randomID()
	if err != nil {
		return Allocation{}, err
	}
	limit := s.profiles.capacity(profile)
	if s.kube != nil {
		if err := s.reserveProfileSlot(ctx, profile, name, limit); err != nil {
			return Allocation{}, err
		}
	}
	spec := map[string]any{"schemaVersion": currentSchemaVersion, "allocationID": name, "revision": revision, "ownerHash": owner, "clientHash": hashText(client), "bindingID": binding, "requestFingerprint": fp, "templateID": profile, "templateRevision": templateRevision, "templateDigest": p.Digest, "image": p.Spec.Image, "storageClass": p.Spec.StorageClass, "storageSize": p.Spec.StorageSize, "resources": map[string]any{"cpuRequest": p.Spec.CPURequest, "memoryRequest": p.Spec.MemoryRequest, "cpuLimit": p.Spec.CPULimit, "memoryLimit": p.Spec.MemoryLimit}, "desired": activeDesired}
	spec[admittedCapabilitiesField] = toAnySlice(admitted)
	if attested.Issuer != "" && attested.Subject != "" {
		spec["ownerIssuer"] = attested.Issuer
		spec["ownerSubject"] = attested.Subject
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": name, "finalizers": []any{environmentFinalizer}}, "spec": spec}}
	created, err := s.resources.Create(ctx, obj, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = s.resources.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		if s.kube != nil && definitiveCreateRejection(err) {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if releaseErr := releaseProfileSlot(cleanupCtx, s.kube, s.namespace, profile, name); releaseErr != nil {
				return Allocation{}, errors.Join(fmt.Errorf("create execution environment: %w", err), fmt.Errorf("release profile allocation: %w", releaseErr))
			}
		}
		return Allocation{}, fmt.Errorf("create execution environment: %w", err)
	}
	if err := allocationIdentityMatches(created, client, owner, binding, profile, templateRevision, fp); err != nil {
		if s.kube != nil && textNested(created.Object, "spec", "templateID") != profile {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if releaseErr := releaseProfileSlot(cleanupCtx, s.kube, s.namespace, profile, name); releaseErr != nil {
				return Allocation{}, fmt.Errorf("release losing profile allocation: %w", releaseErr)
			}
		}
		return Allocation{}, err
	}
	if err := s.profiles.admittedCapabilitiesMatch(created, admitted); err != nil {
		return Allocation{}, err
	}
	if err := s.initializeStatus(ctx, created, client, owner, binding, profile, templateRevision, fp, operationID); err != nil {
		return Allocation{}, err
	}
	created, err = s.resources.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Allocation{}, err
	}
	return s.allocationFromRevision(created, client, owner, binding, profile, templateRevision, fp)
}

func definitiveCreateRejection(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsBadRequest(err) || apierrors.IsMethodNotSupported(err) || apierrors.IsRequestEntityTooLargeError(err)
}

func profileAllocationConfigMap(profile string) string {
	keySum := sha256.Sum256([]byte(profile))
	return "mecatl-exec-alloc-" + hex.EncodeToString(keySum[:16])
}

func profileAllocationKey(_ string) string { return "slots.json" }

func decodeProfileSlots(raw string) ([]string, error) {
	var slots []string
	invalid := &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "profile allocation authority is invalid"}
	if err := kubernetes.DecodeStrict([]byte(raw), &slots); err != nil || slots == nil {
		return nil, invalid
	}
	seen := make(map[string]bool, len(slots))
	for _, slot := range slots {
		if len(validation.IsDNS1123Subdomain(slot)) != 0 || seen[slot] {
			return nil, invalid
		}
		seen[slot] = true
	}
	return slots, nil
}

func (s *Store) reserveProfileSlot(ctx context.Context, profile, allocationID string, limit int) error { //nolint:gocyclo // Durable capacity CAS and CR reconciliation are intentionally one transaction loop.
	cms := s.kube.CoreV1().ConfigMaps(s.namespace)
	key := profileAllocationKey(profile)
	for range 8 {
		cm, err := cms.Get(ctx, profileAllocationConfigMap(profile), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "profile allocation authority is missing; restore retained ConfigMap before retrying"}
		}
		if err != nil {
			return fmt.Errorf("read profile allocation authority: %w", err)
		}
		slots, err := decodeProfileSlots(cm.Data[key])
		if err != nil {
			return err
		}
		if slices.Contains(slots, allocationID) {
			return nil
		}
		all, err := s.resources.List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list profile allocations: %w", err)
		}
		occupied := make(map[string]bool, len(slots)+len(all.Items))
		for _, slot := range slots {
			occupied[slot] = true
		}
		for i := range all.Items {
			item := &all.Items[i]
			deallocating := conditionTrue(item, "Retired") && conditionTrue(item, "ExecutorTerminated") && textNested(item.Object, "status", "lifecycleOperation", "type") == "DeleteRetiredEnvironment" && textNested(item.Object, "status", "lifecycleOperation", "phase") == "ReleasingSlot"
			if textNested(item.Object, "spec", "templateID") == profile && !deallocating && !occupied[item.GetName()] {
				slots = append(slots, item.GetName())
				occupied[item.GetName()] = true
			}
		}
		if len(slots) >= limit {
			return &kubernetes.Error{Code: kubernetes.CodeResourceExhausted, Message: "profile environment limit reached"}
		}
		slots = append(slots, allocationID)
		slices.Sort(slots)
		raw, err := json.Marshal(slots)
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[key] = string(raw)
		if len(raw) > 1<<20 {
			return &kubernetes.Error{Code: kubernetes.CodeResourceExhausted, Message: "template ID allocation ConfigMap exceeds Kubernetes 1 MiB data limit; retire environments before reserving more"}
		}
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("reserve profile allocation: %w", err)
		}
	}
	return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "profile allocation authority changed concurrently", Retryable: true}
}

func releaseProfileSlot(ctx context.Context, kube clientset.Interface, namespace, profile, allocationID string) error {
	cms := kube.CoreV1().ConfigMaps(namespace)
	key := profileAllocationKey(profile)
	for range 8 {
		cm, err := cms.Get(ctx, profileAllocationConfigMap(profile), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "profile allocation authority is missing; restore retained ConfigMap before retrying"}
		}
		if err != nil {
			return err
		}
		slots, err := decodeProfileSlots(cm.Data[key])
		if err != nil {
			return err
		}
		index := slices.Index(slots, allocationID)
		if index < 0 {
			return nil
		}
		slots = append(slots[:index], slots[index+1:]...)
		raw, err := json.Marshal(slots)
		if err != nil {
			return err
		}
		cm.Data[key] = string(raw)
		if _, err = cms.Update(ctx, cm, metav1.UpdateOptions{}); err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
	}
	return errors.New("profile allocation authority changed concurrently")
}

func (s *Store) initializeStatus(ctx context.Context, env *unstructured.Unstructured, client, owner, binding, profile, templateRevision, fp, operationID string) error {
	if operationID == "" {
		return &kubernetes.Error{Code: kubernetes.CodeInvalidArgument, Message: "operation identity is required"}
	}
	if err := allocationIdentityMatches(env, client, owner, binding, profile, templateRevision, fp); err != nil {
		return err
	}
	if intNested(env.Object, "status", "epoch") > 0 {
		return requireCurrentSchema(env)
	}
	return s.retryUpdateStatusRaw(ctx, env.GetName(), func(o *unstructured.Unstructured) error {
		if err := allocationIdentityMatches(o, client, owner, binding, profile, templateRevision, fp); err != nil {
			return err
		}
		if intNested(o.Object, "status", "epoch") > 0 {
			return requireCurrentSchema(o)
		}
		if intNested(o.Object, "spec", "schemaVersion") != currentSchemaVersion {
			return incompatibleSchemaError()
		}
		if err := unstructured.SetNestedField(o.Object, currentSchemaVersion, "status", "schemaVersion"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(o.Object, int64(1), "status", "epoch"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(o.Object, int64(1), "status", "grantGeneration"); err != nil {
			return err
		}
		ref := map[string]any{"bindingID": binding, "state": string(kubernetes.ReferencePendingCreate), operationIDField: operationID, "createdAt": time.Now().UTC().Format(time.RFC3339Nano)}
		if err := unstructured.SetNestedSlice(o.Object, []any{ref}, "status", "references"); err != nil {
			return err
		}
		return unstructured.SetNestedField(o.Object, fenceHealthy, "status", "fenceState")
	})
}
func allocationName(client, owner, binding string) string {
	sum := sha256.Sum256([]byte(client + "\x00" + owner + "\x00" + binding))
	return "exec-" + hex.EncodeToString(sum[:20])
}
func allocationIdentityMatches(o *unstructured.Unstructured, client, owner, binding, profile, templateRevision, fp string) error {
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	if text(spec, "ownerHash") != owner || text(spec, "clientHash") != hashText(client) || text(spec, "bindingID") != binding || text(spec, "templateID") != profile || text(spec, "templateRevision") != templateRevision || text(spec, "requestFingerprint") != fp {
		if text(spec, "templateID") != profile {
			return &kubernetes.Error{Code: kubernetes.CodeAlreadyExists, Message: "binding belongs to another execution template"}
		}
		return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "allocation identity conflicts with existing environment"}
	}
	return nil
}
func (s *Store) allocationFromRevision(
	o *unstructured.Unstructured,
	client string,
	owner string,
	binding string,
	profile string,
	templateRevision string,
	fp string,
) (Allocation, error) {
	if err := allocationIdentityMatches(o, client, owner, binding, profile, templateRevision, fp); err != nil {
		return Allocation{}, err
	}
	return s.admittedAllocation(o, client, owner, binding)
}
func (s *Store) admittedAllocation(
	o *unstructured.Unstructured,
	client string,
	owner string,
	binding string,
) (Allocation, error) {
	a, err := exactAllocation(o, client, owner, binding)
	if err != nil {
		return Allocation{}, err
	}
	a.AdmittedCapabilities, err = s.profiles.admittedCapabilities(o)
	return a, err
}
func exactAllocation(o *unstructured.Unstructured, client, owner, binding string) (Allocation, error) {
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	if text(spec, "ownerHash") != owner || text(spec, "clientHash") != hashText(client) {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
	}
	revision := text(spec, "revision")
	if revision == "" {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment identity is incomplete"}
	}
	epoch, ok := epochValue(o)
	if !ok {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment epoch is invalid"}
	}
	generation := intNested(o.Object, "status", "grantGeneration")
	if generation <= 0 {
		return Allocation{}, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "grant generation is invalid"}
	}
	ready := conditionTrue(o, "Ready") && textNested(o.Object, "status", "fenceState") == fenceHealthy
	return Allocation{Environment: kubernetes.EnvironmentRef{ID: o.GetName(), Revision: revision}, Epoch: epoch, GrantGeneration: uint64(generation), OwnerHash: owner, BindingID: binding, Client: client, Ready: ready}, nil
}

// Attach adds a binding reference only to the exact healthy environment.
func (s *Store) Attach(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding string) (Allocation, error) {
	var out Allocation
	err := s.retryUpdateStatusRaw(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		a, err := s.admittedAllocation(o, client, owner, binding)
		if err != nil {
			return err
		}
		if s.profiles.isRevoked(o) {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: templateRevokedMessage}
		}
		if a.Environment != ref || textNested(o.Object, "spec", "desired") != "Active" {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment revision unavailable"}
		}
		if !a.Ready {
			if textNested(o.Object, statusField, "lifecycleOperation", "type") == replaceExecutor &&
				textNested(o.Object, statusField, "fenceState") == fenceHealthy {
				replacingRefs, replacingErr := referenceRecords(o)
				if replacingErr != nil {
					return replacingErr
				}
				if !attachedReference(replacingRefs, binding) {
					return &kubernetes.Error{
						Code:    kubernetes.CodeNotFound,
						Message: environmentNotFoundMessage,
					}
				}
				return errExecutorReplacing
			}
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "environment is not ready at requested epoch"}
		}
		refs, refsErr := referenceRecords(o)
		if refsErr != nil {
			return refsErr
		}
		if !attachedReference(refs, binding) {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		out = a
		return nil
	})
	return out, err
}

// ReleaseReference removes one binding reference without deleting the environment.
func (s *Store) ReleaseReference(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding string) error {
	return s.retryUpdateStatus(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		a, err := exactAllocation(o, client, owner, binding)
		if err != nil {
			return err
		}
		if a.Environment != ref {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		refs, refsErr := referenceRecords(o)
		if refsErr != nil {
			return refsErr
		}
		for i := range refs {
			if refs[i].BindingID == binding {
				if refs[i].State != kubernetes.ReferencePublished {
					return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference has a pending transaction"}
				}
				return setReferenceRecords(o, append(refs[:i], refs[i+1:]...))
			}
		}
		return nil
	})
}

func (s *Store) retryUpdateStatus(ctx context.Context, name string, mutate func(*unstructured.Unstructured) error) error {
	return s.retryUpdateStatusRaw(ctx, name, func(o *unstructured.Unstructured) error {
		if err := requireCurrentSchema(o); err != nil {
			return err
		}
		return mutate(o)
	})
}

func (s *Store) retryUpdateStatusRaw(ctx context.Context, name string, mutate func(*unstructured.Unstructured) error) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, err := s.resources.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		if err != nil {
			return err
		}
		if err := mutate(cur); err != nil {
			return err
		}
		_, err = s.resources.UpdateStatus(ctx, cur, metav1.UpdateOptions{})
		return err
	})
	if apierrors.IsConflict(err) {
		// The private wire contract treats conflicts as terminal; a retryable
		// conflict would be sanitized to internal instead of preserving Aborted.
		return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment changed concurrently"}
	}
	return err
}
func requireCurrentSchema(o *unstructured.Unstructured) error {
	if intNested(o.Object, "spec", "schemaVersion") != currentSchemaVersion || intNested(o.Object, "status", "schemaVersion") != currentSchemaVersion {
		return incompatibleSchemaError()
	}
	return nil
}

func incompatibleSchemaError() error {
	return &kubernetes.Error{
		Code:    kubernetes.CodeNotReady,
		Message: "environment schema is incompatible; only schema version 3 is supported",
	}
}

func epochValue(o *unstructured.Unstructured) (uint64, bool) {
	epoch, found, err := unstructured.NestedInt64(o.Object, "status", "epoch")
	if err != nil || !found || epoch <= 0 {
		return 0, false
	}
	return uint64(epoch), true
}

func epochMatches(o *unstructured.Unstructured, expected uint64) bool {
	epoch, ok := epochValue(o)
	return ok && epoch == expected
}

func conditionTrue(o *unstructured.Unstructured, name string) bool {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if ok && text(m, "type") == name && text(m, "status") == "True" {
			return true
		}
	}
	return false
}
func text(m map[string]any, k string) string { v, _ := m[k].(string); return v }
func textNested(m map[string]any, p ...string) string {
	v, _, _ := unstructured.NestedString(m, p...)
	return v
}
func intNested(m map[string]any, p ...string) int64 {
	v, _, _ := unstructured.NestedInt64(m, p...)
	return v
}
func hashText(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }
func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
func contains(v []string, s string) bool {
	for _, x := range v {
		if x == s {
			return true
		}
	}
	return false
}

var _ Backend = (*Store)(nil)
