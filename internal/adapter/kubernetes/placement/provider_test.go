//nolint:revive // Test doubles mirror the private protocol's complete method set.
package placement

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

type integrationBackend struct {
	mu                                    sync.Mutex
	allocation                            kubeprovider.Allocation
	claim                                 kubernetes.RunClaim
	ensureCalls, attachCalls, renewCalls  int
	fileRoutes, commandRoutes, staleRoute int
}

const codingRevision = "v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func (*integrationBackend) ValidateTemplate(context.Context, string, string) (kubeprovider.Profile, error) {
	return kubeprovider.Profile{Name: "coding", Digest: "sha256:test"}, nil
}
func (*integrationBackend) CatalogTemplates() []*executionv1.TemplateCatalogItem {
	return []*executionv1.TemplateCatalogItem{{Template: &executionv1.TemplateSelector{Id: "coding", Revision: codingRevision}}}
}
func (b *integrationBackend) EnsurePendingOwnedRevision(
	ctx context.Context,
	client string,
	owner string,
	_ kubernetes.Owner,
	binding string,
	id string,
	revision string,
	fp string,
	operationID string,
	_ []string,
) (kubeprovider.Allocation, error) {
	if id != "coding" || revision != codingRevision {
		return kubeprovider.Allocation{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "execution template not found"}
	}
	return b.EnsurePending(ctx, client, owner, binding, id, fp, operationID)
}
func (b *integrationBackend) Ensure(_ context.Context, client, owner, binding, _, _ string) (kubeprovider.Allocation, error) {
	b.ensureCalls++
	b.allocation = kubeprovider.Allocation{
		Environment:          kubernetes.EnvironmentRef{ID: "env-real", Revision: "rev-1"},
		Epoch:                1,
		OwnerHash:            owner,
		BindingID:            binding,
		Client:               client,
		Ready:                true,
		AdmittedCapabilities: kubernetes.TemplateCapabilities(),
	}
	return b.allocation, nil
}
func (b *integrationBackend) Attach(_ context.Context, ref kubernetes.EnvironmentRef, client, owner, binding string) (kubeprovider.Allocation, error) {
	b.attachCalls++
	if ref != b.allocation.Environment || client != b.allocation.Client || owner != b.allocation.OwnerHash || binding != b.allocation.BindingID {
		return kubeprovider.Allocation{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "not found"}
	}
	return b.allocation, nil
}
func (*integrationBackend) ReleaseReference(context.Context, kubernetes.EnvironmentRef, string, string, string) error {
	return nil
}
func (*integrationBackend) Retire(context.Context, kubernetes.EnvironmentRef, string) error {
	return nil
}
func (b *integrationBackend) EnsurePending(ctx context.Context, client, owner, binding, profile, fp, _ string) (kubeprovider.Allocation, error) {
	return b.Ensure(ctx, client, owner, binding, profile, fp)
}
func (b *integrationBackend) AcquireRun(_ context.Context, ref kubernetes.EnvironmentRef, client, owner, binding, run, _ string, ttl time.Duration) (kubernetes.RunClaim, error) {
	if ref != b.allocation.Environment || client != b.allocation.Client || owner != b.allocation.OwnerHash || binding != b.allocation.BindingID {
		return kubernetes.RunClaim{}, &kubernetes.Error{Code: kubernetes.CodeNotFound, Message: "binding unavailable"}
	}
	b.claim = kubernetes.RunClaim{Environment: ref, BindingID: binding, RunID: run, ClaimID: "claim", Epoch: b.allocation.Epoch + 1, GrantGeneration: 1, ExpiresAt: time.Now().Add(ttl)}
	return b.claim, nil
}

// ExecutorRoute refuses the next staleRoute calls as a stale run claim.
func (b *integrationBackend) ExecutorRoute(
	_ context.Context,
	client string,
	owner string,
	rc kubernetes.RequestContext,
	capability string,
) (kubeprovider.ExecutorRoute, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if client != b.allocation.Client || owner != b.allocation.OwnerHash || rc.Environment != b.claim.Environment || rc.BindingID != b.claim.BindingID || rc.RunID != b.claim.RunID || rc.ClaimID != b.claim.ClaimID || rc.Epoch != b.claim.Epoch || rc.GrantGeneration != b.claim.GrantGeneration || !time.Now().Before(b.claim.ExpiresAt) {
		return kubeprovider.ExecutorRoute{}, &kubernetes.Error{
			Code:    kubernetes.CodePermissionDenied,
			Message: "run unavailable",
		}
	}
	if b.staleRoute > 0 {
		b.staleRoute--
		return kubeprovider.ExecutorRoute{}, &kubernetes.Error{
			Code:      kubernetes.CodeUnauthenticated,
			Message:   "run claim is not current",
			Retryable: true,
		}
	}
	if capability == kubernetes.CapabilityFilesystem {
		b.fileRoutes++
	} else {
		b.commandRoutes++
	}
	return kubeprovider.ExecutorRoute{
		MaxFileBytes:       kubernetes.MaxFileBytes,
		MaxCommandBytes:    kubernetes.MaxCommandBytes,
		MaxCommandDuration: time.Minute,
	}, nil
}
func (b *integrationBackend) RenewRun(_ context.Context, _ kubernetes.EnvironmentRef, _ string, _ string, req kubernetes.RunClaimRequest) (kubernetes.RunClaim, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.renewCalls++
	b.claim = kubernetes.RunClaim{Environment: req.Environment, BindingID: req.BindingID, RunID: req.RunID, ClaimID: req.ClaimID, Epoch: req.Epoch, GrantGeneration: 1, ExpiresAt: time.Now().Add(req.TTL)}
	return b.claim, nil
}
func (*integrationBackend) ReleaseRun(context.Context, kubernetes.EnvironmentRef, string, string, kubernetes.RunClaimRequest) error {
	return nil
}
func (*integrationBackend) CommitReference(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error {
	return nil
}
func (*integrationBackend) AbortReference(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error {
	return nil
}
func (*integrationBackend) ReserveSuccessor(
	context.Context,
	kubernetes.EnvironmentRef,
	string,
	string,
	string,
	string,
	string,
) ([]string, error) {
	return kubernetes.TemplateCapabilities(), nil
}
func (*integrationBackend) PrepareReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error {
	return nil
}
func (*integrationBackend) ConfirmReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error {
	return nil
}
func (*integrationBackend) CancelReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error {
	return nil
}
func (*integrationBackend) ListReferenceIntents(context.Context, string, string, int) ([]kubernetes.ReferenceIntent, error) {
	return nil, nil
}
func (*integrationBackend) FindReferenceIntent(context.Context, kubernetes.EnvironmentRef, string, string, string) (kubernetes.ReferenceIntent, error) {
	return kubernetes.ReferenceIntent{}, nil
}

// startFixture serves the provider; file and command calls reach executor, if given.
func startFixture(
	t *testing.T,
	backend kubeprovider.Backend,
	ready func() bool,
	executor ...grpc.ClientConnInterface,
) fixture.Server {
	t.Helper()
	opts := fixture.Options{Ready: ready}
	if len(executor) > 0 {
		opts.Executor = executor[0]
	}
	return fixture.ServeProvider(t, backend, opts)
}

func TestTemplateProviderRequiresExactRevision(t *testing.T) {
	for _, revision := range []string{"", "v1-" + strings.Repeat("z", 64), "v1-" + strings.Repeat("A", 64), "v1-" + strings.Repeat("a", 63)} {
		if _, err := NewTemplateProvider(&kubeclient.Client{}, "coding", revision); err == nil {
			t.Fatalf("malformed revision %q accepted", revision)
		}
	}
}

func TestProviderThroughRealGRPCSignedHandlerRefreshesAndReattachesExactly(t *testing.T) {
	backend := &integrationBackend{}
	executor := &recordingExecutor{
		data:    []byte("from-grpc"),
		version: []byte{0xff, 0, 1},
		stdout:  "ok\n\xff",
		stderr:  "err\xe2",
	}
	fx := startFixture(t, backend, nil, executor.conn(t))
	defer fx.Stop()
	client, err := kubeclient.New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	provider, _ := NewTemplateProvider(client, "coding", codingRevision)
	principal := &session.Principal{Issuer: "issuer", Subject: "alice", GrantType: session.GrantTypeUser}
	binding, err := provider.Bind(context.Background(), server.PlacementBindRequest{Selector: server.DefaultPlacement(), Principal: principal, BindingID: "session-real"})
	if err != nil {
		t.Fatal(err)
	}
	if binding.Commit != nil {
		if err := binding.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	reattached, err := provider.Reattach(context.Background(), server.PlacementReattachRequest{Ref: binding.Ref, Principal: principal, BindingID: "session-real"})
	if err != nil {
		t.Fatal(err)
	}
	handle, err := provider.AcquireRun(context.Background(), server.ExecutionRunRequest{Ref: reattached.Ref, Principal: principal, BindingID: "session-real", RunID: "run-real"})
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release(context.Background())
	runEnv := handle.Environment()
	resolver := runEnv.Workspace().(tool.AuthorityResourceResolver)
	target, root, err := resolver.AuthorityResourcePath("main.go")
	if err != nil || target != "/workspace/main.go" || root != "/workspace" {
		t.Fatalf("authority=(%q,%q) err=%v", target, root, err)
	}
	data, version, err := runEnv.Workspace().ReadVersion(context.Background(), "main.go")
	if err != nil || string(data) != "from-grpc" {
		t.Fatalf("read=%q err=%v", data, err)
	}
	encoded, err := tool.EncodeFileVersion(version)
	if err != nil || encoded != string([]byte{0xff, 0, 1}) {
		t.Fatalf("opaque version=%q err=%v", encoded, err)
	}
	result, err := runEnv.CommandRunner().Run(context.Background(), "go test ./...")
	if err != nil || result.Stdout != "ok\n�" || result.Stderr != "err�" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if backend.ensureCalls != 1 || backend.attachCalls < 2 || backend.fileRoutes != 2 {
		t.Fatalf(
			"ensure=%d attach=%d file=%d",
			backend.ensureCalls,
			backend.attachCalls,
			backend.fileRoutes,
		)
	}
}

func TestReadOnlyFileCallsRenewAStaleClaimOnce(t *testing.T) {
	backend := &integrationBackend{}
	fx := startFixture(t, backend, nil, (&recordingExecutor{}).conn(t))
	t.Cleanup(fx.Stop)
	ws := acquireRemoteRun(t, fx).Workspace()
	backend.mu.Lock()
	backend.staleRoute = 1
	backend.mu.Unlock()
	data, err := ws.Read(t.Context(), "main.go")
	if err != nil || string(data) != "package main\n" {
		t.Fatalf("read after a stale claim = %q, %v", data, err)
	}
	backend.mu.Lock()
	renewed, reads := backend.renewCalls, backend.fileRoutes
	backend.staleRoute = 2
	backend.mu.Unlock()
	if renewed != 1 || reads != 1 {
		t.Fatalf("renewals=%d forwarded reads=%d, want one each", renewed, reads)
	}
	_, err = ws.Read(t.Context(), "main.go")
	refusal := kubeclient.Refusal(err)
	if refusal == nil || refusal.Code != kubernetes.CodeUnauthenticated {
		t.Fatalf("read refused twice = %v, want the stale-claim refusal", err)
	}
	backend.mu.Lock()
	backend.staleRoute = 1
	backend.mu.Unlock()
	if _, err := ws.CreateFile(t.Context(), "new.go", []byte("x")); kubeclient.Refusal(err) == nil {
		t.Fatalf("write after a stale claim = %v, want the refusal unretried", err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.renewCalls != 2 || backend.fileRoutes != 1 {
		t.Fatalf(
			"renewals=%d forwarded=%d after the refusals",
			backend.renewCalls,
			backend.fileRoutes,
		)
	}
}

func TestConcurrentFileCallsReachTheExecutorTogether(t *testing.T) {
	const calls = 4
	release := make(chan struct{})
	executor := &recordingExecutor{executed: make(chan executorCall, calls), release: release}
	fx := startFixture(t, &integrationBackend{}, nil, executor.conn(t))
	t.Cleanup(fx.Stop)
	ws := acquireRemoteRun(t, fx).Workspace()
	done := make(chan error, calls)
	for range calls {
		go func() {
			_, err := ws.Read(t.Context(), "main.go")
			done <- err
		}()
	}
	for range calls {
		select {
		case <-executor.executed:
		case err := <-done:
			t.Fatalf("read finished while others were held: %v", err)
		}
	}
	close(release)
	for range calls {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestConcurrentCreatesAndReplacesThroughTheProvider(t *testing.T) {
	fx := startFixture(t, &integrationBackend{}, nil, osfsExecutor(t, t.TempDir()))
	t.Cleanup(fx.Stop)
	ws := acquireRemoteRun(t, fx).Workspace()
	if _, err := ws.CreateFile(t.Context(), "shared.txt", []byte("base")); err != nil {
		t.Fatal(err)
	}
	_, base, err := ws.ReadVersion(t.Context(), "shared.txt")
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	var replaced, mismatched atomic.Int32
	errs := make(chan error, 2*n)
	for i := range n {
		wg.Add(2)
		go func() {
			defer wg.Done()
			path := fmt.Sprintf("file-%d.txt", i)
			if _, err := ws.CreateFile(t.Context(), path, []byte(path)); err != nil {
				errs <- err
				return
			}
			if data, err := ws.Read(t.Context(), path); err != nil || string(data) != path {
				errs <- fmt.Errorf("read %s = %q, %w", path, data, err)
			}
		}()
		go func() {
			defer wg.Done()
			_, err := ws.ReplaceFile(t.Context(), "shared.txt", base, []byte(fmt.Sprint(i)))
			var mismatch *tool.VersionMismatchError
			switch {
			case err == nil:
				replaced.Add(1)
			case errors.As(err, &mismatch):
				mismatched.Add(1)
			default:
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if replaced.Load() != 1 || mismatched.Load() != n-1 {
		t.Fatalf("replaced=%d mismatched=%d, want one winner", replaced.Load(), mismatched.Load())
	}
}

func TestValidatePlacementRequiresExecutorServices(t *testing.T) {
	for name, services := range map[string]bool{"current": true, "older provider": false} {
		t.Run(name, func(t *testing.T) {
			opts := fixture.Options{NoExecutorServices: !services}
			fx := fixture.ServeProvider(t, &integrationBackend{}, opts)
			t.Cleanup(fx.Stop)
			client, err := kubeclient.New(fx.Endpoint, fx.ClientTLS)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			provider, err := NewTemplateProvider(client, "coding", codingRevision)
			if err != nil {
				t.Fatal(err)
			}
			err = provider.ValidatePlacement(t.Context())
			if services && err != nil {
				t.Fatalf("preflight = %v", err)
			}
			if services {
				return
			}
			want := server.ErrPlacementUnavailable.Error() +
				": execution provider does not serve the executor file and command services"
			if !errors.Is(err, kubeclient.ErrExecutorServicesMissing) ||
				!errors.Is(err, server.ErrPlacementUnavailable) || err.Error() != want {
				t.Fatalf("preflight against an older provider = %v", err)
			}
		})
	}
}
