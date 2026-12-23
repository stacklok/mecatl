package resourcegroup

import (
	"context"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Handle is a constructor's view of its owning Group. It is created by Load or
// Create, is safe for concurrent use, and may be retained by the resource for
// its lifetime. The zero Handle carries no authority.
type Handle struct {
	gid     groupid.GroupID
	id      engineid.ID
	ctx     context.Context
	backend history.Backend
}

// GroupID returns the owning group's identity, or zero on nil/zero receivers.
func (h *Handle) GroupID() groupid.GroupID {
	if h == nil {
		return groupid.GroupID{}
	}
	return h.gid
}

// ResourceID returns the resource identity, or zero on nil/zero receivers.
func (h *Handle) ResourceID() engineid.ID {
	if h == nil {
		return engineid.ID{}
	}
	return h.id
}

// Context returns the Group ownership context. It is canceled on lease loss,
// when graceful shutdown times out or fails, and always before the Group
// releases its lease and closes Done. Nil/zero receivers return a canceled
// context.
func (h *Handle) Context() context.Context {
	if h == nil || h.ctx == nil {
		return canceledCtx
	}
	return h.ctx
}

// Backend returns history storage restricted to ResourceID and fenced by the
// Group's lease generation, or nil on nil/zero receivers. Appends fail once a
// successor claims the group or the generation is released.
func (h *Handle) Backend() history.Backend {
	if h == nil {
		return nil
	}
	return h.backend
}

// --- Package-internal caller surface ---

// canceledCtx is returned by zero Handles so callers never observe live
// authority without a Group.
var canceledCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()
