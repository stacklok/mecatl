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

// RunInput describes one single-turn run. StartRun validates it against
// Config.Session.Policy.PayloadLimits and detaches it before returning, so the
// caller may reuse its backing afterward.
type RunInput struct {
	// UserInput optionally authors one user submission for the new run.
	// Authoring RunID and ID fields must be zero.
	UserInput *session.UserInput
	// EffectiveInput optionally authors the run's effective input. When
	// UserInput is non-nil and EffectiveInput is nil, StartRun automatically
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
	// order. The run settles them as not invoked (provisional, #2892).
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

// LaunchID identifies one run launch within one live SessionRuntime, for
// equality and event correlation before a session.RunID is accepted. It is
// nonzero when valid, never persisted, carries no ordering contract, and is
// not reset by Reload; another runtime instance for the same Session
// allocates independently.
type LaunchID uint64

// RunState is the closed in-memory lifecycle of a Run.
type RunState int

const (
	// RunStateRunning means a driver goroutine is executing the run.
	RunStateRunning RunState = iota
	// RunStatePaused means the run stopped on unknown acceptance and awaits
	// Run.Retry.
	RunStatePaused
	// RunStateDone is terminal.
	RunStateDone
)

// String returns a stable lowercase label, or RunState(n) for unknown values.
func (s RunState) String() string {
	switch s {
	case RunStateRunning:
		return "running"
	case RunStatePaused:
		return "paused"
	case RunStateDone:
		return "done"
	}
	return "RunState(" + strconv.Itoa(int(s)) + ")"
}

// RunStatus is a detached point-in-time view of a Run.
type RunStatus struct {
	// State is the run's lifecycle state.
	State RunState
	// LaunchID is the run's launch identity.
	LaunchID LaunchID
	// Result is detached. While running it is the latest settled result (zero
	// before any) updated with the live Stage and, once accepted, RunID and
	// RequestID; while paused or done it is that step's result.
	Result RunResult
	// Err is nil while running, the paused step's error (matching
	// session.ErrAcceptanceUnknown) while paused, and the primary error when
	// done.
	Err error
}

// Run is a handle to one run launched by SessionRuntime.StartRun. It is safe
// for concurrent use and only ever controls its own launch. A nil or zero Run
// returns zero values from accessors and resourcegroup.ErrInvalid from
// error-returning methods.
//
// The run's sticky operation context derives from group ownership, survives
// Retry, and ends on Cancel, Shutdown, or run exit. Fields marked as driver
// state are touched only by the driver; successive driver goroutines are
// ordered through SessionRuntime.mu, which guards the remaining fields.
type Run struct {
	rt       *SessionRuntime
	launchID LaunchID
	ctx      context.Context
	cancel   context.CancelFunc
	input    RunInput
	it       *modelexec.Interaction

	// state, step, and settled are guarded by rt.mu. step is the current or
	// last driver step; settled is the last step that finished, or nil.
	state   RunState
	step    *runStep
	settled *runStep
	// liveStage and acceptedRequestID are guarded by rt.mu and feed Status and
	// events. acceptedRequestID (and its RunID) is set once onCommit observes
	// the accepted ModelRequest, so both are zero before request acceptance.
	liveStage         RunStage
	acceptedRequestID session.ModelRequestID

	// Driver state.
	res          RunResult
	pendingUsage *session.UsageReport
	// endReason, primaryErr, and closeoutUsage (usage added by a
	// capture-failure closeout) survive a paused closeout for Retry.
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

// valid reports whether run came from StartRun.
func (run *Run) valid() bool { return run != nil && run.rt != nil }

// LaunchID returns the run's launch identity, or zero for a nil or zero Run.
func (run *Run) LaunchID() LaunchID {
	if run == nil {
		return 0
	}
	return run.launchID
}

// Status returns a detached snapshot of the run without blocking on its work.
func (run *Run) Status() RunStatus {
	if !run.valid() {
		return RunStatus{}
	}
	r := run.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RunStatus{State: run.state, LaunchID: run.launchID}
	if run.state != RunStateRunning {
		st.Result, st.Err = run.step.res.clone(), run.step.err
		return st
	}
	if run.settled != nil {
		st.Result = run.settled.res.clone()
	}
	st.Result.Stage = run.liveStage
	if run.acceptedRequestID != (session.ModelRequestID{}) {
		st.Result.RunID, st.Result.RequestID = run.acceptedRequestID.RunID(), run.acceptedRequestID
	}
	return st
}

// Wait blocks until the current driver step settles, then returns its
// detached result and error: an error matching session.ErrAcceptanceUnknown
// for a pause (see Retry), or the run's final result and primary error once
// done. A paused or done run returns at once. Any number of callers may wait,
// repeatedly. If ctx ends first it returns a zero result and ctx.Err() without
// affecting the run. A nil or zero receiver or nil ctx returns
// resourcegroup.ErrInvalid.
func (run *Run) Wait(ctx context.Context) (RunResult, error) {
	if !run.valid() || ctx == nil {
		return RunResult{}, resourcegroup.ErrInvalid
	}
	run.rt.mu.Lock()
	st := run.step
	run.rt.mu.Unlock()
	select {
	case <-st.done:
	case <-ctx.Done():
		select {
		case <-st.done: // prefer a settled step over a simultaneous cancel
		default:
			return RunResult{}, ctx.Err()
		}
	}
	return st.res.clone(), st.err
}

// Retry resubmits this paused run's frozen batch once, at the request,
// outcome, or closeout commit, on a new driver goroutine under the run's
// original operation context, and returns without waiting; observe it with
// Wait, Status, or a Subscription. It never re-authors a batch and never
// re-invokes the model once invoked. It returns, in order of precedence,
// resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership context's
// error after lease loss, ErrRunEnded once the run is done, and
// sessiongate.ErrBusy while it is running. A nil or zero receiver returns
// resourcegroup.ErrInvalid.
func (run *Run) Retry() error {
	if !run.valid() {
		return resourcegroup.ErrInvalid
	}
	r := run.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return err
	}
	switch {
	case run.state == RunStateDone || r.run != run:
		return ErrRunEnded
	case run.state == RunStateRunning:
		return sessiongate.ErrBusy
	}
	r.unobservedCommit = nil
	r.startStepLocked(run, true)
	return nil
}

// Cancel explicitly stops this run, distinct from canceling a Wait or
// releasing group ownership: it cancels the run's operation context, which
// refuses further execution admission and signals admitted invocation. The
// driver then records the run as interrupted where its stage allows; a paused
// run does so on Retry. Cancel claims no rollback, rejected acceptance, or
// cessation of external effects, never releases the lease, and never blocks.
// It is idempotent while the run is running or paused. It returns, in order
// of precedence, resourcegroup.ErrGroupShuttingDown after Shutdown, the
// ownership context's error after lease loss, and ErrRunEnded once the run is
// done; it never affects another run. A nil or zero receiver returns
// resourcegroup.ErrInvalid.
func (run *Run) Cancel() error {
	if !run.valid() {
		return resourcegroup.ErrInvalid
	}
	r := run.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return err
	}
	if run.state == RunStateDone || r.run != run {
		return ErrRunEnded
	}
	run.cancel()
	return nil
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

// absorb copies an Interaction result into the run's result.
func (run *Run) absorb(m modelexec.Result) {
	res := &run.res
	res.Stage = runStage(m.Stage)
	res.RunID, res.RequestID, res.Request = m.RunID, m.RequestID, m.Request
	if m.RunID == (session.RunID{}) {
		res.UserInputID = session.UserInputID{}
	}
	res.RequestCommit, res.Invoked = m.RequestCommit, m.Invoked
	res.OutcomeKind, res.OutcomeCommit = m.OutcomeKind, m.OutcomeCommit
	res.RequestedCalls, res.UsageID, res.UsageErr = m.RequestedCalls, m.UsageID, m.UsageErr
	res.CaptureFailure, run.pendingUsage = m.CaptureFailure, m.PendingUsage
}

// StartRun launches one single-turn run and returns its handle without
// waiting for storage or the model. It validates and detaches in
// synchronously; then a runtime-owned driver goroutine commits StartRun, the
// inputs, and the ModelRequest atomically, wins final admission, invokes
// Config.Invoker at most once (streaming its Progress to subscriptions),
// commits its outcome with best-effort usage, and closes the run out. Observe
// it with Run.Wait, Run.Status, or Subscribe; stop it with Run.Cancel.
//
// Outcomes, as reported by Run.Wait:
//   - A request commit failing before append starts no run; an uncertain
//     commit (session.ErrAcceptanceUnknown) at the request, outcome, or
//     closeout commit pauses the run for Run.Retry; a commit leaving the
//     Session reload-required stops with ReloadRequired set (and returns
//     session.ErrReloadRequired on a closeout).
//   - A canceled operation (Run.Cancel or Shutdown) before or during
//     invocation, or during the outcome commit, ends the run with
//     RunEndedInterrupted and the context's error. An Invoker error ends it
//     with RunEndedError and that error; nothing is persisted for its Outcome
//     or streamed Progress.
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
// Provisional: runs execute one model interaction without tool execution or
// steering.
//
// StartRun fails before any work on a nil or zero receiver
// (resourcegroup.ErrInvalid), a nil Config.Invoker (ErrNoInvoker), invalid
// input (codec errors), Shutdown, ownership loss, or an active mode or Reload
// (sessiongate.ErrBusy). An active run in accepted history that this runtime
// does not drive makes the launched run's request commit fail with
// session.ErrTransition.
func (r *SessionRuntime) StartRun(in RunInput) (*Run, error) {
	if !r.valid() {
		return nil, resourcegroup.ErrInvalid
	}
	if r.cfg.Invoker == nil {
		return nil, ErrNoInvoker
	}
	limits := r.cfg.Session.Policy.PayloadLimits
	in, err := in.detach(limits)
	if err != nil {
		return nil, err
	}
	run := &Run{rt: r, input: in}
	it, err := modelexec.New(r.gate, r.cfg.Invoker, modelexec.StepInput{
		Prepare:      run.prepare,
		Parameters:   in.Parameters,
		Limits:       limits,
		UsagePurpose: in.UsagePurpose,
		Observer: modelexec.Observer{
			OnStage:    func(s modelexec.Stage) { r.onRunStage(run, s) },
			OnProgress: func(p modelexec.Progress) { r.onRunProgress(run, p) },
		},
	})
	if err != nil {
		return nil, err
	}
	run.it = it
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.claimLocked(); err != nil {
		return nil, err
	}
	r.nextLaunchID++
	run.launchID = LaunchID(r.nextLaunchID)
	run.ctx, run.cancel = context.WithCancel(r.handle.Context())
	r.mode, r.run = modeRun, run
	r.unobservedCommit = nil
	r.startStepLocked(run, false)
	return run, nil
}

// ActiveRun returns the run this runtime currently owns, driving or paused.
// It returns false when idle, after Shutdown or lease loss, on a nil or zero
// receiver, and for an active run in accepted history that this runtime does
// not drive (#2665).
func (r *SessionRuntime) ActiveRun() (*Run, bool) {
	if !r.valid() {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ownedLocked() != nil || r.mode != modeRun || r.run == nil {
		return nil, false
	}
	return r.run, true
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

// enterRunStage records and publishes run entering stage.
func (r *SessionRuntime) enterRunStage(run *Run, stage RunStage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run.liveStage = stage
	r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{
		LaunchID: run.launchID, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID, Stage: stage,
	}}, pruneNone, session.ModelRequestID{})
}

// onRunProgress is the Interaction's OnProgress, called with a detached,
// validated update while Invoke is active. It folds p into the provisional
// cache and publishes it; it never blocks on subscribers.
func (r *SessionRuntime) onRunProgress(run *Run, p modelexec.Progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run != run || run.acceptedRequestID == (session.ModelRequestID{}) {
		return
	}
	if r.provisional == nil {
		r.provisional = &provisionalBuilder{
			launchID: run.launchID, requestID: run.acceptedRequestID,
			limits: r.cfg.Session.Policy.PayloadLimits,
		}
	}
	r.provisional.apply(p)
	r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{
		LaunchID: run.launchID, RunID: run.acceptedRequestID.RunID(), RequestID: run.acceptedRequestID, Progress: p,
	}}, r.provisional)
}

// discardIfUnpersisted clears the provisional cache and publishes
// EventProvisionalDiscarded when m proves its outcome was not persisted: an
// Invoke error or cancellation, an uncapturable outcome, or an outcome batch
// rejected before any append. Uncertain or reload-required stops are left for
// driveStep to clear silently.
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
	r.publishLocked(Event{Kind: EventProvisionalDiscarded, ProvisionalDiscarded: &ProvisionalDiscardedEvent{
		LaunchID: run.launchID, RunID: prov.requestID.RunID(), RequestID: prov.requestID,
	}}, pruneRequest, prov.requestID)
}

// startStepLocked launches the run's sole driver goroutine for one step.
func (r *SessionRuntime) startStepLocked(run *Run, retry bool) {
	st := &runStep{done: make(chan struct{})}
	run.step, run.state = st, RunStateRunning
	go r.driveStep(run, st, retry)
}

// driveStep runs one driver step and publishes its outcome: an uncertain
// commit leaves the run paused in modeRun (EventRunPaused); anything else ends
// the run, clears any unresolved provisional cache without claiming
// non-persistence, returns to idle, and publishes EventRunEnded.
func (r *SessionRuntime) driveStep(run *Run, st *runStep, retry bool) {
	paused, err := r.drive(run, retry)
	res := run.res.clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	st.res, st.err = res, err
	run.settled, run.liveStage = st, res.Stage
	if paused {
		run.state = RunStatePaused
		if r.provisional != nil && res.Stage == RunStageOutcomeCommit {
			r.flushSheddingLocked(r.provisional)
		}
		r.publishLocked(Event{Kind: EventRunPaused, RunPaused: &RunPausedEvent{
			LaunchID: run.launchID, RunID: run.acceptedRequestID.RunID(), Stage: res.Stage, Result: res, Err: err,
		}}, pruneNone, session.ModelRequestID{})
	} else {
		run.state = RunStateDone
		run.cancel()
		r.mode, r.run, r.provisional = modeIdle, nil, nil
		r.publishLocked(Event{Kind: EventRunEnded, RunEnded: &RunEndedEvent{
			LaunchID: run.launchID, RunID: run.acceptedRequestID.RunID(), Result: res, Err: err,
		}}, pruneAll, session.ModelRequestID{})
	}
	close(st.done)
	r.broadcastLocked()
}

// drive runs one driver step on the driver goroutine. It reports whether the
// run paused on an uncertain commit, and the run's error.
func (r *SessionRuntime) drive(run *Run, retry bool) (paused bool, err error) {
	if retry && run.res.Stage == RunStageCloseout {
		r.enterRunStage(run, RunStageCloseout)
		res, err := r.gate.Retry()
		return r.afterCloseout(run, res, err)
	}
	var m modelexec.Result
	if retry {
		m, err = run.it.Retry(run.ctx)
	} else {
		m, err = run.it.Execute(run.ctx)
	}
	run.absorb(m)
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
	r.discardIfUnpersisted(run, m, err)
	switch m.Stage {
	case modelexec.StageCompleted:
		return r.closeOutcome(run, m)
	case modelexec.StageCaptureFailed:
		return r.closeCaptureFailed(run, m)
	case modelexec.StageAdmission:
		if run.ctx.Err() != nil && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			return r.closeRun(run, session.RunEndedInterrupted, run.ctx.Err(), nil)
		}
	case modelexec.StageInvoke:
		if cause := run.ctx.Err(); cause != nil {
			return r.closeRun(run, session.RunEndedInterrupted, cause, nil)
		}
		return r.closeRun(run, session.RunEndedError, err, nil)
	}
	run.res.ReloadRequired = m.RequestCommit.ReloadRequired || m.OutcomeCommit.ReloadRequired || errors.Is(err, session.ErrReloadRequired)
	return false, err
}

// closeOutcome ends a run whose outcome was accepted.
func (r *SessionRuntime) closeOutcome(run *Run, m modelexec.Result) (bool, error) {
	if cause := run.ctx.Err(); cause != nil {
		return r.closeRun(run, session.RunEndedInterrupted, cause, m.RequestedCalls)
	}
	switch {
	case m.OutcomeKind == modelexec.OutcomeFailure:
		return r.closeRun(run, session.RunEndedError, nil, nil)
	case len(m.RequestedCalls) > 0:
		return r.closeRun(run, session.RunEndedError, ErrToolsNotImplemented, m.RequestedCalls)
	}
	return r.closeRun(run, session.RunEndedCompleted, nil, nil)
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
func (r *SessionRuntime) closeRun(run *Run, reason session.RunEndedReason, primary error, calls []session.RequestedCallID) (bool, error) {
	run.res.Stage, run.endReason, run.primaryErr = RunStageCloseout, reason, primary
	r.enterRunStage(run, RunStageCloseout)
	runID := run.res.RunID
	res, err := r.gate.Commit(func(b *session.SessionCommit) error {
		for _, call := range calls {
			if err := b.AddToolDisposition(call, session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}}); err != nil {
				return err
			}
		}
		return b.AddRunEnded(runID, session.RunEnded{Reason: reason})
	})
	if rejectedForLimits(res, err) {
		run.endReason = session.RunEndedLimit
		run.primaryErr = cmp.Or(primary, err)
		res, err = r.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddRunEnded(runID, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
		})
	}
	return r.afterCloseout(run, res, err)
}

// closeCaptureFailed ends a run whose outcome was not capturable. It tries,
// in order, the evidence with pending usage, the evidence alone, and the
// minimal bulk ending that may use reserved closeout room, falling back only
// when a batch was rejected for limits before any append.
func (r *SessionRuntime) closeCaptureFailed(run *Run, m modelexec.Result) (bool, error) {
	run.res.Stage, run.endReason, run.primaryErr = RunStageCloseout, session.RunEndedCaptureFailed, modelexec.ErrCaptureFailed
	r.enterRunStage(run, RunStageCloseout)
	runID, request := run.res.RunID, run.res.RequestID
	purpose := run.input.UsagePurpose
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

// afterCloseout resolves a closeout attempt: uncertainty pauses for Retry;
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
