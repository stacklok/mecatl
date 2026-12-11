package server_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

type runContextTestKey struct{}

// seenRunContext is what a tool executing inside a run observes of its context.
type seenRunContext struct {
	decoration string
	root       session.SessionID
	run        agentcredential.Run
	hasRun     bool
}

type runContextProbeTool struct{ seen chan<- seenRunContext }

func (*runContextProbeTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "Probe", Description: "Probe: test tool", Schema: json.RawMessage(`{"type":"object"}`)}
}
func (*runContextProbeTool) ReadOnly() bool { return true }
func (p *runContextProbeTool) Execute(ctx context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	decoration, _ := ctx.Value(runContextTestKey{}).(string)
	root, _ := port.RootSessionIDFromContext(ctx)
	run, hasRun := agentcredential.RunFromContext(ctx)
	p.seen <- seenRunContext{decoration: decoration, root: root, run: run, hasRun: hasRun}
	return session.NewToolResult(call.ID, "probed"), nil
}

// runWithRunContextHook starts one run whose model calls Probe and returns what
// the tool saw plus every RunContextInfo the hook received.
func runWithRunContextHook(t *testing.T, hook func(context.Context, server.RunContextInfo) context.Context) (seenRunContext, []server.RunContextInfo, session.SessionID) {
	t.Helper()
	seen := make(chan seenRunContext, 1)
	cat := tool.NewCatalog()
	cat.MustRegister(&runContextProbeTool{seen: seen})
	store := memstore.New()
	llm := mockllm.New(mockllm.ToolCallTurn(session.NewToolCall("probe-call", "Probe", []byte(`{}`))), mockllm.TextTurn("done"))
	eng := agent.NewEngine(agent.Deps{LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test-model", Store: store})
	var mu sync.Mutex
	var infos []server.RunContextInfo
	svc, err := newPlacementTestService(server.Config{
		Engine: eng, Store: store, EventLog: memstore.NewEventLog(),
		Now:                 func() time.Time { return time.Unix(0, 0) },
		DefaultCapabilities: llm.Capabilities(),
		RunContext: func(ctx context.Context, info server.RunContextInfo) context.Context {
			// The run entry's context already carries the session as the causal root.
			if root, _ := port.RootSessionIDFromContext(ctx); root != info.SessionID {
				t.Errorf("hook context root = %q, want %q", root, info.SessionID)
			}
			mu.Lock()
			infos = append(infos, info)
			mu.Unlock()
			return hook(ctx, info)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	sess, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.StartRun(t.Context(), sess.ID, "go")
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range run.Events() {
			if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
				_ = run.Approve(ev.Ask.AskID, session.VerdictAllowOnce)
			}
		}
	}()
	var got seenRunContext
	select {
	case got = <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not run")
	}
	// Let the run finish before returning, so nothing races with svc.Close.
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not finish")
	}
	svc.FinishRun(sess.ID, run)
	mu.Lock()
	defer mu.Unlock()
	return got, append([]server.RunContextInfo(nil), infos...), sess.ID
}

func TestRunContextHookDecoratesTheContextTheEngineSees(t *testing.T) {
	got, infos, id := runWithRunContextHook(t, func(ctx context.Context, _ server.RunContextInfo) context.Context {
		return context.WithValue(ctx, runContextTestKey{}, "decorated")
	})
	if got.decoration != "decorated" {
		t.Errorf("tool saw decoration %q, want the hook's value", got.decoration)
	}
	if got.root != id {
		t.Errorf("tool saw root %q, want %q", got.root, id)
	}
	if len(infos) != 1 || infos[0].SessionID != id || infos[0].GovernanceRoot != "/ws" {
		t.Errorf("hook infos = %+v, want one for %q with governance root /ws", infos, id)
	}
}

// A hook cannot replace the run identity: the server sets the run after the hook.
func TestRunContextHookCannotReplaceTheRun(t *testing.T) {
	forged := agentcredential.Run{ID: "run_forged", Owner: identitybroker.Owner{Issuer: "https://login.example.com", Subject: "mallory"}}
	got, _, _ := runWithRunContextHook(t, func(ctx context.Context, _ server.RunContextInfo) context.Context {
		return agentcredential.WithRun(ctx, forged)
	})
	// The session has no recorded run owner, so the server's run is none, and the
	// hook's forged one must not survive it.
	if got.hasRun || got.run == forged {
		t.Errorf("tool saw run %+v (present=%v), want the server's (none)", got.run, got.hasRun)
	}
}

// A hook cannot replace the causal root: the server roots the context at the
// session again after the hook.
func TestRunContextHookCannotReplaceTheRoot(t *testing.T) {
	got, _, id := runWithRunContextHook(t, func(ctx context.Context, _ server.RunContextInfo) context.Context {
		return port.WithRootSessionID(ctx, "sess_forged")
	})
	if got.root != id {
		t.Errorf("tool saw root %q, want the session %q", got.root, id)
	}
}

// A hook that returns a nil context is ignored: the run proceeds with the context
// it was handed, still rooted at the session.
func TestRunContextHookNilContextIsIgnored(t *testing.T) {
	got, infos, id := runWithRunContextHook(t, func(context.Context, server.RunContextInfo) context.Context { return nil })
	if got.root != id || got.decoration != "" {
		t.Errorf("tool saw root %q decoration %q, want root %q and no decoration", got.root, got.decoration, id)
	}
	if len(infos) != 1 {
		t.Errorf("hook ran %d times, want 1", len(infos))
	}
}

func completedPlacementSession(t *testing.T, id session.SessionID) *session.Session {
	t.Helper()
	sess := session.New(id, session.ModeDefault, session.EnvironmentRef{Kind: "microvm", ID: "opaque", Revision: "v1"}, session.Limits{}, time.Unix(1, 0))
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Complete(); err != nil {
		t.Fatal(err)
	}
	return sess
}

// Explicit reflection calls the hook with the placement's private governance root
// when a placement binder is wired, and hands the decorated context to the
// reflector.
func TestReflectSessionCallsRunContextWithThePlacementRoot(t *testing.T) {
	store := memstore.New()
	if err := store.Save(t.Context(), completedPlacementSession(t, "reflect-placement")); err != nil {
		t.Fatal(err)
	}
	var infos []server.RunContextInfo
	var reflected string
	svc, err := newPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test-model"}),
		Store:  store, PlacementProvider: persistedApprovalPlacement{governanceRoot: "/host/private-root"}, PlacementScope: "test",
		Now: func() time.Time { return time.Unix(0, 0) },
		RunContext: func(ctx context.Context, info server.RunContextInfo) context.Context {
			infos = append(infos, info)
			return context.WithValue(ctx, runContextTestKey{}, info.GovernanceRoot)
		},
		ReflectSession: func(ctx context.Context, _ *session.Session) (server.ReflectionReceipt, error) {
			reflected, _ = ctx.Value(runContextTestKey{}).(string)
			return server.ReflectionReceipt{Disposition: "completed"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	if _, err := svc.ReflectSession(t.Context(), "reflect-placement"); err != nil {
		t.Fatalf("ReflectSession: %v", err)
	}
	if len(infos) != 1 || infos[0].SessionID != "reflect-placement" || infos[0].GovernanceRoot != "/host/private-root" {
		t.Errorf("hook infos = %+v, want one with the placement's private root", infos)
	}
	if reflected != "/host/private-root" {
		t.Errorf("reflector saw decoration %q, want the hook's value", reflected)
	}
}
