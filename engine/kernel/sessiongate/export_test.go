package sessiongate

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

// SetSubmitCommit replaces g's storage submission for outcome injection. Call
// it before g is shared.
func SetSubmitCommit(g *Gate, fn func(*session.Session, context.Context, *session.SessionCommit) (session.CommitResult, error)) {
	g.submitCommit = fn
}
