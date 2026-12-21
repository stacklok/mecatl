package server_test

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/serverkit/server"
)

func newPlacementTeamTestService(cfg server.Config) (*server.Service, error) {
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		return nil, err
	}
	if err := createPlacementTestSource(svc); err != nil {
		return nil, err
	}
	return svc, nil
}

//nolint:revive // Test helper keeps the service receiver before its context.
func forkSession(svc *server.Service, ctx context.Context, source session.SessionID, title, effort string) (session.SessionID, error) {
	return svc.ForkSessionSuccessor(ctx, server.ForkSuccessorRequest{Source: source, Title: title, ReasoningEffort: effort})
}

// createPlacementTestSource saves the "source" session the team fixtures place
// from. It is explicitly ownerless (WithOwner(nil)), so it is created the same
// way with or without ownership enforcement.
func createPlacementTestSource(svc *server.Service) error {
	_, err := svc.CreateSessionWithProfile(context.Background(), session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("source"), server.WithOwner(nil))
	return err
}
