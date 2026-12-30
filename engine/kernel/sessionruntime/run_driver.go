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
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// --- Package-internal driver entry points (shared with run.go) ---

// startStepLocked launches the run's sole driver goroutine for one step.
func (r *SessionRuntime) startStepLocked(run *Run, retry bool) {
	st := &runStep{done: make(chan struct{})}
	run.step, run.state = st, RunStateRunning
	go r.driveStep(run, st, retry)
}

// --- File-private driver state and helpers ---

// runStage maps an Interaction stage; an accepted outcome awaits closeout.
func runStage(s modelexec.Stage) RunStage {
	switch s {
	case modelexec.StageRequestCommit:
		return RunStageRequestCommit
	case modelexec.StageAdmission:
		return RunStageAdmission
	case modelexec.StageInvoke:
		return RunStageInvoke
	case modelexec.StageOutcomeCommit, modelexec.StageCompleted:
		return RunStageOutcomeCommit
	case modelexec.StageCaptureFailed:
		return RunStageCaptureFailed
	}
	return RunStageInitial
}

// prepare authors the run start and inputs ahead of request construction in
// the request commit.
func (run *Run) prepare(b *session.SessionCommit) error {
	started, err := b.StartRun()
	if err != nil {
		return err
	}
	if in := run.input.UserInput; in != nil {
		id, err := b.AddUserInput(started, *in)
		if err != nil {
			return err
		}
		run.res.UserInputID = id
		if run.input.EffectiveInput == nil {
			return b.AddEffectiveInput(started, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(id.RunRelative())}}})
		}
	}
	if in := run.input.EffectiveInput; in != nil {
		return b.AddEffectiveInput(started, *in)
	}
	return nil
}

// absorb copies an Interaction result into the run's result. Once the run is
// accepted, RunID and UserInputID survive a later turn's request commit that
// failed before preparation.
func (run *Run) absorb(m modelexec.Result) {
	res := &run.res
	res.Stage = runStage(m.Stage)
	res.RunID, res.RequestID, res.Request = m.RunID, m.RequestID, m.Request
	if m.RunID == (session.RunID{}) {
		if accepted := run.acceptedRun(); accepted != (session.RunID{}) {
			res.RunID = accepted
		} else {
			res.UserInputID = session.UserInputID{}
		}
	}
	if m.RequestCommit.Accepted && !run.turnRequestCounted {
		res.Turns++
		run.turnRequestCounted = true
	}
	res.RequestCommit, res.Invoked = m.RequestCommit, m.Invoked
	res.OutcomeKind, res.OutcomeCommit = m.OutcomeKind, m.OutcomeCommit
	res.ResponseTerminal = m.ResponseTerminal
	res.FailureClass, res.FailureMetadata = m.FailureClass, m.FailureMetadata
	res.RequestedCalls, res.UsageID, res.UsageErr = m.RequestedCalls, m.UsageID, m.UsageErr
	res.CaptureFailure, run.pendingUsage = m.CaptureFailure, m.PendingUsage
}

// newInteraction builds one model turn of run. prepare optionally authors
// pre-request records (Turn 1's StartRun/inputs and any PrepareTurn closure).
func (r *SessionRuntime) newInteraction(run *Run, prepare func(*session.SessionCommit) error) (*modelexec.Interaction, error) {
	return modelexec.New(run.gate, newSettlementInvoker(r, run, r.cfg.Invoker), modelexec.StepInput{
		Prepare:      prepare,
		Parameters:   run.input.Parameters,
		Limits:       r.cfg.Session.Policy.PayloadLimits,
		UsagePurpose: run.input.UsagePurpose,
		Observer: modelexec.Observer{
			OnStage:    func(s modelexec.Stage) { r.onRunStage(run, s) },
			OnProgress: func(p modelexec.Progress) { r.onRunProgress(run, p) },
		},
	})
}

// toolExecutor returns Config.ToolExecutor wrapped for bounded settlement of
// run's current tool batch, or unavailableToolExecutor when none is configured.
func (r *SessionRuntime) toolExecutor(run *Run) toolexec.Executor {
	if r.cfg.ToolExecutor != nil {
		return newSettlementToolExecutor(r, run, run.res.RequestID, r.cfg.ToolExecutor)
	}
	return unavailableToolExecutor{}
}

// unavailableToolExecutor settles every call as ToolNotInvokedUnavailable
// before invocation, so a runtime without a ToolExecutor continues its run.
type unavailableToolExecutor struct{}

// Classify serializes unavailable calls as barriers.
func (unavailableToolExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	return toolexec.ConcurrencySerial
}

// Prepare reports the call as not invoked because no executor is available.
func (unavailableToolExecutor) Prepare(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
	return toolexec.Preparation{NotInvoked: &session.ToolDisposition{
		NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable},
	}}, nil
}

// Execute is unreachable because Prepare never yields an invocation.
func (unavailableToolExecutor) Execute(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
	return toolexec.Outcome{}, toolexec.ErrInvalid
}

// onRunStage is the Interaction's OnStage. StageCompleted is not reported:
// the outcome commit's stage was already published and the driver next
// enters RunStageCloseout.
func (r *SessionRuntime) onRunStage(run *Run, s modelexec.Stage) {
	if s == modelexec.StageCompleted {
		return
	}
	r.enterRunStage(run, runStage(s))
}

// onRunProgress folds a validated streamed update into the provisional cache
// and publishes the resulting subscriber events without blocking.
func (r *SessionRuntime) onRunProgress(run *Run, p modelexec.Progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run != run || run.acceptedRequestID == (session.ModelRequestID{}) {
		return
	}
	if r.provisional == nil {
		if p.Status != nil && p.Status.Phase == modelexec.InvocationStatusCleared {
			return
		}
		r.provisional = &provisionalBuilder{
			run: run, requestID: run.acceptedRequestID,
			limits: r.cfg.Session.Policy.PayloadLimits,
		}
	}
	clearedEvent := func() Event {
		return Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{
			Run: run, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID,
			Progress: modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}},
		}}
	}
	switch r.provisional.apply(p) {
	case progressForward:
		r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{
			Run: run, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID, Progress: p,
		}})
	case progressClearStatus:
		r.publishProgressLocked(clearedEvent())
	case progressClearAndTruncated:
		r.publishProgressLocked(clearedEvent())
		r.publishLocked(Event{Kind: EventProvisionalTruncated, ProvisionalTruncated: &ProvisionalTruncatedEvent{
			Run: run, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID,
		}}, pruneNone, session.ModelRequestID{})
	case progressTruncated:
		r.publishLocked(Event{Kind: EventProvisionalTruncated, ProvisionalTruncated: &ProvisionalTruncatedEvent{
			Run: run, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID,
		}}, pruneNone, session.ModelRequestID{})
	case progressDrop:
	}
}

// discardIfUnpersisted clears the provisional cache and publishes
// EventProvisionalDiscarded when m proves its outcome was not persisted.
// Uncertain/reload stops are cleared silently by driveStep; an empty cache
// emits nothing.
func (r *SessionRuntime) discardIfUnpersisted(run *Run, m modelexec.Result, err error) {
	switch {
	case m.Stage == modelexec.StageInvoke && err != nil:
	case m.Stage == modelexec.StageCaptureFailed:
	case m.Stage == modelexec.StageOutcomeCommit && err != nil && !errors.Is(err, session.ErrAcceptanceUnknown) && m.OutcomeCommit.Proposal == (history.CommitRef{}):
	default:
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prov := r.provisional
	if prov == nil || r.handle.Context().Err() != nil {
		return
	}
	r.provisional = nil
	if prov.empty() {
		return
	}
	r.publishLocked(Event{Kind: EventProvisionalDiscarded, ProvisionalDiscarded: &ProvisionalDiscardedEvent{
		Run: run, RunID: prov.requestID.RunID(), RequestID: prov.requestID,
	}}, pruneRequest, prov.requestID)
}

// driveStep executes one driver step and publishes EventRunPaused (on unknown
// acceptance) or EventRunEnded (releasing driver state and returning to idle).
func (r *SessionRuntime) driveStep(run *Run, st *runStep, retry bool) {
	paused, err := r.drive(run, retry)
	res := run.res.clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	// The single choke point joining ErrSettlementTimeout onto a terminal
	// error, so every ending path reports a settlement-timeout abandonment.
	if !paused && (run.abandonedModel || len(run.abandonedCalls) > 0) && !errors.Is(err, ErrSettlementTimeout) {
		err = errors.Join(err, ErrSettlementTimeout)
	}
	st.res, st.err = res, err
	run.settled, run.liveStage = st, res.Stage
	r.commitStatus = nil
	if paused {
		run.state = RunStatePaused
		r.publishLocked(Event{Kind: EventRunPaused, RunPaused: &RunPausedEvent{
			Run: run, RunID: run.acceptedRunID, Stage: res.Stage, Result: res, Err: err,
		}}, pruneCommitStatus, session.ModelRequestID{})
	} else {
		run.state = RunStateDone
		run.input, run.it, run.pendingUsage = RunInput{}, nil, nil
		run.dropBatch()
		run.pendingCalls, run.closingOut, run.turnRequestCounted = nil, false, false
		run.cancel(nil)
		r.mode, r.run, r.provisional = modeIdle, nil, nil
		r.publishLocked(Event{Kind: EventRunEnded, RunEnded: &RunEndedEvent{
			Run: run, RunID: run.acceptedRunID, Result: res, Err: err,
		}}, pruneAll, session.ModelRequestID{})
	}
	close(st.done)
	r.broadcastLocked()
}

// drive alternates model turns and tool batches until the run stops or pauses.
// Retries route from driver state (closingOut, toolBatch, it), never res.Stage.
func (r *SessionRuntime) drive(run *Run, retry bool) (paused bool, err error) {
	if retry && run.closingOut {
		r.enterRunStage(run, RunStageCloseout)
		res, err := r.gate.Retry()
		return r.afterCloseout(run, res, err)
	}
	resumeModel := retry
	if retry && run.toolBatch != nil {
		cont, paused, err := r.driveTools(run)
		if !cont {
			return paused, err
		}
		resumeModel = false
	}
	for {
		cont, paused, err := r.driveModel(run, resumeModel)
		if !cont {
			return paused, err
		}
		resumeModel = false
		if cont, paused, err = r.driveTools(run); !cont {
			return paused, err
		}
	}
}

// halt adapts a closeout's (paused, err) to the driver helpers' (cont,
// paused, err) results, never continuing.
func halt(paused bool, err error) (bool, bool, error) { return false, paused, err }

// prepareNextTurn builds the next model turn's Interaction, invoking
// Config.PrepareTurn (when configured) outside gate.Commit before composing its
// returned authoring closure into modelexec.StepInput.Prepare. A non-nil err
// stops the turn (with paused set when closeout paused on uncertain commit).
func (r *SessionRuntime) prepareNextTurn(run *Run, turn int) (paused bool, err error) {
	var basePrepare func(*session.SessionCommit) error
	if turn == 1 {
		basePrepare = run.prepare
	}
	var authorFn func(*Authoring) error
	if r.cfg.PrepareTurn != nil {
		authorFn, paused, err = r.runTurnPreparer(run, turn)
		if err != nil {
			return paused, err
		}
	}
	prepare := basePrepare
	if authorFn != nil {
		prepare = func(b *session.SessionCommit) error {
			if basePrepare != nil {
				if err := basePrepare(b); err != nil {
					return err
				}
			}
			return r.runAuthoring(b, authorFn)
		}
	}
	it, err := r.newInteraction(run, prepare)
	if err != nil {
		return r.failTurnPrepare(run, err)
	}
	run.it = it
	return false, nil
}

// runTurnPreparer runs Config.PrepareTurn with run.ctx outside gate.Commit and
// classifies ownership loss, reload, cancellation, or error outcomes.
func (r *SessionRuntime) runTurnPreparer(run *Run, turn int) (authorFn func(*Authoring) error, paused bool, err error) {
	if lost := r.handle.Context().Err(); lost != nil {
		return nil, false, lost
	}
	if r.gate.ReloadRequired() {
		run.res.ReloadRequired = true
		return nil, false, session.ErrReloadRequired
	}
	snap, err := r.gate.Snapshot()
	if err != nil {
		return nil, false, err
	}
	if run.ctx.Err() != nil {
		paused, err = r.cancelTurnPrepare(run)
		return nil, paused, err
	}

	in := TurnPrepareInput{
		Snapshot: snap,
		RunID:    run.acceptedRun(),
		Turn:     turn,
		Limits:   r.cfg.Session.Policy.PayloadLimits,
	}
	authorFn, err = r.cfg.PrepareTurn(run.ctx, in)
	if lost := r.handle.Context().Err(); lost != nil {
		return nil, false, cmp.Or(err, lost)
	}
	if run.ctx.Err() != nil {
		paused, err = r.cancelTurnPrepare(run)
		return nil, paused, err
	}
	if err != nil {
		paused, err = r.failTurnPrepare(run, err)
		return nil, paused, err
	}
	return authorFn, false, nil
}

// cancelTurnPrepare handles a canceled run.ctx before or during PrepareTurn.
func (r *SessionRuntime) cancelTurnPrepare(run *Run) (paused bool, err error) {
	if run.acceptedRun() != (session.RunID{}) {
		if r.gate.ShuttingDown() {
			return false, resourcegroup.ErrGroupShuttingDown
		}
		return r.closeRunCancelled(run, nil, nil)
	}
	_, primary := runCancelOutcome(run)
	return false, primary
}

// endReasonForErr maps a non-cancellation turn-preparation or request-commit
// error to RunEndedLimit when it matches codec.ErrLimitExceeded, else
// RunEndedError.
func endReasonForErr(err error) session.RunEndedReason {
	if errors.Is(err, codec.ErrLimitExceeded) {
		return session.RunEndedLimit
	}
	return session.RunEndedError
}

// failTurnPrepare handles a non-cancellation error from PrepareTurn or
// newInteraction; see Config.PrepareTurn.
func (r *SessionRuntime) failTurnPrepare(run *Run, err error) (paused bool, closeErr error) {
	if run.acceptedRun() == (session.RunID{}) {
		return false, err
	}
	if errors.Is(err, resourcegroup.ErrGroupShuttingDown) && r.gate.ShuttingDown() {
		return false, err
	}
	return r.closeRun(run, endReasonForErr(err), err, nil, nil)
}

// driveModel prepares (when it == nil), runs, or resumes the current model
// turn, returning cont=true only when requested tool calls remain in
// pendingCalls.
func (r *SessionRuntime) driveModel(run *Run, retry bool) (cont, paused bool, err error) {
	if !retry && run.it == nil {
		if paused, err := r.prepareNextTurn(run, run.res.Turns+1); err != nil {
			return false, paused, err
		}
	}
	var m modelexec.Result
	if retry {
		m, err = run.it.RetryCommit(run.ctx)
	} else {
		m, err = run.it.Execute(run.ctx)
	}
	run.absorb(m)
	if errors.Is(err, session.ErrAcceptanceUnknown) {
		return false, true, err
	}
	if lost := r.handle.Context().Err(); lost != nil {
		// Never write a synthetic ending under lost ownership.
		return false, false, cmp.Or(err, lost)
	}
	r.discardIfUnpersisted(run, m, err)
	return r.finishModelTurn(run, m, err)
}

// finishModelTurn closes or continues the run after a model turn's commits
// settled and ownership is intact, dispatching on the turn's final stage.
func (r *SessionRuntime) finishModelTurn(run *Run, m modelexec.Result, err error) (cont, paused bool, _ error) {
	switch m.Stage {
	case modelexec.StageCompleted:
		return r.afterOutcome(run, m)
	case modelexec.StageCaptureFailed:
		return halt(r.closeCaptureFailed(run, m))
	case modelexec.StageAdmission:
		// Gate.Admit returns ErrGroupShuttingDown only once the gate itself
		// closed (no closeout is possible); a canceled run.ctx yields its Err.
		if run.ctx.Err() != nil && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			return halt(r.closeRunCancelled(run, nil, nil))
		}
	case modelexec.StageInvoke:
		// err is the Invoker's and may be context.Cause(ctx), which matches
		// ErrGroupShuttingDown under Shutdown, so it never means a closed gate.
		if run.ctx.Err() != nil {
			return halt(r.closeRunCancelled(run, nil, nil))
		}
		return halt(r.closeRun(run, session.RunEndedError, err, nil, nil))
	case modelexec.StageRequestCommit:
		// A later turn's refused request must not strand the accepted run.
		if run.acceptedRun() != (session.RunID{}) && !m.RequestCommit.ReloadRequired &&
			!errors.Is(err, session.ErrReloadRequired) && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			return halt(r.closeRun(run, endReasonForErr(err), err, nil, nil))
		}
	}
	run.res.ReloadRequired = m.RequestCommit.ReloadRequired || m.OutcomeCommit.ReloadRequired || errors.Is(err, session.ErrReloadRequired)
	return false, false, err
}

// afterOutcome ends a run whose outcome was accepted, unless its response
// requests tool calls the run may still execute.
func (r *SessionRuntime) afterOutcome(run *Run, m modelexec.Result) (cont, paused bool, err error) {
	switch {
	case run.ctx.Err() != nil:
		// Local cancellation wins over the response's own terminal class.
		return halt(r.closeRunCancelled(run, nil, m.RequestedCalls))
	case m.OutcomeKind == modelexec.OutcomeFailure:
		return halt(r.closeRun(run, session.RunEndedError, nil, nil, nil))
	case m.ResponseTerminal != session.ResponseTerminalNormal:
		reason := nonNormalEndReason(m.ResponseTerminal)
		if len(m.RequestedCalls) > 0 {
			return halt(r.closeRunBulk(run, reason, nil))
		}
		return halt(r.closeRun(run, reason, nil, nil, nil))
	case len(m.RequestedCalls) == 0:
		return halt(r.closeRun(run, session.RunEndedCompleted, nil, nil, nil))
	case run.input.MaxTurns > 0 && run.res.Turns >= run.input.MaxTurns:
		return halt(r.closeRunBulk(run, session.RunEndedLimit, nil))
	}
	run.pendingCalls = append([]session.RequestedCallID(nil), m.RequestedCalls...)
	return true, false, nil
}

// nonNormalEndReason maps a non-normal response terminal class to the run's
// ending. Error, other, and any unexpected class fail closed as RunEndedError.
func nonNormalEndReason(t session.ResponseTerminalClass) session.RunEndedReason {
	switch t {
	case session.ResponseTerminalLimit:
		return session.RunEndedLimit
	case session.ResponseTerminalRefusal:
		return session.RunEndedRefusal
	case session.ResponseTerminalCancelled:
		return session.RunEndedInterrupted
	default:
		return session.RunEndedError
	}
}

// driveTools executes or resumes the response's tool batch and prepares the
// next model turn when all calls settle cleanly.
func (r *SessionRuntime) driveTools(run *Run) (cont, paused bool, err error) {
	run.res.Stage = RunStageTools
	r.enterRunStage(run, RunStageTools)

	var bRes toolexec.BatchResult
	if run.toolBatch == nil {
		if lost := r.handle.Context().Err(); lost != nil {
			// Never write a synthetic ending under lost ownership.
			run.pendingCalls = nil
			return false, false, lost
		}
		if run.ctx.Err() != nil {
			uninvoked := run.pendingCalls
			run.pendingCalls = nil
			return halt(r.closeRunCancelled(run, nil, uninvoked))
		}
		batch, newErr := toolexec.NewBatch(run.gate, r.toolExecutor(run), toolexec.BatchInput{
			Calls:  run.pendingCalls,
			Limits: r.cfg.Session.Policy.PayloadLimits,
		})
		if newErr != nil {
			uninvoked := run.pendingCalls
			run.pendingCalls = nil
			return halt(r.closeRun(run, session.RunEndedError, newErr, nil, uninvoked))
		}
		run.toolBatch = batch
		run.batchSettled = 0
		run.pendingCalls = nil
		bRes, err = batch.Execute(run.ctx)
	} else {
		bRes, err = run.toolBatch.RetryCommit(run.ctx)
	}

	if bRes.LastCommit != (session.CommitResult{}) {
		run.res.ToolCommit = bRes.LastCommit
	}
	if delta := bRes.Settled - run.batchSettled; delta > 0 {
		run.res.ToolCalls += delta
		run.batchSettled = bRes.Settled
	}

	if errors.Is(err, session.ErrAcceptanceUnknown) {
		return false, true, err
	}
	return r.finishToolBatch(run, bRes, err)
}

// finishToolBatch resolves a non-uncertain tool batch outcome and prepares the
// next model turn when all requested calls settled cleanly.
func (r *SessionRuntime) finishToolBatch(run *Run, bRes toolexec.BatchResult, err error) (cont, paused bool, closeErr error) {
	switch lost := r.handle.Context().Err(); {
	case lost != nil:
		// Never write a synthetic ending under lost ownership.
		run.dropBatch()
		return false, false, cmp.Or(err, lost)
	case bRes.ReloadRequired || errors.Is(err, session.ErrReloadRequired):
		run.res.ReloadRequired = true
		run.dropBatch()
		return false, false, err
	case errors.Is(err, toolexec.ErrCaptureFailed):
		run.dropBatch()
		return halt(r.closeRunBulk(run, session.RunEndedCaptureFailed, toolexec.ErrCaptureFailed))
	case err == nil:
		run.dropBatch()
		if run.ctx.Err() != nil {
			// Never commit a request the canceled run would not invoke.
			return halt(r.closeRunCancelled(run, nil, nil))
		}
		r.mu.Lock()
		run.acceptedRequestID = session.ModelRequestID{}
		r.mu.Unlock()
		run.turnRequestCounted = false
		run.it = nil
		return true, false, nil
	case errors.Is(err, resourcegroup.ErrGroupShuttingDown) && r.gate.ShuttingDown():
		// This runtime's gate already shut down, so no closeout commit can
		// succeed. An Executor error matching ErrGroupShuttingDown while the
		// gate is still open falls through to closeUnsettledToolBatch.
		run.dropBatch()
		return false, false, err
	default:
		return r.closeUnsettledToolBatch(run, bRes, err)
	}
}

// dropBatch clears the active tool batch and its settled counter together so
// they never drift across terminal transitions.
func (run *Run) dropBatch() {
	run.toolBatch = nil
	run.batchSettled = 0
}

// closeUnsettledToolBatch ends the run after toolBatch stopped with unsettled
// calls, settling each call in UnsettledInvoked as indeterminate and each call
// in UnsettledUninvoked as not invoked.
func (r *SessionRuntime) closeUnsettledToolBatch(run *Run, bRes toolexec.BatchResult, err error) (cont, paused bool, closeErr error) {
	run.dropBatch()
	if run.ctx.Err() != nil {
		return halt(r.closeRunCancelled(run, bRes.UnsettledInvoked, bRes.UnsettledUninvoked))
	}
	if errors.Is(err, toolexec.ErrWorkAbandoned) {
		// Defensive: toolexec.Batch attributes canceled-admission abandonment
		// to its cancellation cause; only a live-context ErrWorkAbandoned can
		// reach here, and we never surface the wrapper's internal sentinel.
		err = context.Canceled
	}
	return halt(r.closeRun(run, session.RunEndedError, err, bRes.UnsettledInvoked, bRes.UnsettledUninvoked))
}
