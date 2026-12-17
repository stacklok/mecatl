package server_test

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/session/server"
)

func newPlacementTeamTestService(cfg server.Config) (*server.Service, error) {
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if cfg.OwnershipEnforced {
		// Create refuses a caller without a principal when ownership is enforced,
		// so the fixture source gets an owner of its own.
		ctx = session.WithPrincipal(ctx, &session.Principal{Issuer: "https://issuer.example", Subject: "placement-fixture"})
	}
	if err := createPlacementTestSource(ctx, svc); err != nil {
		return nil, err
	}
	return svc, nil
}

//nolint:revive // Test helper keeps the service receiver before its context.
func forkSession(svc *server.Service, ctx context.Context, source session.SessionID, title, effort string) (session.SessionID, error) {
	return svc.ForkSessionSuccessor(ctx, server.ForkSuccessorRequest{Source: source, Title: title, ReasoningEffort: effort})
}

func createPlacementTestSource(ctx context.Context, svc *server.Service) error {
	_, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("source"))
	return err
}
