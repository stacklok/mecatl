//nolint:revive // Private store methods implement adapter-only lifecycle interfaces.
package provider

import (
	"context"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

type referenceRecord struct {
	BindingID       string
	State           kubernetes.ReferenceState
	OperationID     string
	SourceBindingID string
	CreatedAt       time.Time
}

func referenceRecords(o *unstructured.Unstructured) ([]referenceRecord, error) {
	raw, found, err := unstructured.NestedSlice(o.Object, "status", "references")
	if err != nil || !found {
		return nil, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment references are invalid"}
	}
	out := make([]referenceRecord, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment references are invalid"}
		}
		created, parseErr := time.Parse(time.RFC3339Nano, text(m, "createdAt"))
		r := referenceRecord{BindingID: text(m, "bindingID"), State: kubernetes.ReferenceState(text(m, "state")), OperationID: text(m, operationIDField), SourceBindingID: text(m, "sourceBindingID"), CreatedAt: created}
		if parseErr != nil || r.BindingID == "" || r.OperationID == "" || (r.State != kubernetes.ReferencePendingCreate && r.State != kubernetes.ReferencePublished && r.State != kubernetes.ReferencePendingDelete) {
			return nil, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment references are invalid"}
		}
		out = append(out, r)
	}
	return out, nil
}

func setReferenceRecords(o *unstructured.Unstructured, refs []referenceRecord) error {
	sort.Slice(refs, func(i, j int) bool { return refs[i].BindingID < refs[j].BindingID })
	raw := make([]any, len(refs))
	for i, r := range refs {
		raw[i] = map[string]any{"bindingID": r.BindingID, "state": string(r.State), operationIDField: r.OperationID, "sourceBindingID": r.SourceBindingID, "createdAt": r.CreatedAt.UTC().Format(time.RFC3339Nano)}
	}
	return unstructured.SetNestedSlice(o.Object, raw, "status", "references")
}

func referenceOperationMatches(o *unstructured.Unstructured, binding, operation string) bool {
	refs, err := referenceRecords(o)
	if err != nil {
		return false
	}
	for _, r := range refs {
		if r.BindingID == binding {
			return r.OperationID == operation && (r.State == kubernetes.ReferencePendingCreate || r.State == kubernetes.ReferencePublished)
		}
	}
	return false
}

func attachedReference(refs []referenceRecord, binding string) bool {
	for _, r := range refs {
		if r.BindingID == binding && (r.State == kubernetes.ReferencePendingCreate || r.State == kubernetes.ReferencePublished) {
			return true
		}
	}
	return false
}

func publishedReference(refs []referenceRecord, binding string) bool {
	for _, r := range refs {
		if r.BindingID == binding && r.State == kubernetes.ReferencePublished {
			return true
		}
	}
	return false
}

func (s *Store) mutateReference(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string, from, to kubernetes.ReferenceState, remove bool) error {
	return s.retryUpdateStatus(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		refs, err := referenceRecords(o)
		if err != nil {
			return err
		}
		for i := range refs {
			if refs[i].BindingID != binding {
				continue
			}
			if refs[i].OperationID == operation && refs[i].State == to {
				return nil
			}
			if refs[i].OperationID == operation && refs[i].State == from {
				if remove {
					refs = append(refs[:i], refs[i+1:]...)
				} else {
					refs[i].State = to
				}
				return setReferenceRecords(o, refs)
			}
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference transaction mismatch"}
		}
		if remove {
			return nil
		}
		return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "reference not found"}
	})
}

func (s *Store) CommitReference(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string) error {
	return s.mutateReference(ctx, ref, client, owner, binding, operation, kubernetes.ReferencePendingCreate, kubernetes.ReferencePublished, false)
}
func (s *Store) AbortReference(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string) error {
	return s.mutateReference(ctx, ref, client, owner, binding, operation, kubernetes.ReferencePendingCreate, "", true)
}
func (s *Store) PrepareReferenceDelete(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string) error {
	return s.retryUpdateStatus(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		refs, err := referenceRecords(o)
		if err != nil {
			return err
		}
		for i := range refs {
			if refs[i].BindingID != binding {
				continue
			}
			if refs[i].State == kubernetes.ReferencePendingDelete && refs[i].OperationID == operation {
				return nil
			}
			if refs[i].State != kubernetes.ReferencePublished {
				return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference transaction mismatch"}
			}
			refs[i].State, refs[i].OperationID, refs[i].CreatedAt = kubernetes.ReferencePendingDelete, operation, time.Now().UTC()
			return setReferenceRecords(o, refs)
		}
		return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "reference not found"}
	})
}
func (s *Store) ConfirmReferenceDelete(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string) error {
	return s.mutateReference(ctx, ref, client, owner, binding, operation, kubernetes.ReferencePendingDelete, "", true)
}
func (s *Store) CancelReferenceDelete(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, operation string) error {
	return s.mutateReference(ctx, ref, client, owner, binding, operation, kubernetes.ReferencePendingDelete, kubernetes.ReferencePublished, false)
}

// ReserveSuccessor returns the shared environment's admitted capabilities.
func (s *Store) ReserveSuccessor(
	ctx context.Context,
	ref kubernetes.EnvironmentRef,
	client string,
	owner string,
	source string,
	destination string,
	operation string,
) ([]string, error) {
	var admitted []string
	err := s.retryUpdateStatus(ctx, ref.ID, func(o *unstructured.Unstructured) error {
		if textNested(o.Object, "status", "lifecycleOperation", "id") != "" {
			return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: transitioningMessage}
		}
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) || textNested(o.Object, "spec", "revision") != ref.Revision {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: environmentNotFoundMessage}
		}
		refs, err := referenceRecords(o)
		if err != nil {
			return err
		}
		if !publishedReference(refs, source) {
			return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "source reference not found"}
		}
		if admitted, err = s.profiles.admittedCapabilities(o); err != nil {
			return err
		}
		if textNested(o.Object, "status", "fenceState") != fenceHealthy {
			return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment is not quiescent"}
		}
		if textNested(o.Object, "status", "activeRun", "claimID") != "" {
			_, _, expires, ok := activeRunFrom(o)
			if !ok || s.now().Before(expires) {
				return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "environment is not quiescent"}
			}
			unstructured.RemoveNestedField(o.Object, "status", "activeRun")
		}
		for _, r := range refs {
			if r.BindingID == destination {
				if r.State == kubernetes.ReferencePendingCreate && r.OperationID == operation && r.SourceBindingID == source {
					return nil
				}
				return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "destination reference conflicts"}
			}
		}
		if len(refs) >= maxReferences {
			return &kubernetes.Error{Code: kubernetes.CodeResourceExhausted, Message: "environment reference limit reached"}
		}
		refs = append(refs, referenceRecord{BindingID: destination, State: kubernetes.ReferencePendingCreate, OperationID: operation, SourceBindingID: source, CreatedAt: time.Now().UTC()})
		return setReferenceRecords(o, refs)
	})
	if err != nil {
		return nil, err
	}
	return admitted, nil
}

func (s *Store) FindReferenceIntent(ctx context.Context, ref kubernetes.EnvironmentRef, client, owner, binding string) (kubernetes.ReferenceIntent, error) {
	o, err := s.resources.Get(ctx, ref.ID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return kubernetes.ReferenceIntent{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "reference intent not found"}
	}
	if err != nil {
		return kubernetes.ReferenceIntent{}, err
	}
	if textNested(o.Object, "spec", "revision") != ref.Revision || textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) {
		return kubernetes.ReferenceIntent{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "reference intent not found"}
	}
	refs, err := referenceRecords(o)
	if err != nil {
		return kubernetes.ReferenceIntent{}, err
	}
	for _, r := range refs {
		if r.BindingID == binding && r.State != kubernetes.ReferencePublished {
			return kubernetes.ReferenceIntent{Environment: ref, BindingID: r.BindingID, State: r.State, OperationID: r.OperationID, SourceBindingID: r.SourceBindingID, CreatedAt: r.CreatedAt}, nil
		}
	}
	return kubernetes.ReferenceIntent{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "reference intent not found"}
}

func (s *Store) ListReferenceIntentsForClient(ctx context.Context, client string, limit int) ([]kubernetes.ReferenceIntent, error) {
	if limit <= 0 || limit > maxReferences {
		limit = maxReferences
	}
	list, err := s.resources.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]kubernetes.ReferenceIntent, 0)
	for i := range list.Items {
		o := &list.Items[i]
		if textNested(o.Object, "spec", "clientHash") != hashText(client) {
			continue
		}
		owner := kubernetes.Owner{Issuer: textNested(o.Object, "spec", "ownerIssuer"), Subject: textNested(o.Object, "spec", "ownerSubject")}
		if owner.Issuer == "" || owner.Subject == "" || ownerHash(owner) != textNested(o.Object, "spec", "ownerHash") {
			return nil, &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference intent owner attestation is unavailable"}
		}
		refs, parseErr := referenceRecords(o)
		if parseErr != nil {
			return nil, parseErr
		}
		for _, r := range refs {
			if r.State == kubernetes.ReferencePublished {
				continue
			}
			out = append(out, kubernetes.ReferenceIntent{Environment: kubernetes.EnvironmentRef{ID: o.GetName(), Revision: textNested(o.Object, "spec", "revision")}, Owner: owner, BindingID: r.BindingID, State: r.State, OperationID: r.OperationID, SourceBindingID: r.SourceBindingID, CreatedAt: r.CreatedAt})
			if len(out) == limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func (s *Store) ListReferenceIntents(ctx context.Context, client, owner string, limit int) ([]kubernetes.ReferenceIntent, error) {
	if limit <= 0 || limit > maxReferences {
		limit = maxReferences
	}
	list, err := s.resources.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]kubernetes.ReferenceIntent, 0)
	for i := range list.Items {
		o := &list.Items[i]
		if textNested(o.Object, "spec", "ownerHash") != owner || textNested(o.Object, "spec", "clientHash") != hashText(client) {
			continue
		}
		refs, parseErr := referenceRecords(o)
		if parseErr != nil {
			return nil, parseErr
		}
		for _, r := range refs {
			if r.State == kubernetes.ReferencePublished {
				continue
			}
			out = append(out, kubernetes.ReferenceIntent{Environment: kubernetes.EnvironmentRef{ID: o.GetName(), Revision: textNested(o.Object, "spec", "revision")}, BindingID: r.BindingID, State: r.State, OperationID: r.OperationID, SourceBindingID: r.SourceBindingID, CreatedAt: r.CreatedAt})
			if len(out) == limit {
				return out, nil
			}
		}
	}
	return out, nil
}
