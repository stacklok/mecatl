package sessionruntime

import (
	"cmp"
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal closeout helpers (shared with recovery.go) ---

// rejectedForLimits reports a batch rejected for limits before any storage
// append, so falling back to a smaller batch never re-authors an attempted one.
func rejectedForLimits(res session.CommitResult, err error) bool {
	return err != nil && !errors.Is(err, session.ErrAcceptanceUnknown) && res.Proposal == (history.CommitRef{}) && errors.Is(err, codec.ErrLimitExceeded)
}

// unsettledToolDisposition returns the honest ToolDisposition for one unsettled
// tool call closed out under reason: invoked calls become indeterminate with
// omitted output, and uninvoked calls become not-invoked. RunEndedCancelled
// selects the cancelled reasons, RunEndedInterrupted selects
// ToolIndeterminateExecutorLost and ToolNotInvokedInterrupted, and any other
// reason selects the Other reasons.
func unsettledToolDisposition(reason session.RunEndedReason, invoked bool) session.ToolDisposition {
	indeterminate, notInvoked := session.ToolIndeterminateOther, session.ToolNotInvokedOther
	switch reason {
	case session.RunEndedCancelled:
		indeterminate, notInvoked = session.ToolIndeterminateCancelled, session.ToolNotInvokedCancelled
	case session.RunEndedInterrupted:
		indeterminate, notInvoked = session.ToolIndeterminateExecutorLost, session.ToolNotInvokedInterrupted
	}
	if invoked {
		return session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{
			Reason: indeterminate,
			Output: session.ToolOutput{Capture: session.ToolCaptureOmitted},
		}}
	}
	return session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: notInvoked}}
}

// closeRunCancelled closes out a run whose operation context was canceled,
// with the reason and primary error runCancelOutcome selects. Callers must
// first rule out lost ownership.
func (r *SessionRuntime) closeRunCancelled(run *Run, invoked, uninvoked []session.RequestedCallID) (bool, error) {
	reason, primary := runCancelOutcome(run)
	return r.closeRun(run, reason, primary, invoked, uninvoked)
}

// closeRun commits the run's ending, settling disjoint response-ordered invoked
// and uninvoked calls via unsettledToolDisposition. If rejected for limits
// before append, it falls back to the minimal reserved-room bulk RunEndedLimit
// closeout.
func (r *SessionRuntime) closeRun(run *Run, reason session.RunEndedReason, primary error, invoked, uninvoked []session.RequestedCallID) (bool, error) {
	runID := r.beginCloseout(run, reason, primary)
	res, err := run.gate.Commit(func(b *session.SessionCommit) error {
		i, j := 0, 0
		for i < len(invoked) || j < len(uninvoked) {
			if j >= len(uninvoked) || (i < len(invoked) && invoked[i].RequestRelative() < uninvoked[j].RequestRelative()) {
				if err := b.AddToolDisposition(invoked[i], unsettledToolDisposition(reason, true)); err != nil {
					return err
				}
				i++
			} else {
				if err := b.AddToolDisposition(uninvoked[j], unsettledToolDisposition(reason, false)); err != nil {
					return err
				}
				j++
			}
		}
		return b.AddRunEnded(runID, session.RunEnded{Reason: reason})
	})
	if rejectedForLimits(res, err) {
		run.endReason = session.RunEndedLimit
		run.primaryErr = cmp.Or(primary, err)
		res, err = run.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
		})
	}
	return r.afterCloseout(run, res, err)
}

// closeRunBulk commits a bulk ending (any reason except RunEndedCompleted).
// Non-reserved reasons rejected for limits before append fall back to the
// minimal bulk RunEndedLimit ending.
func (r *SessionRuntime) closeRunBulk(run *Run, reason session.RunEndedReason, primary error) (bool, error) {
	runID := r.beginCloseout(run, reason, primary)
	res, err := run.gate.Commit(func(b *session.SessionCommit) error {
		return b.AddRunEnded(runID, session.RunEnded{Reason: reason, BulkToolCloseout: true})
	})
	if reason != session.RunEndedLimit && reason != session.RunEndedCaptureFailed && rejectedForLimits(res, err) {
		run.endReason = session.RunEndedLimit
		run.primaryErr = cmp.Or(primary, err)
		res, err = run.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
		})
	}
	return r.afterCloseout(run, res, err)
}

// closeCaptureFailed commits a RunEndedCaptureFailed ending, falling back on
// pre-append limit rejection: evidence + usage -> evidence -> minimal bulk.
func (r *SessionRuntime) closeCaptureFailed(run *Run, m modelexec.Result) (bool, error) {
	runID := r.beginCloseout(run, session.RunEndedCaptureFailed, modelexec.ErrCaptureFailed)
	request := run.res.RequestID
	purpose := run.input.UsagePurpose
	var (
		res        session.CommitResult
		err        error
		usageID    session.UsageID
		usageAdded bool
	)
	commit := func(ending session.RunEnded, usage *session.UsageReport) {
		usageID, usageAdded = session.UsageID{}, false
		res, err = run.gate.Commit(func(b *session.SessionCommit) error {
			if usage != nil {
				id, usageErr := b.AddUsage(nil, &request, purpose, *usage)
				if usageErr != nil {
					run.res.UsageErr = usageErr
				} else {
					usageID, usageAdded = id, true
				}
			}
			return b.AddRunEnded(runID, ending)
		})
	}
	full := session.RunEnded{Reason: session.RunEndedCaptureFailed, Capture: m.CaptureFailure}
	commit(full, run.pendingUsage)
	if usageAdded && rejectedForLimits(res, err) {
		run.res.UsageErr = err
		commit(full, nil)
	}
	if rejectedForLimits(res, err) {
		commit(session.RunEnded{Reason: session.RunEndedCaptureFailed, BulkToolCloseout: true}, nil)
	}
	if usageAdded {
		run.closeoutUsage = usageID
	}
	return r.afterCloseout(run, res, err)
}

// afterCloseout resolves a closeout attempt: uncertainty pauses for RetryCommit;
// acceptance records the ending and returns the run's primary error.
func (*SessionRuntime) afterCloseout(run *Run, res session.CommitResult, err error) (bool, error) {
	run.res.CloseoutCommit = res
	if errors.Is(err, session.ErrAcceptanceUnknown) {
		return true, err
	}
	if res.Accepted {
		run.res.EndReason = run.endReason
		if run.closeoutUsage != (session.UsageID{}) {
			run.res.UsageID = run.closeoutUsage
		}
	}
	run.res.ReloadRequired = res.ReloadRequired
	switch {
	case err != nil:
		return false, err
	case res.ReloadRequired:
		return false, session.ErrReloadRequired
	}
	run.res.Stage = RunStageCompleted
	return false, run.primaryErr
}

// --- File-private closeout helpers ---

// beginCloseout transitions run into its closeout phase, recording the
// driver-owned state that survives a paused closeout for RetryCommit, and
// returns the run's accepted RunID.
func (r *SessionRuntime) beginCloseout(run *Run, reason session.RunEndedReason, primary error) session.RunID {
	run.closingOut = true
	run.res.Stage, run.endReason, run.primaryErr = RunStageCloseout, reason, primary
	r.enterRunStage(run, RunStageCloseout)
	return run.acceptedRun()
}

// runCancelOutcome classifies run's canceled operation context into the
// closeout reason and primary error: Cancel ends with RunEndedCancelled and
// context.Canceled; Shutdown with RunEndedInterrupted and an error matching
// both context.Canceled and resourcegroup.ErrGroupShuttingDown. Any other
// cause fails closed as RunEndedInterrupted with the context's error.
func runCancelOutcome(run *Run) (session.RunEndedReason, error) {
	cause := context.Cause(run.ctx)
	switch {
	case errors.Is(cause, errRunCancelled):
		return session.RunEndedCancelled, run.ctx.Err()
	case errors.Is(cause, errRunShutdown):
		return session.RunEndedInterrupted, errors.Join(run.ctx.Err(), resourcegroup.ErrGroupShuttingDown)
	}
	return session.RunEndedInterrupted, run.ctx.Err()
}
