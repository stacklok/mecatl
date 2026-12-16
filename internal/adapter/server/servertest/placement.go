package servertest

import (
	"context"
	"sync/atomic"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/nofs"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// NewPlacementTestService builds a server.Service over cfg, filling in what
// every test needs to get past placement: a PlacementProvider that binds each
// session to an in-memory workspace rooted at "/ws" (or cfg.SharedEngineRoot), and
// the placement scope "test". A cfg that sets PlacementProvider keeps it, and
// keeps its own PlacementScope.
func NewPlacementTestService(cfg server.Config) (*server.Service, error) {
	if cfg.SharedEngineRoot == "" {
		cfg.SharedEngineRoot = "/ws"
	}
	if cfg.PlacementProvider == nil {
		cfg.PlacementProvider = PlacementProvider{Root: cfg.SharedEngineRoot, FirstBind: &atomic.Bool{}}
		cfg.PlacementScope = "test"
	}
	return server.NewService(cfg)
}

// PlacementProvider is an in-memory server.PlacementProvider. It binds a session
// to a memfs workspace rooted at Root ("/ws" when empty), or to no filesystem
// when the selector asks for none, and reattaches by the recorded reference.
// The zero value is usable.
type PlacementProvider struct {
	// Root is the workspace root a new session binds to; empty means "/ws".
	Root string
	// Workspaces, when set, supplies the workspace for a root instead of a fresh
	// memfs one. Returning nil makes the binding fail with
	// server.ErrPlacementUnavailable.
	Workspaces func(root string) tool.Workspace
	// FirstBind is carried for tests that embed the provider and want a shared
	// first-bind flag; the provider itself does not read it.
	FirstBind *atomic.Bool
}

func (p PlacementProvider) workspace(root string) tool.Workspace {
	if p.Workspaces != nil {
		return p.Workspaces(root)
	}
	return memfs.NewWorkspace(root)
}

// Bind implements server.PlacementProvider.
func (p PlacementProvider) Bind(_ context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	if req.Selector.Kind == server.PlacementSelectorNoFS {
		ref := session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "in-tree-v1"}
		return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, nofs.New(), memledger.New(), nil)}, nil
	}
	root := p.Root
	if root == "" {
		root = "/ws"
	}
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: root, Revision: "in-tree-v1"}
	ws := p.workspace(root)
	if ws == nil {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, ws, memledger.New(), nil)}, nil
}

// ListWorktrees implements server.PlacementProvider; it finds none.
func (PlacementProvider) ListWorktrees(context.Context, server.PlacementDiscoveryRequest) ([]server.ScopedWorktree, error) {
	return nil, nil
}

// Reattach implements server.PlacementProvider.
func (p PlacementProvider) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	if req.Ref.Kind == session.EnvKindNoFS {
		return server.PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, nofs.New(), memledger.New(), nil)}, nil
	}
	ws := p.workspace(req.Ref.ID)
	if ws == nil {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	return server.PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, ws, memledger.New(), nil)}, nil
}
