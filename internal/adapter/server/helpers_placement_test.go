package server_test

import (
	"context"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/nofs"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

type resolverPlacementProvider struct {
	resolve func(context.Context, session.EnvironmentRef) (tool.Environment, error)
}

func (resolverPlacementProvider) Bind(_ context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	if req.Selector.Kind == server.PlacementSelectorNoFS {
		ref := session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "in-tree-v1"}
		return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, nofs.New(), memledger.New(), nil)}, nil
	}
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)}, nil
}

func (p resolverPlacementProvider) Reattach(ctx context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	if req.Ref.Kind == session.EnvKindLocal {
		return server.PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, memfs.NewWorkspace(req.Ref.ID), memledger.New(), nil)}, nil
	}
	if p.resolve == nil {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	env, err := p.resolve(ctx, req.Ref)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	binding := server.PlacementBinding{Ref: req.Ref, Environment: env}
	if env.Workspace() != nil {
		binding.GovernanceRoot = env.Workspace().Root()
	}
	return binding, nil
}

type persistedApprovalPlacement struct{ governanceRoot string }

func (p persistedApprovalPlacement) Bind(_ context.Context, _ server.PlacementBindRequest) (server.PlacementBinding, error) {
	return p.binding(), nil
}

func (p persistedApprovalPlacement) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	binding := p.binding()
	binding.Ref = req.Ref
	binding.Environment = tool.MustEnvironment(req.Ref, memfs.NewWorkspace("/guest/workspace"), memledger.New(), nil)
	return binding, nil
}

func (p persistedApprovalPlacement) binding() server.PlacementBinding {
	ref := session.EnvironmentRef{Kind: "microvm", ID: "opaque", Revision: "v1"}
	return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/guest/workspace"), memledger.New(), nil), GovernanceRoot: p.governanceRoot}
}
