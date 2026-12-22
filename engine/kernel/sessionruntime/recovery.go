package sessionruntime

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// CloseInterruptedRunResult reports the target run, storage outcome, and
// accepted closeout reason of one SessionRuntime.CloseInterruptedRun call.
type CloseInterruptedRunResult struct {
	// RunID is the foreign active run targeted by recovery, or zero when
	// recovery was refused before starting (including session.ErrTransition and
	// session.ErrReloadRequired).
	RunID session.RunID
	// Commit is the storage commit result, or zero when recovery was refused
	// before storage preparation or when waitCtx ended before settlement.
	Commit session.CommitResult
	// EndReason is the accepted closeout's reason (session.RunEndedInterrupted
	// or reserved-room session.RunEndedLimit), or empty when no closeout was
	// accepted (including pre-start refusals, paused uncertain commits, and
	// detached waitCtx expiration).
	EndReason session.RunEndedReason
}

// CloseInterruptedRun closes out a foreign active run already present in
// accepted history (for example after Load or Reload following a prior owner's
// crash or reload-required stop) without invoking Config.Invoker or
// Config.ToolExecutor. It never resumes or continues the run; start any new
// work separately with StartRun.
//
// Preconditions are checked synchronously under the runtime control lock before
// entering modeCommit or starting any storage I/O, in order:
//  1. Nil or zero receiver or nil waitCtx returns resourcegroup.ErrInvalid.
//  2. Shutdown returns resourcegroup.ErrGroupShuttingDown; ownership loss
//     returns the ownership context's error.
//  3. An earlier out-of-band Commit or CloseInterruptedRun paused on
//     session.ErrAcceptanceUnknown returns sessiongate.ErrPendingCommit.
//  4. An active or paused Run, another running Commit or CloseInterruptedRun,
//     or an active Reload returns sessiongate.ErrBusy.
//  5. An already-ended waitCtx returns waitCtx.Err().
//  6. A gate requiring reload returns session.ErrReloadRequired (taking
//     precedence over session.ErrTransition).
//  7. An idle accepted snapshot with no active run returns
//     session.ErrTransition (never a silent no-op).
//
// Refusals before recovery starts return a zero CloseInterruptedRunResult
// without entering modeCommit or leaving an unobserved outcome for WaitCommit.
//
// Once the foreign active run is identified, CloseInterruptedRun authors
// honest, evidence-backed closeout records on a runtime-owned goroutine:
//   - Every unsettled tool call in response order gets a ToolDisposition:
//     ToolIndeterminateExecutorLost with ToolCaptureOmitted when an accepted
//     ToolInvocation exists, or ToolNotInvokedInterrupted otherwise. Settled
//     calls are skipped, and any pending ModelRequest is left unresolved.
//   - The batch ends the run with session.RunEndedInterrupted.
//   - If a batch is rejected for limits before any storage append (never on
//     session.ErrAcceptanceUnknown), CloseInterruptedRun falls back from the
//     ordinary batch to a bulk session.RunEndedInterrupted batch (when at least
//     one unsettled tool call existed) and finally to the minimal bulk
//     session.RunEndedLimit ending eligible for reserved closeout room.
//
// Storage submission uses the same modeCommit slot as Commit, WaitCommit, and
// RetryCommit: when Config.CommitRetry is enabled, transient uncertain commits
// retry automatically (publishing EventCommitStatus with CommitSourceRecovery
// and RunID); an unresolved uncertain commit pauses in modeCommit for
// WaitCommit or RetryCommit; and canceling waitCtx detaches the caller without
// canceling the attempt, returning CloseInterruptedRunResult{RunID: runID},
// waitCtx.Err(). Each accepted recovery commit (including via RetryCommit)
// publishes EventCommitted with CommitSourceRecovery and Run == nil, sets
// EndReason whenever res.Accepted is true, and returns
// (CloseInterruptedRunResult{RunID: runID, Commit: res, EndReason: reason},
// nil) whenever res.Accepted is true and err == nil (including when
// res.ReloadRequired is true).
//
// Provisional: CloseInterruptedRun requires an idle runtime, shares
// modeCommit's caller-observed pause through WaitCommit and RetryCommit rather
// than a dedicated pause subscription event, and leaves any pending
// ModelRequest unresolved without fabricating an InvocationFailure; revisit if
// subscribers need a dedicated pause event.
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

// submitInterruptedRunCloseout runs the 3-tier recovery closeout sequence for
// runID through commitOpGate(op) and records the attempted tier's RunEndedReason
// in *endReason before returning.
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
