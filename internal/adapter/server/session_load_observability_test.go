package server_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func TestSessionLoadObservability_Scenario1_NotFoundConcealsMissingForeignAndLoadFailure(t *testing.T) {
	const target = session.SessionID("private-target-session")
	owner := &session.Principal{Issuer: "https://issuer.example", Subject: "owner", GrantType: session.GrantTypeUser}
	foreign := &session.Principal{Issuer: "https://other.example", Subject: "foreign", GrantType: session.GrantTypeUser}

	stored := session.New(target, session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := stored.RestoreLabels(owner, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	present := memstore.New()
	if err := present.Save(t.Context(), stored); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		store port.SessionStore
		ctx   context.Context
	}{
		{name: "missing", store: memstore.New(), ctx: session.WithPrincipal(t.Context(), foreign)},
		{name: "foreign", store: present, ctx: session.WithPrincipal(t.Context(), foreign)},
		{name: "classified store failure", store: loadFailingStore{err: port.NewSessionLoadFailure(port.SessionLoadFailureStore, fmt.Errorf("redis key mecatl:session:%s", target))}, ctx: session.WithPrincipal(t.Context(), foreign)},
		{name: "classified snapshot failure", store: loadFailingStore{err: port.NewSessionLoadFailure(port.SessionLoadFailureSnapshot, fmt.Errorf("blob for %s", target))}, ctx: session.WithPrincipal(t.Context(), foreign)},
		{name: "unknown failure", store: loadFailingStore{err: fmt.Errorf("raw failure for %s", target)}, ctx: session.WithPrincipal(t.Context(), foreign)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newLoadObservabilityService(t, tc.store, port.NopDiagnostics{}, nil)
			got, err := svc.GetSession(tc.ctx, target)
			if got != nil || !errors.Is(err, server.ErrNotFound) {
				t.Fatalf("GetSession = (%v, %v), want nil NotFound", got, err)
			}
			if got := err.Error(); got != server.ErrNotFound.Error() {
				t.Fatalf("caller error = %q, want target-free %q", got, server.ErrNotFound)
			}
		})
	}
}

func newLoadObservabilityService(t *testing.T, store port.SessionStore, diag port.Diagnostics, metric func(port.SessionLoadFailureClass)) *server.Service {
	t.Helper()
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Store: store})
	svc, err := newPlacementTestService(server.Config{Engine: eng, Store: store, OwnershipEnforced: true, Diagnostics: diag, SessionLoadFailureMetric: metric})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}
