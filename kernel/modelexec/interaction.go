package modelexec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessiongate"
)

// Interaction drives one model interaction through a Gate. Obtain it from New;
// the zero Interaction is unusable. It is not safe for concurrent use: calls
// must be serialized by the caller, and it starts no goroutines.
//
// The Invoker is called at most once over the Interaction's lifetime, and
// only after the request commitment was accepted without reload and final
// admission was granted. Neither Execute nor RetryCommit retries a commit
// automatically (an injected sessiongate.Access decorator may). The Invoker's
// context carries the accepted request identity (see RequestIDFromContext), and
// its emit callback is an in-flight barrier that also drops retry and breaker
// statuses once semantic output has been delivered (see InvocationStatus).
type Interaction struct {
	gate    sessiongate.Access
	invoker Invoker
	input   StepInput

	state state
	res   Result
	// route is the selected ModelBinding.Route of the authored request, kept
	// beside res.Request so a paused request commit retries with it intact.
	route string
	// calls, responseTerminal, failureClass, failureMetadata, usageID, and
	// includedUsage are provisional outcome-commit results, published in res
	// only once the outcome commit is accepted.
	calls            []session.RequestedCallID
	responseTerminal session.ResponseTerminalClass
	failureClass     session.InvocationFailureClass
	failureMetadata  *FailureMetadata
	usageID          session.UsageID
	includedUsage    bool
}

// New validates its arguments without I/O. It returns ErrInvalid for a nil
// gate or invoker or invalid input.Limits.
func New(gate sessiongate.Access, invoker Invoker, input StepInput) (*Interaction, error) {
	if isNilGate(gate) || invoker == nil {
		return nil, ErrInvalid
	}
	if _, err := codec.NewBudget(input.Limits); err != nil {
		return nil, ErrInvalid
	}
	if input.UsagePurpose == "" {
		input.UsagePurpose = session.UsagePurposeMain
	}
	return &Interaction{gate: gate, invoker: invoker, input: input}, nil
}

// Execute runs the request commit, admission, invocation, and outcome
// capture. opCtx governs only final admission and the admitted invocation;
// storage attempts are bounded by the gate.
//
// It returns sessiongate.ErrPendingCommit without work while paused and
// ErrInteractionComplete once started. A request-commit error matching
// session.ErrAcceptanceUnknown, or an outcome-commit one, pauses the
// Interaction for RetryCommit. An accepted commit that leaves the gate
// reload-required returns session.ErrReloadRequired. An admission refusal or
// Invoker error is returned as is, and the Invoker's Outcome is then ignored
// and nothing is persisted for it. An uncapturable outcome returns
// ErrCaptureFailed. Any other gate or storage error is terminal and returned
// as is. A nil or zero receiver or nil opCtx returns ErrInvalid.
func (it *Interaction) Execute(opCtx context.Context) (Result, error) {
	if !it.valid() || opCtx == nil {
		return Result{}, ErrInvalid
	}
	switch it.state {
	case stateIdle:
	case statePaused:
		return it.result(), sessiongate.ErrPendingCommit
	default:
		return it.result(), ErrInteractionComplete
	}
	it.state = stateRunning
	it.enterStage(StageRequestCommit)
	res, err := it.gate.Commit(it.authorRequest)
	if err != nil && res.Proposal == (history.CommitRef{}) {
		// Nothing was prepared, so provisional identities name no proposal.
		it.res.RunID, it.res.RequestID, it.res.Request, it.route = session.RunID{}, session.ModelRequestID{}, modelrequest.Request{}, ""
	}
	return it.afterRequestCommit(opCtx, res, err)
}

// RetryCommit resubmits the gate's frozen batch once when paused and continues
// as Execute would after that commit. It never re-authors a batch or re-invokes
// the Invoker. It returns sessiongate.ErrNoPendingCommit when not paused. A
// retry refused with sessiongate.ErrBusy, or another uncertain outcome, stays
// paused; other refusals are terminal. A nil or zero receiver or nil opCtx
// returns ErrInvalid.
func (it *Interaction) RetryCommit(opCtx context.Context) (Result, error) {
	if !it.valid() || opCtx == nil {
		return Result{}, ErrInvalid
	}
	if it.state != statePaused {
		return it.result(), sessiongate.ErrNoPendingCommit
	}
	it.state = stateRunning
	it.notifyStage(it.res.Stage) // re-entering the paused commit stage
	res, err := it.gate.Retry()
	if errors.Is(err, sessiongate.ErrBusy) {
		// Another caller currently holds the gate slot; stay paused so this
		// Interaction does not drop its paused state before observing a final
		// gate refusal or result.
		return it.pause(err)
	}
	if it.res.Stage == StageRequestCommit {
		if res.Proposal == (history.CommitRef{}) {
			res = it.res.RequestCommit // refused before any attempt
		}
		return it.afterRequestCommit(opCtx, res, err)
	}
	if res.Proposal == (history.CommitRef{}) {
		res = it.res.OutcomeCommit
	}
	return it.afterOutcomeCommit(res, err, nil)
}

// --- File-private state and helpers ---

// Fixed capture-failure details. Evidence never carries error text, provider
// text, or payload bytes.
const (
	detailInvalidOutcome = "invalid model outcome"
	detailOutcomeLimits  = "model outcome exceeded limits"
	detailOutcomeInvalid = "model outcome invalid"
)

// state is the Interaction's call-sequencing state.
type state int

const (
	// stateIdle accepts Execute.
	stateIdle state = iota
	// stateRunning marks an in-progress call; a panic leaves it, so the
	// Interaction can never re-enter invocation.
	stateRunning
	// statePaused retains an uncertain frozen batch in the gate and accepts
	// only RetryCommit.
	statePaused
	// stateDone is terminal.
	stateDone
)

// isNilGate reports whether gate is a nil interface or a typed nil *Gate.
func isNilGate(gate sessiongate.Access) bool {
	if gate == nil {
		return true
	}
	g, ok := gate.(*sessiongate.Gate)
	return ok && g == nil
}

// valid reports whether it was built by New.
func (it *Interaction) valid() bool { return it != nil && it.gate != nil }

// result returns a detached copy of the current Result.
func (it *Interaction) result() Result { return it.res.clone() }

// finish marks the Interaction terminal and reports its Result with err.
func (it *Interaction) finish(err error) (Result, error) {
	it.state = stateDone
	return it.result(), err
}

// pause retains the gate's uncertain frozen batch for an explicit RetryCommit.
func (it *Interaction) pause(err error) (Result, error) {
	it.state = statePaused
	return it.result(), err
}

// authorRequest authors the request commit: preparation, construction from
// the exact batch view, and the ModelRequest commitment. It records the
// provisional identities and request only after the commitment is added.
func (it *Interaction) authorRequest(b *session.SessionCommit) error {
	if it.input.Prepare != nil {
		if err := it.input.Prepare(b); err != nil {
			return err
		}
	}
	src, err := b.View()
	if err != nil {
		return err
	}
	var built modelrequest.ConstructionResult
	if p := it.input.Policy; p != nil {
		built, err = modelrequest.ConstructWithPolicy(src, func(target session.ModelBindingView, observed []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
			// Validation only: the request is built from the stored binding.
			if _, err := p.NormalizeBinding(target.MutableClone()); err != nil {
				return modelrequestformat.ParametersV1{}, fmt.Errorf("normalize model binding: %w", err)
			}
			return p.ReplayParameters(target, observed)
		}, it.input.Limits)
	} else {
		built, err = modelrequest.Construct(src, modelrequestformat.ParametersV1{}, it.input.Limits)
	}
	if err != nil {
		return err
	}
	reqID, err := b.AddModelRequest(src.ActiveRun(), src, session.ModelRequest{Recipe: built.Recipe()})
	if err != nil {
		return err
	}
	it.res.RunID, it.res.RequestID, it.res.Request, it.route = src.ActiveRun(), reqID, built.Request(), built.Route()
	return nil
}

// afterRequestCommit resolves a request-commit attempt and, only on clean
// acceptance, proceeds to admission.
func (it *Interaction) afterRequestCommit(opCtx context.Context, res session.CommitResult, err error) (Result, error) {
	it.res.RequestCommit = res
	switch {
	case errors.Is(err, session.ErrAcceptanceUnknown):
		return it.pause(err)
	case err != nil:
		return it.finish(err)
	case res.ReloadRequired:
		return it.finish(session.ErrReloadRequired)
	}
	return it.admitAndInvoke(opCtx)
}

// admitAndInvoke wins final admission, then calls the Invoker exactly once.
func (it *Interaction) admitAndInvoke(opCtx context.Context) (Result, error) {
	it.enterStage(StageAdmission)
	adm, err := it.gate.Admit(opCtx)
	if err != nil {
		return it.finish(err)
	}
	it.enterStage(StageInvoke)
	it.res.Invoked = true
	out, err := it.invoke(adm)
	if err != nil {
		// Error wins: any partial Outcome is ignored, never persisted.
		return it.finish(err)
	}
	return it.capture(out)
}

// invoke calls the Invoker under adm with a request-ID-stamped context and an
// in-flight emit barrier, releasing adm even if Invoke panics.
func (it *Interaction) invoke(adm *sessiongate.Admission) (Outcome, error) {
	defer adm.Release()
	// emitMu serializes OnProgress and forms an in-flight barrier: the defer
	// closes open under emitMu before adm.Release(), so no OnProgress overlaps
	// or follows Invoke's return and late Invoker goroutines are dropped.
	// emittedSemantic locks out retry/breaker statuses after the first valid
	// content or call delta because provisional items cannot be rewound.
	var emitMu sync.Mutex
	open, emittedSemantic := true, false
	defer func() {
		emitMu.Lock()
		open = false
		emitMu.Unlock()
	}()
	emit := func(p Progress) {
		emitMu.Lock()
		defer emitMu.Unlock()
		if !open || it.input.Observer.OnProgress == nil {
			return
		}
		detached, ok := validateAndDetachProgress(p, it.input.Limits)
		if !ok {
			return
		}
		if detached.UsageSnapshot != nil && defaultSelectedRoute(detached.UsageSnapshot.Buckets, it.route) &&
			codec.Check(*detached.UsageSnapshot, it.input.Limits) != nil {
			return
		}
		if detached.ContentDelta != nil || detached.CallDelta != nil {
			emittedSemantic = true
		}
		if emittedSemantic && detached.Status != nil {
			switch detached.Status.Phase {
			case InvocationStatusWaitingRetry, InvocationStatusRetrying, InvocationStatusWaitingBreaker:
				return
			}
		}
		it.input.Observer.OnProgress(detached)
	}
	ctx := WithRequestID(adm.Context(), it.res.RequestID)
	return it.invoker.Invoke(ctx, it.res.Request, emit)
}

// enterStage records s as the current stage and notifies Observer.OnStage.
func (it *Interaction) enterStage(s Stage) {
	it.res.Stage = s
	it.notifyStage(s)
}

// notifyStage reports entry into s to the optional Observer.OnStage.
func (it *Interaction) notifyStage(s Stage) {
	if it.input.Observer.OnStage != nil {
		it.input.Observer.OnStage(s)
	}
}

// capture commits a well-formed Outcome with best-effort usage. Usage is
// dropped and the outcome committed alone only when AddUsage fails or the
// combined batch is rejected for limits before any append; an attempted
// append is never re-authored.
func (it *Interaction) capture(out Outcome) (Result, error) {
	it.enterStage(StageOutcomeCommit)
	var detachedMeta *FailureMetadata
	switch {
	case out.Response != nil && out.Failure == nil && out.FailureMetadata == nil:
		it.res.OutcomeKind = OutcomeResponse
	case out.Failure != nil && out.Response == nil:
		if out.FailureMetadata != nil {
			// Detach before validation so a concurrent post-return mutation by
			// an Invoker cannot bypass Validate or alter the published copy.
			c := out.FailureMetadata.Clone()
			if err := c.Validate(); err != nil {
				return it.captureFailed(out.Usage, detailInvalidOutcome)
			}
			detachedMeta = &c
		}
		it.res.OutcomeKind = OutcomeFailure
	default:
		return it.captureFailed(out.Usage, detailInvalidOutcome)
	}
	res, err, authorErr := it.commitOutcome(out, detachedMeta, true)
	if authorErr == nil && err != nil && it.includedUsage && res.Proposal == (history.CommitRef{}) && errors.Is(err, codec.ErrLimitExceeded) {
		it.res.UsageErr = err
		res, err, authorErr = it.commitOutcome(out, detachedMeta, false)
	}
	if authorErr != nil {
		return it.captureFailed(out.Usage, captureDetail(authorErr))
	}
	return it.afterOutcomeCommit(res, err, out.Usage)
}

// commitOutcome authors and submits one outcome batch. authorErr reports an
// outcome addition failure, in which case the gate discarded the batch without
// I/O. A usage addition failure is recorded in UsageErr and leaves the outcome
// addition intact. The Session copies all payloads while authoring.
func (it *Interaction) commitOutcome(out Outcome, meta *FailureMetadata, withUsage bool) (res session.CommitResult, err, authorErr error) {
	it.calls, it.responseTerminal, it.failureClass, it.failureMetadata, it.usageID, it.includedUsage = nil, "", "", nil, session.UsageID{}, false
	reqID := it.res.RequestID
	res, err = it.gate.Commit(func(b *session.SessionCommit) error {
		if out.Response != nil {
			if authorErr = b.AddModelResponse(reqID, *out.Response); authorErr != nil {
				return authorErr
			}
			// Derive call identities and the terminal class from the
			// Session-owned record, not the Invoker's backing.
			view, viewErr := b.View()
			if viewErr != nil {
				authorErr = viewErr
				return viewErr
			}
			resp, _ := view.RecordAt(view.RecordCount() - 1).ModelResponse()
			it.responseTerminal = resp.Terminal()
			for call := range resp.Calls() {
				it.calls = append(it.calls, call.ID())
			}
		} else {
			if authorErr = b.AddInvocationFailure(reqID, *out.Failure); authorErr != nil {
				return authorErr
			}
			// Derive the failure class from the Session-owned record before
			// AddUsage appends a trailing usage record, not from the Invoker's backing.
			view, viewErr := b.View()
			if viewErr != nil {
				authorErr = viewErr
				return viewErr
			}
			failView, _ := view.RecordAt(view.RecordCount() - 1).InvocationFailure()
			it.failureClass = failView.Class()
			it.failureMetadata = meta
		}
		if withUsage && out.Usage != nil {
			// Outcome.Usage must be active. AddUsage (session/format.Usage.Validate)
			// enforces that too; this early check fails fast with
			// codec.ErrInvalidData without calling AddUsage, matching captureFailed.
			if out.Usage.State != session.UsageReportActive {
				it.res.UsageErr = codec.ErrInvalidData
				return nil
			}
			id, usageErr := b.AddUsage(nil, &reqID, it.input.UsagePurpose, it.routedUsage(*out.Usage))
			if usageErr != nil {
				it.res.UsageErr = usageErr
				return nil
			}
			it.usageID, it.includedUsage = id, true
		}
		return nil
	})
	return res, err, authorErr
}

// afterOutcomeCommit resolves an outcome-commit attempt. usage is the
// Invoker's report for a capture failure, or nil on RetryCommit, whose frozen
// batch cannot fail before append.
func (it *Interaction) afterOutcomeCommit(res session.CommitResult, err error, usage *session.UsageReport) (Result, error) {
	it.res.OutcomeCommit = res
	switch {
	case errors.Is(err, session.ErrAcceptanceUnknown):
		return it.pause(err)
	case err != nil && res.Proposal == (history.CommitRef{}) && (errors.Is(err, codec.ErrLimitExceeded) || errors.Is(err, codec.ErrInvalidData)):
		return it.captureFailed(usage, captureDetail(err))
	case err != nil:
		return it.finish(err)
	case res.ReloadRequired:
		return it.finish(session.ErrReloadRequired)
	}
	it.enterStage(StageCompleted)
	it.res.RequestedCalls = it.calls
	it.res.ResponseTerminal = it.responseTerminal
	it.res.FailureClass = it.failureClass
	it.res.FailureMetadata = it.failureMetadata
	if it.includedUsage {
		it.res.UsageID = it.usageID
	}
	return it.finish(nil)
}

// captureDetail maps a capture error to a fixed detail without its text.
func captureDetail(err error) string {
	if errors.Is(err, codec.ErrLimitExceeded) {
		return detailOutcomeLimits
	}
	return detailOutcomeInvalid
}

// captureFailed ends the Interaction with bounded evidence correlated to the
// request, dropping Evidence if even the fixed detail exceeds Limits. usage
// is retained as a detached PendingUsage only if active and within Limits;
// otherwise UsageErr explains its loss.
func (it *Interaction) captureFailed(usage *session.UsageReport, detail string) (Result, error) {
	it.enterStage(StageCaptureFailed)
	ev := session.CaptureFailureEvidence{RequestID: it.res.RequestID.RunRelative(), Evidence: &session.ObservedEvidence{Detail: &detail}}
	if codec.Check(ev, it.input.Limits) != nil {
		ev.Evidence = nil
	}
	it.res.CaptureFailure = &ev
	it.res.UsageErr = nil
	if usage != nil {
		report := it.routedUsage(*usage)
		switch err := codec.Check(report, it.input.Limits); {
		case err != nil:
			it.res.UsageErr = err
		case report.State != session.UsageReportActive:
			it.res.UsageErr = codec.ErrInvalidData
		default:
			c := report.Clone()
			it.res.PendingUsage = &c
		}
	}
	return it.finish(ErrCaptureFailed)
}

// routedUsage returns r with nil bucket SelectedRoute values defaulted to the
// request's route, cloning r only when a default applies so the Invoker's
// backing is never mutated.
func (it *Interaction) routedUsage(r session.UsageReport) session.UsageReport {
	if it.route == "" || !slices.ContainsFunc(r.Buckets, func(b session.UsageBucket) bool { return b.SelectedRoute == nil }) {
		return r
	}
	c := r.Clone()
	defaultSelectedRoute(c.Buckets, it.route)
	return c
}

// defaultSelectedRoute sets each nil SelectedRoute in the caller-owned buckets
// to a fresh copy of route, reporting whether any changed. Explicit labels are
// kept verbatim.
func defaultSelectedRoute(buckets []session.UsageBucket, route string) bool {
	if route == "" {
		return false
	}
	changed := false
	for i := range buckets {
		if buckets[i].SelectedRoute == nil {
			r := route
			buckets[i].SelectedRoute = &r
			changed = true
		}
	}
	return changed
}
