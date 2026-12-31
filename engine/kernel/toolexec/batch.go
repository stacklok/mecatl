package toolexec

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// BatchInput configures one response-level Batch. NewBatch copies Calls.
type BatchInput struct {
	// Calls is the response's complete unsettled call set in response order.
	// Required and non-empty; every ID must be structurally valid, share the
	// same RequestID, and have strictly increasing RequestRelative ordinals.
	Calls []session.RequestedCallID
	// Limits bounds payloads handed to and returned by the Executor. Required;
	// NewBatch rejects invalid limits.
	Limits codec.Limits
}

// BatchResult reports a Batch's cumulative progress. Every returned copy has
// freshly allocated unsettled slices so callers cannot alias Batch state.
// Commit results are factual storage evidence as defined by
// session.CommitResult, never acceptance by themselves.
type BatchResult struct {
	// Settled is the cumulative count of calls whose ToolDisposition commit
	// was accepted by this Batch. It survives pauses.
	Settled int
	// LastCommit is the latest ToolInvocation or ToolDisposition commit
	// attempt's result, or zero when no commit was attempted.
	LastCommit session.CommitResult
	// ReloadRequired reports that a commit left the gate reload-required.
	ReloadRequired bool
	// UnsettledInvoked lists unsettled calls in response order for which
	// Executor.Execute was entered. A caller closing out the run must record
	// Indeterminate for these calls, never NotInvoked.
	UnsettledInvoked []session.RequestedCallID
	// UnsettledUninvoked lists unsettled calls in response order for which
	// Executor.Execute was not entered.
	UnsettledUninvoked []session.RequestedCallID
}

// Batch drives a response's requested tool calls through a Gate using
// read-parallel / mutate-serial wave scheduling. Obtain it from NewBatch; the
// zero Batch is unusable. It is not safe for concurrent use: Execute and
// RetryCommit must be serialized by the caller.
//
// Executor.Classify and Executor.Prepare run sequentially on the caller's
// goroutine; Executor.Execute may run concurrently for multi-call
// ConcurrencyParallelRead waves (see Executor). Ready read outcomes are
// committed independently while sibling reads remain in flight, and collected
// outcomes never authorize dependent waves until their ToolDisposition commits
// are accepted. Already-admitted sibling read calls continue running across an
// ErrAcceptanceUnknown pause and buffer their outcomes for RetryCommit.
//
// Batch never retries storage automatically, never re-runs Prepare or Execute
// after a paused commit, and never ends the run.
//
// Provisional: Executor.Prepare remains sequential, read waves are unbounded
// beyond codec.Limits (using a 1-call bridge wave above 4096 calls), and
// scheduling covers only synchronous/worker execution; revisit for hooks/asks
// (#2670) and parkable tools (#3292).
type Batch struct {
	gate   sessiongate.Access
	exec   Executor
	calls  []batchCall
	limits codec.Limits

	state state
	waves []waveSpec

	// Active wave execution state; survives ErrAcceptanceUnknown pauses.
	// Coordinator invariant: the caller's goroutine owns all Gate, Classify,
	// Prepare, and Batch-field access; worker goroutines run only
	// Executor.Execute for multi-call read waves. Each worker releases its
	// Admission (and cancels waveCtx on execution or capture failure) before
	// sending its detached result to the wave-sized buffered doneCh, so ready
	// outcomes collect without waiting on storage, running siblings observe
	// failure or cancellation during blocked appends, and inFlight == 0
	// guarantees zero active Admissions remain.
	waveIdx              int
	nextLaunch           int
	inFlight             int
	doneCh               chan workerResult
	execOpCtx            context.Context
	retryOpCtx           context.Context // non-nil only during RetryCommit when opCtx != execOpCtx
	retryCancelErr       error           // sticky error when an active RetryCommit's distinct opCtx canceled waveCtx
	retryCancelCause     error           // context.Cause of that opCtx, recorded with retryCancelErr
	stopRetry            func() bool     // detaches retryOpCtx AfterFunc for the active wave
	waveCtx              context.Context
	waveCancel           context.CancelCauseFunc
	siblingCaptureFailed atomic.Bool // set by a parallel worker before waveCancel on invalid Outcome; reset in startWave

	// Paused commit state (valid only when state == statePaused).
	pausedKind pauseKind
	pausedIdx  int

	// Stopping and error state; survives ErrAcceptanceUnknown pauses.
	stopping        bool
	captureFailed   bool
	noCommits       bool
	hasNoCommitsErr bool
	primaryErr      error

	// Cumulative progress reported in BatchResult.
	settled        int
	lastCommit     session.CommitResult
	reloadRequired bool
}

// NewBatch validates its arguments without I/O. It returns ErrInvalid for a nil
// gate or executor, invalid in.Limits, an empty in.Calls, any invalid call ID,
// mismatched RequestIDs, or non-strictly-increasing RequestRelative ordinals.
func NewBatch(gate sessiongate.Access, exec Executor, in BatchInput) (*Batch, error) {
	if isNilGate(gate) || exec == nil || len(in.Calls) == 0 {
		return nil, ErrInvalid
	}
	if _, err := codec.NewBudget(in.Limits); err != nil {
		return nil, ErrInvalid
	}
	calls := make([]batchCall, len(in.Calls))
	var reqID session.ModelRequestID
	var prevRel uint64
	for i, id := range in.Calls {
		if id.Validate() != nil {
			return nil, ErrInvalid
		}
		rel := id.RequestRelative()
		if i == 0 {
			reqID = id.RequestID()
		} else if id.RequestID() != reqID || rel <= prevRel {
			return nil, ErrInvalid
		}
		prevRel = rel
		calls[i] = batchCall{id: id, state: callPending}
	}
	return &Batch{
		gate:   gate,
		exec:   exec,
		calls:  calls,
		limits: in.Limits,
	}, nil
}

// Execute validates response membership, classifies all calls in one pure pass,
// partitions them into read-parallel and serial-barrier waves with
// immediate-barrier Prerequisites, and drives all waves to completion.
//
// opCtx governs all Prepare, final admission, and admitted Execute work of the
// Batch until the Batch reaches a terminal state, including across
// ErrAcceptanceUnknown pauses. Callers that may pause and call RetryCommit must
// pass a sticky operation context (for example a run context) rather than a
// per-call context canceled on return. Storage attempts remain bounded by the
// gate's ownership context and commit timeout. Calls stopped by opCtx
// cancellation settle with the reasons documented on ErrCancelled; Execute
// still returns opCtx's Err.
//
// Execute returns sessiongate.ErrPendingCommit without work while paused and
// ErrCallComplete once started. A nil or zero receiver or nil opCtx returns
// ErrInvalid. Any invalid Concurrency returned by Executor.Classify fails
// closed with ErrCaptureFailed before any commit is appended. On any non-paused
// return, every spawned worker has exited and released its Gate Admission.
func (b *Batch) Execute(opCtx context.Context) (BatchResult, error) {
	if !b.valid() || opCtx == nil {
		return BatchResult{}, ErrInvalid
	}
	switch b.state {
	case stateIdle:
	case statePaused:
		return b.result(), sessiongate.ErrPendingCommit
	default:
		return b.result(), ErrCallComplete
	}
	b.state = stateRunning
	b.execOpCtx = opCtx

	if err := opCtx.Err(); err != nil {
		return b.finish(err)
	}
	snap, err := b.gate.Snapshot()
	if err != nil {
		b.stopGate(err, false)
		return b.finish(err)
	}
	views, err := b.lookupRequestedCalls(snap)
	if err != nil {
		return b.finish(err)
	}

	concurrencies := make([]Concurrency, len(b.calls))
	ordinals := make([]uint64, len(b.calls))
	for i := range b.calls {
		b.calls[i].view = views[i]
		ordinals[i] = b.calls[i].id.RequestRelative()
		concurrency := b.exec.Classify(ClassifyInput{Call: views[i]})
		if !concurrency.Valid() {
			return b.finish(ErrCaptureFailed)
		}
		b.calls[i].concurrency = concurrency
		concurrencies[i] = concurrency
	}
	b.waves = partitionWaves(concurrencies, ordinals)
	b.waveIdx = 0
	b.startWave()
	return b.driveWaves(opCtx)
}

// RetryCommit resubmits the gate's frozen batch once when paused and resumes
// scheduling or draining from the paused point without re-preparing or
// re-invoking any call. When opCtx differs from Execute's opCtx, cancellation
// of opCtx is linked additively to the active wave context for the duration of
// this call without replacing Execute's sticky opCtx: if opCtx is already
// canceled on entry or cancels while RetryCommit is active, that cancellation
// (and its context.Cause) stays sticky for the rest of the Batch (including
// across further pauses), whereas canceling opCtx after RetryCommit returns
// has no effect.
//
// It returns sessiongate.ErrNoPendingCommit when not paused. A retry refused
// with sessiongate.ErrBusy, or another session.ErrAcceptanceUnknown, stays
// paused without canceling already-admitted siblings. Any other terminal error
// stops further launches and drains all in-flight workers before returning. A
// nil or zero receiver or nil opCtx returns ErrInvalid.
func (b *Batch) RetryCommit(opCtx context.Context) (BatchResult, error) {
	if !b.valid() || opCtx == nil {
		return BatchResult{}, ErrInvalid
	}
	if b.state != statePaused {
		return b.result(), sessiongate.ErrNoPendingCommit
	}
	b.state = stateRunning

	if opCtx != b.execOpCtx {
		b.retryOpCtx = opCtx
		b.attachRetryCtx()
		defer func() {
			stopped := b.detachRetryCtx()
			if b.state == statePaused && (!stopped || opCtx.Err() != nil) {
				b.stopForRetryCtx(opCtx)
			}
			b.retryOpCtx = nil
		}()
	}

	res, err := b.gate.Retry()
	if errors.Is(err, sessiongate.ErrBusy) {
		return b.pause(err)
	}
	if res.Proposal == (history.CommitRef{}) {
		res = b.lastCommit
	}
	kind, idx := b.pausedKind, b.pausedIdx
	b.pausedKind = pauseNone

	var paused bool
	var pauseErr error
	if kind == pauseInvocationCommit {
		paused, pauseErr = b.afterInvocationCommit(opCtx, idx, res, err)
	} else {
		paused, pauseErr = b.afterDispositionCommit(idx, res, err)
	}
	if paused {
		return b.pause(pauseErr)
	}
	return b.driveWaves(opCtx)
}

// --- File-private state and helpers ---

// callState tracks one call's explicit lifecycle state independently of active
// worker counts and gate Admissions.
type callState int

const (
	// callPending precedes an accepted ToolInvocation.
	callPending callState = iota
	// callInvocationCommitted marks an accepted ToolInvocation not yet admitted
	// for Executor.Execute.
	callInvocationCommitted
	// callInvoked marks a call whose final Admission was granted and whose
	// Executor.Execute is in flight.
	callInvoked
	// callOutcomeReady marks a call whose Executor.Execute returned (and
	// released its Admission) but whose ToolDisposition is not yet accepted.
	callOutcomeReady
	// callSettled marks a call whose ToolDisposition commit was accepted.
	callSettled
)

// pauseKind identifies which commit phase a paused Batch will resume on
// RetryCommit.
type pauseKind int

const (
	pauseNone pauseKind = iota
	pauseInvocationCommit
	pauseDispositionCommit
)

// batchCall holds per-call execution state owned exclusively by the Batch's
// coordinator goroutine.
type batchCall struct {
	id          session.RequestedCallID
	view        session.RequestedCallView
	concurrency Concurrency
	state       callState
	invPrevHead history.CommitRef
	invHead     history.CommitRef
}

// waveSpec describes one contiguous slice [start, end) of calls executed
// together under the same immediate-barrier Prerequisites.
type waveSpec struct {
	start         int
	end           int
	prerequisites []uint64
}

// workerResult carries one worker goroutine's Executor.Execute return back to
// the coordinator goroutine after the worker releases its Admission.
type workerResult struct {
	idx      int
	out      Outcome
	err      error
	admCause error // sampled from context.Cause(adm.Context()) before Admission.Release and worker waveCancel
}

// siblingExecuteError wraps a parallel worker's Executor.Execute error when
// passed to waveCancel so running siblings observe cancellation immediately
// during blocked storage appends and the coordinator preserves the failing
// worker's error even if a canceled sibling reaches doneCh first.
type siblingExecuteError struct {
	err error
}

func (e siblingExecuteError) Error() string { return e.err.Error() }

func (e siblingExecuteError) Unwrap() error { return e.err }

// valid reports whether b was built by NewBatch.
func (b *Batch) valid() bool { return b != nil && b.gate != nil }

// result constructs a detached BatchResult snapshot of b's current progress.
func (b *Batch) result() BatchResult {
	res := BatchResult{
		Settled:        b.settled,
		LastCommit:     b.lastCommit,
		ReloadRequired: b.reloadRequired,
	}
	for i := range b.calls {
		switch b.calls[i].state {
		case callSettled:
		case callInvoked, callOutcomeReady:
			res.UnsettledInvoked = append(res.UnsettledInvoked, b.calls[i].id)
		default:
			res.UnsettledUninvoked = append(res.UnsettledUninvoked, b.calls[i].id)
		}
	}
	return res
}

// finish marks the Batch terminal, cancels any active wave context, and returns
// the final BatchResult with err. Callers must ensure inFlight == 0 first.
func (b *Batch) finish(err error) (BatchResult, error) {
	b.closeWave()
	b.state = stateDone
	return b.result(), err
}

// pause retains the gate's uncertain frozen batch for an explicit RetryCommit
// without canceling already-admitted sibling workers.
func (b *Batch) pause(err error) (BatchResult, error) {
	b.state = statePaused
	return b.result(), err
}

// lookupRequestedCalls performs one O(records since response + len(calls))
// backward scan to verify that every call in b.calls belongs to the active
// run's latest accepted ModelResponse and has no accepted ToolInvocation or
// ToolDisposition.
func (b *Batch) lookupRequestedCalls(snap session.Snapshot) ([]session.RequestedCallView, error) {
	reqID := b.calls[0].id.RequestID()
	if reqID.RunID() != snap.ActiveRun() {
		return nil, session.ErrTransition
	}
	want := make(map[session.RequestedCallID]int, len(b.calls))
	for i := range b.calls {
		want[b.calls[i].id] = i
	}
	for i := snap.RecordCount() - 1; i >= 0; i-- {
		r := snap.RecordAt(i)
		if v, ok := r.ToolInvocation(); ok {
			if _, ours := want[v.CallID()]; ours {
				return nil, session.ErrTransition
			}
			continue
		}
		if v, ok := r.ToolDisposition(); ok {
			if _, ours := want[v.CallID()]; ours {
				return nil, session.ErrTransition
			}
			continue
		}
		if resp, ok := r.ModelResponse(); ok {
			if resp.RequestID() != reqID {
				return nil, session.ErrTransition
			}
			views := make([]session.RequestedCallView, len(b.calls))
			found := 0
			for call := range resp.Calls() {
				if idx, ok := want[call.ID()]; ok {
					views[idx] = call
					found++
				}
			}
			if found != len(b.calls) {
				return nil, session.ErrTransition
			}
			return views, nil
		}
		if isPhaseBoundary(r) {
			return nil, session.ErrTransition
		}
	}
	return nil, session.ErrTransition
}

// partitionWaves groups calls into ordered waves with immediate-barrier
// (transitive-reduction) Prerequisites. Each ConcurrencySerial call forms a
// 1-call wave. Consecutive ConcurrencyParallelRead calls form concurrent waves
// of at most maxPrerequisites calls; immediately after a full maxPrerequisites
// wave, the next read runs as a 1-call bridge wave carrying all
// maxPrerequisites edges and collapsing the barrier to that single call so
// subsequent reads resume concurrently without exceeding the schema bound.
func partitionWaves(concurrencies []Concurrency, ordinals []uint64) []waveSpec {
	var waves []waveSpec
	var barrier []uint64
	for i := 0; i < len(concurrencies); {
		start := i
		var end int
		switch {
		case concurrencies[i] == ConcurrencySerial:
			end = i + 1
		case len(barrier) == maxPrerequisites:
			// 1-call bridge wave collapses a full maxPrerequisites barrier into
			// one edge so following reads remain concurrent within schema limits.
			end = i + 1
		default:
			end = i + 1
			for end < len(concurrencies) && concurrencies[end] == ConcurrencyParallelRead && end-start < maxPrerequisites {
				end++
			}
		}
		waves = append(waves, waveSpec{
			start:         start,
			end:           end,
			prerequisites: barrier,
		})
		nextBarrier := make([]uint64, end-start)
		copy(nextBarrier, ordinals[start:end])
		barrier = nextBarrier
		i = end
	}
	return waves
}

// startWave initializes waveCtx and doneCh for b.waves[b.waveIdx].
func (b *Batch) startWave() {
	wave := b.waves[b.waveIdx]
	b.nextLaunch = wave.start
	b.inFlight = 0
	b.siblingCaptureFailed.Store(false)
	if wave.end-wave.start > 1 {
		b.doneCh = make(chan workerResult, wave.end-wave.start)
	} else {
		b.doneCh = nil
	}
	b.waveCtx, b.waveCancel = context.WithCancelCause(b.execOpCtx)
	b.attachRetryCtx()
}

// attachRetryCtx links b.retryOpCtx (when set) to the current wave's cancel
// function by capturing a local copy of b.waveCancel so the AfterFunc
// goroutine never reads Batch fields concurrently with coordinator writes.
func (b *Batch) attachRetryCtx() {
	if b.retryOpCtx == nil || b.waveCancel == nil {
		return
	}
	retryCtx := b.retryOpCtx
	if retryCtx.Err() != nil {
		b.stopForRetryCtx(retryCtx)
		return
	}
	cancel := b.waveCancel
	b.stopRetry = context.AfterFunc(retryCtx, func() { cancel(context.Cause(retryCtx)) })
}

// stopForRetryCtx records a distinct RetryCommit opCtx cancellation as sticky
// for the remainder of the Batch and cancels the active wave synchronously.
func (b *Batch) stopForRetryCtx(retryCtx context.Context) {
	retryErr := retryCtx.Err()
	if retryErr == nil {
		return
	}
	cause := context.Cause(retryCtx)
	if b.retryCancelErr == nil {
		b.retryCancelErr = retryErr
		b.retryCancelCause = cause
	}
	b.beginStop(retryErr, cause, false)
}

// detachRetryCtx unregisters the current wave's retryOpCtx AfterFunc, if any.
// It returns false when a registered AfterFunc could not be prevented from
// running.
func (b *Batch) detachRetryCtx() bool {
	if b.stopRetry == nil {
		return true
	}
	stopped := b.stopRetry()
	b.stopRetry = nil
	return stopped
}

// closeWave releases waveCtx resources after all workers of the wave exited.
func (b *Batch) closeWave() {
	b.detachRetryCtx()
	if b.waveCancel != nil {
		b.waveCancel(nil)
		b.waveCancel = nil
	}
	b.doneCh = nil
}

// opCtxState returns the active operation-context error and its context.Cause
// with one shared precedence: Execute's sticky opCtx, the current call's
// distinct opCtx, or a sticky cancellation recorded when an earlier RetryCommit
// opCtx canceled the active wave. Both results are nil when no operation
// context has ended. Cancellation classification reads this cause rather than
// waveCtx's, which may instead carry a sibling failure.
func (b *Batch) opCtxState(opCtx context.Context) (err, cause error) {
	if err = b.execOpCtx.Err(); err != nil {
		return err, context.Cause(b.execOpCtx)
	}
	if opCtx != nil && opCtx != b.execOpCtx {
		if err = opCtx.Err(); err != nil {
			return err, context.Cause(opCtx)
		}
	}
	return b.retryCancelErr, b.retryCancelCause
}

// siblingFailure returns the wrapped Execute error if a parallel worker in the
// active wave canceled waveCtx with siblingExecuteError, or nil otherwise.
func (b *Batch) siblingFailure() error {
	if sib, ok := errors.AsType[siblingExecuteError](context.Cause(b.waveCtx)); ok {
		return sib.err
	}
	return nil
}

// stopIfSiblingFailed transitions b into capture-failed or stopping mode if a
// parallel worker in the active wave already signaled a failure.
func (b *Batch) stopIfSiblingFailed() bool {
	if b.siblingCaptureFailed.Load() {
		b.beginCaptureFailed()
		return true
	}
	if sibErr := b.siblingFailure(); sibErr != nil {
		b.beginStop(sibErr, nil, false)
		return true
	}
	return false
}

// stopIfWaveCanceled transitions b into capture-failed or stopping mode if a
// parallel worker failed or the caller's operation context was canceled.
func (b *Batch) stopIfWaveCanceled(opCtx context.Context) bool {
	if b.siblingCaptureFailed.Load() {
		b.beginCaptureFailed()
		return true
	}
	if ctxErr, cause := b.opCtxState(opCtx); ctxErr != nil {
		b.beginStop(ctxErr, cause, false)
		return true
	}
	if sibErr := b.siblingFailure(); sibErr != nil {
		b.beginStop(sibErr, nil, false)
		return true
	}
	return false
}

// finalErr returns the error reported when the Batch terminates in stopping
// mode. Caller opCtx cancellation takes precedence over ordinary Prepare or
// Execute errors, but never masks ErrCaptureFailed or gate/storage errors that
// stopped further commits.
func (b *Batch) finalErr(opCtx context.Context) error {
	if !b.noCommits && !b.captureFailed {
		if ctxErr, _ := b.opCtxState(opCtx); ctxErr != nil {
			return ctxErr
		}
	}
	return b.primaryErr
}

// beginStop transitions b into stopping mode, signals in-flight workers via
// waveCancel with cause (defaulting to retErr when cause is nil), and records
// retErr according to precedence.
func (b *Batch) beginStop(retErr, cause error, noCommits bool) {
	b.stopping = true
	if noCommits {
		b.noCommits = true
		if !b.captureFailed && (b.primaryErr == nil || !b.hasNoCommitsErr) {
			b.primaryErr = retErr
			b.hasNoCommitsErr = true
		}
	} else if b.primaryErr == nil {
		b.primaryErr = retErr
	}
	if b.waveCancel != nil {
		if cause == nil {
			cause = retErr
		}
		b.waveCancel(cause)
	}
}

// beginCaptureFailed marks capture failure terminal, stops further commits,
// and signals in-flight workers via waveCancel.
func (b *Batch) beginCaptureFailed() {
	b.beginStop(ErrCaptureFailed, nil, true)
	b.captureFailed = true
}

// stopGate records a gate, storage, ownership, shutdown, or reload failure
// that must stop all further commits, marking reloadRequired when reported.
func (b *Batch) stopGate(err error, reload bool) {
	if reload || errors.Is(err, session.ErrReloadRequired) {
		b.reloadRequired = true
	}
	b.beginStop(err, nil, true)
}

// stopOnCommitFailure handles commit failure outcomes shared by
// afterInvocationCommit and afterDispositionCommit.
func (b *Batch) stopOnCommitFailure(outcome commitOutcome, res session.CommitResult, err error) bool {
	switch outcome {
	case commitCaptureFailed:
		b.beginCaptureFailed()
		return true
	case commitReloadRequired:
		b.stopGate(session.ErrReloadRequired, true)
		return true
	case commitError:
		b.stopGate(err, res.ReloadRequired)
		return true
	default:
		return false
	}
}

// driveWaves runs the current wave and all subsequent waves until completion,
// pause, or terminal stop. Every non-paused exit leaves inFlight == 0.
func (b *Batch) driveWaves(opCtx context.Context) (BatchResult, error) {
	for {
		paused, pauseErr := b.driveCurrentWave(opCtx)
		if paused {
			return b.pause(pauseErr)
		}
		if b.stopping {
			return b.finish(b.finalErr(opCtx))
		}
		b.closeWave()
		b.waveIdx++
		if b.waveIdx >= len(b.waves) {
			return b.finish(nil)
		}
		if ctxErr, cause := b.opCtxState(opCtx); ctxErr != nil {
			b.beginStop(ctxErr, cause, false)
			return b.finish(b.finalErr(opCtx))
		}
		b.startWave()
	}
}

// driveCurrentWave launches remaining calls in the active wave (draining any
// ready sibling results non-blockingly before each Prepare), then drains all
// in-flight workers in completion order.
func (b *Batch) driveCurrentWave(opCtx context.Context) (paused bool, pauseErr error) {
	wave := b.waves[b.waveIdx]
	for !b.stopping && b.nextLaunch < wave.end {
		// Commit any already-finished sibling outcomes promptly and observe
		// failures before preparing the next call.
		for !b.stopping && b.inFlight > 0 {
			select {
			case wr := <-b.doneCh:
				b.inFlight--
				if p, err := b.handleWorkerResult(opCtx, wr); p {
					return true, err
				}
			default:
				goto prepareNext
			}
		}
	prepareNext:
		if b.stopping {
			break
		}
		if b.stopIfWaveCanceled(opCtx) {
			break
		}
		if p, err := b.launchCall(opCtx, b.nextLaunch); p {
			return true, err
		}
	}

	// Drain every spawned worker so zero Gate Admissions remain on exit.
	for b.inFlight > 0 {
		wr := <-b.doneCh
		b.inFlight--
		if p, err := b.handleWorkerResult(opCtx, wr); p {
			return true, err
		}
	}
	return false, nil
}

// launchCall prepares call idx, commits its ToolInvocation (or pre-invocation
// NotInvoked), and admits/launches Executor.Execute.
func (b *Batch) launchCall(opCtx context.Context, idx int) (paused bool, pauseErr error) {
	snap, err := b.gate.Snapshot()
	if err != nil {
		b.stopGate(err, false)
		return false, nil
	}
	b.calls[idx].invPrevHead = snap.Head()

	prep, err := b.exec.Prepare(b.waveCtx, PrepareInput{
		Call:        b.calls[idx].view,
		Snapshot:    snap,
		Limits:      b.limits,
		Concurrency: b.calls[idx].concurrency,
	})
	b.nextLaunch = idx + 1
	if err != nil {
		if b.stopIfWaveCanceled(opCtx) {
			return false, nil
		}
		b.beginStop(err, nil, false)
		return b.commitDisposition(idx, notInvoked(session.ToolNotInvokedInfrastructureFailed))
	}
	if !prep.valid() {
		b.beginCaptureFailed()
		return false, nil
	}
	if b.stopIfSiblingFailed() {
		return false, nil
	}
	if prep.NotInvoked != nil {
		return b.commitDisposition(idx, *prep.NotInvoked)
	}

	inv := *prep.Invocation
	inv.Prerequisites = b.waves[b.waveIdx].prerequisites
	callID := b.calls[idx].id
	res, err := b.gate.Commit(func(sc *session.SessionCommit) error { return sc.AddToolInvocation(callID, inv) })
	return b.afterInvocationCommit(opCtx, idx, res, err)
}

// afterInvocationCommit resolves call idx's ToolInvocation commit attempt and,
// only on clean acceptance, proceeds to final admission and execution.
func (b *Batch) afterInvocationCommit(opCtx context.Context, idx int, res session.CommitResult, err error) (paused bool, pauseErr error) {
	b.lastCommit = res
	outcome := classifyInvocationCommit(res, err)
	switch outcome {
	case commitPaused:
		b.pausedKind = pauseInvocationCommit
		b.pausedIdx = idx
		return true, err
	case commitPreparationLimit:
		return b.commitDisposition(idx, notInvoked(session.ToolNotInvokedPreparationFailed))
	}
	if b.stopOnCommitFailure(outcome, res, err) {
		return false, nil
	}
	b.calls[idx].invHead = res.Head
	b.calls[idx].state = callInvocationCommitted
	return b.admitAndLaunch(opCtx, idx)
}

// admitAndLaunch reads back the accepted ToolInvocation, acquires final Gate
// Admission, and runs Executor.Execute (inline for a 1-call wave, or in a
// worker goroutine for a multi-call read wave).
func (b *Batch) admitAndLaunch(opCtx context.Context, idx int) (paused bool, pauseErr error) {
	view, err := acceptedInvocation(b.gate, b.calls[idx].id, b.calls[idx].invPrevHead, b.calls[idx].invHead)
	if err != nil {
		b.stopGate(err, false)
		return false, nil
	}
	// Propagate any already-canceled opCtx or sibling capture failure
	// synchronously into waveCtx before Admit so Gate still checks
	// ownership/shutdown precedence first without waiting for AfterFunc or
	// worker scheduling.
	if b.siblingCaptureFailed.Load() {
		b.waveCancel(ErrCaptureFailed)
	} else if ctxErr, cause := b.opCtxState(opCtx); ctxErr != nil {
		b.waveCancel(cause)
	}
	adm, err := b.gate.Admit(b.waveCtx)
	if err != nil {
		if errors.Is(err, b.waveCtx.Err()) {
			if b.siblingCaptureFailed.Load() {
				b.beginCaptureFailed()
				return false, nil
			}
			if ctxErr, cause := b.opCtxState(opCtx); ctxErr != nil {
				_, reason := cancelDispositionReasons(cause)
				b.beginStop(ctxErr, cause, false)
				return b.commitDisposition(idx, notInvoked(reason))
			}
			if sibErr := b.siblingFailure(); sibErr != nil {
				b.beginStop(sibErr, nil, false)
				// Reserve cancellation reasons for caller cancellation; a
				// sibling Execute failure settles an unadmitted invocation as Other.
				return b.commitDisposition(idx, notInvoked(session.ToolNotInvokedOther))
			}
		}
		b.stopGate(err, false)
		return false, nil
	}

	b.calls[idx].state = callInvoked
	if b.doneCh == nil {
		out, admCause, execErr := b.runAdmitted(adm, view)
		return b.handleWorkerResult(opCtx, workerResult{idx: idx, out: out, err: execErr, admCause: admCause})
	}
	b.inFlight++
	doneCh := b.doneCh
	waveCancel := b.waveCancel
	go func(idx int, adm *sessiongate.Admission, view session.ToolInvocationView) {
		out, admCause, execErr := b.runAdmitted(adm, view) // adm.Release() completes before waveCancel and doneCh send
		if execErr != nil {
			if errors.Is(execErr, ErrWorkAbandoned) && admCause != nil {
				waveCancel(admCause)
			} else {
				waveCancel(siblingExecuteError{err: execErr})
			}
		} else if !validOutcome(out) {
			b.siblingCaptureFailed.Store(true)
			waveCancel(ErrCaptureFailed)
		}
		doneCh <- workerResult{idx: idx, out: out, err: execErr, admCause: admCause}
	}(idx, adm, view)
	return false, nil
}

// runAdmitted executes one admitted call under adm, sampling
// context.Cause(adm.Context()) before releasing adm (and before any worker-side
// waveCancel) so the coordinator can distinguish an originally failing call
// from a sibling canceled by waveCancel, opCtx, gate shutdown, or lost
// ownership.
func (b *Batch) runAdmitted(adm *sessiongate.Admission, view session.ToolInvocationView) (Outcome, error, error) {
	defer adm.Release()
	out, err := b.exec.Execute(adm.Context(), ExecuteInput{Invocation: view, Limits: b.limits})
	return out, context.Cause(adm.Context()), err
}

// handleWorkerResult commits or records one finished worker's outcome.
func (b *Batch) handleWorkerResult(opCtx context.Context, wr workerResult) (paused bool, pauseErr error) {
	b.calls[wr.idx].state = callOutcomeReady
	if b.noCommits {
		return false, nil
	}
	if b.siblingCaptureFailed.Load() {
		b.beginCaptureFailed()
		return false, nil
	}
	if errors.Is(wr.err, ErrWorkAbandoned) {
		// Stop with the usual precedence but commit nothing: the call stays
		// callOutcomeReady (UnsettledInvoked) for the caller's closeout.
		switch ctxErr, cause := b.opCtxState(opCtx); {
		case ctxErr != nil:
			b.beginStop(ctxErr, cause, false)
		case wr.admCause != nil && b.siblingFailure() != nil:
			b.beginStop(b.siblingFailure(), nil, false)
		case wr.admCause != nil:
			b.beginStop(wr.admCause, nil, false)
		default:
			b.beginStop(wr.err, nil, false)
		}
		return false, nil
	}
	if wr.err != nil {
		if ctxErr, cause := b.opCtxState(opCtx); ctxErr != nil {
			reason, _ := cancelDispositionReasons(cause)
			b.beginStop(ctxErr, cause, false)
			return b.commitDisposition(wr.idx, indeterminate(reason))
		}
		primary := wr.err
		if wr.admCause != nil {
			// Sibling failure ended the Admission context without caller
			// cancellation: attribute the batch's primary error to the failing
			// sibling while keeping ToolIndeterminateOther (reserving
			// ToolIndeterminateCancelled for explicit user cancellation).
			if sibErr := b.siblingFailure(); sibErr != nil {
				primary = sibErr
			}
		}
		b.beginStop(primary, nil, false)
		return b.commitDisposition(wr.idx, indeterminate(session.ToolIndeterminateOther))
	}
	if !validOutcome(wr.out) {
		b.beginCaptureFailed()
		return false, nil
	}
	return b.commitDisposition(wr.idx, wr.out)
}

// commitDisposition commits d for call idx.
func (b *Batch) commitDisposition(idx int, d session.ToolDisposition) (paused bool, pauseErr error) {
	callID := b.calls[idx].id
	res, err := b.gate.Commit(func(sc *session.SessionCommit) error { return sc.AddToolDisposition(callID, d) })
	return b.afterDispositionCommit(idx, res, err)
}

// afterDispositionCommit resolves call idx's ToolDisposition commit attempt.
func (b *Batch) afterDispositionCommit(idx int, res session.CommitResult, err error) (paused bool, pauseErr error) {
	b.lastCommit = res
	outcome := classifyDispositionCommit(res, err)
	if outcome == commitPaused {
		b.pausedKind = pauseDispositionCommit
		b.pausedIdx = idx
		return true, err
	}
	if b.stopOnCommitFailure(outcome, res, err) {
		return false, nil
	}
	b.calls[idx].state = callSettled
	b.settled++
	return false, nil
}
