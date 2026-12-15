package sessionruntime

import (
	"cmp"
	"context"
	"errors"
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// RunStage is the closed in-memory vocabulary of a run's progress. A RunResult's
// Stage names the last phase reached; with a non-nil error it is where the run
// stopped or paused.
type RunStage int

const (
	// RunStageInitial precedes any work.
	RunStageInitial RunStage = iota
	// RunStageRequestCommit is the atomic commit of StartRun, inputs, and the
	// ModelRequest commitment. Stopping here means the model was not invoked.
	RunStageRequestCommit
	// RunStageAdmission is final execution admission after an accepted request.
	RunStageAdmission
	// RunStageInvoke is the single Invoker call.
	RunStageInvoke
	// RunStageOutcomeCommit is the outcome commit after invocation; it is also
	// where a run stops when its accepted outcome could not be closed out
	// because group ownership ended.
	RunStageOutcomeCommit
	// RunStageCaptureFailed means the outcome was not capturable and the
	// capture-failure closeout was not attempted because ownership ended.
	RunStageCaptureFailed
	// RunStageCloseout is the commit that ends the run.
	RunStageCloseout
	// RunStageCompleted is terminal: the closeout was accepted without reload.
	RunStageCompleted
)

// String returns a stable lowercase label, or RunStage(n) for unknown values.
func (s RunStage) String() string {
	switch s {
	case RunStageInitial:
		return "initial"
	case RunStageRequestCommit:
		return "request-commit"
	case RunStageAdmission:
		return "admission"
	case RunStageInvoke:
		return "invoke"
	case RunStageOutcomeCommit:
		return "outcome-commit"
	case RunStageCaptureFailed:
		return "capture-failed"
	case RunStageCloseout:
		return "closeout"
	case RunStageCompleted:
		return "completed"
	}
	return "RunStage(" + strconv.Itoa(int(s)) + ")"
}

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

// RunInput describes one single-turn run. Run validates it against
// Config.Session.Policy.PayloadLimits and detaches it before returning, so the
// caller may reuse its backing afterward.
type RunInput struct {
	// UserInput optionally authors one user submission for the new run.
	// Authoring RunID and ID fields must be zero.
	UserInput *session.UserInput
	// EffectiveInput optionally authors the run's effective input. When
	// UserInput is non-nil and EffectiveInput is nil, Run automatically
	// authors an EffectiveInput referencing the allocated UserInputID.
	// Authoring RunID must be zero.
	EffectiveInput *session.EffectiveInput
	// Parameters supplies the logical request parameters.
	Parameters modelrequestformat.ParametersV1
	// UsagePurpose optionally labels UsageReport records; defaults to
	// session.UsagePurposeMain.
	UsagePurpose string
}

// detach validates in's authoring fields and sizes before cloning it, so
// oversized input fails without unbounded allocation. Checked copies carry
// placeholder ordinals because persisted validation requires them.
func (in RunInput) detach(limits codec.Limits) (RunInput, error) {
	out := RunInput{UsagePurpose: cmp.Or(in.UsagePurpose, session.UsagePurposeMain)}
	if in.UserInput != nil {
		probe := *in.UserInput
		if probe.RunID != 0 || probe.ID != 0 {
			return RunInput{}, codec.ErrInvalidData
		}
		probe.RunID, probe.ID = 1, 1
		if err := codec.Check(probe, limits); err != nil {
			return RunInput{}, err
		}
		c := in.UserInput.Clone()
		out.UserInput = &c
	}
	if in.EffectiveInput != nil {
		probe := *in.EffectiveInput
		if probe.RunID != 0 {
			return RunInput{}, codec.ErrInvalidData
		}
		probe.RunID = 1
		if err := codec.Check(probe, limits); err != nil {
			return RunInput{}, err
		}
		c := in.EffectiveInput.Clone()
		out.EffectiveInput = &c
	}
	if err := codec.Check(in.Parameters, limits); err != nil {
		return RunInput{}, err
	}
	out.Parameters = in.Parameters.Clone()
	return out, nil
}

// RunResult reports a run's progress. Every call returns a detached copy.
//
// Identities and Request are provisional until RequestCommit reports
// acceptance; they are zero when the request commit failed before
// preparation. Commit results are factual storage evidence as defined by
// session.CommitResult, never acceptance by themselves.
type RunResult struct {
	// Stage is where the run stopped, paused, or completed.
	Stage RunStage
	// RunID is the run started by the request commit.
	RunID session.RunID
	// UserInputID is the authored user submission, or zero without one.
	UserInputID session.UserInputID
	// RequestID is the ModelRequest commitment's identity.
	RequestID session.ModelRequestID
	// Request is the immutable logical request handed to the Invoker.
	Request modelrequest.Request
	// RequestCommit is the latest request-commit attempt's result.
	RequestCommit session.CommitResult
	// Invoked reports that the Invoker was called; once true the run never
	// calls it again.
	Invoked bool
	// OutcomeKind is the invoked Outcome's branch, or modelexec.OutcomeNone.
	OutcomeKind modelexec.OutcomeKind
	// OutcomeCommit is the latest outcome-commit attempt's result.
	OutcomeCommit session.CommitResult
	// RequestedCalls are the accepted response's call identities in response
	// order. Run settles them as not invoked (provisional, #2892).
	RequestedCalls []session.RequestedCallID
	// UsageID identifies the accepted usage record, if usage was captured with
	// the outcome or the capture-failure closeout.
	UsageID session.UsageID
	// UsageErr explains why a supplied UsageReport was not captured. It never
	// fails the run.
	UsageErr error
	// CaptureFailure is the bounded, payload-free evidence of an uncapturable
	// outcome. The closeout may retain less if limits refuse it.
	CaptureFailure *session.CaptureFailureEvidence
	// CloseoutCommit is the latest closeout attempt's result.
	CloseoutCommit session.CommitResult
	// EndReason is the accepted closeout's reason, or empty when no closeout
	// was accepted.
	EndReason session.RunEndedReason
	// ReloadRequired reports that the run stopped because the Session needs
	// an explicit Reload before further writes.
	ReloadRequired bool
}

// clone detaches RunResult's mutable fields.
func (r RunResult) clone() RunResult {
	r.RequestedCalls = append([]session.RequestedCallID(nil), r.RequestedCalls...)
	if r.CaptureFailure != nil {
		c := r.CaptureFailure.Clone()
		r.CaptureFailure = &c
	}
	return r
}

// runOp is the single run owned by modeRun. Fields other than the ones
// guarded by SessionRuntime.mu are touched only by the run driver; successive
// driver goroutines are ordered through mu.
type runOp struct {
	// ctx is the sticky operation context: it derives from group ownership,
	// survives RetryRun, and ends on Cancel, Shutdown, or run exit.
	ctx    context.Context
	cancel context.CancelFunc
	input  RunInput
	it     *modelexec.Interaction

	// driving, paused, and step are guarded by SessionRuntime.mu. step is the
	// current driver step, or the paused one.
	driving bool
	paused  bool
	step    *runStep

	res          RunResult
	pendingUsage *session.UsageReport
	// endReason, primaryErr, and closeoutUsage (usage added by a
	// capture-failure closeout) survive a paused closeout for RetryRun.
	endReason     session.RunEndedReason
	primaryErr    error
	closeoutUsage session.UsageID
}

// runStep is one driver goroutine's execution. res and err are written before
// done closes and are read-only afterward.
type runStep struct {
	done chan struct{}
	res  RunResult
	err  error
}

// prepare authors the run start and inputs ahead of request construction in
// the request commit.
func (op *runOp) prepare(b *session.SessionCommit) error {
	run, err := b.StartRun()
	if err != nil {
		return err
	}
	if in := op.input.UserInput; in != nil {
		id, err := b.AddUserInput(run, *in)
		if err != nil {
			return err
		}
		op.res.UserInputID = id
		if op.input.EffectiveInput == nil {
			return b.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(id.RunRelative())}}})
		}
	}
	if in := op.input.EffectiveInput; in != nil {
		return b.AddEffectiveInput(run, *in)
	}
	return nil
}

// absorb copies an Interaction result into the run's result.
func (op *runOp) absorb(m modelexec.Result) {
	res := &op.res
	res.Stage = runStage(m.Stage)
	res.RunID, res.RequestID, res.Request = m.RunID, m.RequestID, m.Request
	if m.RunID == (session.RunID{}) {
		res.UserInputID = session.UserInputID{}
	}
	res.RequestCommit, res.Invoked = m.RequestCommit, m.Invoked
	res.OutcomeKind, res.OutcomeCommit = m.OutcomeKind, m.OutcomeCommit
	res.RequestedCalls, res.UsageID, res.UsageErr = m.RequestedCalls, m.UsageID, m.UsageErr
	res.CaptureFailure, op.pendingUsage = m.CaptureFailure, m.PendingUsage
}

// Run starts one single-turn run and waits for its outcome. It validates and
// detaches in synchronously, then a runtime-owned driver goroutine commits
// StartRun, the inputs, and the ModelRequest atomically, wins final admission,
// invokes Config.Invoker at most once, commits its outcome with best-effort
// usage, and closes the run out. Run returns the final RunResult and the run's
// primary error, or a zero result and waitCtx.Err() if waitCtx ends first; that
// never cancels the run, whose outcome WaitRun then reports. Use Cancel to stop
// it.
//
// Outcomes:
//   - A request commit failing before append starts no run; an uncertain
//     commit (session.ErrAcceptanceUnknown) at the request, outcome, or
//     closeout commit pauses the run for RetryRun; a commit leaving the
//     Session reload-required stops with ReloadRequired set (and returns
//     session.ErrReloadRequired on a closeout).
//   - A canceled operation (Cancel or Shutdown) before or during invocation,
//     or during the outcome commit, ends the run with RunEndedInterrupted and
//     the context's error. An Invoker error ends it with RunEndedError and that
//     error; nothing is persisted for its Outcome.
//   - A response without tool calls ends with RunEndedCompleted and a nil
//     error; a normalized InvocationFailure with RunEndedError and a nil error.
//     If an ordinary closeout is rejected for limits before append, it falls
//     back to the minimal bulk RunEndedLimit ending (returning the limit error
//     when no earlier run error applies).
//   - Provisional (#2892): a response with tool calls settles each as not
//     invoked (unavailable) and ends with RunEndedError and
//     ErrToolsNotImplemented.
//   - An uncapturable outcome ends with RunEndedCaptureFailed and
//     modelexec.ErrCaptureFailed, retaining bounded evidence and usage where
//     limits allow and otherwise the minimal bulk closeout.
//   - After group ownership is lost nothing more is written: the run stops
//     with the error that observed the loss, leaving it active in history.
//
// Provisional: the Run(waitCtx, in)/WaitRun/RetryRun caller-wait shape is
// provisional pending the #2664 streaming/subscription design (independent run
// launch plus session/run event streams for deltas, stages, HiL prompts, and
// completion). Runs execute one model interaction without tool execution or
// steering.
//
// Run fails before any work on a nil or zero receiver or nil waitCtx
// (resourcegroup.ErrInvalid), a nil Config.Invoker (ErrNoInvoker), invalid
// input (codec errors), Shutdown, ownership loss, an active mode or Reload
// (sessiongate.ErrBusy), or an already-ended waitCtx. An active run in accepted
// history that this runtime does not drive makes the request commit fail with
// session.ErrTransition.
func (r *SessionRuntime) Run(waitCtx context.Context, in RunInput) (RunResult, error) {
	if !r.valid() || waitCtx == nil {
		return RunResult{}, resourcegroup.ErrInvalid
	}
	if r.cfg.Invoker == nil {
		return RunResult{}, ErrNoInvoker
	}
	limits := r.cfg.Session.Policy.PayloadLimits
	in, err := in.detach(limits)
	if err != nil {
		return RunResult{}, err
	}
	op := &runOp{input: in}
	it, err := modelexec.New(r.gate, r.cfg.Invoker, modelexec.StepInput{
		Prepare:      op.prepare,
		Parameters:   in.Parameters,
		Limits:       limits,
		UsagePurpose: in.UsagePurpose,
	})
	if err != nil {
		return RunResult{}, err
	}
	op.it = it
	r.mu.Lock()
	if err := r.claimLocked(); err != nil {
		r.mu.Unlock()
		return RunResult{}, err
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return RunResult{}, err
	}
	op.ctx, op.cancel = context.WithCancel(r.handle.Context())
	r.mode, r.run = modeRun, op
	r.unobservedCommit, r.unobservedRun = nil, nil
	st := r.startStepLocked(op, false)
	r.mu.Unlock()
	return r.awaitRun(waitCtx, st)
}

// startStepLocked launches the run's sole driver goroutine for one step.
func (r *SessionRuntime) startStepLocked(op *runOp, retry bool) *runStep {
	st := &runStep{done: make(chan struct{})}
	op.step, op.driving, op.paused = st, true, false
	go r.driveStep(op, st, retry)
	return st
}

// driveStep runs one driver step and publishes its outcome: an uncertain
// commit leaves the run paused in modeRun, anything else ends the run, returns
// to idle, and is kept for one detached WaitRun.
func (r *SessionRuntime) driveStep(op *runOp, st *runStep, retry bool) {
	paused, err := r.drive(op, retry)
	res := op.res.clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	st.res, st.err = res, err
	op.driving, op.paused = false, paused
	if !paused {
		op.cancel()
		r.mode, r.run = modeIdle, nil
		r.unobservedRun = st
	}
	close(st.done)
	r.broadcastLocked()
}

// awaitRun waits for st on behalf of one caller without affecting the run.
func (r *SessionRuntime) awaitRun(waitCtx context.Context, st *runStep) (RunResult, error) {
	select {
	case <-st.done:
	case <-waitCtx.Done():
		select {
		case <-st.done: // prefer a completed outcome over a simultaneous cancel
		default:
			return RunResult{}, waitCtx.Err()
		}
	}
	return r.observeRun(st)
}

// observeRun reports a finished step, consuming it if still unobserved.
func (r *SessionRuntime) observeRun(st *runStep) (RunResult, error) {
	r.mu.Lock()
	if r.unobservedRun == st {
		r.unobservedRun = nil
	}
	r.mu.Unlock()
	return st.res.clone(), st.err
}

// WaitRun reports the run's outcome without starting any work. It waits for
// a running driver (or until waitCtx ends, returning its error), returns a
// paused run's uncertain outcome as often as asked without retrying, or
// returns once the outcome of a finished run whose caller stopped waiting.
// With nothing to report it returns resourcegroup.ErrGroupShuttingDown after
// Shutdown, the ownership context's error after lease loss, and otherwise
// ErrNoActiveRun. A nil or zero receiver or nil waitCtx returns
// resourcegroup.ErrInvalid.
//
// Provisional: see Run; this caller-wait observation shape will be revisited
// with the #2664 streaming/subscription design.
func (r *SessionRuntime) WaitRun(waitCtx context.Context) (RunResult, error) {
	if !r.valid() || waitCtx == nil {
		return RunResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	switch {
	case r.mode == modeRun && r.run.driving:
		st := r.run.step
		r.mu.Unlock()
		return r.awaitRun(waitCtx, st)
	case r.mode == modeRun:
		st := r.run.step
		r.mu.Unlock()
		return st.res.clone(), st.err
	case r.unobservedRun != nil:
		st := r.unobservedRun
		r.unobservedRun = nil
		r.mu.Unlock()
		return st.res.clone(), st.err
	}
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return RunResult{}, err
	}
	return RunResult{}, ErrNoActiveRun
}

// RetryRun resubmits a paused run's frozen batch once, at the request,
// outcome, or closeout commit, and continues the run as Run would, under the
// run's original operation context. It never re-authors a batch and never
// re-invokes the model once invoked. It waits like Run: canceling waitCtx never
// cancels the run. It returns sessiongate.ErrBusy while the driver is running
// and ErrNoActiveRun when no run is owned. It also fails on a nil or zero
// receiver or nil waitCtx (resourcegroup.ErrInvalid), Shutdown, ownership loss,
// and an already-ended waitCtx.
//
// Provisional: see Run; this caller-wait retry shape will be revisited with
// the #2664 streaming/subscription design.
func (r *SessionRuntime) RetryRun(waitCtx context.Context) (RunResult, error) {
	if !r.valid() || waitCtx == nil {
		return RunResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return RunResult{}, err
	}
	switch {
	case r.mode != modeRun || r.run == nil:
		r.mu.Unlock()
		return RunResult{}, ErrNoActiveRun
	case r.run.driving:
		r.mu.Unlock()
		return RunResult{}, sessiongate.ErrBusy
	case !r.run.paused:
		r.mu.Unlock()
		return RunResult{}, ErrNoActiveRun
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return RunResult{}, err
	}
	r.unobservedCommit, r.unobservedRun = nil, nil
	st := r.startStepLocked(r.run, true)
	r.mu.Unlock()
	return r.awaitRun(waitCtx, st)
}

// drive runs one driver step on the driver goroutine. It reports whether the
// run paused on an uncertain commit, and the run's error.
func (r *SessionRuntime) drive(op *runOp, retry bool) (paused bool, err error) {
	if retry && op.res.Stage == RunStageCloseout {
		res, err := r.gate.Retry()
		return r.afterCloseout(op, res, err)
	}
	var m modelexec.Result
	if retry {
		m, err = op.it.Retry(op.ctx)
	} else {
		m, err = op.it.Execute(op.ctx)
	}
	op.absorb(m)
	if errors.Is(err, session.ErrAcceptanceUnknown) {
		return true, err
	}
	if lost := r.handle.Context().Err(); lost != nil {
		// Never write a synthetic ending under lost ownership.
		if err == nil {
			err = lost
		}
		return false, err
	}
	switch m.Stage {
	case modelexec.StageCompleted:
		return r.closeOutcome(op, m)
	case modelexec.StageCaptureFailed:
		return r.closeCaptureFailed(op, m)
	case modelexec.StageAdmission:
		if op.ctx.Err() != nil && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			return r.closeRun(op, session.RunEndedInterrupted, op.ctx.Err(), nil)
		}
	case modelexec.StageInvoke:
		if cause := op.ctx.Err(); cause != nil {
			return r.closeRun(op, session.RunEndedInterrupted, cause, nil)
		}
		return r.closeRun(op, session.RunEndedError, err, nil)
	}
	op.res.ReloadRequired = m.RequestCommit.ReloadRequired || m.OutcomeCommit.ReloadRequired || errors.Is(err, session.ErrReloadRequired)
	return false, err
}

// closeOutcome ends a run whose outcome was accepted.
func (r *SessionRuntime) closeOutcome(op *runOp, m modelexec.Result) (bool, error) {
	if cause := op.ctx.Err(); cause != nil {
		return r.closeRun(op, session.RunEndedInterrupted, cause, m.RequestedCalls)
	}
	switch {
	case m.OutcomeKind == modelexec.OutcomeFailure:
		return r.closeRun(op, session.RunEndedError, nil, nil)
	case len(m.RequestedCalls) > 0:
		return r.closeRun(op, session.RunEndedError, ErrToolsNotImplemented, m.RequestedCalls)
	}
	return r.closeRun(op, session.RunEndedCompleted, nil, nil)
}

// rejectedForLimits reports a batch rejected for limits before any storage
// append, so falling back to a smaller batch never re-authors an attempted one.
func rejectedForLimits(res session.CommitResult, err error) bool {
	return err != nil && !errors.Is(err, session.ErrAcceptanceUnknown) && res.Proposal == (history.CommitRef{}) && errors.Is(err, codec.ErrLimitExceeded)
}

// closeRun commits the run's ordinary ending, first settling calls as not
// invoked (provisional stub until #2892). If the ordinary batch is rejected for
// limits before any append, it falls back to the minimal bulk RunEndedLimit
// ending that may use reserved closeout room. primary is the run's error once
// the closeout is accepted (or the limit error when primary is nil and the
// fallback runs).
func (r *SessionRuntime) closeRun(op *runOp, reason session.RunEndedReason, primary error, calls []session.RequestedCallID) (bool, error) {
	op.res.Stage, op.endReason, op.primaryErr = RunStageCloseout, reason, primary
	run := op.res.RunID
	res, err := r.gate.Commit(func(b *session.SessionCommit) error {
		for _, call := range calls {
			if err := b.AddToolDisposition(call, session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}}); err != nil {
				return err
			}
		}
		return b.AddRunEnded(run, session.RunEnded{Reason: reason})
	})
	if rejectedForLimits(res, err) {
		op.endReason = session.RunEndedLimit
		op.primaryErr = cmp.Or(primary, err)
		res, err = r.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(run, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
		})
	}
	return r.afterCloseout(op, res, err)
}

// closeCaptureFailed ends a run whose outcome was not capturable. It tries,
// in order, the evidence with pending usage, the evidence alone, and the
// minimal bulk ending that may use reserved closeout room, falling back only
// when a batch was rejected for limits before any append.
func (r *SessionRuntime) closeCaptureFailed(op *runOp, m modelexec.Result) (bool, error) {
	op.res.Stage, op.endReason, op.primaryErr = RunStageCloseout, session.RunEndedCaptureFailed, modelexec.ErrCaptureFailed
	run, request := op.res.RunID, op.res.RequestID
	purpose := op.input.UsagePurpose
	var (
		res        session.CommitResult
		err        error
		usageID    session.UsageID
		usageAdded bool
	)
	commit := func(ending session.RunEnded, usage *session.UsageReport) {
		usageID, usageAdded = session.UsageID{}, false
		res, err = r.gate.Commit(func(b *session.SessionCommit) error {
			if usage != nil {
				id, usageErr := b.AddUsage(nil, &request, purpose, *usage)
				if usageErr != nil {
					op.res.UsageErr = usageErr
				} else {
					usageID, usageAdded = id, true
				}
			}
			return b.AddRunEnded(run, ending)
		})
	}
	full := session.RunEnded{Reason: session.RunEndedCaptureFailed, Capture: m.CaptureFailure}
	commit(full, op.pendingUsage)
	if usageAdded && rejectedForLimits(res, err) {
		op.res.UsageErr = err
		commit(full, nil)
	}
	if rejectedForLimits(res, err) {
		commit(session.RunEnded{Reason: session.RunEndedCaptureFailed, BulkToolCloseout: true}, nil)
	}
	if usageAdded {
		op.closeoutUsage = usageID
	}
	return r.afterCloseout(op, res, err)
}

// afterCloseout resolves a closeout attempt: uncertainty pauses for RetryRun;
// acceptance records the ending and returns the run's primary error.
func (*SessionRuntime) afterCloseout(op *runOp, res session.CommitResult, err error) (bool, error) {
	op.res.CloseoutCommit = res
	if errors.Is(err, session.ErrAcceptanceUnknown) {
		return true, err
	}
	if res.Accepted {
		op.res.EndReason = op.endReason
		if op.closeoutUsage != (session.UsageID{}) {
			op.res.UsageID = op.closeoutUsage
		}
	}
	op.res.ReloadRequired = res.ReloadRequired
	switch {
	case err != nil:
		return false, err
	case res.ReloadRequired:
		return false, session.ErrReloadRequired
	}
	op.res.Stage = RunStageCompleted
	return false, op.primaryErr
}
