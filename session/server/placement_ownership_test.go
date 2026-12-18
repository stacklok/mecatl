package server

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type ownershipPlacementProvider struct {
	ref         session.EnvironmentRef
	binds       atomic.Int32
	reattaches  atomic.Int32
	detaches    atomic.Int32
	rollbacks   atomic.Int32
	rollbackErr error
	commitErr   error
	afterBind   func(context.Context, PlacementBindRequest)
	// governanceRoot overrides the default "/owned", for a test that needs a
	// host directory that exists (the ACP cwd assertion resolves it).
	governanceRoot string
}

func (p *ownershipPlacementProvider) binding(reattach bool) PlacementBinding {
	if reattach {
		p.reattaches.Add(1)
	} else {
		p.binds.Add(1)
	}
	governanceRoot := p.governanceRoot
	if governanceRoot == "" {
		governanceRoot = "/owned"
	}
	return PlacementBinding{
		Ref:            p.ref,
		Environment:    tool.MustEnvironment(p.ref, memfs.NewWorkspace("/owned"), memledger.New(), nil),
		GovernanceRoot: governanceRoot,
		Close:          func() error { p.detaches.Add(1); return nil },
		Rollback:       func() error { p.rollbacks.Add(1); return p.rollbackErr },
		Commit:         func(context.Context) error { return p.commitErr },
	}
}

func (p *ownershipPlacementProvider) Bind(ctx context.Context, req PlacementBindRequest) (PlacementBinding, error) {
	binding := p.binding(false)
	if p.afterBind != nil {
		p.afterBind(ctx, req)
	}
	return binding, nil
}

func (*ownershipPlacementProvider) ListExecutionTemplates(context.Context, *session.Principal) ([]ExecutionTemplateInfo, string, error) {
	return []ExecutionTemplateInfo{{ID: "coding", Revision: "v1-" + strings.Repeat("a", 64), DisplayToken: "v1-" + strings.Repeat("b", 64)}}, "inventory", nil
}

func (p *ownershipPlacementProvider) Reattach(_ context.Context, req PlacementReattachRequest) (PlacementBinding, error) {
	if req.Ref != p.ref {
		return PlacementBinding{}, ErrPlacementNotFound
	}
	return p.binding(true), nil
}

func newOwnershipService(t *testing.T, store *memstore.Store, provider *ownershipPlacementProvider) *Service {
	t.Helper()
	svc, err := NewService(Config{Engine: repairEngine(), Store: store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned", NewID: func() session.SessionID { return "owned-session" }, Now: func() time.Time { return time.Unix(1, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// With ownership enforced, an ownerless create is refused without leaking a
// placement: CreateACPSession refuses before it binds, and a binding the caller
// already made (WithPlacementBinding) is rolled back.
func TestOwnerlessCreateLeavesNoPlacement(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	alice := &session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser}
	newService := func(t *testing.T) (*Service, *ownershipPlacementProvider, *memstore.Store) {
		t.Helper()
		root := t.TempDir()
		provider := &ownershipPlacementProvider{ref: ref, governanceRoot: root}
		store := memstore.New()
		svc, err := NewService(Config{Engine: repairEngine(), Store: store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: root, OwnershipEnforced: true, NewID: func() session.SessionID { return "owned-session" }, Now: func() time.Time { return time.Unix(1, 0) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		return svc, provider, store
	}
	assertNothingSaved := func(t *testing.T, store *memstore.Store, id session.SessionID) {
		t.Helper()
		if _, err := store.Load(t.Context(), id); !errors.Is(err, port.ErrSessionNotFound) {
			t.Fatalf("refused create saved %q: %v", id, err)
		}
	}

	t.Run("acp refuses before binding", func(t *testing.T) {
		svc, provider, store := newService(t)
		// cwd matches the placement, so only the ownership check refuses.
		if _, err := svc.CreateACPSession(t.Context(), provider.governanceRoot, session.ModeDefault, session.Limits{}, nil, nil); !errors.Is(err, errOwnerlessCreate) {
			t.Fatalf("CreateACPSession(no principal) = %v, want errOwnerlessCreate", err)
		}
		if binds, rollbacks, detaches := provider.binds.Load(), provider.rollbacks.Load(), provider.detaches.Load(); binds != 0 || rollbacks != 0 || detaches != 0 {
			t.Fatalf("binds/rollbacks/detaches = %d/%d/%d, want 0/0/0", binds, rollbacks, detaches)
		}
		assertNothingSaved(t, store, "owned-session")
	})

	t.Run("caller binding is rolled back", func(t *testing.T) {
		svc, provider, store := newService(t)
		_, err := svc.CreateSessionWithProfile(t.Context(), session.ModeDefault, session.Limits{}, ProviderSelector{}, ProfileDefault,
			WithSessionID("bound"), WithPlacementBinding(provider.binding(false)))
		if !errors.Is(err, errOwnerlessCreate) {
			t.Fatalf("create(no principal, WithPlacementBinding) = %v, want errOwnerlessCreate", err)
		}
		if got := provider.rollbacks.Load(); got != 1 {
			t.Fatalf("rollbacks = %d, want 1", got)
		}
		assertNothingSaved(t, store, "bound")
	})

	t.Run("a verified caller keeps the binding", func(t *testing.T) {
		svc, provider, store := newService(t)
		ctx := session.WithPrincipal(t.Context(), alice)
		if _, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{}, ProfileDefault,
			WithSessionID("bound"), WithPlacementBinding(provider.binding(false))); err != nil {
			t.Fatalf("create(alice, WithPlacementBinding): %v", err)
		}
		if got := provider.rollbacks.Load(); got != 0 {
			t.Fatalf("rollbacks = %d, want 0", got)
		}
		if _, err := store.Load(t.Context(), "bound"); err != nil {
			t.Fatalf("create(alice) did not save: %v", err)
		}
	})
}

// A CreateACPSession whose create fails before the create path installs its
// placement rollback still releases the binding it made; a successful one keeps it.
func TestACPCreateFailureReleasesBinding(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	alice := &session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser}
	ctx := session.WithPrincipal(t.Context(), alice)
	newService := func(t *testing.T) (*Service, *ownershipPlacementProvider, *memstore.Store) {
		t.Helper()
		root := t.TempDir()
		provider := &ownershipPlacementProvider{ref: ref, governanceRoot: root}
		store := memstore.New()
		svc, err := NewService(Config{Engine: repairEngine(), Store: store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: root, OwnershipEnforced: true, NewID: func() session.SessionID { return "acp-session" }, Now: func() time.Time { return time.Unix(1, 0) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		return svc, provider, store
	}

	t.Run("an early create failure releases the binding", func(t *testing.T) {
		svc, provider, store := newService(t)
		// Client MCP needs a per-session engine, and none is configured: the create
		// fails before it installs its placement rollback.
		specs := []MCPServerSpec{testMCPSpec{Name: "docs", URL: "https://docs.example/mcp"}}
		if _, err := svc.CreateACPSession(ctx, provider.governanceRoot, session.ModeDefault, session.Limits{}, specs, nil); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("CreateACPSession(specs, no factory) = %v, want ErrInvalidArgument", err)
		}
		if binds, released := provider.binds.Load(), provider.detaches.Load()+provider.rollbacks.Load(); binds != 1 || released == 0 {
			t.Fatalf("binds = %d, released = %d, want 1 bind released", binds, released)
		}
		if _, err := store.Load(t.Context(), "acp-session"); !errors.Is(err, port.ErrSessionNotFound) {
			t.Fatalf("failed create saved the session: %v", err)
		}
	})

	t.Run("a successful create keeps the binding", func(t *testing.T) {
		svc, provider, store := newService(t)
		if _, err := svc.CreateACPSession(ctx, provider.governanceRoot, session.ModeDefault, session.Limits{}, nil, nil); err != nil {
			t.Fatalf("CreateACPSession(alice): %v", err)
		}
		if detaches, rollbacks := provider.detaches.Load(), provider.rollbacks.Load(); detaches != 0 || rollbacks != 0 {
			t.Fatalf("detaches/rollbacks = %d/%d, want 0/0", detaches, rollbacks)
		}
		if _, err := store.Load(t.Context(), "acp-session"); err != nil {
			t.Fatalf("create did not save: %v", err)
		}
	})
}

func TestPlacementFirstRunReattachIsOwnedUntilCloseSession(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	store := memstore.New()
	persisted := session.New("owned-session", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	if err := store.Save(t.Context(), persisted); err != nil {
		t.Fatal(err)
	}
	svc := newOwnershipService(t, store, provider)

	run, err := svc.StartRun(t.Context(), persisted.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	for range run.Events() {
	}
	svc.FinishRun(persisted.ID, run)
	if got := provider.reattaches.Load(); got != 1 {
		t.Fatalf("reattaches = %d, want 1", got)
	}
	if got := provider.detaches.Load(); got != 0 {
		t.Fatalf("detaches before CloseSession = %d, want 0", got)
	}

	svc.CloseSession(persisted.ID)
	if got := provider.detaches.Load(); got != 1 {
		t.Fatalf("detaches after CloseSession = %d, want 1", got)
	}
}

func TestPlacementRepeatedRunsAndShutdownShareOneOwner(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	store := memstore.New()
	persisted := session.New("owned-session", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	if err := store.Save(t.Context(), persisted); err != nil {
		t.Fatal(err)
	}
	svc := newOwnershipService(t, store, provider)
	for _, prompt := range []string{"one", "two"} {
		run, err := svc.StartRun(t.Context(), persisted.ID, prompt)
		if err != nil {
			t.Fatal(err)
		}
		for range run.Events() {
		}
		svc.FinishRun(persisted.ID, run)
	}
	if got := provider.reattaches.Load(); got != 1 {
		t.Fatalf("reattaches = %d, want 1", got)
	}
	svc.Close()
	if got := provider.detaches.Load(); got != 1 {
		t.Fatalf("shutdown detaches = %d, want 1", got)
	}
}

func TestPlacementBorrowersDelayDetachUntilLastRelease(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	store := memstore.New()
	persisted := session.New("owned-session", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	if err := store.Save(t.Context(), persisted); err != nil {
		t.Fatal(err)
	}
	svc := newOwnershipService(t, store, provider)
	_, releaseA, err := svc.borrowSessionPlacement(t.Context(), persisted)
	if err != nil {
		t.Fatal(err)
	}
	_, releaseB, err := svc.borrowSessionPlacement(t.Context(), persisted)
	if err != nil {
		t.Fatal(err)
	}
	svc.CloseSession(persisted.ID)
	releaseA()
	if got := provider.detaches.Load(); got != 0 {
		t.Fatalf("detach with borrower live = %d, want 0", got)
	}
	releaseB()
	if got := provider.detaches.Load(); got != 1 {
		t.Fatalf("detach after final borrower = %d, want 1", got)
	}
}

func TestFailedCreateRollsBackUnpublishedPlacement(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	store := failingPlacementStore{Store: memstore.New(), err: errors.New("store failed")}
	svc, err := NewService(Config{Engine: repairEngine(), Store: store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{}); err == nil {
		t.Fatal("CreateSession succeeded")
	}
	if got := provider.rollbacks.Load(); got != 1 {
		t.Fatalf("rollbacks = %d, want 1", got)
	}
	if got := provider.detaches.Load(); got != 0 {
		t.Fatalf("detach used instead of rollback: %d", got)
	}
}

func TestFailedFactoryCreateRollsBackUnpublishedPlacement(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	svc, err := NewService(Config{
		Engine: repairEngine(), Store: memstore.New(), PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned",
		SessionEngine: func(context.Context, ProviderSelector, []MCPServerSpec, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			return SessionEngineResult{}, errors.New("factory failed")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateSessionWithProvider(t.Context(), session.ModeDefault, session.Limits{}, ProviderSelector{ProviderID: "other"})
	if err == nil {
		t.Fatal("CreateSessionWithProvider succeeded")
	}
	if got := provider.rollbacks.Load(); got != 1 {
		t.Fatalf("rollbacks = %d, want 1", got)
	}
}

func TestCapacityFailurePrecedesPlacementProvisioning(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	svc, err := NewService(Config{
		Engine: repairEngine(), Store: memstore.New(), PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned", MaxSessionEngines: 1,
		SessionEngine: func(context.Context, ProviderSelector, []MCPServerSpec, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			return SessionEngineResult{Engine: repairEngine()}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.sessionEngines["full"] = &sessionEngine{engine: repairEngine()}
	svc.mu.Unlock()
	_, err = svc.CreateSessionWithProvider(t.Context(), session.ModeDefault, session.Limits{}, ProviderSelector{ProviderID: "other"})
	if !errors.Is(err, ErrTooManySessionEngines) {
		t.Fatalf("CreateSessionWithProvider = %v, want ErrTooManySessionEngines", err)
	}
	if got := provider.binds.Load(); got != 0 {
		t.Fatalf("placement binds = %d, want 0", got)
	}
}

func TestCollisionAfterProvisioningRollsBackUnpublishedPlacement(t *testing.T) {
	for _, perSession := range []bool{false, true} {
		name := "shared engine"
		if perSession {
			name = "per-session engine"
		}
		t.Run(name, func(t *testing.T) {
			ref := session.EnvironmentRef{Kind: "microvm", ID: "candidate", Revision: "1"}
			provider := &ownershipPlacementProvider{ref: ref}
			winnerRef := ref
			winnerRef.ID = "winner"
			winnerProvider := &ownershipPlacementProvider{ref: winnerRef}
			store := memstore.New()
			cfg := Config{Engine: repairEngine(), Store: store, PlacementProvider: winnerProvider, PlacementScope: "test", SharedEngineRoot: "/owned", OwnershipEnforced: true}
			sel := ProviderSelector{}
			if perSession {
				sel.ProviderID = "test"
				cfg.SessionEngine = func(context.Context, ProviderSelector, []MCPServerSpec, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
					return SessionEngineResult{Engine: repairEngine()}, nil
				}
			}
			winnerSvc, err := NewService(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(winnerSvc.Close)
			cfg.PlacementProvider = provider
			svc, err := NewService(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Close)
			owner := &session.Principal{Issuer: "issuer", Subject: "alice", GrantType: session.GrantTypeUser}
			ctx := session.WithPrincipal(t.Context(), owner)
			var winner *session.Session
			provider.afterBind = func(ctx context.Context, req PlacementBindRequest) {
				if provider.binds.Load() != 1 || req.BindingID != "collision" || !req.Principal.SameIdentity(owner) {
					t.Fatal("candidate was not provisioned for the exact binding and owner")
				}
				if _, err := store.Load(ctx, req.BindingID); !errors.Is(err, port.ErrSessionNotFound) {
					t.Fatalf("winner published before candidate provisioning: %v", err)
				}
				// Publish the competing placement only after the candidate's absence
				// probe and provisioning, but before its atomic Store.Create.
				var err error
				winner, err = winnerSvc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, sel, ProfileDefault, WithSessionID(req.BindingID))
				if err != nil {
					t.Fatal(err)
				}
			}
			created, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, sel, ProfileDefault, WithSessionID("collision"))
			if !errors.Is(err, ErrInvalidArgument) || created != nil {
				t.Fatalf("colliding create = %v, %v; want exact-ref mismatch", created, err)
			}
			svc.Close()
			if provider.binds.Load() != 1 || provider.rollbacks.Load() != 1 || provider.detaches.Load() != 0 {
				t.Fatalf("candidate binds=%d rollbacks=%d closes=%d, want 1/1/0", provider.binds.Load(), provider.rollbacks.Load(), provider.detaches.Load())
			}
			stored, err := store.Load(ctx, "collision")
			if err != nil || winner == nil || stored.Incarnation() != winner.Incarnation() || stored.EnvironmentRef != winnerRef || !stored.Owner.SameIdentity(owner) || stored.Mode != winner.Mode || stored.Limits != winner.Limits || stored.ProviderID != winner.ProviderID {
				t.Fatalf("published winner changed: %v, %v", stored, err)
			}
			if winnerProvider.rollbacks.Load() != 0 || winnerProvider.detaches.Load() != 0 {
				t.Fatal("loser cleanup touched the published winner's placement")
			}
			winnerSvc.CloseSession(winner.ID)
			if winnerProvider.detaches.Load() != 1 || winnerProvider.rollbacks.Load() != 0 {
				t.Fatal("winner did not retain its own close-only placement lifetime")
			}
		})
	}
}

func TestKnownExplicitIDRetryDoesNotProvisionOrRollbackPlacement(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "winner", Revision: "1"}
	winnerProvider := &ownershipPlacementProvider{ref: ref}
	store := memstore.New()
	winnerSvc := newOwnershipService(t, store, winnerProvider)
	t.Cleanup(winnerSvc.Close)
	owner := &session.Principal{Issuer: "issuer", Subject: "alice", GrantType: session.GrantTypeUser}
	ctx := session.WithPrincipal(t.Context(), owner)
	winner, err := winnerSvc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	retryProvider := &ownershipPlacementProvider{ref: ref}
	retrySvc, err := NewService(Config{Engine: repairEngine(), Store: store, PlacementProvider: retryProvider, PlacementScope: "test", SharedEngineRoot: "/owned", OwnershipEnforced: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(retrySvc.Close)
	retried, err := retrySvc.CreateSessionWithProfile(ctx, winner.Mode, winner.Limits, ProviderSelector{}, ProfileDefault, WithSessionID(winner.ID))
	if err != nil || retried == nil || retried.Incarnation() != winner.Incarnation() || retried.EnvironmentRef != ref {
		t.Fatalf("known retry = %v, %v; want persisted winner", retried, err)
	}
	retrySvc.Close()
	if retryProvider.binds.Load() != 0 || retryProvider.rollbacks.Load() != 0 || retryProvider.reattaches.Load() != 1 || retryProvider.detaches.Load() != 1 {
		t.Fatalf("retry binds=%d rollbacks=%d reattaches=%d closes=%d, want 0/0/1/1", retryProvider.binds.Load(), retryProvider.rollbacks.Load(), retryProvider.reattaches.Load(), retryProvider.detaches.Load())
	}
	if winnerProvider.detaches.Load() != 0 || winnerProvider.rollbacks.Load() != 0 {
		t.Fatal("retry released the original winner's placement ownership")
	}
}

func TestRollbackFailureRetainsExplicitRecoveryDiagnostic(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref, rollbackErr: errors.New("dirty placement retained")}
	diag := &repairDiagnostics{}
	svc, err := NewService(Config{
		Engine: repairEngine(), Store: failingPlacementStore{Store: memstore.New(), err: errors.New("store failed")},
		PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned", Diagnostics: diag,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{}); err == nil {
		t.Fatal("CreateSession succeeded")
	}
	if !strings.Contains(diag.text, "exact placement retained for recovery") {
		t.Fatalf("diagnostics = %q, want retryable recovery record", diag.text)
	}
}

func TestSelectedTemplateAmbiguousCommitNeverRollsBackPublishedPlacement(t *testing.T) {
	provider := &ownershipPlacementProvider{ref: session.EnvironmentRef{Kind: "microvm", ID: "published", Revision: "1"}, commitErr: errors.New("commit response lost")}
	store := memstore.New()
	svc, err := NewService(Config{
		Engine: repairEngine(), Store: store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/owned", OwnershipEnforced: true,
		ExecutionTemplateAllowed: func(*session.Principal, string, string) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	ctx := session.WithPrincipal(t.Context(), &session.Principal{Issuer: "issuer", Subject: "alice", GrantType: session.GrantTypeUser})
	selection := ExecutionSelection{Kind: PlacementSelectorTemplate, ID: "coding", Revision: "v1-" + strings.Repeat("a", 64)}
	created, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{}, ProfileDefault, WithSessionID("ambiguous"), WithExecutionSelection(selection))
	if !errors.Is(err, ErrInternal) || created == nil {
		t.Fatalf("create = %v, %v", created, err)
	}
	persisted, err := store.Load(ctx, created.ID)
	if err != nil || persisted.EnvironmentRef != provider.ref || persisted.ExecutionTemplateRevision != selection.Revision {
		t.Fatalf("published session lost: %v, %v", persisted, err)
	}
	svc.CloseSession(created.ID)
	if provider.rollbacks.Load() != 0 || provider.detaches.Load() != 1 {
		t.Fatalf("published placement rollbacks=%d detaches=%d", provider.rollbacks.Load(), provider.detaches.Load())
	}
}

func TestSuccessfulCreateNeverRollsBack(t *testing.T) {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "logical.environment", Revision: "1"}
	provider := &ownershipPlacementProvider{ref: ref}
	svc := newOwnershipService(t, memstore.New(), provider)
	created, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := provider.rollbacks.Load(); got != 0 {
		t.Fatalf("rollbacks = %d, want 0", got)
	}
	svc.CloseSession(created.ID)
}
