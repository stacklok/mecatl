package server_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// openCountStore records how many broker opens had happened each time the
// service created a session in the store.
type openCountStore struct {
	*memstore.Store
	broker *recordingBroker

	mu      sync.Mutex
	atSaves []int
}

func (s *openCountStore) Create(ctx context.Context, sess *session.Session) error {
	s.mu.Lock()
	s.atSaves = append(s.atSaves, s.broker.openCount())
	s.mu.Unlock()
	return s.Store.Create(ctx, sess)
}

func (s *openCountStore) opensAtCreate() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.atSaves...)
}

// TestIdentityBrokerOpensBeforeTheCreateSavesOnlyWithAToken proves where a
// create's broker open sits relative to its save. A request with an access
// token opens first, so a refused token fails the create before it saved
// anything; a request without one saves first and opens for the saved session.
func TestIdentityBrokerOpensBeforeTheCreateSavesOnlyWithAToken(t *testing.T) {
	var store *openCountStore
	f := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) {
		store = &openCountStore{Store: cfg.Store.(*memstore.Store)}
		cfg.Store = store
	})
	store.broker = f.broker

	f.within(t, func(ctx context.Context) {
		if _, err := f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{}); err != nil {
			t.Error(err)
		}
	})
	if got := store.opensAtCreate(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("broker opens when a create with a token saved = %v, want [1]", got)
	}
	if f.broker.openCount() != 1 {
		t.Fatalf("broker opens after the create with a token = %d, want its one pre-open", f.broker.openCount())
	}

	if _, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{}); err != nil {
		t.Fatal(err)
	}
	if got := store.opensAtCreate(); len(got) != 2 || got[1] != 1 {
		t.Fatalf("broker opens when a create without a token saved = %v, want the second save to see no new open", got)
	}
	if f.broker.openCount() != 2 {
		t.Fatalf("broker opens after the create without a token = %d, want 2: the open after the save", f.broker.openCount())
	}
}

// rollbackProvider is the test placement provider with a counted Rollback on
// every binding it provisions.
type rollbackProvider struct {
	testPlacementProvider
	rollbacks atomic.Int32
}

func (p *rollbackProvider) Bind(ctx context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	binding, err := p.testPlacementProvider.Bind(ctx, req)
	if err == nil {
		binding.Rollback = func() error { p.rollbacks.Add(1); return nil }
	}
	return binding, err
}

// TestIdentityBrokerRefusedCreateReleasesWhatItBuilt proves a create whose
// token the broker refuses releases the per-session engine slot it took and
// rolls back the placement it provisioned: the refusal comes after both are
// built, and the session was never saved.
func TestIdentityBrokerRefusedCreateReleasesWhatItBuilt(t *testing.T) {
	provider := &rollbackProvider{testPlacementProvider: testPlacementProvider{root: "/ws", firstBind: &atomic.Bool{}}}
	var built, closed atomic.Int32
	f := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) {
		cfg.MaxSessionEngines = 1
		cfg.PlacementProvider = provider
		cfg.PlacementScope = "test"
		cfg.SessionEngine = func(context.Context, server.ProviderSelector, []mcp.ServerConfig, server.SessionProfile, string, session.PermissionMode) (server.SessionEngineResult, error) {
			built.Add(1)
			eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model"})
			return server.SessionEngineResult{Engine: eng, ModelID: "test-model", ProviderID: "test", Close: func() error { closed.Add(1); return nil }}, nil
		}
	})
	selector := server.ProviderSelector{ProviderID: "test"}
	create := func(bearer string) error {
		var err error
		withinRequest(t, "unary", f.auth, bearer, func(ctx context.Context) {
			_, err = f.svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, selector, server.ProfileDefault)
		})
		return err
	}

	f.as1.refuseWith("token_used")
	if err := create(f.token()); !errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("create with a refused token = %v, want %v", err, server.ErrBearerRejected)
	}
	if built.Load() != 1 || closed.Load() != 1 {
		t.Fatalf("the refused create built %d engines and closed %d, want 1 and 1", built.Load(), closed.Load())
	}
	if got := provider.rollbacks.Load(); got != 1 {
		t.Fatalf("placement rollbacks after the refused create = %d, want 1", got)
	}
	// The one engine slot is free again: with the cap at 1, this create would
	// fail with ErrTooManySessionEngines if the refused one still held it.
	f.as1.refuseWith("")
	if err := create(f.token()); err != nil {
		t.Fatalf("create after the refused one = %v, want the engine slot free", err)
	}
	if got := provider.rollbacks.Load(); got != 1 {
		t.Fatalf("placement rollbacks after a create that saved = %d, want still 1", got)
	}
}

// TestIdentityBrokerOpenRecordRefusalsArePerService proves two services over
// one broker keep separate refusal windows: a second unrecorded open is
// answered as unavailable only by the service that already answered a first
// one for the same caller.
func TestIdentityBrokerOpenRecordRefusalsArePerService(t *testing.T) {
	first := newSessionOpenFixture(t, mockllm.New())
	second := newIdentityBrokerService(t, first.broker, mockllm.New())
	create := func(svc *server.Service) error {
		var err error
		withinRequest(t, "unary", first.auth, first.token(), func(ctx context.Context) {
			_, err = svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
		})
		return err
	}
	first.records.refuseOpens.Store(true)
	for _, step := range []struct {
		name string
		svc  *server.Service
		want error
	}{
		{"the first service's first refusal", first.svc, server.ErrBearerRejected},
		// Its window is open, but only for the first service.
		{"the second service's first refusal", second, server.ErrBearerRejected},
		{"the first service's repeat", first.svc, server.ErrIdentityBrokerUnavailable},
		{"the second service's repeat", second, server.ErrIdentityBrokerUnavailable},
	} {
		if err := create(step.svc); !errors.Is(err, step.want) {
			t.Fatalf("%s = %v, want %v", step.name, err, step.want)
		}
	}
}
