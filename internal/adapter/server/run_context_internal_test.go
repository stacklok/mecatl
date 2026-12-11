package server

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// rootedRunContext is the one place the seven run entries (RetryFailedRun,
// startRunContentLocked, resolvePersistedRunAsk, resumeFromAwaiting, both
// authorization continuations and resolvePersistedPlanAsk) build the context
// they hand the engine, so the hook contract is pinned here on a fabricated
// session.
func TestRootedRunContextCallsTheHook(t *testing.T) {
	alice := &session.Principal{Issuer: "https://login.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}
	sess := session.New("root-7", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "r1"}, session.Limits{}, time.Unix(1, 0))
	sess.BeginRunFor("run_a", alice)
	want := agentcredential.Run{ID: "run_a", Owner: identitybroker.Owner{Issuer: alice.Issuer, Subject: alice.Subject}}
	type key struct{}
	// A caller context carrying another root, which the session overwrites.
	outer := port.WithRootSessionID(t.Context(), "stale-root")

	for name, tc := range map[string]struct {
		hook       func(context.Context, RunContextInfo) context.Context
		decoration any
	}{
		"decorating hook": {func(ctx context.Context, _ RunContextInfo) context.Context {
			return context.WithValue(ctx, key{}, "set")
		}, "set"},
		"nil result is ignored": {func(context.Context, RunContextInfo) context.Context { return nil }, nil},
		"hook cannot replace the run": {func(ctx context.Context, _ RunContextInfo) context.Context {
			return agentcredential.WithRun(ctx, agentcredential.Run{ID: "run_forged", Owner: identitybroker.Owner{Issuer: "i", Subject: "mallory"}})
		}, nil},
		"nil hook": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var got []RunContextInfo
			var rootSeen session.SessionID
			svc := &Service{}
			if tc.hook != nil {
				svc.cfg.RunContext = func(ctx context.Context, info RunContextInfo) context.Context {
					got = append(got, info)
					rootSeen, _ = port.RootSessionIDFromContext(ctx)
					return tc.hook(ctx, info)
				}
			}
			ctx := svc.rootedRunContext(outer, sess, "/governance")
			if tc.hook != nil {
				if len(got) != 1 || got[0] != (RunContextInfo{SessionID: "root-7", GovernanceRoot: "/governance"}) {
					t.Fatalf("hook infos = %+v, want one with the session and its governance root", got)
				}
				if rootSeen != "root-7" {
					t.Errorf("hook context root = %q, want the session", rootSeen)
				}
			}
			if root, _ := port.RootSessionIDFromContext(ctx); root != "root-7" {
				t.Errorf("root = %q, want root-7", root)
			}
			if run, ok := agentcredential.RunFromContext(ctx); !ok || run != want {
				t.Errorf("run = %+v, %v; want the server's %+v", run, ok, want)
			}
			if d := ctx.Value(key{}); d != tc.decoration {
				t.Errorf("decoration = %v, want %v", d, tc.decoration)
			}
		})
	}
}

// Without a placement binder explicit reflection has no private root to bind, so
// the hook is not called and the reflector gets the caller's context.
func TestReflectSessionWithoutPlacementBinderSkipsRunContext(t *testing.T) {
	store := memstore.New()
	if err := store.Save(t.Context(), completedAuxiliaryUsageSession(t, "reflect-no-binder")); err != nil {
		t.Fatal(err)
	}
	called := false
	svc := &Service{cfg: Config{
		Store: store, Diagnostics: port.NopDiagnostics{},
		MutationCapability: NewSessionMutationCapability(false),
		RunContext: func(ctx context.Context, _ RunContextInfo) context.Context {
			called = true
			return ctx
		},
		ReflectSession: func(context.Context, *session.Session) (ReflectionReceipt, error) {
			return ReflectionReceipt{Disposition: "completed"}, nil
		},
	}}
	if _, err := svc.ReflectSession(t.Context(), "reflect-no-binder"); err != nil {
		t.Fatalf("ReflectSession: %v", err)
	}
	if called {
		t.Error("RunContext ran for a reflection with no placement binder")
	}
}
