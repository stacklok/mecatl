package modelexec

import (
	"errors"
	"strconv"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/session"
)

var (
	// ErrInvalid reports a nil or zero receiver, a nil gate or invoker, invalid
	// Limits, or a nil opCtx.
	ErrInvalid = errors.New("invalid model execution argument")
	// ErrCaptureFailed reports that an invoked outcome could not be captured as
	// an admissible ModelResponse or InvocationFailure: an invalid Outcome shape,
	// a malformed payload, or a limit rejection before storage append. Nothing
	// was appended for the outcome. The caller should end the run with
	// session.RunEndedCaptureFailed using Result.CaptureFailure and, optionally,
	// Result.PendingUsage.
	ErrCaptureFailed = errors.New("model outcome capture failed")
	// ErrInteractionComplete reports Execute on an Interaction that already
	// started or reached a terminal state.
	ErrInteractionComplete = errors.New("model interaction already complete")
)

// Stage is the closed in-memory vocabulary of Interaction progress. A Result's
// Stage names the last phase reached; with a non-nil error it is where the
// Interaction stopped or paused.
type Stage int

const (
	// StageInitial precedes any work.
	StageInitial Stage = iota
	// StageRequestCommit is the request commit: an error here means the
	// request is not known accepted and the Invoker was not called.
	StageRequestCommit
	// StageAdmission is final execution admission after an accepted request.
	StageAdmission
	// StageInvoke is the single Invoker call.
	StageInvoke
	// StageOutcomeCommit is the outcome commit after invocation.
	StageOutcomeCommit
	// StageCaptureFailed is terminal: the outcome was not capturable.
	StageCaptureFailed
	// StageCompleted is terminal: the outcome commit was accepted without
	// reload.
	StageCompleted
)

// String returns a stable lowercase label, or Stage(n) for unknown values.
func (s Stage) String() string {
	switch s {
	case StageInitial:
		return "initial"
	case StageRequestCommit:
		return "request-commit"
	case StageAdmission:
		return "admission"
	case StageInvoke:
		return "invoke"
	case StageOutcomeCommit:
		return "outcome-commit"
	case StageCaptureFailed:
		return "capture-failed"
	case StageCompleted:
		return "completed"
	}
	return "Stage(" + strconv.Itoa(int(s)) + ")"
}

// OutcomeKind is the closed in-memory vocabulary of a well-formed Outcome's
// branch.
type OutcomeKind int

const (
	// OutcomeNone means no well-formed Outcome was observed.
	OutcomeNone OutcomeKind = iota
	// OutcomeResponse means the Outcome carried a ModelResponse.
	OutcomeResponse
	// OutcomeFailure means the Outcome carried an InvocationFailure.
	OutcomeFailure
)

// String returns a stable lowercase label, or OutcomeKind(n) for unknown values.
func (k OutcomeKind) String() string {
	switch k {
	case OutcomeNone:
		return "none"
	case OutcomeResponse:
		return "response"
	case OutcomeFailure:
		return "failure"
	}
	return "OutcomeKind(" + strconv.Itoa(int(k)) + ")"
}

// StepInput configures one Interaction. New copies it; Prepare stays
// caller-owned until the request commit has been authored.
type StepInput struct {
	// Prepare optionally authors preceding same-batch records (for example
	// StartRun, AddUserInput, AddEffectiveInput) before b.View() and request
	// construction run. Must not call AddModelRequest or Discard. Its error
	// aborts the request commit without storage I/O.
	Prepare func(*session.SessionCommit) error
	// Policy optionally validates the active ModelBinding through
	// NormalizeBinding and derives request parameters via
	// modelrequest.ConstructWithPolicy; the request is built from the stored
	// binding. When nil, zero parameters are used (failing closed on any
	// Private envelope). A Policy error fails the request commit without storage
	// I/O or invocation.
	Policy ModelPolicy
	// Limits bounds request construction and capture validation. Required;
	// New rejects invalid limits.
	Limits codec.Limits
	// UsagePurpose labels optional UsageReport records. Optional; defaults to
	// session.UsagePurposeMain when empty.
	UsagePurpose string
	// Observer optionally receives stage transitions and streamed Progress.
	// The zero Observer observes nothing.
	Observer Observer
}

// Result reports an Interaction's progress. Each call returns a detached
// copy; mutating it does not affect the Interaction.
//
// Identities and Request are provisional until RequestCommit reports
// acceptance; they are zero when the request commit failed before
// preparation. Commit results are factual storage evidence as defined by
// session.CommitResult, never acceptance by themselves.
type Result struct {
	// Stage is where the Interaction stopped, paused, or completed.
	Stage Stage
	// RunID is the request's run.
	RunID session.RunID
	// RequestID is the ModelRequest commitment's identity.
	RequestID session.ModelRequestID
	// Request is the immutable logical request handed to the Invoker.
	Request modelrequest.Request
	// RequestCommit is the latest request-commit attempt's result.
	RequestCommit session.CommitResult
	// Invoked reports that the Invoker was called. Once true it never resets,
	// and the Interaction never calls the Invoker again.
	Invoked bool
	// OutcomeKind is the invoked Outcome's branch, or OutcomeNone when the
	// Invoker returned an error or a malformed Outcome.
	OutcomeKind OutcomeKind
	// OutcomeCommit is the latest outcome-commit attempt's result.
	OutcomeCommit session.CommitResult
	// RequestedCalls are the accepted response's derived call identities in
	// response order, set only at StageCompleted with OutcomeResponse. The
	// calls are neither settled nor is the run ended.
	RequestedCalls []session.RequestedCallID
	// ResponseTerminal is the normalized terminal class read from the accepted
	// ModelResponse record, set only at StageCompleted with OutcomeResponse. It
	// is empty before the outcome commit is accepted, including while paused
	// for RetryCommit, and for OutcomeFailure or any failed Interaction.
	ResponseTerminal session.ResponseTerminalClass
	// FailureClass is the normalized failure class read from the accepted
	// InvocationFailure record, set only at StageCompleted with OutcomeFailure.
	// It is empty before the outcome commit is accepted, including while paused
	// for RetryCommit, and for OutcomeResponse or any failed Interaction.
	FailureClass session.InvocationFailureClass
	// FailureMetadata is a detached copy of the Invoker's transient
	// Outcome.FailureMetadata, set only at StageCompleted with OutcomeFailure
	// when the Invoker supplied one. It is nil before acceptance, including
	// while paused for RetryCommit, and for OutcomeResponse or any failed
	// Interaction.
	//
	// Behind a resilience decorator, it is the final attempt's causal metadata,
	// passed through unchanged.
	//
	// Provisional: revisit whether Result keeps FailureMetadata alongside
	// FailureClass once host retry UX (#2668) wires a concrete consumer.
	FailureMetadata *FailureMetadata
	// UsageID identifies the accepted usage record, set only at
	// StageCompleted when the UsageReport was captured with the outcome.
	UsageID session.UsageID
	// UsageErr explains why a supplied UsageReport was not captured with the
	// outcome or retained as PendingUsage. It never fails the Interaction.
	UsageErr error
	// CaptureFailure is bounded, payload-free evidence correlated to RequestID,
	// set only at StageCaptureFailed.
	CaptureFailure *session.CaptureFailureEvidence
	// PendingUsage is a detached active UsageReport validated against
	// StepInput.Limits, set only at StageCaptureFailed when admissible.
	PendingUsage *session.UsageReport
}

// --- Package-internal caller surface ---

// clone detaches Result's mutable fields.
func (r Result) clone() Result {
	r.RequestedCalls = append([]session.RequestedCallID(nil), r.RequestedCalls...)
	if r.FailureMetadata != nil {
		c := r.FailureMetadata.Clone()
		r.FailureMetadata = &c
	}
	if r.CaptureFailure != nil {
		c := r.CaptureFailure.Clone()
		r.CaptureFailure = &c
	}
	if r.PendingUsage != nil {
		c := r.PendingUsage.Clone()
		r.PendingUsage = &c
	}
	return r
}
