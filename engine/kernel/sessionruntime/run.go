package sessionruntime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/codec"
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

// runStep is one driver goroutine's execution. res and err are written before
// done closes and are read-only afterward.
type runStep struct {
	done chan struct{}
	res  RunResult
	err  error
}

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

// valid reports whether run came from StartRun.
func (run *Run) valid() bool { return run != nil && run.rt != nil }
