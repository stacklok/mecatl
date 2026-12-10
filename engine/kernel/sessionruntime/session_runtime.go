package sessionruntime

import (
	"context"
	"errors"
	"sync"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// ErrNotImplemented reports a provisional operation that accepts no input,
// executes nothing, and sends no cancellation signal.
var ErrNotImplemented = errors.New("session runtime operation not implemented")

var _ resourcegroup.Resource = (*SessionRuntime)(nil)

// SessionRuntime is the live execution owner of one Session under a hosting
// group. Obtain it from Create or Load; zero is unusable and it must not be
// copied after use. It is safe for concurrent use.
//
// The runtime privately owns one passive Session and serializes access to it
// under mu. Callers get immutable snapshots, never the mutable aggregate or raw
// storage. Different member runtimes progress concurrently. The runtime lives
// until its Group shuts it down; callers never retire it themselves.
type SessionRuntime struct {
	handle    *resourcegroup.Handle
	sessionID sessionid.SessionID

	// mu serializes Session access and guards closed.
	mu     sync.Mutex
	sess   *session.Session
	closed bool
}

// GroupID returns the hosting group's stable identity, or zero for a zero/nil
// runtime. It does not assert that the runtime is still resident or authorized.
func (r *SessionRuntime) GroupID() groupid.GroupID {
	if r == nil {
		return groupid.GroupID{}
	}
	return r.handle.GroupID()
}

// SessionID returns the Session identity, which also keys its canonical History,
// or zero for a zero/nil runtime.
func (r *SessionRuntime) SessionID() sessionid.SessionID {
	if r == nil {
		return sessionid.SessionID{}
	}
	return r.sessionID
}

// ID returns the same stable identity as SessionID, including zero on nil/zero
// runtimes.
func (r *SessionRuntime) ID() sessionid.SessionID { return r.SessionID() }

// validGroup reports whether g can host a resource.
func validGroup(g *resourcegroup.Group) bool {
	return g != nil && g.GroupID() != (groupid.GroupID{})
}

// Create allocates a new Session in g, commits its creation record, and returns
// the live runtime with its SessionID. Group, config, and ctx are checked before
// the ID is allocated, so those failures return a zero ID. After that the
// allocated nonzero ID is returned even on error: it proves neither acceptance
// nor membership. A failed or uncertain root commit can leave accepted history
// behind, which is never deleted as rollback, so an abandoned ID can orphan
// history; a future janitor policy may reclaim initialization-only histories.
// ctx cancels only this caller's wait, not shared creation. A nil or zero g
// returns resourcegroup.ErrInvalid; other errors come from cfg.Validate and
// resourcegroup.Create.
func Create(ctx context.Context, g *resourcegroup.Group, cfg Config) (*SessionRuntime, sessionid.SessionID, error) {
	if !validGroup(g) {
		return nil, sessionid.SessionID{}, resourcegroup.ErrInvalid
	}
	if err := cfg.Validate(); err != nil {
		return nil, sessionid.SessionID{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, sessionid.SessionID{}, err
	}
	id := sessionid.NewSessionID()
	rt, err := resourcegroup.Create(ctx, g, id.ResourceID(), func(initCtx context.Context, h *resourcegroup.Handle) (*SessionRuntime, error) {
		hist, err := history.New(h.Backend(), cfg.History)
		if err != nil {
			return nil, err
		}
		sess, err := session.New(hist, id, cfg.Session)
		if err != nil {
			return nil, err
		}
		commit, err := sess.BeginCommit()
		if err != nil {
			return nil, err
		}
		defer commit.Discard() //nolint:errcheck // a no-op after submission; the batch is abandoned with the Session otherwise
		if err := commit.Create(); err != nil {
			return nil, err
		}
		if _, err := sess.SubmitCommit(initCtx, commit); err != nil {
			return nil, err
		}
		return &SessionRuntime{handle: h, sessionID: id, sess: sess}, nil
	})
	return rt, id, err
}

// Load returns the runtime for existing Session id in g, replaying its History
// if it is not resident. Concurrent Loads share one construction. A resident
// runtime is returned as is, without applying cfg. An unknown id returns an
// error matching history.ErrNotFound; an id indexed to a different group returns
// the backend's non-member error (groupstorage.ErrNotMember). A nil or zero g,
// or a zero or malformed id, returns resourcegroup.ErrInvalid; invalid cfg
// returns its validation error; all are checked before any lookup. ctx cancels
// only this caller's wait.
func Load(ctx context.Context, g *resourcegroup.Group, id sessionid.SessionID, cfg Config) (*SessionRuntime, error) {
	if !validGroup(g) {
		return nil, resourcegroup.ErrInvalid
	}
	if _, err := sessionid.ParseSessionID(id.String()); err != nil {
		return nil, resourcegroup.ErrInvalid
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return resourcegroup.Load(ctx, g, id.ResourceID(), func(initCtx context.Context, h *resourcegroup.Handle) (*SessionRuntime, error) {
		hist, err := history.New(h.Backend(), cfg.History)
		if err != nil {
			return nil, err
		}
		sess, err := session.Load(initCtx, hist, id, cfg.Session)
		if err != nil {
			return nil, err
		}
		return &SessionRuntime{handle: h, sessionID: id, sess: sess}, nil
	})
}

// Snapshot captures accepted state through the runtime's serialized Session
// access. The returned snapshot retains immutable backing, may be read
// concurrently, and stays readable after Shutdown or lease loss; it neither
// pins residency nor needs further runtime access. A nil or zero runtime returns
// resourcegroup.ErrInvalid, a canceled ctx its error, a runtime that Shutdown
// has retired resourcegroup.ErrGroupShuttingDown, and a runtime whose group
// ownership context has ended that context's error.
func (r *SessionRuntime) Snapshot(ctx context.Context) (session.Snapshot, error) {
	if r == nil || r.sess == nil || r.handle == nil {
		return session.Snapshot{}, resourcegroup.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return session.Snapshot{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return session.Snapshot{}, resourcegroup.ErrGroupShuttingDown
	}
	if err := r.handle.Context().Err(); err != nil {
		return session.Snapshot{}, err
	}
	return r.sess.Snapshot(), nil
}

// Shutdown implements resourcegroup.Resource: it retires the runtime so later
// Snapshot calls fail, waiting for any in-progress Snapshot capture. It is
// idempotent, does no I/O, and returns nil, including on nil/zero receivers.
// Already-captured snapshots remain readable. No execution exists yet to drain.
func (r *SessionRuntime) Shutdown(context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

// Run proposes submitting input and driving one execution sequence. It reuses
// the Session payload: input's authoring ordinals must be zero; allocation and
// accepted identity belong to the runtime/aggregate, not the caller. Input must
// stay stable during the call; retained input will require bounded detachment.
// At most one sequence may be active; no queue/steering policy is selected here.
//
// Provisional: the first interaction consumer must refine accepted identity,
// progress, and uncertainty reporting before implementation. Stopping a caller's
// wait must not imply rejected acceptance, cancel execution, or discard pending
// state; explicit Cancel is separate. Neither an accepted commitment nor Run's
// context grants ownership, permits automatic re-invocation, or bypasses final
// execution admission. A bare error is not the intended complete outcome report.
// Currently it always returns ErrNotImplemented and neither accepts nor runs input.
func (*SessionRuntime) Run(context.Context, session.UserInput) error {
	return ErrNotImplemented
}

// Cancel proposes explicitly stopping the currently active execution sequence,
// distinct from canceling an observer's wait or releasing group ownership.
// It must close further execution admission and signal admitted work, not claim
// rollback, rejected storage acceptance, or cessation of external effects.
// Run correlation and acknowledgment/reporting need refinement with Run before
// implementation; this signature is not a chosen steering or queue protocol.
// Currently it always returns ErrNotImplemented and sends no cancellation signal.
func (*SessionRuntime) Cancel(context.Context) error {
	return ErrNotImplemented
}
