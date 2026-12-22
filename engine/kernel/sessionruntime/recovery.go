package sessionruntime

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// CloseInterruptedRunResult reports the target run, storage outcome, and
// accepted closeout reason of a CloseInterruptedRun call.
type CloseInterruptedRunResult struct {
	// RunID is the targeted foreign active run, or zero if recovery was refused
	// before starting.
	RunID session.RunID
	// Commit is the storage commit result, or zero if refused before storage
	// preparation or if waitCtx ended before settlement.
	Commit session.CommitResult
	// EndReason is the accepted closeout reason (session.RunEndedInterrupted or
	// reserved-room session.RunEndedLimit), or empty if no closeout was accepted.
	EndReason session.RunEndedReason
}

// CloseInterruptedRun closes out a foreign active run already present in
// accepted history (for example after Load or Reload following a prior owner's
// crash) without invoking Config.Invoker or Config.ToolExecutor. It never
// resumes the run; start new work separately with StartRun.
//
// For each unsettled tool call it records ToolIndeterminateExecutorLost if an
// accepted ToolInvocation exists or ToolNotInvokedInterrupted otherwise, leaves
// any pending ModelRequest unresolved, and ends the run with
// session.RunEndedInterrupted. If limits reject the batch before append, it
// falls back to a bulk session.RunEndedInterrupted closeout and finally to the
// minimal reserved-room bulk session.RunEndedLimit closeout.
//
// Storage submission shares Commit's out-of-band slot (Config.CommitRetry,
// pause on session.ErrAcceptanceUnknown for WaitCommit/RetryCommit, and
// EventCommitted with CommitSourceRecovery). If waitCtx ends first, the caller
// detaches without canceling the commit and receives
// (CloseInterruptedRunResult{RunID: runID}, waitCtx.Err()).
//
// Refusals before starting return a zero result with resourcegroup.ErrInvalid,
// resourcegroup.ErrGroupShuttingDown (or the ownership context's error),
// sessiongate.ErrPendingCommit, sessiongate.ErrBusy, waitCtx.Err(),
// session.ErrReloadRequired, or session.ErrTransition (when no active run
// exists).
//
// Provisional: requires an idle runtime, shares Commit's caller-observed pause
// rather than emitting a pause event, and leaves pending ModelRequests
// unresolved; revisit if subscribers need a dedicated pause event.
func (r *SessionRuntime) CloseInterruptedRun(waitCtx context.Context) (CloseInterruptedRunResult, error) {
	if !r.valid() || waitCtx == nil {
		return CloseInterruptedRunResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, err
	}
	if r.mode == modeCommit && !r.commit.running {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, sessiongate.ErrPendingCommit
	}
	if err := r.claimLocked(); err != nil {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, err
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, err
	}
	if r.gate.ReloadRequired() {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, session.ErrReloadRequired
	}
	runID := r.published.ActiveRun()
	if runID == (session.RunID{}) {
		r.mu.Unlock()
		return CloseInterruptedRunResult{}, session.ErrTransition
	}
	op := r.startCommitLocked(CommitSourceRecovery, runID)
	var endReason session.RunEndedReason
	go r.finishCommit(op, func() (session.CommitResult, error) {
		return r.submitInterruptedRunCloseout(op, runID, &endReason)
	})
	r.mu.Unlock()

	res, err := r.awaitCommit(waitCtx, op)
	var reason session.RunEndedReason
	if res.Accepted {
		// res.Accepted is true only after <-op.done, which happens-after
		// submitInterruptedRunCloseout writes endReason.
		reason = endReason
	}
	return CloseInterruptedRunResult{RunID: runID, Commit: res, EndReason: reason}, err
}

// --- File-private recovery commit helpers ---

// submitInterruptedRunCloseout attempts the 3-tier recovery closeout for runID
// and records the attempted tier's reason in *endReason.
func (r *SessionRuntime) submitInterruptedRunCloseout(op *commitOp, runID session.RunID, endReason *session.RunEndedReason) (session.CommitResult, error) {
	gate := r.commitOpGate(op)
	unsettled := 0
	*endReason = session.RunEndedInterrupted
	res, err := gate.Commit(func(b *session.SessionCommit) error {
		snap, snapErr := gate.Snapshot()
		if snapErr != nil {
			return snapErr
		}
		if snap.ActiveRun() != runID {
			return session.ErrTransition
		}
		run, ok := snap.RunByID(runID)
		if !ok {
			return session.ErrTransition
		}
		for _, call := range run.ToolCalls().All() {
			if _, settled := call.Disposition(); settled {
				continue
			}
			unsettled++
			_, invoked := call.Invocation()
			if err := b.AddToolDisposition(call.ID(), unsettledToolDisposition(session.RunEndedInterrupted, invoked)); err != nil {
				return err
			}
		}
		return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedInterrupted})
	})
	if !rejectedForLimits(res, err) {
		return res, err
	}
	if unsettled > 0 {
		*endReason = session.RunEndedInterrupted
		res, err = gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedInterrupted, BulkToolCloseout: true})
		})
		if !rejectedForLimits(res, err) {
			return res, err
		}
	}
	*endReason = session.RunEndedLimit
	return gate.Commit(func(b *session.SessionCommit) error {
		return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
	})
}
