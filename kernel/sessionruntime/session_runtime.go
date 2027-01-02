package sessionruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessiongate"
)

var _ resourcegroup.Resource = (*SessionRuntime)(nil)

// SessionRuntime is the live execution owner of one Session under a hosting
// group. Obtain it from Create, Load, or Get; zero is unusable and it must not
// be copied after use. It is safe for concurrent use.
//
// Callers observe immutable snapshots rather than the mutable aggregate or raw
// storage, and different member runtimes progress concurrently. A runtime lives
// until its Group shuts it down.
//
// At most one operation owns writes at a time — an out-of-band Commit,
// CloseInterruptedRun, or one Run — including any paused uncertain batch it
// leaves, so a retry never resumes another operation's batch. Reload runs only
// while idle. Canceling a caller's wait context never cancels started work.
type SessionRuntime struct {
	handle    *resourcegroup.Handle
	sessionID sessionid.SessionID
	cfg       Config
	// policy is cfg.modelPolicy() resolved once at construction.
	policy modelexec.ModelPolicy
	gate   *sessiongate.Gate

	// mu is a short control lock guarding the fields below and each Run's
	// shared state. It is never held across authoring, storage I/O, Reload, or
	// invocation. Lock order is a settlement wrapper's fenceMu, then
	// modelexec's emit barrier, then mu, then any Subscription.mu.
	mu sync.Mutex
	// closing is set once by Shutdown and refuses new work.
	closing bool
	// shutdownWake is closed once under mu when Shutdown begins; never
	// reassigned so retry loops read it lock-free.
	shutdownWake chan struct{}
	// drainStopped (under mu) guards closing drainStop once when drainCtx ends;
	// drainStop is never reassigned so retry loops read it lock-free.
	drainStopped bool
	drainStop    chan struct{}
	mode         runtimeMode
	// reloading marks an in-flight Reload while idle.
	reloading bool
	// commit is the modeCommit operation; run is the modeRun operation.
	commit *commitOp
	run    *Run
	// unobservedCommit is a resolved detached commit outcome that no caller
	// has returned yet; WaitCommit reports it once.
	unobservedCommit *commitOp
	// published is the latest locally applied accepted snapshot, advanced
	// only by onCommit and Reload, so Snapshot and Subscribe agree exactly.
	published session.Snapshot
	// provisional is the active request's tip cache, or nil.
	provisional *provisionalBuilder
	// commitStatus is the active automatic storage-commit retry status, or nil
	// when no automatic commit retry is in progress.
	commitStatus *CommitStatusEvent
	// subs are the registered, not closed, lagged, or shut down subscriptions.
	subs map[*Subscription]struct{}
	// stateChanged is closed and replaced whenever active work finishes or the
	// last abandoned call exits.
	stateChanged chan struct{}
	// abandonedCount is the number of abandoned calls whose goroutines have not
	// returned yet; Shutdown waits for it to reach zero within drainCtx.
	abandonedCount int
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

// Create allocates a new Session in g, commits its creation record, and returns
// the live runtime with its SessionID. Group, fn, and ctx are validated before
// ID allocation, and a failure there, or an fn or Config.Validate error this
// call observes (see ConfigFunc), returns a zero ID. Otherwise the allocated
// nonzero ID is returned even on error, proving neither acceptance nor
// membership. A failed or uncertain root commit can orphan accepted history.
// ctx cancels only this caller's wait; the root append is bounded by
// Config.CommitTimeout and stays single-attempt even when Config.CommitRetry is
// enabled. Returns resourcegroup.ErrInvalid for a nil/zero g or nil fn, or
// errors from fn, Config.Validate, resourcegroup.Create, and the root commit.
func Create(ctx context.Context, g *resourcegroup.Group, fn ConfigFunc) (*SessionRuntime, sessionid.SessionID, error) {
	if !validGroup(g) || fn == nil {
		return nil, sessionid.SessionID{}, resourcegroup.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, sessionid.SessionID{}, err
	}
	id := sessionid.NewSessionID()
	var configFailed atomic.Bool
	rt, err := resourcegroup.Create(ctx, g, id.ResourceID(), func(h *resourcegroup.Handle) (*SessionRuntime, error) {
		cfg, err := fn(h.Context(), id)
		if err != nil {
			configFailed.Store(true)
			return nil, err
		}
		if err := cfg.Validate(); err != nil {
			configFailed.Store(true)
			return nil, err
		}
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
	if err != nil && configFailed.Load() {
		return nil, sessionid.SessionID{}, err
	}
	return rt, id, err
}

// Load returns the runtime for existing Session id in g, replaying its History
// if it is not resident. Concurrent Loads share one construction. A resident
// runtime is returned as is without calling fn (see ConfigFunc). An unknown id
// returns an error matching history.ErrNotFound; an id indexed to a different
// group returns the backend's non-member error (groupstorage.ErrNotMember). A
// nil or zero g, a zero or malformed id, or a nil fn returns
// resourcegroup.ErrInvalid before any lookup; errors from fn and
// Config.Validate propagate from cold construction. ctx cancels only this
// caller's wait.
//
// Loading never starts, resumes, or closes a run. If accepted history holds an
// active run, ActiveRun reports none and StartRun fails with
// session.ErrTransition until the caller explicitly closes it out with
// CloseInterruptedRun.
func Load(ctx context.Context, g *resourcegroup.Group, id sessionid.SessionID, fn ConfigFunc) (*SessionRuntime, error) {
	if !validGroup(g) || fn == nil || !id.Valid() {
		return nil, resourcegroup.ErrInvalid
	}
	return resourcegroup.Load(ctx, g, id.ResourceID(), func(h *resourcegroup.Handle) (*SessionRuntime, error) {
		cfg, err := fn(h.Context(), id)
		if err != nil {
			return nil, err
		}
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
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

// Get returns the currently resident runtime for Session id in g without
// triggering cold loading or storage I/O. It returns (nil, false, nil) when
// absent or still constructing, resourcegroup.ErrInvalid on a nil/zero g or
// zero/malformed id, and otherwise the errors of resourcegroup.Get.
func Get(g *resourcegroup.Group, id sessionid.SessionID) (*SessionRuntime, bool, error) {
	if !validGroup(g) || !id.Valid() {
		return nil, false, resourcegroup.ErrInvalid
	}
	return resourcegroup.Get[*SessionRuntime](g, id.ResourceID())
}

// Snapshot returns the latest locally applied accepted state without waiting
// for authoring, storage, invocation, or Reload. The returned snapshot retains
// immutable backing, may be read concurrently, and stays readable after
// Shutdown or lease loss; it neither pins residency nor needs further runtime
// access. A nil or zero runtime returns resourcegroup.ErrInvalid, a runtime
// whose Shutdown has begun resourcegroup.ErrGroupShuttingDown, and a runtime
// whose group ownership context has ended that context's error. It equals
// the Snapshot of the latest EventCommitted or EventReloaded published.
func (r *SessionRuntime) Snapshot() (session.Snapshot, error) {
	if !r.valid() {
		return session.Snapshot{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return session.Snapshot{}, err
	}
	return r.published, nil
}

// Reload replaces the runtime's Session with a fresh replay of accepted
// history after an operation reported ReloadRequired. It is never called
// automatically and grants no invocation authority. It requires an idle
// runtime: an active or paused commit or run, or another Reload, returns
// sessiongate.ErrBusy. It also fails on a nil or zero receiver or nil ctx
// (resourcegroup.ErrInvalid), Shutdown (resourcegroup.ErrGroupShuttingDown),
// ownership loss (the ownership context's error), an already-ended ctx, and
// otherwise with sessiongate.Gate.Reload's errors, including
// sessiongate.ErrNotReloadRequired. On success, it discards an unobserved
// commit outcome and publishes EventReloaded with the reloaded snapshot;
// subscriptions stay open.
//
// A reloaded history may hold a foreign active run this runtime does not drive;
// call CloseInterruptedRun to close it out before starting a new run.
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
	var (
		succeeded bool
		snap      session.Snapshot
		snapErr   error
	)
	defer func() {
		r.mu.Lock()
		r.reloading = false
		if succeeded {
			r.unobservedCommit, r.provisional, r.commitStatus = nil, nil, nil
			if snapErr == nil {
				r.published = snap
				r.publishLocked(Event{Kind: EventReloaded, Reloaded: &ReloadedEvent{Snapshot: snap}}, pruneAll, session.ModelRequestID{})
			}
		}
		r.broadcastLocked()
		r.mu.Unlock()
	}()
	err := r.gate.Reload(ctx)
	if succeeded = err == nil; succeeded {
		snap, snapErr = r.gate.Snapshot()
	}
	return err
}

// Shutdown implements resourcegroup.Resource. It refuses new work (including
// Run.Cancel), cancels any active run with resourcegroup.ErrGroupShuttingDown
// (unless Run.Cancel already signaled it), wakes any active commit-retry
// backoff early once, and waits up to drainCtx for active work (run driver,
// out-of-band/recovery commit, or Reload) to finish while subscriptions remain
// open. A paused uncertain commit or run with no active driver does not block
// this wait, though the gate still drains any admitted tool workers up to
// drainCtx.
//
// Afterward, subscriptions close (their Next drains queued events then returns
// resourcegroup.ErrGroupShuttingDown), the gate shuts down with drainCtx, and
// Shutdown waits up to drainCtx for abandoned calls (see
// Config.SettlementTimeout) to return. When drainCtx ends, active commit-retry
// backoff aborts immediately and calls still waiting out their settlement grace
// period are abandoned with AbandonShutdownDrain. If drainCtx ends with
// unresolved or still-running abandoned work, Shutdown returns an error
// matching sessiongate.ErrUnresolvedWork and drainCtx.Err() without claiming
// that work or external effects stopped.
//
// Shutdown is idempotent and returns nil on nil/zero receivers; a nil drainCtx
// returns resourcegroup.ErrInvalid. Captured snapshots remain readable.
func (r *SessionRuntime) Shutdown(drainCtx context.Context) error {
	if !r.valid() {
		return nil
	}
	if drainCtx == nil {
		return resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	drainLive := drainCtx.Err() == nil
	if !r.closing {
		r.closing = true
		if drainLive {
			close(r.shutdownWake)
		}
	}
	if drainLive {
		r.cancelRunLocked()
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
	for sub := range r.subs {
		sub.shutdownLocked()
	}
	clear(r.subs)
	r.mu.Unlock()
	gateErr := r.gate.Shutdown(drainCtx)

	r.mu.Lock()
	// Close drainStop and cancel any still-live run only after r.gate.Shutdown
	// has closed the gate under its lock, so work woken from settlement
	// abandonment, retry backoff, or run cancellation cannot start a new commit
	// that races Gate.Shutdown.
	if drainCtx.Err() != nil {
		r.closeDrainStopLocked()
		r.cancelRunLocked()
	}
	for r.abandonedCount > 0 {
		if drainCtx.Err() != nil {
			unresolved = true
			r.closeDrainStopLocked()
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
	if unresolved && gateErr == nil {
		return errors.Join(sessiongate.ErrUnresolvedWork, drainCtx.Err())
	}
	return gateErr
}

// --- Package-internal caller surface ---

// runtimeMode is the runtime's exclusive active mode.
type runtimeMode int

const (
	// modeIdle admits Commit, CloseInterruptedRun, StartRun, and Reload.
	modeIdle runtimeMode = iota
	// modeCommit owns an out-of-band Commit or CloseInterruptedRun, running or
	// paused on unknown acceptance, and its WaitCommit/RetryCommit.
	modeCommit
	// modeRun owns one Run, driven or paused, until it is done.
	modeRun
)

// valid reports whether r was built by Create or Load.
func (r *SessionRuntime) valid() bool { return r != nil && r.handle != nil && r.gate != nil }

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

// --- File-private helpers ---

// newRuntime wraps sess in a gate whose Reload replays hist. r exists before
// the gate so the gate's OnCommit can publish every commit, including
// Create's root commit.
func newRuntime(h *resourcegroup.Handle, id sessionid.SessionID, cfg Config, hist *history.History, sess *session.Session) (*SessionRuntime, error) {
	r := &SessionRuntime{
		handle: h, sessionID: id, cfg: cfg, policy: cfg.modelPolicy(),
		published:    sess.Snapshot(),
		subs:         map[*Subscription]struct{}{},
		stateChanged: make(chan struct{}),
		shutdownWake: make(chan struct{}),
		drainStop:    make(chan struct{}),
	}
	gate, err := sessiongate.New(h, sess, cfg.gateConfig(func(ctx context.Context) (*session.Session, error) {
		return session.Load(ctx, hist, id, cfg.Session)
	}, r.onCommit))
	if err != nil {
		return nil, err
	}
	r.gate = gate
	return r, nil
}

// onCommit runs once per locally applied accepted commit in acceptance order,
// advancing published, updating run identities/provisional state, and
// publishing EventCommitted. O(records in the commit).
func (r *SessionRuntime) onCommit(prev, next session.Snapshot, res session.CommitResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.published = next
	r.commitStatus = nil
	ev := &CommittedEvent{PrevHead: prev.Head(), Snapshot: next, ReloadRequired: res.ReloadRequired}
	scope, cleared := pruneCommitStatus, session.ModelRequestID{}
	if r.mode == modeCommit && r.commit != nil {
		ev.Source = r.commit.source
	} else if run := r.run; r.mode == modeRun && run != nil {
		ev.Source, ev.Run = CommitSourceRun, run
		if recs, err := next.RecordsBetween(prev.Head(), next.Head()); err == nil {
			for rec := range recs {
				if mr, ok := rec.ModelRequest(); ok {
					run.acceptedRunID, run.acceptedRequestID = mr.ID().RunID(), mr.ID()
				}
				if r.provisional != nil && resolvesRequest(rec, r.provisional.requestID) {
					scope |= pruneRequest
					cleared = r.provisional.requestID
					r.provisional = nil
				}
			}
		}
	}
	r.publishLocked(Event{Kind: EventCommitted, Committed: ev}, scope, cleared)
}

// resolvesRequest reports whether rec is request's accepted outcome.
func resolvesRequest(rec session.RecordView, request session.ModelRequestID) bool {
	if v, ok := rec.ModelResponse(); ok {
		return v.RequestID() == request
	}
	if v, ok := rec.InvocationFailure(); ok {
		return v.RequestID() == request
	}
	return false
}

// validGroup reports whether g can host a resource.
func validGroup(g *resourcegroup.Group) bool {
	return g != nil && g.GroupID() != (groupid.GroupID{})
}

// cancelRunLocked cancels any run owned by r for Shutdown. r.mu must be held.
func (r *SessionRuntime) cancelRunLocked() {
	if r.mode == modeRun && r.run != nil {
		r.run.cancel(errRunShutdown)
	}
}

// closeDrainStopLocked closes drainStop once. r.mu must be held.
func (r *SessionRuntime) closeDrainStopLocked() {
	if !r.drainStopped {
		r.drainStopped = true
		close(r.drainStop)
	}
}

// activeLocked reports whether a runtime goroutine or Reload is still working.
func (r *SessionRuntime) activeLocked() bool {
	return r.reloading || (r.run != nil && r.run.state == RunStateRunning) || (r.commit != nil && r.commit.running)
}
