package server_test

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
)

type loadFailingStore struct{ err error }

func (loadFailingStore) Save(context.Context, *session.Session) error { return nil }

// Create accepts every session as Save does, so a service with ownership
// enforced accepts the store (NewService refuses a store that cannot create).
func (loadFailingStore) Create(context.Context, *session.Session) error { return nil }

func (s loadFailingStore) Load(context.Context, session.SessionID) (*session.Session, error) {
	return nil, s.err
}
