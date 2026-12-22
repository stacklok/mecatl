package toolexec

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// state is a Call or Batch's call-sequencing state.
type state int

const (
	// stateIdle accepts Execute.
	stateIdle state = iota
	// stateRunning marks an in-progress call; a panic leaves it, so the Call
	// can never re-enter Prepare or Execute.
	stateRunning
	// statePaused retains an uncertain frozen batch in the gate and accepts
	// only RetryCommit.
	statePaused
	// stateDone is terminal.
	stateDone
)

// Call drives one requested tool call through a Gate. Obtain it from New; the
// zero Call is unusable. It is not safe for concurrent use: calls must be
// serialized by the caller, and it starts no goroutines.
//
// Executor.Prepare is called at most once, only for a call of the active
// run's latest accepted response with no accepted invocation or disposition.
// Executor.Execute is called at most once, only after the ToolInvocation was
// accepted without reload and final admission was granted. Neither Execute
// nor RetryCommit retries a commit automatically (an injected
// sessiongate.Access decorator may).
type Call struct {
	gate          sessiongate.Access
	exec          Executor
	callID        session.RequestedCallID
	prerequisites []uint64
	limits        codec.Limits
	observer      Observer

	state state
	res   Result
	// invPrevHead is the accepted head observed before Prepare. The accepted
	// ToolInvocation lies in (invPrevHead, InvocationCommit.Head], including
	// after a paused RetryCommit.
	invPrevHead history.CommitRef
	// primaryErr is the operation or Executor error returned once the
	// disposition commit is accepted. It survives pauses.
	primaryErr error
}

// isNilGate reports whether gate is a nil interface or a typed nil *Gate.
func isNilGate(gate sessiongate.Access) bool {
	if gate == nil {
		return true
	}
	g, ok := gate.(*sessiongate.Gate)
	return ok && g == nil
}

// New validates its arguments without I/O. It returns ErrInvalid for a nil
// gate or executor, an invalid in.CallID, invalid in.Limits, or invalid
// in.Prerequisites.
func New(gate sessiongate.Access, exec Executor, in StepInput) (*Call, error) {
	if isNilGate(gate) || exec == nil || in.CallID.Validate() != nil {
		return nil, ErrInvalid
	}
	if _, err := codec.NewBudget(in.Limits); err != nil {
		return nil, ErrInvalid
	}
	prerequisites, err := in.prerequisiteComponents()
	if err != nil {
		return nil, err
	}
	return &Call{
		gate:          gate,
		exec:          exec,
		callID:        in.CallID,
		prerequisites: prerequisites,
		limits:        in.Limits,
		observer:      in.Observer,
		res:           Result{CallID: in.CallID},
	}, nil
}

// valid reports whether it was built by New.
func (c *Call) valid() bool { return c != nil && c.gate != nil }

// finish marks the Call terminal and reports its Result with err.
func (c *Call) finish(err error) (Result, error) {
	c.state = stateDone
	return c.res, err
}

// pause retains the gate's uncertain frozen batch for an explicit RetryCommit.
func (c *Call) pause(err error) (Result, error) {
	c.state = statePaused
	return c.res, err
}

// Execute checks the requested call, prepares it, commits the invocation,
// executes it under final admission, and commits its disposition. opCtx
// governs Prepare, final admission, and the admitted Execute; storage attempts
// are bounded by the gate.
//
// It returns sessiongate.ErrPendingCommit without work while paused and
// ErrCallComplete once started. An ended opCtx before Prepare, or a Prepare
// error after opCtx ends, returns opCtx's error with nothing committed. A
// CallID that is not an unsettled call of the active run's latest accepted
// response returns session.ErrTransition before Prepare.
//
// Once a disposition is chosen it is committed: a live-context Prepare error
// settles ToolNotInvokedInfrastructureFailed, a valid invocation rejected for
// limits before append settles ToolNotInvokedPreparationFailed, a
// cancellation-caused admission refusal settles ToolNotInvokedInterrupted, and
// an Execute error settles ToolIndeterminate with omitted output (reason
// ToolIndeterminateExecutorLost after opCtx ends). An opCtx whose cause
// matches ErrCancelled records ToolNotInvokedCancelled and
// ToolIndeterminateCancelled instead. After that disposition is accepted,
// Execute returns the causing Prepare, opCtx, or Executor error, or nil for
// the Executor's own disposition. Any other admission refusal is returned as
// is without writing.
//
// A commit error matching session.ErrAcceptanceUnknown pauses the Call for
// RetryCommit. An accepted commit that leaves the gate reload-required returns
// session.ErrReloadRequired. A contract-violating Preparation or Outcome, or a
// disposition rejected for limits or invalid data before append, returns
// ErrCaptureFailed. Any other gate or storage error is terminal and returned
// as is. A nil or zero receiver or nil opCtx returns ErrInvalid.
func (c *Call) Execute(opCtx context.Context) (Result, error) {
	if !c.valid() || opCtx == nil {
		return Result{}, ErrInvalid
	}
	switch c.state {
	case stateIdle:
	case statePaused:
		return c.res, sessiongate.ErrPendingCommit
	default:
		return c.res, ErrCallComplete
	}
	c.state = stateRunning
	c.enterStage(StagePrepare)
	if err := opCtx.Err(); err != nil {
		return c.finish(err)
	}
	snap, err := c.gate.Snapshot()
	if err != nil {
		return c.finish(err)
	}
	requested, err := c.requestedCall(snap)
	if err != nil {
		return c.finish(err)
	}
	c.invPrevHead = snap.Head()
	prep, err := c.exec.Prepare(opCtx, PrepareInput{Call: requested, Snapshot: snap, Limits: c.limits})
	if err != nil {
		if ctxErr := opCtx.Err(); ctxErr != nil {
			return c.finish(ctxErr)
		}
		c.primaryErr = err
		return c.commitDisposition(notInvoked(session.ToolNotInvokedInfrastructureFailed))
	}
	if !prep.valid() {
		return c.captureFailed()
	}
	if prep.NotInvoked != nil {
		return c.commitDisposition(*prep.NotInvoked)
	}
	return c.commitInvocation(opCtx, *prep.Invocation)
}

// RetryCommit resubmits the gate's frozen batch once when paused and continues
// as Execute would after that commit. It never re-runs Prepare, re-authors a
// batch, or re-invokes the Executor. It returns sessiongate.ErrNoPendingCommit
// when not paused. A retry refused with sessiongate.ErrBusy, or another
// uncertain outcome, stays paused; other refusals are terminal. A nil or zero
// receiver or nil opCtx returns ErrInvalid.
func (c *Call) RetryCommit(opCtx context.Context) (Result, error) {
	if !c.valid() || opCtx == nil {
		return Result{}, ErrInvalid
	}
	if c.state != statePaused {
		return c.res, sessiongate.ErrNoPendingCommit
	}
	c.state = stateRunning
	c.notifyStage(c.res.Stage) // re-entering the paused commit stage
	res, err := c.gate.Retry()
	if errors.Is(err, sessiongate.ErrBusy) {
		// Another caller holds the gate slot; stay paused until a final
		// refusal or result is observed.
		return c.pause(err)
	}
	if c.res.Stage == StageInvocationCommit {
		if res.Proposal == (history.CommitRef{}) {
			res = c.res.InvocationCommit // refused before any attempt
		}
		return c.afterInvocationCommit(opCtx, res, err)
	}
	if res.Proposal == (history.CommitRef{}) {
		res = c.res.DispositionCommit
	}
	return c.afterDispositionCommit(res, err)
}

// requestedCall returns the requested call only if it belongs to the active
// run's latest accepted ModelResponse and has no accepted invocation or
// disposition; otherwise session.ErrTransition. It scans backward from the
// newest record and stops at that response or the first earlier lifecycle
// boundary, so it costs O(records since the response) and never reads earlier
// turns. Records that do not end a response's tool phase, such as usage or
// replacements, are skipped. The Session still enforces membership when the
// invocation or disposition is authored.
func (c *Call) requestedCall(snap session.Snapshot) (session.RequestedCallView, error) {
	if c.callID.RequestID().RunID() != snap.ActiveRun() {
		return session.RequestedCallView{}, session.ErrTransition
	}
	for i := snap.RecordCount() - 1; i >= 0; i-- {
		r := snap.RecordAt(i)
		if v, ok := r.ToolInvocation(); ok {
			if v.CallID() == c.callID {
				return session.RequestedCallView{}, session.ErrTransition
			}
			continue
		}
		if v, ok := r.ToolDisposition(); ok {
			if v.CallID() == c.callID {
				return session.RequestedCallView{}, session.ErrTransition
			}
			continue
		}
		if resp, ok := r.ModelResponse(); ok {
			if resp.RequestID() == c.callID.RequestID() {
				for call := range resp.Calls() {
					if call.ID() == c.callID {
						return call, nil
					}
				}
			}
			return session.RequestedCallView{}, session.ErrTransition
		}
		if isPhaseBoundary(r) {
			return session.RequestedCallView{}, session.ErrTransition
		}
	}
	return session.RequestedCallView{}, session.ErrTransition
}

// isPhaseBoundary reports records that end or precede any active response in
// the scanned run, so the backward scan must stop before reaching them.
func isPhaseBoundary(r session.RecordView) bool {
	if _, ok := r.ModelRequest(); ok {
		return true
	}
	if _, ok := r.InvocationFailure(); ok {
		return true
	}
	if _, ok := r.RunStarted(); ok {
		return true
	}
	_, ok := r.RunEnded()
	return ok
}

// commitInvocation commits inv with the Call's prerequisites. inv is a
// shallow copy: the Session copies its payload while authoring, so neither
// the Executor's backing nor the Call's prerequisites are retained or mutated.
func (c *Call) commitInvocation(opCtx context.Context, inv session.ToolInvocation) (Result, error) {
	inv.Prerequisites = c.prerequisites
	c.enterStage(StageInvocationCommit)
	call := c.callID
	res, err := c.gate.Commit(func(b *session.SessionCommit) error { return b.AddToolInvocation(call, inv) })
	return c.afterInvocationCommit(opCtx, res, err)
}

// afterInvocationCommit resolves an invocation-commit attempt and, only on
// clean acceptance, proceeds to admission.
func (c *Call) afterInvocationCommit(opCtx context.Context, res session.CommitResult, err error) (Result, error) {
	c.res.InvocationCommit = res
	switch classifyInvocationCommit(res, err) {
	case commitPaused:
		return c.pause(err)
	case commitPreparationLimit:
		// Nothing ran and nothing was appended, so the model loop can continue
		// with a known non-invocation that retains no Executor text.
		return c.commitDisposition(notInvoked(session.ToolNotInvokedPreparationFailed))
	case commitCaptureFailed:
		return c.captureFailed()
	case commitError:
		return c.finish(err)
	case commitReloadRequired:
		return c.finish(session.ErrReloadRequired)
	}
	return c.admitAndExecute(opCtx)
}

// admitAndExecute reads back the accepted invocation, wins final admission,
// and calls Executor.Execute once, then commits the resulting disposition.
func (c *Call) admitAndExecute(opCtx context.Context) (Result, error) {
	c.enterStage(StageAdmission)
	view, err := acceptedInvocation(c.gate, c.callID, c.invPrevHead, c.res.InvocationCommit.Head)
	if err != nil {
		return c.finish(err)
	}
	out, execErr, admitErr := c.invoke(opCtx, view)
	if admitErr != nil {
		if ctxErr := opCtx.Err(); ctxErr != nil && errors.Is(admitErr, ctxErr) {
			// Execute never ran. If ownership was actually lost or the gate
			// shut down, the gate refuses this commit before authoring.
			c.primaryErr = ctxErr
			_, reason := cancelDispositionReasons(context.Cause(opCtx))
			return c.commitDisposition(notInvoked(reason))
		}
		return c.finish(admitErr)
	}
	if execErr != nil {
		// Error wins: the Outcome is ignored, and execution may have occurred.
		reason := session.ToolIndeterminateOther
		c.primaryErr = execErr
		if ctxErr := opCtx.Err(); ctxErr != nil {
			reason, _ = cancelDispositionReasons(context.Cause(opCtx))
			c.primaryErr = ctxErr
		}
		return c.commitDisposition(indeterminate(reason))
	}
	if !validOutcome(out) {
		return c.captureFailed()
	}
	return c.commitDisposition(out)
}

// acceptedInvocation returns the Session-owned accepted ToolInvocation for
// callID, scanning only the commits in (prevHead, commitHead]. A gate that
// shut down or lost ownership reports that error, as Admit would.
func acceptedInvocation(gate sessiongate.Access, callID session.RequestedCallID, prevHead, commitHead history.CommitRef) (session.ToolInvocationView, error) {
	snap, err := gate.Snapshot()
	if err != nil {
		return session.ToolInvocationView{}, err
	}
	records, err := snap.RecordsBetween(prevHead, commitHead)
	if err != nil {
		return session.ToolInvocationView{}, err
	}
	for r := range records {
		if v, ok := r.ToolInvocation(); ok && v.CallID() == callID {
			return v, nil
		}
	}
	return session.ToolInvocationView{}, session.ErrIdentity
}

// invoke acquires final admission and calls Executor.Execute under it,
// releasing the admission as soon as Execute returns or panics, before any
// disposition commit or pause. admitErr reports a refused admission, in which
// case Execute was not called.
func (c *Call) invoke(opCtx context.Context, view session.ToolInvocationView) (out Outcome, execErr, admitErr error) {
	adm, err := c.gate.Admit(opCtx)
	if err != nil {
		return Outcome{}, nil, err
	}
	defer adm.Release()
	c.res.Invoked = true
	c.enterStage(StageInvoke)
	out, execErr = c.exec.Execute(adm.Context(), ExecuteInput{Invocation: view, Limits: c.limits})
	return out, execErr, nil
}

// commitDisposition commits d for the call. d is a shallow copy read only
// while authoring, during which the Session copies its payload.
func (c *Call) commitDisposition(d session.ToolDisposition) (Result, error) {
	c.res.DispositionKind = dispositionKind(d)
	c.enterStage(StageDispositionCommit)
	call := c.callID
	res, err := c.gate.Commit(func(b *session.SessionCommit) error { return b.AddToolDisposition(call, d) })
	return c.afterDispositionCommit(res, err)
}

// afterDispositionCommit resolves a disposition-commit attempt. Output is
// never stripped to fit: a payload rejected before append is a capture
// failure.
func (c *Call) afterDispositionCommit(res session.CommitResult, err error) (Result, error) {
	c.res.DispositionCommit = res
	switch classifyDispositionCommit(res, err) {
	case commitPaused:
		return c.pause(err)
	case commitCaptureFailed:
		return c.captureFailed()
	case commitError:
		return c.finish(err)
	case commitReloadRequired:
		return c.finish(session.ErrReloadRequired)
	}
	c.enterStage(StageCompleted)
	return c.finish(c.primaryErr)
}

// commitOutcome classifies the result of a ToolInvocation or ToolDisposition
// commit attempt identically for Call and Batch.
type commitOutcome int

const (
	commitAccepted commitOutcome = iota
	commitPaused
	commitPreparationLimit
	commitCaptureFailed
	commitReloadRequired
	commitError
)

// classifyInvocationCommit maps a ToolInvocation commit attempt to its shared
// lifecycle outcome.
func classifyInvocationCommit(res session.CommitResult, err error) commitOutcome {
	preAppend := err != nil && res.Proposal == (history.CommitRef{})
	switch {
	case errors.Is(err, session.ErrAcceptanceUnknown):
		return commitPaused
	case preAppend && errors.Is(err, codec.ErrLimitExceeded):
		return commitPreparationLimit
	case preAppend && errors.Is(err, codec.ErrInvalidData):
		return commitCaptureFailed
	case err != nil:
		return commitError
	case res.ReloadRequired:
		return commitReloadRequired
	default:
		return commitAccepted
	}
}

// classifyDispositionCommit maps a ToolDisposition commit attempt to its
// shared lifecycle outcome. Output is never stripped to fit: a pre-append
// limit or data rejection is always a capture failure.
func classifyDispositionCommit(res session.CommitResult, err error) commitOutcome {
	preAppend := err != nil && res.Proposal == (history.CommitRef{})
	switch {
	case errors.Is(err, session.ErrAcceptanceUnknown):
		return commitPaused
	case preAppend && (errors.Is(err, codec.ErrLimitExceeded) || errors.Is(err, codec.ErrInvalidData)):
		return commitCaptureFailed
	case err != nil:
		return commitError
	case res.ReloadRequired:
		return commitReloadRequired
	default:
		return commitAccepted
	}
}

// captureFailed ends the Call without retaining error or payload text.
func (c *Call) captureFailed() (Result, error) {
	c.enterStage(StageCaptureFailed)
	return c.finish(ErrCaptureFailed)
}

// enterStage records s as the current stage and notifies Observer.OnStage.
func (c *Call) enterStage(s Stage) {
	c.res.Stage = s
	c.notifyStage(s)
}

// notifyStage reports entry into s to the optional Observer.OnStage.
func (c *Call) notifyStage(s Stage) {
	if c.observer.OnStage != nil {
		c.observer.OnStage(s)
	}
}

// notInvoked returns a package-authored known non-invocation without diagnostic.
func notInvoked(reason session.ToolNotInvokedReason) session.ToolDisposition {
	return session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}}
}

// indeterminate returns a package-authored indeterminate disposition with
// omitted output and no diagnostic.
func indeterminate(reason session.ToolIndeterminateReason) session.ToolDisposition {
	return session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{
		Reason: reason,
		Output: session.ToolOutput{Capture: session.ToolCaptureOmitted},
	}}
}
