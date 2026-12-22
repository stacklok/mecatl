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
	// RunStageTools covers the preparation, invocation, and disposition commits
	// of the tool calls an accepted model response requested (scheduled in
	// read-parallel / mutate-serial waves by toolexec.Batch). It is coarse:
	// individual calls are observed through their committed ToolInvocation and
	// ToolDisposition records. Stopping here means a tool commit paused, failed,
	// or required reload, or ownership ended.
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
	// MaxModelSteps optionally bounds the run's accepted model requests. Zero
	// is unbounded; a negative value is invalid. When the response to request
	// MaxModelSteps asks for tools and is a normal response, the run ends with
	// session.RunEndedLimit and a bulk tool closeout, without preparing or
	// invoking those tools. A non-normal response's own ending takes precedence.
	MaxModelSteps int
}

// detach validates in's authoring fields and sizes before cloning it, so
// oversized input fails without unbounded allocation. Checked copies carry
// placeholder ordinals because persisted validation requires them.
func (in RunInput) detach(limits codec.Limits) (RunInput, error) {
	if in.MaxModelSteps < 0 {
		return RunInput{}, resourcegroup.ErrInvalid
	}
	out := RunInput{UsagePurpose: cmp.Or(in.UsagePurpose, session.UsagePurposeMain), MaxModelSteps: in.MaxModelSteps}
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
	// ModelSteps counts the run's accepted model requests.
	ModelSteps int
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
// RetryCommit, and ends on Cancel, Shutdown, or run exit. Fields marked as driver
// state are touched only by the driver; successive driver goroutines are
// ordered through SessionRuntime.mu, which guards the remaining fields.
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

	// Driver state. RetryCommit routes from closingOut, toolBatch, and it, in
	// that order, never from res.Stage.
	res          RunResult
	pendingUsage *session.UsageReport
	// it is the current model turn's interaction.
	it *modelexec.Interaction
	// turnRequestCounted reports that the current turn's accepted request was
	// counted in res.ModelSteps, so retried later commits never recount it.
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

// runStep is one driver goroutine's execution. res and err are written before
// done closes and are read-only afterward.
type runStep struct {
	done chan struct{}
	res  RunResult
	err  error
}

// valid reports whether run came from StartRun.
func (run *Run) valid() bool { return run != nil && run.rt != nil }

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

// acceptedRun returns the run's accepted RunID, or zero before acceptance.
func (run *Run) acceptedRun() session.RunID {
	run.rt.mu.Lock()
	defer run.rt.mu.Unlock()
	return run.acceptedRunID
}

// Wait blocks until the current driver step settles, then returns its
// detached result and error: an error matching session.ErrAcceptanceUnknown
// for a pause (see RetryCommit), or the run's final result and primary error once
// done (context.Canceled after Cancel, or an error also matching
// resourcegroup.ErrGroupShuttingDown after Shutdown; see StartRun). A paused or
// done run returns at once. Any number of callers may wait, repeatedly. If ctx
// ends first it returns a zero result and ctx.Err() without affecting the run.
// A nil or zero receiver or nil ctx returns resourcegroup.ErrInvalid.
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
// automatically retrying that paused proposal even when Config.CommitRetry is
// enabled), at a turn's request or outcome commit, a tool call's invocation or
// disposition commit, or the closeout commit, on a new driver goroutine under
// the run's original operation context, and returns without waiting; once that
// proposal resolves, the run continues where it paused and subsequent commits
// resume Config.CommitRetry through any remaining tool calls, model turns, and
// closeout. Observe it with Wait, Status, or a Subscription. It never
// re-authors a batch, never re-prepares a tool call, and never re-invokes the
// model or a tool once invoked. It returns, in order of precedence,
// resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership context's
// error after lease loss, ErrRunEnded once the run is done, and
// sessiongate.ErrBusy while it is running. A nil or zero receiver returns
// resourcegroup.ErrInvalid.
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

// Cancel explicitly stops this run on the user's behalf, distinct from
// canceling a Wait, Shutdown, or releasing group ownership: it cancels the
// run's operation context without waiting on in-flight storage appends, which
// refuses further execution admission, signals admitted invocation and
// concurrent tool workers immediately (their context.Cause matches
// context.Canceled and toolexec.ErrCancelled, never
// resourcegroup.ErrGroupShuttingDown), and wakes any active automatic
// commit-retry backoff early once while leaving any in-flight storage append
// bounded by group ownership, CommitTimeout, and expired Shutdown drain. Once
// a frozen non-closeout commit resolves, the driver records the run as
// session.RunEndedCancelled where its stage allows (never re-authoring an
// already-frozen closeout batch), and Wait returns context.Canceled; a paused
// run does so on RetryCommit. The first of Cancel and Shutdown to signal the
// run decides its ending, so a later Shutdown never turns a cancelled run
// into an interrupted one. Cancel claims no rollback, rejected acceptance, or
// cessation of external effects, never releases the lease, and never blocks.
// It is idempotent while the run is running or paused. It returns, in order of
// precedence, resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership
// context's error after lease loss, and ErrRunEnded once the run is done; it
// never affects another run. A nil or zero receiver returns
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
	run.cancel(errRunCancelled)
	return nil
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
		res.ModelSteps++
		run.turnRequestCounted = true
	}
	res.RequestCommit, res.Invoked = m.RequestCommit, m.Invoked
	res.OutcomeKind, res.OutcomeCommit = m.OutcomeKind, m.OutcomeCommit
	res.ResponseTerminal = m.ResponseTerminal
	res.FailureClass, res.FailureMetadata = m.FailureClass, m.FailureMetadata
	res.RequestedCalls, res.UsageID, res.UsageErr = m.RequestedCalls, m.UsageID, m.UsageErr
	res.CaptureFailure, run.pendingUsage = m.CaptureFailure, m.PendingUsage
}

// StartRun launches one run and returns its handle without waiting for
// storage, the model, or tools. It validates and detaches in synchronously;
// then a runtime-owned driver goroutine runs model turns in sequence. The
// first turn commits StartRun, the inputs, and the ModelRequest atomically;
// each turn wins final admission, invokes Config.Invoker at most once
// (streaming its Progress to subscriptions), and commits its outcome with
// best-effort usage. When an accepted response requests tool calls, the
// driver enters RunStageTools and executes them through Config.ToolExecutor
// via toolexec.Batch (overlapping adjacent ConcurrencyParallelRead calls and
// committing ready dispositions independently while enforcing serial barriers
// and durable immediate-barrier Prerequisites), then commits the next turn's
// ModelRequest once every requested call has settled. The run
// is closed out when a response requests no tools or the run stops. Observe it
// with Run.Wait, Run.Status, or Subscribe; stop it with Run.Cancel.
//
// Outcomes, as reported by Run.Wait:
//   - A first request commit failing before append starts no run; a later
//     turn's request commit failing before append ends the run with
//     RunEndedError, or RunEndedLimit for a limit error, and that error. An
//     uncertain commit (session.ErrAcceptanceUnknown) at any request,
//     outcome, tool invocation, tool disposition, or closeout commit is
//     automatically retried when Config.CommitRetry is enabled (without
//     re-authoring or re-invoking), or pauses the run for Run.RetryCommit when
//     automatic retry is disabled, exhausted, or stopped by a non-transient
//     error, ownership loss, or expired Shutdown drain; a commit leaving the
//     Session reload-required stops with ReloadRequired set (and returns
//     session.ErrReloadRequired on a closeout).
//   - A canceled operation before or during a model invocation, during an
//     outcome commit, during tool execution, or before the next turn's
//     request ends the run, settling unsettled calls as not invoked, or as
//     indeterminate when already invoked. After Run.Cancel the ending is
//     RunEndedCancelled with ToolNotInvokedCancelled and
//     ToolIndeterminateCancelled, and the error is context.Canceled (never
//     matching resourcegroup.ErrGroupShuttingDown). After Shutdown it is
//     RunEndedInterrupted with ToolNotInvokedInterrupted and
//     ToolIndeterminateExecutorLost, and the error matches both
//     context.Canceled and resourcegroup.ErrGroupShuttingDown. Whichever of
//     the two signals the run first decides. Such a Shutdown closeout has
//     EndReason set and Stage RunStageCompleted, whereas a commit refused
//     because the gate already shut down writes no closeout and leaves
//     EndReason empty. An Invoker error ends the run with RunEndedError and
//     that error; nothing is persisted for its Outcome or streamed Progress.
//   - A response without tool calls and a normal terminal class ends with
//     RunEndedCompleted and a nil error; a normalized InvocationFailure with
//     RunEndedError and a nil error.
//   - A response with any non-normal terminal class never executes its tool
//     calls: limit ends with RunEndedLimit, refusal with RunEndedRefusal,
//     provider-reported cancelled with RunEndedInterrupted, and error, other,
//     or an unexpected class with RunEndedError, all with a nil error.
//     Requested calls are settled by a bulk tool closeout. Local Run.Cancel or
//     Shutdown takes precedence with its own ending as above.
//     If an ordinary closeout is rejected for limits before append, it falls
//     back to the minimal bulk RunEndedLimit ending (returning the limit error
//     when no earlier run error applies).
//   - Tool dispositions returned by the Executor and preparation-limit
//     settlements (ToolNotInvokedPreparationFailed) continue the run. A tool
//     call returning an error after its disposition was accepted (for example
//     a Prepare or Execute error, or cancellation during admission), or a
//     terminal tool commit error, ends the run with RunEndedError and that
//     error, settling remaining calls as ToolNotInvokedOther and an invoked
//     unsettled call as ToolIndeterminateOther; a canceled operation ends it
//     as described above instead.
//     A tool capture failure ends it with RunEndedCaptureFailed, a bulk tool
//     closeout, and toolexec.ErrCaptureFailed.
//   - When a normal response requesting tools is the run's MaxModelSteps-th
//     accepted request, the run ends with RunEndedLimit, a bulk tool
//     closeout, and a nil error, without preparing those tools.
//   - An uncapturable outcome ends with RunEndedCaptureFailed and
//     modelexec.ErrCaptureFailed, retaining bounded evidence and usage where
//     limits allow and otherwise the minimal bulk closeout.
//   - After group ownership is lost nothing more is written: the run stops
//     with the error that observed the loss, leaving it active in history.
//
// Provisional: no steering is selected.
//
// StartRun fails before any work on a nil or zero receiver
// (resourcegroup.ErrInvalid), a nil Config.Invoker (ErrNoInvoker), invalid
// input (codec errors, or resourcegroup.ErrInvalid for a negative
// MaxModelSteps), Shutdown, ownership loss, or an active mode or Reload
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
	run.ctx, run.cancel = context.WithCancelCause(r.handle.Context())
	started := false
	defer func() {
		if !started {
			run.cancel(nil)
		}
	}()
	run.gate = r.runGate(run)
	it, err := r.newInteraction(run, run.prepare)
	if err != nil {
		return nil, err
	}
	run.it = it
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

// newInteraction builds one model turn of run. prepare authors the run start
// on the first turn and is nil on later turns.
func (r *SessionRuntime) newInteraction(run *Run, prepare func(*session.SessionCommit) error) (*modelexec.Interaction, error) {
	return modelexec.New(run.gate, r.cfg.Invoker, modelexec.StepInput{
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

// toolExecutor returns Config.ToolExecutor, or unavailableToolExecutor when
// none is configured.
func (r *SessionRuntime) toolExecutor() toolexec.Executor {
	if r.cfg.ToolExecutor != nil {
		return r.cfg.ToolExecutor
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
		Run: run, RunID: run.acceptedRunID, RequestID: run.acceptedRequestID, Stage: stage,
	}}, pruneNone, session.ModelRequestID{})
}

// onRunProgress is the Interaction's OnProgress, called with a detached,
// validated update while Invoke is active. It folds p into the provisional
// cache and publishes EventModelProgress and/or EventProvisionalTruncated;
// content/call deltas after truncation are suppressed (while still publishing
// InvocationStatusCleared if an active trouble status was present), and
// UsageSnapshot and Status updates continue. It never blocks on subscribers.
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
// EventProvisionalDiscarded when m proves its outcome was not persisted: an
// Invoke error or cancellation, an uncapturable outcome, or an outcome batch
// rejected before any append. Uncertain or reload-required stops are left for
// driveStep to clear silently. If the cache is already empty (for example after
// a trouble status was explicitly cleared with no items or usage), the cache is
// dropped without emitting a spurious EventProvisionalDiscarded.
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

// driveStep runs one driver step and publishes its outcome: an uncertain
// commit leaves the run paused in modeRun (EventRunPaused); anything else ends
// the run, clears any unresolved provisional cache without claiming
// non-persistence, releases driver-only payloads, returns to idle, and
// publishes EventRunEnded.
func (r *SessionRuntime) driveStep(run *Run, st *runStep, retry bool) {
	paused, err := r.drive(run, retry)
	res := run.res.clone()
	r.mu.Lock()
	defer r.mu.Unlock()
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

// drive runs one driver step on the driver goroutine: model turns alternating
// with their responses' tool calls until the run stops or pauses. It reports
// whether the run paused on an uncertain commit, and the run's error. A retry
// resumes the paused commit named by driver state, never by res.Stage.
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

// driveModel executes the current model turn, or resumes its paused commit.
// It continues (cont) only when the accepted response requests tool calls
// the run may execute, leaving them in pendingCalls; otherwise the run
// stopped or paused with the reported result.
func (r *SessionRuntime) driveModel(run *Run, retry bool) (cont, paused bool, err error) {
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
			reason := session.RunEndedError
			if errors.Is(err, codec.ErrLimitExceeded) {
				reason = session.RunEndedLimit
			}
			return halt(r.closeRun(run, reason, err, nil, nil))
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
	case run.input.MaxModelSteps > 0 && run.res.ModelSteps >= run.input.MaxModelSteps:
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

// driveTools executes the current response's requested tool calls through
// toolexec.Batch, resuming a paused toolBatch first, and then prepares the
// next model turn. It continues (cont) only once every call settled and the
// next turn's Interaction is in run.it; otherwise the run stopped or paused
// with the reported result.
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
		batch, newErr := toolexec.NewBatch(run.gate, r.toolExecutor(), toolexec.BatchInput{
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
	switch {
	case r.handle.Context().Err() != nil:
		// Never write a synthetic ending under lost ownership.
		run.dropBatch()
		return false, false, cmp.Or(err, r.handle.Context().Err())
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
		it, err := r.newInteraction(run, nil)
		if err != nil {
			return halt(r.closeRun(run, session.RunEndedError, err, nil, nil))
		}
		run.it = it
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
	return halt(r.closeRun(run, session.RunEndedError, err, bRes.UnsettledInvoked, bRes.UnsettledUninvoked))
}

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

// closeRunCancelled closes out a run whose operation context was canceled,
// with the reason and primary error runCancelOutcome selects. Callers must
// first rule out lost ownership.
func (r *SessionRuntime) closeRunCancelled(run *Run, invoked, uninvoked []session.RequestedCallID) (bool, error) {
	reason, primary := runCancelOutcome(run)
	return r.closeRun(run, reason, primary, invoked, uninvoked)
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

// closeRun commits the run's ordinary ending, first settling the unsettled
// calls it is given in response order: each of invoked (invoked calls whose
// disposition was not accepted) as indeterminate with omitted output, and each
// of uninvoked as not invoked. RunEndedCancelled uses the cancelled reasons,
// RunEndedInterrupted ToolIndeterminateExecutorLost and
// ToolNotInvokedInterrupted, and any other reason the Other reasons. Both
// slices must be disjoint and sorted in response order; callers never pass
// settled calls. If the ordinary batch is rejected for limits before any
// append, it falls back to the minimal bulk RunEndedLimit ending that may use
// reserved closeout room and derives the same settlement. primary is the run's
// error once the closeout is accepted (or the limit error when primary is nil
// and the fallback runs).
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

// closeRunBulk commits a bulk ending, which derives indeterminate for invoked
// unsettled calls and not invoked for the rest. reason may be any reason but
// RunEndedCompleted; primary is the run's error once the closeout is accepted.
// Only minimal RunEndedLimit and RunEndedCaptureFailed endings may use reserved
// closeout room, so any other reason rejected for limits before append falls
// back to the minimal bulk RunEndedLimit ending (returning the limit error when
// primary is nil).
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

// closeCaptureFailed ends a run whose outcome was not capturable. It tries,
// in order, the evidence with pending usage, the evidence alone, and the
// minimal bulk ending that may use reserved closeout room, falling back only
// when a batch was rejected for limits before any append.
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
