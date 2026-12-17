package server_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/session/server"
)

// bindOnlyHostProvider implements only the declared PlacementProvider method,
// as a host that read the interface alone would write it.
type bindOnlyHostProvider struct{}

func (bindOnlyHostProvider) Bind(context.Context, server.PlacementBindRequest) (server.PlacementBinding, error) {
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}
	return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)}, nil
}

// reattachingHostProvider adds Reattach, which every prompt and every reload of
// a saved session uses to resolve the session's placement.
type reattachingHostProvider struct{ bindOnlyHostProvider }

func (reattachingHostProvider) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	return server.PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, memfs.NewWorkspace(req.Ref.ID), memledger.New(), nil)}, nil
}

// A provider without Reattach could create sessions but every prompt on them
// would fail with ErrPlacementUnavailable (503), because the binder never falls
// back to Bind. NewService refuses it at startup instead.
func TestNewServiceRefusesPlacementProviderWithoutReattach(t *testing.T) {
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Model: "m"})
	svc, err := server.NewService(server.Config{
		Engine: eng, Store: memstore.New(), PlacementProvider: bindOnlyHostProvider{}, PlacementScope: "host", SharedEngineRoot: "/ws",
	})
	if !errors.Is(err, server.ErrConfig) || !strings.Contains(err.Error(), "Reattach") || svc != nil {
		t.Fatalf("NewService(bind-only provider) = %v, %v; want ErrConfig naming Reattach", svc, err)
	}

	svc, err = server.NewService(server.Config{
		Engine: eng, Store: memstore.New(), PlacementProvider: reattachingHostProvider{}, PlacementScope: "host", SharedEngineRoot: "/ws",
	})
	if err != nil {
		t.Fatalf("NewService(reattaching provider): %v", err)
	}
	t.Cleanup(svc.Close)
	ctx := context.Background()
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// The prompt resolves the placement through Reattach and reaches the model.
	if got := persistedTurn(t, svc, sess.ID, "hello"); got != "ok" {
		t.Fatalf("prompt reply = %q, want ok", got)
	}
}

// SetModel on a session that runs on the server default needs
// Config.DefaultResolvedModel.ProviderID: without it the provider the new model
// belongs to cannot be determined. The wire answers InvalidArgument with this
// text, and nothing is built.
func TestSetModelWithoutDefaultProviderIDWireError(t *testing.T) {
	probe := &modelSwitchProbe{}
	svc := modelSwitchServiceWith(t, memstore.New(), probe, func(cfg *server.Config) {
		cfg.DefaultResolvedModel = server.ResolvedModel{ModelID: "shared-model"}
	})
	h := server.NewHarnessServer(svc)
	ctx := context.Background()
	created, err := h.CreateSession(ctx, &mecatlv1.CreateSessionRequest{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_, err = h.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: created.GetSessionId(), ModelId: strp("any-model")})
	const want = "server: invalid argument: the session's provider cannot be determined, so model_id is ambiguous"
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != want {
		t.Fatalf("SetModel without DefaultResolvedModel.ProviderID = %v, want InvalidArgument %q", err, want)
	}
	if built := probe.built(); len(built) != 0 {
		t.Fatalf("factory built %v for a refused switch", built)
	}
}

// With a determinable provider and no listed models for it, SetModel passes any
// model id through to the factory, as create does.
func TestSetModelPassesUnlistedModelWhenProviderListsNone(t *testing.T) {
	probe := &modelSwitchProbe{}
	svc := modelSwitchServiceWith(t, memstore.New(), probe, func(cfg *server.Config) {
		cfg.DefaultResolvedModel = server.ResolvedModel{ProviderID: "unlisted", ModelID: "shared-model"}
	})
	ctx := context.Background()
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	got, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("never-listed")})
	if err != nil {
		t.Fatalf("SetModel(unlisted provider): %v", err)
	}
	if got.ProviderID != "unlisted" || got.ModelID != "never-listed" {
		t.Fatalf("SetModel stored %q/%q, want unlisted/never-listed", got.ProviderID, got.ModelID)
	}
	if built := probe.built(); len(built) != 1 || built[0].ModelID != "never-listed" {
		t.Fatalf("factory built %v, want one build for never-listed", built)
	}
}

// A host that leaves SharedEngineRoot empty sends every create whose placement
// root differs from it to SessionEngine; without a factory those creates are
// refused (the rule the NewService doc states).
func TestCreateOffSharedEngineRootNeedsSessionEngine(t *testing.T) {
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Model: "m"})
	for _, tc := range []struct {
		root    string
		wantErr bool
	}{{root: "/ws"}, {root: "", wantErr: true}} {
		svc, err := server.NewService(server.Config{
			Engine: eng, Store: memstore.New(), PlacementProvider: reattachingHostProvider{}, PlacementScope: "host", SharedEngineRoot: tc.root,
		})
		if err != nil {
			t.Fatalf("NewService(SharedEngineRoot %q): %v", tc.root, err)
		}
		_, err = svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
		svc.Close()
		if tc.wantErr != (err != nil) || tc.wantErr && !errors.Is(err, server.ErrInvalidArgument) {
			t.Fatalf("CreateSession(SharedEngineRoot %q, no SessionEngine) = %v, want error %v (ErrInvalidArgument)", tc.root, err, tc.wantErr)
		}
	}
}

// A SessionEngine factory that returns no Engine is refused at the factory
// boundary with ErrInternal, and whatever it returned is closed: otherwise the
// create would register a nil engine and the first prompt would panic.
func TestSessionEngineWithoutEngineIsRefused(t *testing.T) {
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Model: "m"})
	store := memstore.New()
	closed := 0
	svc, err := server.NewService(server.Config{
		Engine: eng, Store: store, PlacementProvider: reattachingHostProvider{}, PlacementScope: "host",
		NewID: func() session.SessionID { return "no-engine" },
		SessionEngine: func(context.Context, server.ProviderSelector, []server.MCPServerSpec, server.SessionProfile, string, session.PermissionMode) (server.SessionEngineResult, error) {
			return server.SessionEngineResult{ProviderID: "p", ModelID: "m", Close: func() error { closed++; return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	_, err = svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if !errors.Is(err, server.ErrInternal) || !strings.Contains(err.Error(), "returned no Engine") {
		t.Fatalf("CreateSession(factory without Engine) = %v, want ErrInternal naming the missing Engine", err)
	}
	if closed != 1 {
		t.Fatalf("factory result closed %d times, want 1", closed)
	}
	if _, err := store.Load(context.Background(), "no-engine"); err == nil {
		t.Fatal("a create refused for a missing Engine saved the session")
	}
}
