package sessionruntime

import (
	"cmp"
	"context"
	"errors"
	"maps"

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
// and uninvoked calls via unsettledToolDisposition. On pre-append limit
// rejection it retries without settlement diagnostics, then falls back to the
// minimal reserved-room bulk RunEndedLimit closeout.
func (r *SessionRuntime) closeRun(run *Run, reason session.RunEndedReason, primary error, invoked, uninvoked []session.RequestedCallID) (bool, error) {
	if r.drainExpired() {
		return false, resourcegroup.ErrGroupShuttingDown
	}
	runID := r.beginCloseout(run, reason, primary)
	// explanation is non-nil whenever any call was abandoned, so it alone says
	// whether the detailed closeout differs from the plain one.
	explanation, abandoned := r.settlementAbandonment(run)
	commit := func(withDetail bool) (session.CommitResult, error) {
		return run.gate.Commit(func(b *session.SessionCommit) error {
			i, j := 0, 0
			for i < len(invoked) || j < len(uninvoked) {
				if j >= len(uninvoked) || (i < len(invoked) && invoked[i].RequestRelative() < uninvoked[j].RequestRelative()) {
					d := unsettledToolDisposition(reason, true)
					if _, ok := abandoned[invoked[i]]; ok && withDetail {
						d.Diagnostic = new(toolAbandonedExplanation)
					}
					if err := b.AddToolDisposition(invoked[i], d); err != nil {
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
			ending := session.RunEnded{Reason: reason}
			if withDetail {
				ending.Explanation = explanation
			}
			return b.AddRunEnded(runID, ending)
		})
	}
	res, err := commit(true)
	if explanation != nil && rejectedForLimits(res, err) {
		res, err = commit(false)
	}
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
// Pre-append limit rejection drops any settlement explanation, then
// non-reserved reasons fall back to minimal bulk RunEndedLimit.
func (r *SessionRuntime) closeRunBulk(run *Run, reason session.RunEndedReason, primary error) (bool, error) {
	if r.drainExpired() {
		return false, resourcegroup.ErrGroupShuttingDown
	}
	runID := r.beginCloseout(run, reason, primary)
	explanation, _ := r.settlementAbandonment(run)
	res, err := run.gate.Commit(func(b *session.SessionCommit) error {
		return b.AddRunEnded(runID, session.RunEnded{Reason: reason, BulkToolCloseout: true, Explanation: explanation})
	})
	if explanation != nil && rejectedForLimits(res, err) {
		res, err = run.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(runID, session.RunEnded{Reason: reason, BulkToolCloseout: true})
		})
	}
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
	if r.drainExpired() {
		return false, resourcegroup.ErrGroupShuttingDown
	}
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

// Static, payload-free closeout diagnostics for settlement-timeout
// abandonment; they never carry error text or external payloads.
const (
	modelAbandonedExplanation = "model invocation abandoned after settlement timeout"
	toolAbandonedExplanation  = "tool execution abandoned after settlement timeout"
)

// beginCloseout transitions run into its closeout phase, recording the
// driver-owned state that survives a paused closeout for RetryCommit, and
// returns the run's accepted RunID.
func (r *SessionRuntime) beginCloseout(run *Run, reason session.RunEndedReason, primary error) session.RunID {
	run.closingOut = true
	run.res.Stage, run.endReason, run.primaryErr = RunStageCloseout, reason, primary
	r.enterRunStage(run, RunStageCloseout)
	return run.acceptedRun()
}

// settlementAbandonment snapshots run's settlement-timeout abandonment: the
// RunEnded explanation (nil when nothing was abandoned) and the abandoned
// tool calls.
func (r *SessionRuntime) settlementAbandonment(run *Run) (*string, map[session.RequestedCallID]struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := maps.Clone(run.abandonedCalls)
	switch {
	case run.abandonedModel:
		return new(modelAbandonedExplanation), calls
	case len(calls) > 0:
		return new(toolAbandonedExplanation), calls
	}
	return nil, calls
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
