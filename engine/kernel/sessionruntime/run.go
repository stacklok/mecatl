package sessionruntime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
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
	// RunStageTools covers tool call preparation, invocation, and disposition
	// commits via toolexec.Batch; individual calls are observed through their
	// committed records. Stopping here means a tool commit paused, failed, or
	// required reload, or ownership ended.
	RunStageTools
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
	case RunStageTools:
		return "tools"
	case RunStageCaptureFailed:
		return "capture-failed"
	case RunStageCloseout:
		return "closeout"
	case RunStageCompleted:
		return "completed"
	}
	return "RunStage(" + strconv.Itoa(int(s)) + ")"
}

// RunInput describes one run of one or more model turns. StartRun validates
// it against Config.Session.Policy.PayloadLimits and detaches it before
// returning, so the caller may reuse its backing afterward.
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
	// MaxTurns optionally bounds the run's accepted model turns. Zero is
	// unbounded; a negative value is invalid. When the response to turn
	// MaxTurns asks for tools and is a normal response, the run ends with
	// session.RunEndedLimit and a bulk tool closeout, without preparing or
	// invoking those tools. A non-normal response's own ending takes precedence.
	MaxTurns int
}

// RunResult reports a run's progress. Every call returns a detached copy.
//
// RunID and UserInputID come from the first turn's request commit and stay
// fixed once its ModelRequest is accepted. RequestID, Request, RequestCommit,
// Invoked, OutcomeKind, OutcomeCommit, ResponseTerminal, FailureClass,
// FailureMetadata, RequestedCalls, UsageID, UsageErr, and CaptureFailure
// describe the latest model turn. A turn's identities and Request are
// provisional until its RequestCommit reports acceptance; they are zero when
// its request commit failed before preparation, as are RunID and UserInputID
// when that was the first turn. Commit results are factual storage evidence as
// defined by session.CommitResult, never acceptance by themselves.
type RunResult struct {
	// Stage is where the run stopped, paused, or completed.
	Stage RunStage
	// RunID is the run started by the first request commit.
	RunID session.RunID
	// UserInputID is the authored user submission, or zero without one.
	UserInputID session.UserInputID
	// Turns counts the run's accepted model turns (accepted model requests).
	Turns int
	// ToolCalls counts the run's tool calls whose disposition commit was
	// accepted by tool execution, excluding calls settled by a closeout.
	ToolCalls int
	// ToolCommit is the latest tool invocation or disposition commit
	// attempt's result, or zero before any.
	ToolCommit session.CommitResult
	// RequestID is the latest ModelRequest commitment's identity.
	RequestID session.ModelRequestID
	// Request is the latest immutable logical request handed to the Invoker.
	Request modelrequest.Request
	// RequestCommit is the latest turn's latest request-commit attempt result.
	RequestCommit session.CommitResult
	// Invoked reports that the latest turn called the Invoker; a turn never
	// calls it again once invoked.
	Invoked bool
	// OutcomeKind is the latest invoked Outcome's branch, or
	// modelexec.OutcomeNone.
	OutcomeKind modelexec.OutcomeKind
	// OutcomeCommit is the latest turn's latest outcome-commit attempt result.
	OutcomeCommit session.CommitResult
	// ResponseTerminal is the latest accepted response's terminal class, or
	// empty before a response is accepted (including after a later turn starts,
	// or when its outcome was a failure). Any class other than
	// session.ResponseTerminalNormal ends the run without invoking tools.
	ResponseTerminal session.ResponseTerminalClass
	// FailureClass is the latest accepted invocation failure's class, or empty
	// before a failure outcome is accepted (including after a later turn starts,
	// or when its outcome was a response).
	FailureClass session.InvocationFailureClass
	// FailureMetadata is a detached copy of the Invoker's transient
	// modelexec.FailureMetadata for the latest accepted invocation failure, or
	// nil when absent or before a failure outcome is accepted.
	//
	// Behind a resilience decorator, it is the final attempt's causal metadata,
	// passed through unchanged.
	//
	// Provisional: revisit whether RunResult keeps FailureMetadata alongside
	// FailureClass once host retry UX (#2668) wires a concrete consumer.
	FailureMetadata *modelexec.FailureMetadata
	// RequestedCalls are the latest accepted response's call identities in
	// response order.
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

// RunState is the closed in-memory lifecycle of a Run.
type RunState int

const (
	// RunStateRunning means a driver goroutine is executing the run.
	RunStateRunning RunState = iota
	// RunStatePaused means the run stopped on unknown acceptance and awaits
	// Run.RetryCommit.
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
	// Result is detached. While running it is the latest settled result (zero
	// before any) updated with the live Stage and, once the run is accepted,
	// its RunID and the current turn's accepted RequestID (zero until that
	// turn's request is accepted); while paused or done it is that step's
	// result.
	Result RunResult
	// Err is nil while running, the paused step's error (matching
	// session.ErrAcceptanceUnknown) while paused, and the primary error when
	// done.
	Err error
	// CommitStatus is a detached copy of the active automatic storage-commit
	// retry status while State is RunStateRunning and this run is retrying an
	// uncertain commit, or nil otherwise.
	CommitStatus *CommitStatus
}

// Run is a handle to one run launched by SessionRuntime.StartRun. Pointer
// identity correlates a launch across events and ProvisionalInvocation, including
// before a session.RunID is accepted. It is safe for concurrent use and only
// ever controls its own launch. A nil or zero Run returns zero values from
// accessors and resourcegroup.ErrInvalid from error-returning methods.
//
// The run's sticky operation context derives from group ownership, survives
// RetryCommit, and ends on Cancel, Shutdown, or run exit.
type Run struct {
	rt  *SessionRuntime
	ctx context.Context
	// cancel ends ctx with errRunCancelled (Cancel), errRunShutdown
	// (Shutdown), or nil (run exit); the first signal's cause is retained.
	cancel context.CancelCauseFunc
	input  RunInput

	// state, step, and settled are guarded by rt.mu. step is the current or
	// last driver step; settled is the last step that finished, or nil.
	state   RunState
	step    *runStep
	settled *runStep
	// liveStage, acceptedRunID, and acceptedRequestID are guarded by rt.mu and
	// feed Status and events. onCommit sets both identities when it observes
	// an accepted ModelRequest. acceptedRunID then stays fixed for the run;
	// the driver zeroes acceptedRequestID before each later turn's request
	// commit, so it names only the current turn's accepted request.
	liveStage         RunStage
	acceptedRunID     session.RunID
	acceptedRequestID session.ModelRequestID
	// abandonedModel and abandonedCalls are guarded by rt.mu and record work
	// abandoned on AbandonSettlementTimeout only, so a Shutdown drain never
	// surfaces as ErrSettlementTimeout.
	abandonedModel bool
	abandonedCalls map[session.RequestedCallID]struct{}

	// Driver state (touched only by the active driver goroutine; successive
	// driver goroutines are ordered through rt.mu). RetryCommit routes from
	// closingOut, toolBatch, and it, in that order, never from res.Stage.
	res          RunResult
	pendingUsage *session.UsageReport
	// it is the current model turn's interaction, or nil when the next turn has
	// not yet been prepared (before Turn 1 and after finishToolBatch).
	it *modelexec.Interaction
	// turnRequestCounted reports that the current turn's accepted request was
	// counted in res.Turns, so retried later commits never recount it.
	turnRequestCounted bool
	// pendingCalls holds the current response's unsettled calls in response
	// order between afterOutcome and toolBatch creation.
	pendingCalls []session.RequestedCallID
	// toolBatch is the executing or paused response tool batch, or nil.
	toolBatch *toolexec.Batch
	// batchSettled is the cumulative settled count already absorbed from
	// toolBatch into res.ToolCalls across pauses.
	batchSettled int
	// closingOut reports that the run entered its closeout, so a paused
	// closeout resubmits the gate's frozen batch.
	closingOut bool
	// endReason, primaryErr, and closeoutUsage (usage added by a
	// capture-failure closeout) survive a paused closeout for RetryCommit.
	endReason     session.RunEndedReason
	primaryErr    error
	closeoutUsage session.UsageID
	// gate is this run's sessiongate.Access (retryingGate when
	// Config.CommitRetry is enabled, or raw r.gate otherwise).
	gate sessiongate.Access
}

// Status returns a detached snapshot of the run without blocking on its work.
func (run *Run) Status() RunStatus {
	if !run.valid() {
		return RunStatus{}
	}
	r := run.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RunStatus{State: run.state}
	if run.state != RunStateRunning {
		st.Result, st.Err = run.step.res.clone(), run.step.err
		return st
	}
	if run.settled != nil {
		st.Result = run.settled.res.clone()
	}
	st.Result.Stage = run.liveStage
	if run.acceptedRunID != (session.RunID{}) {
		st.Result.RunID, st.Result.RequestID = run.acceptedRunID, run.acceptedRequestID
	}
	if r.commitStatus != nil && r.commitStatus.Source == CommitSourceRun && r.commitStatus.Run == run {
		cs := r.commitStatus.Status.Clone()
		st.CommitStatus = &cs
	}
	return st
}

// Wait blocks until the current driver step settles, then returns its
// detached result and error: an error matching session.ErrAcceptanceUnknown
// for a pause (see RetryCommit), or the run's final result and primary error
// once done (context.Canceled after Cancel, or an error also matching
// resourcegroup.ErrGroupShuttingDown after Shutdown; see StartRun). A paused
// or done run returns at once. Any number of callers may wait, repeatedly. If
// ctx ends first it returns a zero result and ctx.Err() without affecting the
// run. A nil or zero receiver or nil ctx returns resourcegroup.ErrInvalid.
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

// RetryCommit resubmits this paused run's frozen batch strictly once (never
// automatically retrying that proposal even when Config.CommitRetry is enabled)
// under the run's original operation context and returns without waiting. Once
// that proposal resolves, the run continues where it paused and subsequent
// commits resume Config.CommitRetry. Observe progress with Wait, Status, or a
// Subscription. It never re-authors a batch, re-prepares a tool call, or
// re-invokes the model or an already-invoked tool.
//
// Returns resourcegroup.ErrInvalid (nil/zero receiver),
// resourcegroup.ErrGroupShuttingDown (after Shutdown), the ownership context's
// error (after lease loss), ErrRunEnded (when done), or sessiongate.ErrBusy
// (while running).
func (run *Run) RetryCommit() error {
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

// Cancel stops this run on the user's behalf without blocking or releasing the
// lease. It cancels the run's operation context (cause matching
// context.Canceled and toolexec.ErrCancelled, never
// resourcegroup.ErrGroupShuttingDown), refusing further admission, signaling
// active invocation and tool workers immediately, and waking any active
// commit-retry backoff early once while leaving in-flight storage appends
// bounded by group ownership and CommitTimeout.
//
// Once any frozen non-closeout commit resolves, the run closes out with
// session.RunEndedCancelled (never re-authoring an already-frozen closeout) and
// Wait returns context.Canceled; a paused run does so on RetryCommit. Whichever
// of Cancel and Shutdown signals first decides the ending. Cancel claims no
// rollback or cessation of external effects and is idempotent while running or
// paused.
//
// Returns resourcegroup.ErrInvalid (nil/zero receiver),
// resourcegroup.ErrGroupShuttingDown (after Shutdown), the ownership context's
// error (after lease loss), or ErrRunEnded (when done).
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
	run.cancel(errRunCancelled)
	return nil
}

// StartRun launches one multi-turn run (model → tool → model) and returns its
// handle without waiting for storage, model, or tool work. It validates and
// detaches in synchronously, so the caller may reuse its backing afterward.
// Observe the run with Run.Wait, Run.Status, or Subscribe; stop it with
// Run.Cancel.
//
// Each turn optionally prepares records via Config.PrepareTurn, commits its
// ModelRequest, invokes Config.Invoker at most once (streaming Progress to
// subscriptions), and commits the outcome with best-effort usage. Normal
// responses requesting tools execute them with Config.ToolExecutor via
// toolexec.Batch (or settle them unavailable when nil) before the next turn.
// The run closes out on a normal response with no tools, a non-normal terminal
// response, an InvocationFailure, hitting in.MaxTurns, cancellation, Shutdown,
// or an unrecoverable error.
//
// Uncertain commits (session.ErrAcceptanceUnknown) retry automatically when
// Config.CommitRetry is enabled and otherwise pause for Run.RetryCommit; a
// commit leaving the session reload-required stops with ReloadRequired set.
// Once a run is accepted, Run.Cancel ends it with session.RunEndedCancelled
// (context.Canceled) and Shutdown ends it with session.RunEndedInterrupted
// (matching resourcegroup.ErrGroupShuttingDown); whichever signals first
// decides (see Config.PrepareTurn for cancellation before Turn 1's
// RequestCommit). If a canceled model or tool call is abandoned after
// Config.SettlementTimeout, the run's final error also matches
// ErrSettlementTimeout. After ownership loss no further writes occur and the
// run remains active in history. Limit-rejected closeouts fall back to a
// minimal bulk session.RunEndedLimit closeout; uncapturable outcomes end with
// session.RunEndedCaptureFailed.
//
// Synchronous refusals return resourcegroup.ErrInvalid (nil/zero receiver or
// negative MaxTurns), ErrNoInvoker (nil Config.Invoker), codec validation
// errors, resourcegroup.ErrGroupShuttingDown (or the ownership error), or
// sessiongate.ErrBusy. A foreign active run in accepted history fails the
// launched run's first request commit with session.ErrTransition.
//
// Provisional: no steering or queuing is supported.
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
	run.ctx, run.cancel = context.WithCancelCause(r.handle.Context())
	started := false
	defer func() {
		if !started {
			run.cancel(nil)
		}
	}()
	run.gate = r.runGate(run)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.claimLocked(); err != nil {
		return nil, err
	}
	started = true
	r.mode, r.run = modeRun, run
	r.unobservedCommit = nil
	r.startStepLocked(run, false)
	return run, nil
}

// ActiveRun returns the run this runtime currently owns, driving or paused.
// It returns false when idle, after Shutdown or lease loss, on a nil or zero
// receiver, and for a foreign active run already present in accepted history
// that this runtime does not drive (close it out with CloseInterruptedRun).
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

// --- Package-internal caller surface ---

// clone detaches RunResult's mutable fields.
func (r RunResult) clone() RunResult {
	r.RequestedCalls = append([]session.RequestedCallID(nil), r.RequestedCalls...)
	if r.FailureMetadata != nil {
		c := r.FailureMetadata.Clone()
		r.FailureMetadata = &c
	}
	if r.CaptureFailure != nil {
		c := r.CaptureFailure.Clone()
		r.CaptureFailure = &c
	}
	return r
}

// Run cancellation causes. errRunCancelled joins context.Canceled and
// toolexec.ErrCancelled so Invokers and Executors see user cancellation and
// toolexec opts into *Cancelled dispositions, while errors.Is(cause,
// errRunCancelled) distinguishes Cancel from lease loss. errRunShutdown wraps
// resourcegroup.ErrGroupShuttingDown (matching sessiongate's shutdown cause
// while run.ctx.Err() remains context.Canceled); without toolexec.ErrCancelled,
// toolexec fails closed to interrupted dispositions.
var (
	errRunCancelled = errors.Join(context.Canceled, toolexec.ErrCancelled)
	errRunShutdown  = fmt.Errorf("session runtime shutting down: %w", resourcegroup.ErrGroupShuttingDown)
)

// acceptedRun returns the run's accepted RunID, or zero before acceptance.
func (run *Run) acceptedRun() session.RunID {
	run.rt.mu.Lock()
	defer run.rt.mu.Unlock()
	return run.acceptedRunID
}

// enterRunStage records and publishes run entering stage.
func (r *SessionRuntime) enterRunStage(run *Run, stage RunStage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run.liveStage = stage
	r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{
		Run: run, RunID: run.acceptedRunID, RequestID: run.acceptedRequestID, Stage: stage,
	}}, pruneNone, session.ModelRequestID{})
}

// --- File-private state and helpers ---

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

// detach validates in's authoring fields and sizes before cloning it, so
// oversized input fails without unbounded allocation. Checked copies carry
// placeholder ordinals because persisted validation requires them.
func (in RunInput) detach(limits codec.Limits) (RunInput, error) {
	if in.MaxTurns < 0 {
		return RunInput{}, resourcegroup.ErrInvalid
	}
	out := RunInput{UsagePurpose: cmp.Or(in.UsagePurpose, session.UsagePurposeMain), MaxTurns: in.MaxTurns}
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

// runStep is one driver goroutine's execution. res and err are written before
// done closes and are read-only afterward.
type runStep struct {
	done chan struct{}
	res  RunResult
	err  error
}

// valid reports whether run came from StartRun.
func (run *Run) valid() bool { return run != nil && run.rt != nil }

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

// startStepLocked launches the run's sole driver goroutine for one step.
func (r *SessionRuntime) startStepLocked(run *Run, retry bool) {
	st := &runStep{done: make(chan struct{})}
	run.step, run.state = st, RunStateRunning
	go r.driveStep(run, st, retry)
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
// returned authoring closure into modelexec.StepInput.Prepare.
func (r *SessionRuntime) prepareNextTurn(run *Run, turn int) (cont, paused bool, err error) {
	var basePrepare func(*session.SessionCommit) error
	if turn == 1 {
		basePrepare = run.prepare
	}
	var authorFn func(*Authoring) error
	if r.cfg.PrepareTurn != nil {
		authorFn, cont, paused, err = r.runTurnPreparer(run, turn)
		if !cont {
			return false, paused, err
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
	return true, false, nil
}

// runTurnPreparer runs Config.PrepareTurn with run.ctx outside gate.Commit and
// classifies ownership loss, reload, cancellation, or error outcomes.
func (r *SessionRuntime) runTurnPreparer(run *Run, turn int) (func(*Authoring) error, bool, bool, error) {
	if lost := r.handle.Context().Err(); lost != nil {
		return nil, false, false, lost
	}
	if r.gate.ReloadRequired() {
		run.res.ReloadRequired = true
		return nil, false, false, session.ErrReloadRequired
	}
	snap, err := r.gate.Snapshot()
	if err != nil {
		return nil, false, false, err
	}
	if run.ctx.Err() != nil {
		cont, paused, err := r.cancelTurnPrepare(run)
		return nil, cont, paused, err
	}

	in := TurnPrepareInput{
		Snapshot: snap,
		RunID:    run.acceptedRun(),
		Turn:     turn,
		Limits:   r.cfg.Session.Policy.PayloadLimits,
	}
	authorFn, err := r.cfg.PrepareTurn(run.ctx, in)
	if lost := r.handle.Context().Err(); lost != nil {
		return nil, false, false, cmp.Or(err, lost)
	}
	if run.ctx.Err() != nil {
		cont, paused, err := r.cancelTurnPrepare(run)
		return nil, cont, paused, err
	}
	if err != nil {
		cont, paused, err := r.failTurnPrepare(run, err)
		return nil, cont, paused, err
	}
	return authorFn, true, false, nil
}

// cancelTurnPrepare handles a canceled run.ctx before or during PrepareTurn.
func (r *SessionRuntime) cancelTurnPrepare(run *Run) (cont, paused bool, err error) {
	if run.acceptedRun() != (session.RunID{}) {
		if r.gate.ShuttingDown() {
			return false, false, resourcegroup.ErrGroupShuttingDown
		}
		return halt(r.closeRunCancelled(run, nil, nil))
	}
	_, primary := runCancelOutcome(run)
	return false, false, primary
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
func (r *SessionRuntime) failTurnPrepare(run *Run, err error) (cont, paused bool, closeErr error) {
	if run.acceptedRun() == (session.RunID{}) {
		return false, false, err
	}
	if errors.Is(err, resourcegroup.ErrGroupShuttingDown) && r.gate.ShuttingDown() {
		return false, false, err
	}
	return halt(r.closeRun(run, endReasonForErr(err), err, nil, nil))
}

// driveModel prepares (when it == nil), runs, or resumes the current model
// turn, returning cont=true only when requested tool calls remain in
// pendingCalls.
func (r *SessionRuntime) driveModel(run *Run, retry bool) (cont, paused bool, err error) {
	if !retry && run.it == nil {
		if cont, paused, err := r.prepareNextTurn(run, run.res.Turns+1); !cont {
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
