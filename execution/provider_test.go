package execution_test

import (
	"context"
	"sync"
	"testing"
	"time"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/executor/fake"
)

const (
	templateID       = "coding"
	templateRevision = "v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// backend is the provider's state for one environment, its reference and its
// run claim. References follow provider.Store.
type backend struct {
	mu         sync.Mutex
	allocation kubeprovider.Allocation
	reference  kubernetes.ReferenceState
	operation  string
	claim      kubernetes.RunClaim
	released   bool
}

func (*backend) ValidateTemplate(context.Context, string, string) (kubeprovider.Profile, error) {
	return kubeprovider.Profile{Name: templateID, Digest: "sha256:test"}, nil
}

func (*backend) CatalogTemplates() []*executionv1.TemplateCatalogItem { return nil }

func (b *backend) EnsurePendingOwnedRevision(
	_ context.Context,
	client string,
	owner string,
	_ kubernetes.Owner,
	binding string,
	_ string,
	_ string,
	_ string,
	operation string,
	_ []string,
) (kubeprovider.Allocation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.allocation.Epoch != 0 {
		return b.allocation, nil
	}
	b.reference, b.operation = kubernetes.ReferencePendingCreate, operation
	b.allocation = kubeprovider.Allocation{
		Environment:          kubernetes.EnvironmentRef{ID: "env", Revision: "rev"},
		Epoch:                1,
		OwnerHash:            owner,
		BindingID:            binding,
		Client:               client,
		Ready:                true,
		AdmittedCapabilities: kubernetes.TemplateCapabilities(),
	}
	return b.allocation, nil
}

func (b *backend) Attach(
	_ context.Context,
	ref kubernetes.EnvironmentRef,
	client string,
	owner string,
	binding string,
) (kubeprovider.Allocation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.allocation
	if ref != a.Environment || client != a.Client || owner != a.OwnerHash ||
		binding != a.BindingID || b.reference == "" {
		return kubeprovider.Allocation{}, notFound()
	}
	return a, nil
}

func (b *backend) AcquireRun(
	_ context.Context,
	ref kubernetes.EnvironmentRef,
	_ string,
	_ string,
	binding string,
	run string,
	_ string,
	ttl time.Duration,
) (kubernetes.RunClaim, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reference != kubernetes.ReferencePublished {
		return kubernetes.RunClaim{}, notFound()
	}
	b.claim = kubernetes.RunClaim{
		Environment:     ref,
		BindingID:       binding,
		RunID:           run,
		ClaimID:         "claim-1",
		Epoch:           b.allocation.Epoch + 1,
		GrantGeneration: 1,
		ExpiresAt:       time.Now().Add(ttl),
	}
	b.released = false
	return b.claim, nil
}

func (b *backend) RenewRun(
	_ context.Context,
	_ kubernetes.EnvironmentRef,
	_ string,
	_ string,
	req kubernetes.RunClaimRequest,
) (kubernetes.RunClaim, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.ClaimID != b.claim.ClaimID || b.released {
		return kubernetes.RunClaim{}, notFound()
	}
	b.claim.ClaimID = "claim-2"
	b.claim.ExpiresAt = time.Now().Add(req.TTL)
	return b.claim, nil
}

func (b *backend) ReleaseRun(
	_ context.Context,
	_ kubernetes.EnvironmentRef,
	_ string,
	_ string,
	req kubernetes.RunClaimRequest,
) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.ClaimID != b.claim.ClaimID {
		return notFound()
	}
	b.released = true
	return nil
}

// ExecutorRoute admits calls of the current, unreleased run claim only.
func (b *backend) ExecutorRoute(
	_ context.Context,
	_ string,
	_ string,
	rc kubernetes.RequestContext,
	_ string,
) (kubeprovider.ExecutorRoute, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.claim
	if b.released || rc.Environment != c.Environment || rc.RunID != c.RunID ||
		rc.ClaimID != c.ClaimID || rc.Epoch != c.Epoch || rc.GrantGeneration != c.GrantGeneration {
		return kubeprovider.ExecutorRoute{}, &kubernetes.Error{
			Code:    kubernetes.CodePermissionDenied,
			Message: "run unavailable",
		}
	}
	return kubeprovider.ExecutorRoute{
		MaxFileBytes:       kubernetes.MaxFileBytes,
		MaxCommandBytes:    kubernetes.MaxCommandBytes,
		MaxCommandDuration: time.Minute,
	}, nil
}

func (*backend) FenceOutcomeUnknown(context.Context, string, kubeprovider.ExecutorPin) error {
	return nil
}

func (*backend) ReleaseReference(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
) error {
	return nil
}

func (b *backend) CommitReference(
	_ context.Context,
	ref kubernetes.EnvironmentRef,
	_ string,
	_ string,
	binding string,
	operation string,
) error {
	return b.mutateReference(ref, binding, operation, kubernetes.ReferencePublished)
}

func (b *backend) AbortReference(
	_ context.Context,
	ref kubernetes.EnvironmentRef,
	_ string,
	_ string,
	binding string,
	operation string,
) error {
	return b.mutateReference(ref, binding, operation, "")
}

func (b *backend) mutateReference(
	ref kubernetes.EnvironmentRef,
	binding string,
	operation string,
	to kubernetes.ReferenceState,
) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ref != b.allocation.Environment || binding != b.allocation.BindingID {
		return notFound()
	}
	if b.reference == "" {
		if to == "" {
			return nil
		}
		return notFound()
	}
	if b.operation == operation && b.reference == to {
		return nil
	}
	if b.operation != operation || b.reference != kubernetes.ReferencePendingCreate {
		return &kubernetes.Error{Code: kubernetes.CodeConflict, Message: "reference mismatch"}
	}
	b.reference = to
	return nil
}

func (*backend) ReserveSuccessor(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
	string,
	string,
) ([]string, error) {
	return nil, notFound()
}

func (*backend) PrepareReferenceDelete(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
	string,
) error {
	return nil
}

func (*backend) ConfirmReferenceDelete(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
	string,
) error {
	return nil
}

func (*backend) CancelReferenceDelete(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
	string,
) error {
	return nil
}

func (*backend) ListReferenceIntents(
	context.Context,
	string,
	string,
	int,
) ([]kubernetes.ReferenceIntent, error) {
	return nil, nil
}

func (*backend) FindReferenceIntent(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
) (kubernetes.ReferenceIntent, error) {
	return kubernetes.ReferenceIntent{}, notFound()
}

func notFound() error {
	return &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "not found"}
}

// provider serves the real provider handler over b, routing file and command
// calls to an in-memory executor with runner's scripts.
func provider(t *testing.T, b *backend, runner *fake.Runner) fixture.Server {
	t.Helper()
	executor := fake.NewClient(t, fake.Executor{
		Files:    memfs.NewWorkspace("/workspace"),
		Commands: runner,
	})
	srv := fixture.ServeProvider(t, b, fixture.Options{Executor: executor})
	t.Cleanup(srv.Stop)
	return srv
}
