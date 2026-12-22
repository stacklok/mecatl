package sessionruntime

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// WaitCommit reports the outcome of an out-of-band Commit or
// CloseInterruptedRun without starting any I/O. It waits for a running attempt
// (or until waitCtx ends, returning its error), returns a paused uncertain
// outcome as often as asked without retrying, or returns once the outcome of a
// resolved attempt whose caller stopped waiting. With nothing to report it
// returns resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership
// context's error after lease loss, and otherwise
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

// RetryCommit resubmits a paused out-of-band Commit or CloseInterruptedRun
// batch strictly once (never automatically retrying even when
// Config.CommitRetry is enabled), without re-authoring, and waits like Commit:
// canceling waitCtx never cancels the attempt. On acceptance it preserves the
// original CommitSource (CommitSourceOutOfBand or CommitSourceRecovery) on
// EventCommitted. It returns sessiongate.ErrBusy during a run or while the
// commit's attempt is running (including during automatic commit-retry
// backoff), and sessiongate.ErrNoPendingCommit when idle; a run's paused batch
// is never resumed here. It also fails on a nil or zero receiver or nil waitCtx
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
	op := r.startCommitLocked(r.commit.source, r.commit.runID)
	go r.finishCommit(op, r.gate.Retry)
	r.mu.Unlock()
	return r.awaitCommit(waitCtx, op)
}

// --- Package-internal caller surface ---

// commitOp is one modeCommit attempt (out-of-band Commit, CloseInterruptedRun,
// or RetryCommit). source and runID are immutable once constructed; running is
// guarded by SessionRuntime.mu and cleared when done closes; res and err are
// written before done closes and are read-only afterward.
type commitOp struct {
	done   chan struct{}
	source CommitSource
	runID  session.RunID
	// running is guarded by SessionRuntime.mu and cleared when done closes.
	running bool
	res     session.CommitResult
	err     error
}

// startCommitLocked enters modeCommit with a new running attempt.
func (r *SessionRuntime) startCommitLocked(source CommitSource, runID session.RunID) *commitOp {
	op := &commitOp{done: make(chan struct{}), source: source, runID: runID, running: true}
	r.mode, r.commit = modeCommit, op
	r.unobservedCommit = nil
	return op
}

// finishCommit runs submit on the attempt's own goroutine and resolves op: an
// uncertain outcome stays paused in modeCommit, any other returns to idle and
// is kept for one detached WaitCommit. When automatic retries published status
// and the commit stops without local acceptance (including ErrAcceptedApply),
// it atomically clears live commitStatus and publishes CommitStatusCleared.
func (r *SessionRuntime) finishCommit(op *commitOp, submit func() (session.CommitResult, error)) {
	res, err := submit()
	r.mu.Lock()
	defer r.mu.Unlock()
	if (!res.Accepted || err != nil) && r.commitStatus != nil {
		r.commitStatus = nil
		r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
			Source: op.source,
			RunID:  op.runID,
			Stage:  RunStageInitial,
			Status: CommitStatus{Phase: CommitStatusCleared},
		}})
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
