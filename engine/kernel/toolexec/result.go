package toolexec

import (
	"errors"
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

var (
	// ErrInvalid reports a nil or zero receiver, a nil gate or executor,
	// invalid Limits, an invalid CallID, Calls, or Prerequisites, or a nil
	// opCtx.
	ErrInvalid = errors.New("invalid tool execution argument")
	// ErrCaptureFailed reports that tool scheduling or outcome capture failed
	// because of an invalid Concurrency from Executor.Classify, a
	// contract-violating Preparation or Outcome shape, a malformed payload, or a
	// limit rejection of a disposition before storage append. Nothing was
	// appended for the failing step and no error or payload text is retained. A
	// valid ToolInvocation rejected for limits is not a capture failure: it
	// settles as ToolNotInvokedPreparationFailed. The caller should end the run
	// with session.RunEndedCaptureFailed.
	ErrCaptureFailed = errors.New("tool outcome capture failed")
	// ErrCallComplete reports Execute on a Call or Batch that already started
	// or reached a terminal state.
	ErrCallComplete = errors.New("tool call already complete")
	// ErrCancelled is a caller-supplied context.WithCancelCause cause marking
	// an operation-context cancellation as explicit user cancellation rather
	// than host or executor interruption. When context.Cause of the operation
	// context matches it (errors.Is, so it may be wrapped or joined), a
	// cancellation-refused admission settles session.ToolNotInvokedCancelled
	// and an Execute error settles session.ToolIndeterminateCancelled; any
	// other operation-context cancellation (including plain context.Canceled or
	// context.DeadlineExceeded) fails closed to
	// session.ToolNotInvokedInterrupted and
	// session.ToolIndeterminateExecutorLost. This package never returns
	// ErrCancelled: Call and Batch still return the operation context's Err (or
	// the gate's refusal error) as documented.
	ErrCancelled = errors.New("tool execution cancelled")
	// ErrWorkAbandoned is a sentinel that a wrapped Executor.Execute returns
	// (errors.Is, so it may be wrapped) when its caller abandons an
	// unresponsive admitted call after cancellation. Batch commits no
	// ToolDisposition for that call, stops further launches, and reports the
	// call in BatchResult.UnsettledInvoked so the caller can close it out under
	// its own diagnostic policy. The Batch error follows the usual stopping
	// precedence: an ended operation context's Err, else an earlier sibling's
	// Execute failure in a parallel-read wave, else the admission context's
	// cancellation cause (such as resourcegroup.ErrGroupShuttingDown or lost
	// group ownership), else the returned error. Only Batch recognizes it; Call
	// settles it like any other Execute error.
	ErrWorkAbandoned = errors.New("tool execution abandoned")
)

// Stage is the closed in-memory vocabulary of Call progress. A Result's Stage
// names the last phase reached; with a non-nil error it is where the Call
// stopped or paused.
type Stage int

const (
	// StageInitial precedes any work.
	StageInitial Stage = iota
	// StagePrepare covers the requested-call check and Executor.Prepare: an
	// error here means nothing was committed.
	StagePrepare
	// StageInvocationCommit is the ToolInvocation commit: an error here means
	// the invocation is not known accepted and Execute was not called.
	StageInvocationCommit
	// StageAdmission is final execution admission after an accepted
	// invocation. An error here means Execute was not called and nothing
	// further was committed.
	StageAdmission
	// StageInvoke is the single Executor.Execute call.
	StageInvoke
	// StageDispositionCommit is the ToolDisposition commit.
	StageDispositionCommit
	// StageCaptureFailed is terminal: a Preparation or Outcome was not
	// capturable.
	StageCaptureFailed
	// StageCompleted is terminal: the disposition commit was accepted without
	// reload.
	StageCompleted
)

// String returns a stable lowercase label, or Stage(n) for unknown values.
func (s Stage) String() string {
	switch s {
	case StageInitial:
		return "initial"
	case StagePrepare:
		return "prepare"
	case StageInvocationCommit:
		return "invocation-commit"
	case StageAdmission:
		return "admission"
	case StageInvoke:
		return "invoke"
	case StageDispositionCommit:
		return "disposition-commit"
	case StageCaptureFailed:
		return "capture-failed"
	case StageCompleted:
		return "completed"
	}
	return "Stage(" + strconv.Itoa(int(s)) + ")"
}

// DispositionKind is the closed in-memory vocabulary of the branch of the
// disposition a Call authored.
type DispositionKind int

const (
	// DispositionNone means no disposition was authored.
	DispositionNone DispositionKind = iota
	// DispositionReturned means the disposition carried ToolReturned.
	DispositionReturned
	// DispositionNotInvoked means the disposition carried ToolNotInvoked.
	DispositionNotInvoked
	// DispositionIndeterminate means the disposition carried
	// ToolIndeterminate.
	DispositionIndeterminate
)

// String returns a stable lowercase label, or DispositionKind(n) for unknown
// values.
func (k DispositionKind) String() string {
	switch k {
	case DispositionNone:
		return "none"
	case DispositionReturned:
		return "returned"
	case DispositionNotInvoked:
		return "not-invoked"
	case DispositionIndeterminate:
		return "indeterminate"
	}
	return "DispositionKind(" + strconv.Itoa(int(k)) + ")"
}

// Observer receives a Call's synchronous notifications. The zero Observer
// observes nothing. Callbacks must not call back into the same Call.
type Observer struct {
	// OnStage is optional. It is called on the Execute or RetryCommit
	// goroutine whenever the Call enters a Stage other than StageInitial,
	// including when RetryCommit re-enters a commit stage before resubmitting.
	OnStage func(Stage)
}

// StepInput configures one Call. New copies it, including Prerequisites.
type StepInput struct {
	// CallID is the requested call to execute. Required and structurally
	// valid; membership is checked against accepted state by Execute.
	CallID session.RequestedCallID
	// Prerequisites optionally names distinct calls of the same response with
	// a smaller request-relative component, recorded in order on the
	// ToolInvocation. ToolInvocation admission requires every prerequisite to be
	// settled in an earlier accepted commit; the caller must schedule accordingly.
	Prerequisites []session.RequestedCallID
	// Limits bounds payloads handed to and returned by the Executor. Required;
	// New rejects invalid limits.
	Limits codec.Limits
	// Observer optionally receives stage transitions.
	Observer Observer
}

// Result reports a Call's progress. It holds no mutable backing, so every
// returned copy is detached from the Call. Commit results are factual storage
// evidence as defined by session.CommitResult, never acceptance by
// themselves.
type Result struct {
	// Stage is where the Call stopped, paused, or completed.
	Stage Stage
	// CallID is the requested call.
	CallID session.RequestedCallID
	// InvocationCommit is the latest ToolInvocation commit attempt's result;
	// zero when no invocation commit was attempted.
	InvocationCommit session.CommitResult
	// Invoked reports that Executor.Execute was entered. Once true it never
	// resets, and the Call never calls Execute again. A caller closing out an
	// unsettled invoked call must record Indeterminate, never NotInvoked.
	Invoked bool
	// DispositionKind is the branch of the disposition the Call authored, or
	// DispositionNone when none was authored.
	DispositionKind DispositionKind
	// DispositionCommit is the latest ToolDisposition commit attempt's result.
	DispositionCommit session.CommitResult
}

// --- Package-internal caller surface ---

// cancelDispositionReasons maps an operation-context cancellation cause to
// the Indeterminate and NotInvoked reasons recorded for calls it stopped.
func cancelDispositionReasons(cause error) (session.ToolIndeterminateReason, session.ToolNotInvokedReason) {
	if errors.Is(cause, ErrCancelled) {
		return session.ToolIndeterminateCancelled, session.ToolNotInvokedCancelled
	}
	return session.ToolIndeterminateExecutorLost, session.ToolNotInvokedInterrupted
}

// dispositionKind returns d's single branch, or DispositionNone unless
// exactly one branch is set.
func dispositionKind(d session.ToolDisposition) DispositionKind {
	kind, n := DispositionNone, 0
	if d.Returned != nil {
		kind, n = DispositionReturned, n+1
	}
	if d.NotInvoked != nil {
		kind, n = DispositionNotInvoked, n+1
	}
	if d.Indeterminate != nil {
		kind, n = DispositionIndeterminate, n+1
	}
	if n != 1 {
		return DispositionNone
	}
	return kind
}

// maxPrerequisites mirrors ToolInvocation's persisted prerequisite bound.
const maxPrerequisites = 4096

// prerequisiteComponents validates Prerequisites against CallID, bounding
// their count before allocating, and returns fresh request-relative
// components in caller order, or nil when empty.
func (in StepInput) prerequisiteComponents() ([]uint64, error) {
	if len(in.Prerequisites) == 0 {
		return nil, nil
	}
	if len(in.Prerequisites) > maxPrerequisites {
		return nil, ErrInvalid
	}
	call := in.CallID.RequestRelative()
	out := make([]uint64, 0, len(in.Prerequisites))
	seen := make(map[uint64]struct{}, len(in.Prerequisites))
	for _, p := range in.Prerequisites {
		c := p.RequestRelative()
		if p.Validate() != nil || p.RequestID() != in.CallID.RequestID() || c >= call {
			return nil, ErrInvalid
		}
		if _, dup := seen[c]; dup {
			return nil, ErrInvalid
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out, nil
}
