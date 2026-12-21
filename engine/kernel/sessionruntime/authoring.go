package sessionruntime

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// errAuthorAborted aborts the gate's authoring when fn panics or exits its
// goroutine; it is never returned to callers.
var errAuthorAborted = errors.New("session runtime authoring aborted")

// Authoring adds out-of-band, non-run-control records to the batch of one
// SessionRuntime.Commit call, scoped to the runtime's Session. It is valid only
// while Commit's callback runs and must be used from that goroutine; afterward,
// and for a nil or zero Authoring, every method returns session.ErrBatch. Each
// method has the semantics of the like-named session.SessionCommit addition,
// and a failed addition leaves earlier additions unchanged.
type Authoring struct {
	batch *session.SessionCommit
	scope sessionid.SessionID
}

// live returns the batch while the callback runs.
func (a *Authoring) live() (*session.SessionCommit, error) {
	if a == nil || a.batch == nil {
		return nil, session.ErrBatch
	}
	return a.batch, nil
}

// ReplaceModelBinding adds a complete Session-scoped ModelBinding replacement.
func (a *Authoring) ReplaceModelBinding(v session.ModelBinding) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceModelBinding(a.scope, v)
}

// ReplaceRootInstructions adds a complete Session-scoped RootInstructions
// replacement.
func (a *Authoring) ReplaceRootInstructions(v session.RootInstructions) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceRootInstructions(a.scope, v)
}

// ReplaceUserInstructions adds a complete Session-scoped UserInstructions
// replacement.
func (a *Authoring) ReplaceUserInstructions(v session.UserInstructions) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceUserInstructions(a.scope, v)
}

// ReplaceToolCatalog adds a complete Session-scoped ToolCatalog replacement.
func (a *Authoring) ReplaceToolCatalog(v session.ToolCatalog) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceToolCatalog(a.scope, v)
}

// AddUsage adds a usage record with an active report and at most one of run or
// request as correlation, returning its provisional identity.
func (a *Authoring) AddUsage(run *session.RunID, request *session.ModelRequestID, purpose string, report session.UsageReport) (session.UsageID, error) {
	b, err := a.live()
	if err != nil {
		return session.UsageID{}, err
	}
	return b.AddUsage(run, request, purpose, report)
}

// ReplaceUsage adds a complete replacement report for an existing usage
// identity.
func (a *Authoring) ReplaceUsage(id session.UsageID, report session.UsageReport) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceUsage(id, report)
}

// commitOp is one out-of-band commit or retry attempt owned by modeCommit.
// res and err are written before done closes and are read-only afterward.
type commitOp struct {
	done chan struct{}
	// running is guarded by SessionRuntime.mu and cleared when done closes.
	running bool
	res     session.CommitResult
	err     error
}

// startCommitLocked enters modeCommit with a new running attempt.
func (r *SessionRuntime) startCommitLocked() *commitOp {
	op := &commitOp{done: make(chan struct{}), running: true}
	r.mode, r.commit = modeCommit, op
	r.unobservedCommit = nil
	return op
}

// finishCommit runs submit on the attempt's own goroutine, automatically
// retrying uncertain outcomes via a non-nil retryFn under Config.CommitRetry
// while keeping op.running set across backoff; a nil retryFn (manual
// RetryCommit) keeps submit single-attempt. A retry refused before any storage
// attempt (Shutdown or ownership loss) keeps the prior uncertain outcome. An
// unresolved uncertain outcome stays paused in modeCommit; any other returns
// to idle and is kept for one detached WaitCommit. When automatic retries
// published status and the commit stops without local acceptance (including
// ErrAcceptedApply), it clears live commitStatus and publishes
// CommitStatusCleared.
func (r *SessionRuntime) finishCommit(op *commitOp, submit, retryFn func() (session.CommitResult, error)) {
	res, err := submit()
	retry := newCommitRetry(r, CommitSourceOutOfBand, nil, false, history.CommitRef{})
	for retryFn != nil && retry.waitNext(RunStageInitial, res.Proposal, err) {
		nextRes, nextErr := retryFn()
		if nextRes.Proposal == (history.CommitRef{}) && !errors.Is(nextErr, session.ErrAcceptanceUnknown) {
			break
		}
		res, err = nextRes, nextErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !res.Accepted || err != nil {
		r.commitStatus = nil
		if retry.emitted {
			r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
				Source: CommitSourceOutOfBand,
				Stage:  RunStageInitial,
				Status: CommitStatus{Phase: CommitStatusCleared},
			}})
		}
	}
	op.res, op.err, op.running = res, err, false
	if !errors.Is(err, session.ErrAcceptanceUnknown) {
		r.mode, r.commit = modeIdle, nil
		r.unobservedCommit = op
	}
	close(op.done)
	r.broadcastLocked()
}

// awaitCommit waits for op on behalf of one caller without affecting it.
func (r *SessionRuntime) awaitCommit(waitCtx context.Context, op *commitOp) (session.CommitResult, error) {
	select {
	case <-op.done:
	case <-waitCtx.Done():
		select {
		case <-op.done: // prefer a completed outcome over a simultaneous cancel
		default:
			return session.CommitResult{}, waitCtx.Err()
		}
	}
	return r.observeCommit(op)
}

// observeCommit reports a resolved op, consuming it if still unobserved.
func (r *SessionRuntime) observeCommit(op *commitOp) (session.CommitResult, error) {
	r.mu.Lock()
	if r.unobservedCommit == op {
		r.unobservedCommit = nil
	}
	r.mu.Unlock()
	return op.res, op.err
}

// Commit authors and submits one out-of-band batch. fn runs synchronously on
// the caller's goroutine with an Authoring that is invalidated when fn returns
// or panics; a panic discards the batch, returns the runtime to idle, and
// propagates. An fn error or a gate refusal ends the commit without storage
// I/O, as in sessiongate.Gate.Commit, whose CommitResult and error Commit
// otherwise returns. An error matching session.ErrAcceptanceUnknown leaves the
// frozen batch paused for RetryCommit or WaitCommit.
//
// Once authored, the batch is submitted by a runtime goroutine bounded by group
// ownership and Config.CommitTimeout. When Config.CommitRetry is enabled,
// transient session.ErrAcceptanceUnknown outcomes are automatically retried
// using the frozen proposal while the commit stays running (so WaitCommit waits
// for recovery, Commit and RetryCommit return sessiongate.ErrBusy, and Shutdown
// drains up to drainCtx); if automatic retrying stops unresolved, the frozen
// batch pauses for manual RetryCommit or WaitCommit and subscribers receive
// CommitStatusCleared. If waitCtx ends first, Commit returns a zero result and
// waitCtx.Err() without canceling the attempt, whose outcome WaitCommit then
// reports.
//
// Each accepted commit, including one by RetryCommit, is published to
// subscriptions as EventCommitted with CommitSourceOutOfBand.
//
// Provisional: Commit requires an idle runtime, returning sessiongate.ErrBusy
// during a run, another commit, or Reload, and sessiongate.ErrPendingCommit
// while an earlier commit is paused. Revisit if records must be authored
// out of band during an active run. An out-of-band commit's pause stays
// caller-observed through WaitCommit and RetryCommit rather than a dedicated
// pause subscription event (active automatic retry trouble and its clearance
// are surfaced via EventCommitStatus); revisit if subscribers need a pause event.
//
// It returns resourcegroup.ErrInvalid for a nil or zero receiver, nil waitCtx,
// or nil fn, resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership
// context's error after lease loss, and waitCtx.Err() if already ended.
func (r *SessionRuntime) Commit(waitCtx context.Context, fn func(*Authoring) error) (session.CommitResult, error) {
	if !r.valid() || waitCtx == nil || fn == nil {
		return session.CommitResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	if r.mode == modeCommit && !r.commit.running {
		r.mu.Unlock()
		return session.CommitResult{}, sessiongate.ErrPendingCommit
	}
	if err := r.claimLocked(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	op := r.startCommitLocked()
	// The gate's authoring callback hands its batch to this goroutine, which
	// runs fn and replies; the channels order all batch access.
	batches := make(chan *session.SessionCommit)
	replies := make(chan error)
	go r.finishCommit(op, func() (session.CommitResult, error) {
		return r.gate.Commit(func(b *session.SessionCommit) error {
			batches <- b
			return <-replies
		})
	}, r.gate.Retry)
	r.mu.Unlock()

	select {
	case b := <-batches:
		r.author(op, b, replies, fn)
	case <-op.done: // refused before authoring
		return r.observeCommit(op)
	}
	return r.awaitCommit(waitCtx, op)
}

// author runs fn on the caller's goroutine and replies with its result. If fn
// panics or exits the goroutine, it aborts the gate's authoring and waits for
// the runtime to return to idle before the panic continues.
func (r *SessionRuntime) author(op *commitOp, b *session.SessionCommit, replies chan<- error, fn func(*Authoring) error) {
	a := &Authoring{batch: b, scope: r.sessionID}
	finished := false
	defer func() {
		a.batch = nil
		if finished {
			return
		}
		replies <- errAuthorAborted
		<-op.done
		r.mu.Lock()
		if r.unobservedCommit == op {
			r.unobservedCommit = nil
		}
		r.mu.Unlock()
	}()
	err := fn(a)
	a.batch = nil
	finished = true
	replies <- err
}

// WaitCommit reports the out-of-band commit outcome without starting any I/O.
// It waits for a running attempt (or until waitCtx ends, returning its error),
// returns a paused uncertain outcome as often as asked without retrying, or
// returns once the outcome of a resolved attempt whose caller stopped waiting.
// With nothing to report it returns resourcegroup.ErrGroupShuttingDown after
// Shutdown, the ownership context's error after lease loss, and otherwise
// sessiongate.ErrNoPendingCommit, including during a run. A nil or zero
// receiver or nil waitCtx returns resourcegroup.ErrInvalid.
func (r *SessionRuntime) WaitCommit(waitCtx context.Context) (session.CommitResult, error) {
	if !r.valid() || waitCtx == nil {
		return session.CommitResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	switch {
	case r.mode == modeCommit && r.commit.running:
		op := r.commit
		r.mu.Unlock()
		return r.awaitCommit(waitCtx, op)
	case r.mode == modeCommit:
		op := r.commit
		r.mu.Unlock()
		return op.res, op.err
	case r.unobservedCommit != nil:
		op := r.unobservedCommit
		r.unobservedCommit = nil
		r.mu.Unlock()
		return op.res, op.err
	}
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return session.CommitResult{}, err
	}
	return session.CommitResult{}, sessiongate.ErrNoPendingCommit
}

// RetryCommit resubmits a paused out-of-band batch strictly once (never
// automatically retrying even when Config.CommitRetry is enabled), without
// re-authoring, and waits like Commit: canceling waitCtx never cancels the
// attempt. It returns sessiongate.ErrBusy during a run or while the commit's
// attempt is running (including during automatic commit-retry backoff), and
// sessiongate.ErrNoPendingCommit when idle; a run's paused batch is never
// resumed here. It also fails on a nil or zero receiver or nil waitCtx
// (resourcegroup.ErrInvalid), Shutdown, ownership loss, and an already-ended
// waitCtx.
func (r *SessionRuntime) RetryCommit(waitCtx context.Context) (session.CommitResult, error) {
	if !r.valid() || waitCtx == nil {
		return session.CommitResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	switch {
	case r.mode == modeRun || (r.mode == modeCommit && r.commit.running):
		r.mu.Unlock()
		return session.CommitResult{}, sessiongate.ErrBusy
	case r.mode != modeCommit:
		r.mu.Unlock()
		return session.CommitResult{}, sessiongate.ErrNoPendingCommit
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	op := r.startCommitLocked()
	go r.finishCommit(op, r.gate.Retry, nil)
	r.mu.Unlock()
	return r.awaitCommit(waitCtx, op)
}
