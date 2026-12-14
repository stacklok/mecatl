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
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

var _ resourcegroup.Resource = (*SessionRuntime)(nil)

// runtimeMode is the runtime's exclusive active mode.
type runtimeMode int

const (
	// modeIdle admits Commit, Run, and Reload.
	modeIdle runtimeMode = iota
	// modeCommit owns an out-of-band commit, running or paused on unknown
	// acceptance, and its WaitCommit/RetryCommit.
	modeCommit
	// modeRun owns one run, driven or paused, and its WaitRun/RetryRun/Cancel.
	modeRun
)

// SessionRuntime is the live execution owner of one Session under a hosting
// group. Obtain it from Create or Load; zero is unusable and it must not be
// copied after use. It is safe for concurrent use.
//
// The runtime privately owns one sessiongate.Gate, which owns the passive
// Session and serializes its commits. Callers get immutable snapshots, never the
// mutable aggregate or raw storage. Different member runtimes progress
// concurrently. The runtime lives until its Group shuts it down; callers never
// retire it themselves.
//
// At most one mode is active: an out-of-band commit (modeCommit) or one run
// (modeRun), each owning the gate's single commit slot and any uncertain batch
// it leaves, so a retry can never resume another operation's batch. Explicit
// Reload runs only while idle. Work started by Commit, Run, or a retry runs on
// a runtime-owned goroutine; canceling a caller's wait never cancels it.
type SessionRuntime struct {
	handle    *resourcegroup.Handle
	sessionID sessionid.SessionID
	cfg       Config
	gate      *sessiongate.Gate

	// mu is a short control lock guarding the fields below. It is never held
	// across authoring, storage I/O, Reload, or invocation.
	mu sync.Mutex
	// closing is set once by Shutdown and refuses new work.
	closing bool
	mode    runtimeMode
	// reloading marks an in-flight Reload while idle.
	reloading bool
	// commit is the modeCommit operation; run is the modeRun operation.
	commit *commitOp
	run    *runOp
	// unobservedCommit and unobservedRun are resolved detached outcomes that
	// no caller has returned yet; WaitCommit and WaitRun report each once.
	unobservedCommit *commitOp
	unobservedRun    *runStep
	// stateChanged is closed and replaced whenever active work finishes.
	stateChanged chan struct{}
}

// newRuntime wraps sess in a gate whose Reload replays hist.
func newRuntime(h *resourcegroup.Handle, id sessionid.SessionID, cfg Config, hist *history.History, sess *session.Session) (*SessionRuntime, error) {
	gate, err := sessiongate.New(h, sess, cfg.gateConfig(func(ctx context.Context) (*session.Session, error) {
		return session.Load(ctx, hist, id, cfg.Session)
	}))
	if err != nil {
		return nil, err
	}
	return &SessionRuntime{handle: h, sessionID: id, cfg: cfg, gate: gate, stateChanged: make(chan struct{})}, nil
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

// valid reports whether r was built by Create or Load.
func (r *SessionRuntime) valid() bool { return r != nil && r.handle != nil && r.gate != nil }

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
// ctx cancels only this caller's wait, not shared creation; the root append is
// bounded by Config.CommitTimeout. A nil or zero g returns
// resourcegroup.ErrInvalid; other errors come from cfg.Validate,
// resourcegroup.Create, and the root commit.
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
	rt, err := resourcegroup.Create(ctx, g, id.ResourceID(), func(h *resourcegroup.Handle) (*SessionRuntime, error) {
		hist, err := history.New(h.Backend(), cfg.History)
		if err != nil {
			return nil, err
		}
		sess, err := session.New(hist, id, cfg.Session)
		if err != nil {
			return nil, err
		}
		rt, err := newRuntime(h, id, cfg, hist, sess)
		if err != nil {
			return nil, err
		}
		res, err := rt.gate.Commit(func(b *session.SessionCommit) error { return b.Create() })
		if err != nil {
			return nil, err
		}
		if res.ReloadRequired {
			return nil, session.ErrReloadRequired
		}
		return rt, nil
	})
	return rt, id, err
}

// Load returns the runtime for existing Session id in g, replaying its History
// if it is not resident. Concurrent Loads share one construction. A resident
// runtime is returned as is, without applying cfg, including its Invoker. An
// unknown id returns an error matching history.ErrNotFound; an id indexed to a
// different group returns the backend's non-member error
// (groupstorage.ErrNotMember). A nil or zero g, or a zero or malformed id,
// returns resourcegroup.ErrInvalid; invalid cfg returns its validation error;
// all are checked before any lookup. ctx cancels only this caller's wait.
//
// Loading never starts, resumes, or closes a run. If accepted history holds an
// active run, Run returns session.ErrTransition and Cancel, WaitRun, and
// RetryRun return ErrNoActiveRun; recovering such runs is deferred (#2665).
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
	return resourcegroup.Load(ctx, g, id.ResourceID(), func(h *resourcegroup.Handle) (*SessionRuntime, error) {
		hist, err := history.New(h.Backend(), cfg.History)
		if err != nil {
			return nil, err
		}
		sess, err := session.Load(h.Context(), hist, id, cfg.Session)
		if err != nil {
			return nil, err
		}
		return newRuntime(h, id, cfg, hist, sess)
	})
}

// broadcastLocked wakes every goroutine waiting for active work to finish.
func (r *SessionRuntime) broadcastLocked() {
	close(r.stateChanged)
	r.stateChanged = make(chan struct{})
}

// ownedLocked reports Shutdown, then loss of group ownership.
func (r *SessionRuntime) ownedLocked() error {
	if r.closing {
		return resourcegroup.ErrGroupShuttingDown
	}
	return r.handle.Context().Err()
}

// claimLocked checks that r can start new mode-owning work; any active mode or
// Reload returns sessiongate.ErrBusy.
func (r *SessionRuntime) claimLocked() error {
	if err := r.ownedLocked(); err != nil {
		return err
	}
	if r.mode != modeIdle || r.reloading {
		return sessiongate.ErrBusy
	}
	return nil
}

// activeLocked reports whether a runtime goroutine or Reload is still working.
func (r *SessionRuntime) activeLocked() bool {
	return r.reloading || (r.run != nil && r.run.driving) || (r.commit != nil && r.commit.running)
}

// Snapshot returns the latest locally applied accepted state without waiting
// for authoring, storage, invocation, or Reload. The returned snapshot retains
// immutable backing, may be read concurrently, and stays readable after
// Shutdown or lease loss; it neither pins residency nor needs further runtime
// access. A nil or zero runtime returns resourcegroup.ErrInvalid, a runtime
// whose Shutdown has begun resourcegroup.ErrGroupShuttingDown, and a runtime
// whose group ownership context has ended that context's error.
func (r *SessionRuntime) Snapshot() (session.Snapshot, error) {
	if !r.valid() {
		return session.Snapshot{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	err := r.ownedLocked()
	r.mu.Unlock()
	if err != nil {
		return session.Snapshot{}, err
	}
	return r.gate.Snapshot()
}

// Reload replaces the runtime's Session with a fresh replay of accepted
// history after an operation reported ReloadRequired. It is never called
// automatically and grants no invocation authority. It requires an idle
// runtime: an active or paused commit or run, or another Reload, returns
// sessiongate.ErrBusy. It also fails on a nil or zero receiver or nil ctx
// (resourcegroup.ErrInvalid), Shutdown (resourcegroup.ErrGroupShuttingDown),
// ownership loss (the ownership context's error), an already-ended ctx, and
// otherwise with sessiongate.Gate.Reload's errors, including
// sessiongate.ErrNotReloadRequired. On success, it discards unobserved
// outcomes.
//
// A reloaded history may hold an active run this runtime does not drive; see
// Load for the deferred handling.
func (r *SessionRuntime) Reload(ctx context.Context) error {
	if !r.valid() || ctx == nil {
		return resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return err
	}
	if r.mode != modeIdle || r.reloading {
		r.mu.Unlock()
		return sessiongate.ErrBusy
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.reloading = true
	r.mu.Unlock()
	succeeded := false
	defer func() {
		r.mu.Lock()
		r.reloading = false
		if succeeded {
			r.unobservedCommit, r.unobservedRun = nil, nil
		}
		r.broadcastLocked()
		r.mu.Unlock()
	}()
	err := r.gate.Reload(ctx)
	succeeded = err == nil
	return err
}

// Shutdown implements resourcegroup.Resource. It refuses new work, cancels the
// active run's operation context (as Cancel does), and then, while the gate is
// still open and the lease still renewed, waits up to drainCtx for the run
// driver, an out-of-band commit, or Reload to finish, so an interrupted run can
// record its RunEndedInterrupted closeout. It then shuts the gate down with
// drainCtx. If drainCtx ends while work is unresolved, it returns an error
// matching sessiongate.ErrUnresolvedWork and drainCtx's error without claiming
// that the work or its external effects stopped. A paused uncertain commit or
// run with no running goroutine does not block. It is idempotent and returns
// nil on nil or zero receivers; a nil drainCtx returns resourcegroup.ErrInvalid.
// Already-captured snapshots remain readable.
func (r *SessionRuntime) Shutdown(drainCtx context.Context) error {
	if !r.valid() {
		return nil
	}
	if drainCtx == nil {
		return resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	r.closing = true
	if r.mode == modeRun && r.run != nil {
		r.run.cancel()
	}
	r.broadcastLocked()
	unresolved := false
	for r.activeLocked() {
		if drainCtx.Err() != nil {
			unresolved = true
			break
		}
		ch := r.stateChanged
		r.mu.Unlock()
		select {
		case <-ch:
		case <-drainCtx.Done():
		}
		r.mu.Lock()
	}
	r.mu.Unlock()
	gateErr := r.gate.Shutdown(drainCtx)
	if unresolved && gateErr == nil {
		return errors.Join(sessiongate.ErrUnresolvedWork, drainCtx.Err())
	}
	return gateErr
}

// Cancel explicitly stops the active run, distinct from canceling a caller's
// wait or releasing group ownership: it cancels the run's operation context,
// which refuses further execution admission and signals admitted invocation.
// The run driver then records the run as interrupted where its stage allows;
// a paused run does so on RetryRun. Cancel claims no rollback, rejected
// acceptance, or cessation of external effects, and never releases the lease.
// It is idempotent while the run is owned. It returns resourcegroup.ErrInvalid
// for a nil or zero receiver or nil ctx, resourcegroup.ErrGroupShuttingDown
// after Shutdown, the ownership context's error after lease loss, and
// ErrNoActiveRun when no run is owned. ctx is reserved for future
// acknowledgment; Cancel does not block.
func (r *SessionRuntime) Cancel(ctx context.Context) error {
	if !r.valid() || ctx == nil {
		return resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return err
	}
	if r.mode != modeRun || r.run == nil {
		return ErrNoActiveRun
	}
	r.run.cancel()
	return nil
}
