package sessiongate

import (
	"context"
	"errors"
	"sync"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

var _ resourcegroup.Resource = (*Gate)(nil)

// Gate serializes live access to one Session owned by a resource group. Obtain
// it from New; the zero Gate is unusable and it must not be copied after use.
// It is safe for concurrent use and implements resourcegroup.Resource.
//
// mu is a short control lock: it guards slot state and the cached snapshot and
// is never held across authoring, Reload, storage I/O, or admitted execution.
// The Session itself is touched only by the goroutine holding the slot
// (Commit, Retry, or Reload caller), so slot exclusivity, not mu, serializes
// Session access.
type Gate struct {
	handle    *resourcegroup.Handle
	cfg       Config
	sessionID sessionid.SessionID
	// submitCommit is (*session.Session).SubmitCommit; in-package tests replace
	// it to reach outcomes, such as session.ErrAcceptedApply, that a real
	// Session cannot produce on demand.
	submitCommit func(*session.Session, context.Context, *session.SessionCommit) (session.CommitResult, error)

	mu sync.Mutex
	// sess is replaced only by Reload while it holds the slot.
	sess *session.Session
	// snapshot is the latest locally applied accepted state.
	snapshot session.Snapshot
	closed   bool
	// authoring, submitting, and reloading mark a caller goroutine holding the
	// slot.
	authoring  bool
	submitting bool
	reloading  bool
	// submitCancel cancels the in-flight SubmitCommit attempt on expired
	// Shutdown drain.
	submitCancel context.CancelCauseFunc
	// reloadCancel cancels the in-flight Reload callback's context.
	reloadCancel context.CancelCauseFunc
	// reloadRequired is sticky until a successful Reload.
	reloadRequired bool
	// pending is the frozen batch whose acceptance is unknown; nil unless paused
	// on ErrAcceptanceUnknown.
	pending    *session.SessionCommit
	admissions map[*Admission]struct{}
	// stateChanged is closed and replaced whenever slot state changes.
	stateChanged chan struct{}
}

// submitAttempt carries the prepared batch and bounded attempt context handed
// from Commit or Retry to submit on the caller's goroutine.
type submitAttempt struct {
	batch  *session.SessionCommit
	ctx    context.Context
	cancel context.CancelCauseFunc
	stop   func()
}

// New wraps sess, taking exclusive ownership of it: the caller must not use
// sess afterward. It requires a handle with a backend, a valid cfg, and a
// Session whose identity is the handle's resource. It returns ErrInvalid
// otherwise and does no I/O.
func New(handle *resourcegroup.Handle, sess *session.Session, cfg Config) (*Gate, error) {
	if handle == nil || handle.Backend() == nil || sess == nil || cfg.Validate() != nil {
		return nil, ErrInvalid
	}
	snap := sess.Snapshot()
	if handle.ResourceID() != snap.SessionID().ResourceID() {
		return nil, ErrInvalid
	}
	return &Gate{
		handle:       handle,
		cfg:          cfg,
		sessionID:    snap.SessionID(),
		submitCommit: (*session.Session).SubmitCommit,
		sess:         sess,
		snapshot:     snap,
		admissions:   map[*Admission]struct{}{},
		stateChanged: make(chan struct{}),
	}, nil
}

// valid reports whether g was built by New.
func (g *Gate) valid() bool { return g != nil && g.handle != nil }

// broadcastLocked wakes every goroutine waiting for a slot state change.
func (g *Gate) broadcastLocked() {
	close(g.stateChanged)
	g.stateChanged = make(chan struct{})
}

// ownedLocked reports Shutdown, then loss of group ownership.
func (g *Gate) ownedLocked() error {
	if g.closed {
		return resourcegroup.ErrGroupShuttingDown
	}
	return g.handle.Context().Err()
}

// busyLocked reports whether a goroutine holds the authoring, storage, or
// reload slot.
func (g *Gate) busyLocked() bool {
	return g.authoring || g.submitting || g.reloading
}

// Snapshot returns the cached accepted state without waiting for authoring,
// Reload, or storage. The snapshot is immutable and stays readable after
// Shutdown. A nil or zero receiver returns ErrInvalid, a shut-down gate
// resourcegroup.ErrGroupShuttingDown, and a gate whose group ownership ended
// that context's error.
func (g *Gate) Snapshot() (session.Snapshot, error) {
	if !g.valid() {
		return session.Snapshot{}, ErrInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ownedLocked(); err != nil {
		return session.Snapshot{}, err
	}
	return g.snapshot, nil
}

// ShuttingDown reports whether Shutdown has begun on g. Once true, it never
// reverts. A nil or zero receiver returns false.
func (g *Gate) ShuttingDown() bool {
	if !g.valid() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// ReloadRequired reports whether g requires an explicit Reload before further
// writes or admissions. It remains true until a successful Reload clears it. A
// nil or zero receiver returns false.
func (g *Gate) ReloadRequired() bool {
	if !g.valid() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reloadRequired
}

// Commit authors one batch and submits it synchronously on the caller's
// goroutine. author runs with the freshly begun batch and must not retain it;
// it may Discard it to abandon the commit. Commit fails before authoring on
// Shutdown, ownership loss, a required reload (session.ErrReloadRequired), a
// busy slot (ErrBusy), or a retained uncertain batch (ErrPendingCommit). An
// author error, discarded batch, or Shutdown or ownership loss during
// authoring ends the commit without storage I/O, reporting only ReloadRequired.
// A panic in author releases the slot and propagates.
//
// Otherwise Commit submits the batch once, bounded by group ownership,
// Config.CommitTimeout, and an expired Shutdown drain, returning the attempt's
// CommitResult and error. A locally applied acceptance calls Config.OnCommit
// before returning. An error matching session.ErrAcceptanceUnknown leaves
// the frozen batch pending for Retry. A panic during storage submission marks
// the gate reload-required, clears any pending batch, releases the slot, and
// propagates. A nil or zero receiver or nil author returns ErrInvalid.
func (g *Gate) Commit(author func(*session.SessionCommit) error) (session.CommitResult, error) {
	if !g.valid() || author == nil {
		return session.CommitResult{}, ErrInvalid
	}
	g.mu.Lock()
	if err := g.writableLocked(); err != nil {
		g.mu.Unlock()
		return session.CommitResult{}, err
	}
	if g.pending != nil {
		g.mu.Unlock()
		return session.CommitResult{}, ErrPendingCommit
	}
	g.authoring = true
	sess := g.sess
	g.mu.Unlock()

	sa, res, err := g.authorBatch(sess, author)
	if sa == nil {
		return res, err
	}
	return g.submit(sess, sa)
}

// writableLocked reports conditions that refuse starting a new commit attempt.
func (g *Gate) writableLocked() error {
	if err := g.ownedLocked(); err != nil {
		return err
	}
	if g.reloadRequired {
		return session.ErrReloadRequired
	}
	if g.busyLocked() {
		return ErrBusy
	}
	return nil
}

// authorBatch runs author on a new batch while the caller holds the authoring
// slot, then transitions directly into the storage slot. It returns a nil
// attempt when no storage I/O starts; the slot is then released, the batch
// discarded, and res carries ReloadRequired. A panic in author takes the same
// cleanup path.
func (g *Gate) authorBatch(sess *session.Session, author func(*session.SessionCommit) error) (sa *submitAttempt, res session.CommitResult, err error) {
	var b *session.SessionCommit
	defer func() {
		if sa != nil {
			return
		}
		if b != nil {
			_ = b.Discard() // ErrBatch if author already discarded it
		}
		g.mu.Lock()
		g.authoring = false
		res = session.CommitResult{ReloadRequired: g.reloadRequired}
		g.broadcastLocked()
		g.mu.Unlock()
	}()
	b, err = sess.BeginCommit()
	if err != nil {
		b = nil
		return nil, res, err
	}
	if err = author(b); err != nil {
		return nil, res, err
	}
	// The batch is unsubmitted, so View fails only if author discarded it.
	if _, err = b.View(); err != nil {
		return nil, res, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err = g.ownedLocked(); err != nil {
		return nil, res, err
	}
	g.authoring = false
	return g.beginSubmitLocked(b), res, nil
}

// beginSubmitLocked marks the storage slot active and derives the attempt
// context bounded by group ownership, Config.CommitTimeout, and Shutdown drain.
func (g *Gate) beginSubmitLocked(b *session.SessionCommit) *submitAttempt {
	parent, cancel := context.WithCancelCause(g.handle.Context())
	ctx, stop := withClockTimeout(parent, g.cfg.Clock, g.cfg.CommitTimeout)
	g.submitting = true
	g.submitCancel = cancel
	return &submitAttempt{batch: b, ctx: ctx, cancel: cancel, stop: stop}
}

// submit runs sess.SubmitCommit synchronously for sa and resolves the slot
// under mu: it records sticky reload, refreshes the cached snapshot on clean
// acceptance, and either retains the frozen batch as pending (acceptance
// unknown) or clears pending. On clean acceptance it then calls
// Config.OnCommit with mu released but the storage slot still held, so
// notifications cannot be overtaken by another commit. The slot is released
// even if SubmitCommit or OnCommit panics; only a SubmitCommit panic fails
// closed, because a callback panic leaves Session state intact.
func (g *Gate) submit(sess *session.Session, sa *submitAttempt) (session.CommitResult, error) {
	completed := false
	defer func() {
		if !completed {
			sa.stop()
			sa.cancel(context.Canceled)
		}
		g.mu.Lock()
		if !completed {
			// Fail closed if SubmitCommit panics: Session state may be torn.
			g.reloadRequired = true
			g.pending = nil
		}
		g.submitting = false
		g.submitCancel = nil
		g.broadcastLocked()
		g.mu.Unlock()
	}()
	res, err := g.submitCommit(sess, sa.ctx, sa.batch)
	completed = true
	sa.stop()
	sa.cancel(context.Canceled)

	var prev, next session.Snapshot
	g.mu.Lock()
	g.reloadRequired = g.reloadRequired || res.ReloadRequired
	notify := false
	if res.Accepted && err == nil {
		prev, next = g.snapshot, sess.Snapshot()
		g.snapshot = next
		notify = g.cfg.OnCommit != nil
	}
	if errors.Is(err, session.ErrAcceptanceUnknown) {
		g.pending = sa.batch
	} else {
		g.pending = nil
	}
	// The attempt is over, so an expired Shutdown drain has nothing to cancel.
	g.submitCancel = nil
	g.mu.Unlock()
	if notify {
		g.cfg.OnCommit(prev, next, res)
	}
	return res, err
}

// Retry synchronously runs one new storage attempt for the retained frozen
// batch, resubmitting the identical proposal without re-authoring. It fails on
// Shutdown, ownership loss, a required reload (session.ErrReloadRequired), a
// busy slot (ErrBusy), or no retained batch (ErrNoPendingCommit). The attempt
// is bounded by group ownership, Config.CommitTimeout, and an expired Shutdown
// drain; a panic during storage submission fails closed as in Commit, and a
// locally applied acceptance calls Config.OnCommit as in Commit. A nil or
// zero receiver returns ErrInvalid.
func (g *Gate) Retry() (session.CommitResult, error) {
	if !g.valid() {
		return session.CommitResult{}, ErrInvalid
	}
	g.mu.Lock()
	if err := g.writableLocked(); err != nil {
		g.mu.Unlock()
		return session.CommitResult{}, err
	}
	if g.pending == nil {
		g.mu.Unlock()
		return session.CommitResult{}, ErrNoPendingCommit
	}
	sess := g.sess
	sa := g.beginSubmitLocked(g.pending)
	g.mu.Unlock()
	return g.submit(sess, sa)
}

// Reload replaces the Session through Config.Reload after a commit left the
// gate reload-required. It never runs automatically and grants no execution
// authority. It fails on a nil or zero receiver, nil ctx, or nil Config.Reload
// (ErrInvalid), Shutdown, ownership loss, no required reload
// (ErrNotReloadRequired), authoring, reloading, a commit attempt, a retained
// batch, or an active admission (ErrBusy), or an already-ended ctx.
//
// The callback's context ends with ctx, group ownership, or an expired
// Shutdown drain. A callback error is returned as is; a nil Session or one with
// a different SessionID returns ErrInvalid. A reloaded Session whose head
// regresses behind or diverges from the gate's last accepted head returns
// session.ErrIdentity without replacing the current Session. Shutdown during
// the callback discards its result. On success the new Session, its snapshot,
// and a cleared reload requirement are installed together.
func (g *Gate) Reload(ctx context.Context) error {
	if !g.valid() || ctx == nil || g.cfg.Reload == nil {
		return ErrInvalid
	}
	g.mu.Lock()
	if err := g.ownedLocked(); err != nil {
		g.mu.Unlock()
		return err
	}
	if !g.reloadRequired {
		g.mu.Unlock()
		return ErrNotReloadRequired
	}
	if g.busyLocked() || g.pending != nil || len(g.admissions) > 0 {
		g.mu.Unlock()
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return err
	}
	reloadCtx, cancel := context.WithCancelCause(g.handle.Context())
	stopCtx := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	g.reloading = true
	g.reloadCancel = cancel
	g.mu.Unlock()

	defer func() {
		stopCtx()
		cancel(context.Canceled)
		g.mu.Lock()
		g.reloading = false
		g.reloadCancel = nil
		g.broadcastLocked()
		g.mu.Unlock()
	}()
	loaded, err := g.cfg.Reload(reloadCtx)
	if err != nil {
		return err
	}
	if loaded == nil {
		return ErrInvalid
	}
	snap := loaded.Snapshot()
	if snap.SessionID() != g.sessionID {
		return ErrInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ownedLocked(); err != nil {
		return err
	}
	if prevHead := g.snapshot.Head(); prevHead.Sequence > 0 {
		if _, err := snap.RecordsBetween(prevHead, snap.Head()); err != nil {
			return session.ErrIdentity
		}
	}
	g.sess = loaded
	g.snapshot = snap
	g.reloadRequired = false
	return nil
}

// Shutdown implements resourcegroup.Resource. It closes the gate to new work,
// cancels every admission's context, and waits until admissions are released
// and any authoring, Reload, or commit attempt finishes. If drainCtx ends first
// it cancels the in-flight attempt and Reload callback and returns an error
// matching ErrUnresolvedWork and drainCtx's error, claiming nothing about
// external cessation. A paused uncertain batch with no running attempt does not
// block. It is idempotent and returns nil on nil or zero receivers; a nil
// drainCtx returns ErrInvalid.
func (g *Gate) Shutdown(drainCtx context.Context) error {
	if !g.valid() {
		return nil
	}
	if drainCtx == nil {
		return ErrInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.closed = true
		g.cancelAdmissionsLocked()
		g.broadcastLocked()
	}
	for g.busyLocked() || len(g.admissions) > 0 {
		if err := drainCtx.Err(); err != nil {
			if g.submitCancel != nil {
				g.submitCancel(resourcegroup.ErrGroupShuttingDown)
			}
			if g.reloadCancel != nil {
				g.reloadCancel(resourcegroup.ErrGroupShuttingDown)
			}
			return errors.Join(ErrUnresolvedWork, err)
		}
		ch := g.stateChanged
		g.mu.Unlock()
		select {
		case <-ch:
		case <-drainCtx.Done():
		}
		g.mu.Lock()
	}
	return nil
}
