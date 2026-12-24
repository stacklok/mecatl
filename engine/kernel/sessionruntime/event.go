package sessionruntime

import (
	"strconv"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// EventKind discriminates Event. It is a closed in-memory vocabulary.
type EventKind int

const (
	// EventCommitted reports one locally applied accepted commit.
	EventCommitted EventKind = iota
	// EventReloaded reports state replaced by an explicit Reload.
	EventReloaded
	// EventModelProgress delivers one provisional streamed update (possibly
	// coalesced across unread deltas for the same item/part, usage, or status
	// key). See modelexec.Progress for status-clearing semantics.
	EventModelProgress
	// EventProvisionalTruncated reports that the active request's provisional
	// content/call stream froze (see ProvisionalInvocation.Truncated).
	EventProvisionalTruncated
	// EventProvisionalDiscarded reports that the active request's provisional
	// output was proven not persisted.
	EventProvisionalDiscarded
	// EventRunStage reports a run entering a stage.
	EventRunStage
	// EventRunPaused reports a run paused on unknown acceptance.
	EventRunPaused
	// EventRunEnded reports a run launch terminating.
	EventRunEnded
	// EventCommitStatus reports ephemeral automatic storage-commit retry status
	// (see CommitStatusEvent and SubscribeOptions).
	EventCommitStatus
	// EventWorkAbandoned reports that a model invocation or tool execution
	// ignored cancellation past Config.SettlementTimeout or Shutdown's drain and
	// was abandoned (see WorkAbandonedEvent). It is structural: never coalesced
	// or pruned, and delivered in causal FIFO order before the
	// EventProvisionalDiscarded, closeout EventCommitted, and EventRunEnded it
	// precedes, whenever abandonment occurs while the subscription is open. A
	// late exit of the abandoned call is never reported to subscribers, and
	// abandonment that races with or follows Shutdown teardown is reliably
	// reported only through Config.Observer, not Subscribe.
	EventWorkAbandoned
)

// String returns a stable lowercase label, or EventKind(n) for unknown values.
func (k EventKind) String() string {
	switch k {
	case EventCommitted:
		return "committed"
	case EventReloaded:
		return "reloaded"
	case EventModelProgress:
		return "model-progress"
	case EventProvisionalTruncated:
		return "provisional-truncated"
	case EventProvisionalDiscarded:
		return "provisional-discarded"
	case EventRunStage:
		return "run-stage"
	case EventRunPaused:
		return "run-paused"
	case EventRunEnded:
		return "run-ended"
	case EventCommitStatus:
		return "commit-status"
	case EventWorkAbandoned:
		return "work-abandoned"
	}
	return "EventKind(" + strconv.Itoa(int(k)) + ")"
}

// CommitSource attributes an EventCommitted or EventCommitStatus. It is a
// closed in-memory vocabulary.
type CommitSource int

const (
	// CommitSourceOutOfBand is a commit not made by a run or recovery, such as
	// SessionRuntime.Commit or the creation record.
	CommitSourceOutOfBand CommitSource = iota
	// CommitSourceRun is a commit made by the run identified by CommittedEvent.Run.
	CommitSourceRun
	// CommitSourceRecovery is a commit made by
	// SessionRuntime.CloseInterruptedRun to close out a foreign active run in
	// accepted history.
	CommitSourceRecovery
)

// String returns a stable lowercase label, or CommitSource(n) for unknown
// values.
func (s CommitSource) String() string {
	switch s {
	case CommitSourceOutOfBand:
		return "out-of-band"
	case CommitSourceRun:
		return "run"
	case CommitSourceRecovery:
		return "recovery"
	}
	return "CommitSource(" + strconv.Itoa(int(s)) + ")"
}

// Event is one subscription event: Kind selects exactly one non-nil payload.
// Committed and Reloaded carry durable accepted state; every other kind is
// runtime-local and provisional, never persisted and carrying no durable
// cursor. Each Next call returns a copy whose mutable fields the caller owns.
type Event struct {
	// Kind selects the payload.
	Kind EventKind
	// Committed is set for EventCommitted.
	Committed *CommittedEvent
	// Reloaded is set for EventReloaded.
	Reloaded *ReloadedEvent
	// ModelProgress is set for EventModelProgress.
	ModelProgress *ModelProgressEvent
	// ProvisionalTruncated is set for EventProvisionalTruncated.
	ProvisionalTruncated *ProvisionalTruncatedEvent
	// ProvisionalDiscarded is set for EventProvisionalDiscarded.
	ProvisionalDiscarded *ProvisionalDiscardedEvent
	// RunStage is set for EventRunStage.
	RunStage *RunStageEvent
	// RunPaused is set for EventRunPaused.
	RunPaused *RunPausedEvent
	// RunEnded is set for EventRunEnded.
	RunEnded *RunEndedEvent
	// CommitStatus is set for EventCommitStatus.
	CommitStatus *CommitStatusEvent
	// WorkAbandoned is set for EventWorkAbandoned.
	WorkAbandoned *WorkAbandonedEvent
}

// Summary returns one bounded diagnostic line: the kind label, structural
// metadata (sequences, counts, stages, classes, or modelexec.Progress.Summary),
// and non-zero scoped IDs (omitting run when request already carries its
// prefix), or "payload=missing" when Kind's payload is nil. EventWorkAbandoned
// also includes its deterministic Config.Clock-domain elapsed time
// (elapsed=<dur>). Records, delta text, tool arguments/outputs, and other
// payloads are omitted, and errors are reduced to err=true. Diagnostic-only,
// not a wire or parseable format; Event intentionally has no String method so
// fmt never renders payloads implicitly.
func (e Event) Summary() string {
	var w summaryfmt.Writer
	w.Write(e.Kind.String())
	switch e.Kind {
	case EventCommitted:
		summarizeCommittedEvent(&w, e.Committed)
	case EventReloaded:
		if e.Reloaded == nil {
			w.Field("payload", "missing")
			break
		}
		w.Field("head", commitSequence(e.Reloaded.Snapshot.Head().Sequence))
		w.Count("records", e.Reloaded.Snapshot.RecordCount())
	case EventModelProgress:
		if e.ModelProgress == nil {
			w.Field("payload", "missing")
			break
		}
		m := e.ModelProgress
		w.Byte(' ')
		w.Write(m.Progress.Summary())
		writeRunRequest(&w, m.RunID, m.RequestID)
	case EventProvisionalTruncated:
		if e.ProvisionalTruncated == nil {
			w.Field("payload", "missing")
			break
		}
		writeRunRequest(&w, e.ProvisionalTruncated.RunID, e.ProvisionalTruncated.RequestID)
	case EventProvisionalDiscarded:
		if e.ProvisionalDiscarded == nil {
			w.Field("payload", "missing")
			break
		}
		writeRunRequest(&w, e.ProvisionalDiscarded.RunID, e.ProvisionalDiscarded.RequestID)
	case EventRunStage:
		if e.RunStage == nil {
			w.Field("payload", "missing")
			break
		}
		r := e.RunStage
		w.Token("stage", r.Stage.String())
		writeRunRequest(&w, r.RunID, r.RequestID)
	case EventRunPaused:
		summarizeRunPausedEvent(&w, e.RunPaused)
	case EventRunEnded:
		summarizeRunEndedEvent(&w, e.RunEnded)
	case EventCommitStatus:
		summarizeCommitStatusEvent(&w, e.CommitStatus)
	case EventWorkAbandoned:
		summarizeWorkAbandonedEvent(&w, e.WorkAbandoned)
	}
	return w.String()
}

// CommittedEvent reports one locally applied accepted commit, including one
// accepted with a newer storage head. Successive events chain PrevHead to the
// previous Snapshot.Head until EventReloaded.
type CommittedEvent struct {
	// PrevHead is the head before this commit; read the new records with
	// Snapshot.RecordsBetween(PrevHead, Snapshot.Head()).
	PrevHead history.CommitRef
	// Snapshot is the immutable state pinned at the new head.
	Snapshot session.Snapshot
	// Source attributes the commit.
	Source CommitSource
	// Run is the committing run handle with CommitSourceRun, else nil.
	Run *Run
	// ReloadRequired reports that the commit applied locally but storage had
	// a newer head, so an explicit Reload is needed before further writes.
	ReloadRequired bool
}

// ReloadedEvent reports state replaced by an explicit Reload; it does not
// chain from the previous CommittedEvent.
type ReloadedEvent struct {
	// Snapshot is the reloaded state.
	Snapshot session.Snapshot
}

// ModelProgressEvent is one provisional streamed update of the active request.
// Unread updates for the same content part, call item, usage snapshot, or
// invocation status may be coalesced before delivery, and an unread status slot
// is dropped when superseded by a ContentDelta or CallDelta for the same
// request. See modelexec.Progress for status-clearing semantics.
type ModelProgressEvent struct {
	// Run is the streaming run handle.
	Run *Run
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the accepted request being answered.
	RequestID session.ModelRequestID
	// Progress is the detached update.
	Progress modelexec.Progress
}

// ProvisionalTruncatedEvent reports that the active request's provisional
// content/call stream froze (see ProvisionalInvocation.Truncated); the
// committed ModelResponse supersedes provisional output.
type ProvisionalTruncatedEvent struct {
	// Run is the streaming run handle.
	Run *Run
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the request whose provisional output truncated.
	RequestID session.ModelRequestID
}

// ProvisionalDiscardedEvent reports that the request's provisional output was
// proven not persisted: the invocation failed or was canceled, its outcome
// was uncapturable, or the outcome batch was rejected before any append. It
// is never sent when persistence is uncertain.
type ProvisionalDiscardedEvent struct {
	// Run is the streaming run handle.
	Run *Run
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the request whose provisional output is discarded.
	RequestID session.ModelRequestID
}

// RunStageEvent reports a run entering Stage.
type RunStageEvent struct {
	// Run is the run handle.
	Run *Run
	// RunID is the accepted run, or zero before its request commit is accepted.
	RunID session.RunID
	// RequestID is the accepted request, or zero before acceptance.
	RequestID session.ModelRequestID
	// Stage is the stage entered.
	Stage RunStage
}

// RunPausedEvent reports a run paused on unknown acceptance; Run.RetryCommit
// resumes it.
type RunPausedEvent struct {
	// Run is the run handle.
	Run *Run
	// RunID is the accepted run, or zero if its request commit is unresolved.
	RunID session.RunID
	// Stage is the paused commit stage.
	Stage RunStage
	// Result is the detached paused result.
	Result RunResult
	// Err matches session.ErrAcceptanceUnknown.
	Err error
}

// RunEndedEvent reports runtime termination of a run launch, as Run.Wait
// would report it. It is not proof that a persisted session.RunEnded record
// was written: Result.EndReason is empty when no closeout was accepted, such
// as after a failed request commit, ownership loss, or a commit refused by an
// already shut-down gate. A Shutdown closeout instead records
// session.RunEndedInterrupted, and Run.Cancel session.RunEndedCancelled.
type RunEndedEvent struct {
	// Run is the run handle.
	Run *Run
	// RunID is the accepted run, or zero if its request commit was never
	// accepted.
	RunID session.RunID
	// Result is the detached final result.
	Result RunResult
	// Err is the run's primary error, or nil.
	Err error
}

// WorkAbandonedEvent reports that already-admitted external work ignored
// cancellation past Config.SettlementTimeout or Shutdown's drain (see
// AbandonedWork.Reason) and the runtime stopped waiting for it; see
// AbandonedWork for the details and the exclusivity consequences.
type WorkAbandonedEvent struct {
	// Run is the run handle whose work was abandoned.
	Run *Run
	// Work identifies and describes the abandoned call.
	Work AbandonedWork
}

// --- Package-internal caller surface ---

// clone copies e's payload and detaches its mutable fields, so subscribers
// sharing one queued event never alias each other.
func (e Event) clone() Event {
	switch {
	case e.Committed != nil:
		c := *e.Committed
		e.Committed = &c
	case e.Reloaded != nil:
		c := *e.Reloaded
		e.Reloaded = &c
	case e.ModelProgress != nil:
		c := *e.ModelProgress
		c.Progress = c.Progress.Clone()
		e.ModelProgress = &c
	case e.ProvisionalTruncated != nil:
		c := *e.ProvisionalTruncated
		e.ProvisionalTruncated = &c
	case e.ProvisionalDiscarded != nil:
		c := *e.ProvisionalDiscarded
		e.ProvisionalDiscarded = &c
	case e.RunStage != nil:
		c := *e.RunStage
		e.RunStage = &c
	case e.RunPaused != nil:
		c := *e.RunPaused
		c.Result = c.Result.clone()
		e.RunPaused = &c
	case e.RunEnded != nil:
		c := *e.RunEnded
		c.Result = c.Result.clone()
		e.RunEnded = &c
	case e.CommitStatus != nil:
		c := e.CommitStatus.clone()
		e.CommitStatus = &c
	case e.WorkAbandoned != nil:
		c := *e.WorkAbandoned
		e.WorkAbandoned = &c
	}
	return e
}

// prunedBy reports whether e is removed by a structural event with scope.
func (e Event) prunedBy(scope pruneScope, request session.ModelRequestID) bool {
	if scope&pruneCommitStatus != 0 && e.Kind == EventCommitStatus {
		return true
	}
	if scope&pruneAllProgress != 0 {
		return e.progress(request, true)
	}
	if scope&pruneRequest != 0 {
		return e.progress(request, false)
	}
	return false
}

// --- File-private helpers ---

func summarizeCommitStatusEvent(w *summaryfmt.Writer, c *CommitStatusEvent) {
	if c == nil {
		w.Field("payload", "missing")
		return
	}
	w.Token("phase", c.Status.Phase.String())
	if c.Status.Attempt != 0 {
		w.Count("attempt", c.Status.Attempt)
	}
	if c.Status.MaxAttempts != 0 {
		w.Count("max-attempts", c.Status.MaxAttempts)
	}
	if !c.Status.NextAttemptAt.IsZero() {
		w.Field("next", c.Status.NextAttemptAt.UTC().Format(time.RFC3339Nano))
	}
	if c.Status.Proposal != (history.CommitRef{}) {
		w.Field("proposal", commitSequence(c.Status.Proposal.Sequence))
	}
	w.Token("source", c.Source.String())
	if c.Stage != RunStageInitial {
		w.Token("stage", c.Stage.String())
	}
	writeRunRequest(w, c.RunID, c.RequestID)
}

func summarizeCommittedEvent(w *summaryfmt.Writer, c *CommittedEvent) {
	if c == nil {
		w.Field("payload", "missing")
		return
	}
	w.Field("seq", commitSequence(c.PrevHead.Sequence)+"->"+commitSequence(c.Snapshot.Head().Sequence))
	w.Token("source", c.Source.String())
	if records, err := c.Snapshot.RecordsBetween(c.PrevHead, c.Snapshot.Head()); err == nil {
		n := 0
		for range records {
			n++
		}
		noun := "records"
		if n == 1 {
			noun = "record"
		}
		w.Write(" +")
		w.Write(strconv.Itoa(n))
		w.Byte(' ')
		w.Write(noun)
		w.Write(" (total=")
		w.Write(strconv.Itoa(c.Snapshot.RecordCount()))
		w.Byte(')')
	} else {
		w.Count("records", c.Snapshot.RecordCount())
	}
	if c.ReloadRequired {
		w.Field("reload-required", "true")
	}
}

// writeRunRequest appends non-zero run/request IDs, omitting run when request
// already carries the same run prefix.
func writeRunRequest(w *summaryfmt.Writer, runID session.RunID, reqID session.ModelRequestID) {
	if req := reqID.String(); req != "" {
		if run := runID.String(); run != "" && !runID.Equal(reqID.RunID()) {
			w.Field("run", run)
		}
		w.Field("request", req)
		return
	}
	if run := runID.String(); run != "" {
		w.Field("run", run)
	}
}

// summarizeWorkAbandonedEvent appends the most specific non-zero scoped ID
// (call, else request, else run); each already carries its parents' prefixes.
func summarizeWorkAbandonedEvent(w *summaryfmt.Writer, a *WorkAbandonedEvent) {
	if a == nil {
		w.Field("payload", "missing")
		return
	}
	k := a.Work
	w.Token("kind", k.Kind.String())
	w.Token("reason", k.Reason.String())
	w.Field("elapsed", k.Elapsed.String())
	switch {
	case k.CallID.String() != "":
		w.Field("call", k.CallID.String())
	case k.RequestID.String() != "":
		w.Field("request", k.RequestID.String())
	case k.RunID.String() != "":
		w.Field("run", k.RunID.String())
	}
}

func summarizeRunPausedEvent(w *summaryfmt.Writer, r *RunPausedEvent) {
	if r == nil {
		w.Field("payload", "missing")
		return
	}
	w.Token("stage", r.Stage.String())
	summarizeRunResult(w, r.Result)
	if r.Err != nil {
		w.Field("err", "true")
	}
	if run := r.RunID.String(); run != "" {
		w.Field("run", run)
	}
}

func summarizeRunEndedEvent(w *summaryfmt.Writer, r *RunEndedEvent) {
	if r == nil {
		w.Field("payload", "missing")
		return
	}
	summarizeRunResult(w, r.Result)
	if r.Err != nil {
		w.Field("err", "true")
	}
	if run := r.RunID.String(); run != "" {
		w.Field("run", run)
	}
}

// summarizeRunResult appends r's stage, counters, closed-vocabulary classes and
// reload flag. Request contents, commit results and error text are omitted.
func summarizeRunResult(w *summaryfmt.Writer, r RunResult) {
	w.Token("result-stage", r.Stage.String())
	w.Count("model-steps", r.ModelSteps)
	w.Count("tool-calls", r.ToolCalls)
	if r.EndReason != "" {
		w.Token("end-reason", string(r.EndReason))
	}
	if r.ResponseTerminal != "" {
		w.Token("terminal", string(r.ResponseTerminal))
	}
	if r.FailureClass != "" {
		w.Token("failure-class", string(r.FailureClass))
	}
	if r.ReloadRequired {
		w.Field("reload-required", "true")
	}
}

// commitSequence renders a commit sequence, with "none" for the zero reference.
func commitSequence(n int64) string {
	if n == 0 {
		return "none"
	}
	return strconv.FormatInt(n, 10)
}

// progress reports whether e is provisional progress for request (any
// request when all is true).
func (e Event) progress(request session.ModelRequestID, all bool) bool {
	switch {
	case e.ModelProgress != nil:
		return all || e.ModelProgress.RequestID == request
	case e.ProvisionalTruncated != nil:
		return all || e.ProvisionalTruncated.RequestID == request
	}
	return false
}
