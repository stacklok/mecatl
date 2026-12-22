package sessionruntime

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

const (
	// defaultSubscribeBuffer is SubscribeOptions.Buffer's zero-value default.
	defaultSubscribeBuffer = 256
	// initialRingCap caps initial ring-buffer allocation until demand grows.
	initialRingCap = 16
)

// SubscribeOptions bounds one Subscription's in-memory queue.
type SubscribeOptions struct {
	// Buffer bounds queued events. Unread EventModelProgress deltas (by
	// item/part/usage/status key, with unread status slots removed when
	// superseded by a content or call delta) and unread EventCommitStatus
	// updates (by singleton commit-status key) in the contiguous queue tail
	// coalesce in place; when Buffer still fills, the subscriber closes with
	// ErrSubscriberLagged. Zero selects 256; negative is invalid.
	Buffer int
}

// resolve applies defaults and validates o.
func (o SubscribeOptions) resolve() (int, error) {
	if o.Buffer < 0 {
		return 0, resourcegroup.ErrInvalid
	}
	if o.Buffer == 0 {
		return defaultSubscribeBuffer, nil
	}
	return o.Buffer, nil
}

// SubscribeState is the state atomically captured when a Subscription
// registers: every later change is delivered by its Next, with no gap and no
// duplicate.
type SubscribeState struct {
	// Snapshot is the latest locally applied accepted state, equal to what
	// SessionRuntime.Snapshot returned at that instant.
	Snapshot session.Snapshot
	// ActiveRun is the owned driving or paused run, or nil.
	ActiveRun *Run
	// Provisional is a detached copy of the active request's provisional tip
	// cache, or nil when no unresolved request has active items, usage,
	// truncation, or trouble status.
	Provisional *ProvisionalInvocation
	// CommitStatus is a detached copy of the active automatic storage-commit
	// retry status (CommitStatusWaitingRetry or CommitStatusRetrying), or nil
	// when no automatic commit retry is active.
	CommitStatus *CommitStatusEvent
}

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
	// content/call stream hit PayloadLimits or a branch/kind conflict and froze;
	// further content/call EventModelProgress updates are suppressed while
	// UsageSnapshot and Status updates continue (see ProvisionalInvocation).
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
	// (coalesced in place in the unread queue tail and pruned on structural
	// resolution).
	EventCommitStatus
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
}

// Summary returns one line of bounded diagnostic text: the kind label then the
// action/branch metadata followed by any non-zero scoped IDs on the right (or
// "payload=missing" when the payload Kind selects is nil; the zero Event reads
// "committed payload=missing"). When a request ID is present under the event's
// run, only request=<id> is emitted because it already carries the run prefix.
// Committed and Reloaded report commit sequence numbers and record counts, never
// records; model progress is summarized by modelexec.Progress.Summary; commit
// status reports phase, counters, next-attempt instant, proposal sequence,
// source, and stage; run events report stage, counters, end reason,
// failure/terminal classes and accepted IDs. Error values are reduced to
// err=true because their text is unbounded. Delta text, tool arguments, outputs
// and all other payloads are omitted. The text is diagnostic-only, neither a
// wire nor a parseable format. Event deliberately has no String method, so fmt
// never renders its payloads implicitly.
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
	}
	return w.String()
}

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
// content/call stream hit Config.Session.Policy.PayloadLimits or a branch/kind
// conflict and froze. No further content or call EventModelProgress updates
// arrive for this request; UsageSnapshot and Status updates continue (see
// ProvisionalInvocation), and the committed ModelResponse supersedes
// provisional output.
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

// progressKind discriminates unread tail-coalescing keys in Subscription.
type progressKind uint8

const (
	progressContent progressKind = iota + 1
	progressCall
	progressUsage
	progressStatus
	progressCommitStatus
)

// progressKey identifies one coalescing progress slot within the unread tail.
type progressKey struct {
	kind      progressKind
	itemIndex int
	partIndex int
}

// queuedEvent is one ring-buffer slot. For EventModelProgress entries, key is
// non-zero and text or args holds the subscriber-owned append buffer until pop.
type queuedEvent struct {
	ev   Event
	key  progressKey
	text *strings.Builder
	args []byte
}

// Subscription is one pull-based, bounded, session-scoped event stream from
// SessionRuntime.Subscribe. Events arrive in causal FIFO order. It is safe for
// concurrent use; Close may race Next. A nil or zero Subscription is inert.
//
// Lock order is SessionRuntime.mu before mu; mu is a leaf lock and its holder
// never acquires SessionRuntime.mu.
type Subscription struct {
	rt     *SessionRuntime
	buffer int
	// notify is 1-buffered so wakeups never block publishers.
	notify chan struct{}

	mu sync.Mutex
	// queue is a ring buffer growing up to buffer slots; head is the oldest
	// unread index and count is the number of live entries.
	queue []queuedEvent
	head  int
	count int
	// tail indexes unread EventModelProgress slots after the latest structural
	// event so slow subscribers receive coalesced deltas in O(delta) time.
	tail map[progressKey]int
	// closed is set by Close, lagged on buffer overflow, and shutdown once
	// Shutdown finishes draining; each stops further enqueueing.
	closed, lagged, shutdown bool
}

// Subscribe atomically captures the current SubscribeState and registers a
// Subscription that receives every later event. It never blocks on storage
// or invocation. Close the Subscription when done. It returns
// resourcegroup.ErrInvalid for a nil or zero receiver or invalid opts,
// resourcegroup.ErrGroupShuttingDown after Shutdown, and the ownership
// context's error after lease loss.
func (r *SessionRuntime) Subscribe(opts SubscribeOptions) (SubscribeState, *Subscription, error) {
	if !r.valid() {
		return SubscribeState{}, nil, resourcegroup.ErrInvalid
	}
	buffer, err := opts.resolve()
	if err != nil {
		return SubscribeState{}, nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ownedLocked(); err != nil {
		return SubscribeState{}, nil, err
	}
	st := SubscribeState{Snapshot: r.published}
	if r.mode == modeRun && r.run != nil {
		st.ActiveRun = r.run
	}
	if r.provisional != nil {
		st.Provisional = r.provisional.snapshot()
	}
	if r.commitStatus != nil {
		cs := r.commitStatus.clone()
		st.CommitStatus = &cs
	}
	sub := &Subscription{rt: r, buffer: buffer, notify: make(chan struct{}, 1)}
	r.subs[sub] = struct{}{}
	return st, sub, nil
}

// pruneScope selects which queued ephemeral events a structural event makes
// obsolete.
type pruneScope uint8

const (
	pruneNone         pruneScope = 0
	pruneRequest      pruneScope = 1 << iota // prune model progress + truncated for request
	pruneAllProgress                         // prune all model progress + truncated
	pruneCommitStatus                        // prune all EventCommitStatus
	pruneAll          = pruneAllProgress | pruneCommitStatus
)

// publishLocked enqueues a structural or non-coalescing event to every
// subscriber, dropping any that lag. r.mu must be held.
func (r *SessionRuntime) publishLocked(ev Event, scope pruneScope, request session.ModelRequestID) {
	for sub := range r.subs {
		sub.mu.Lock()
		remove := sub.enqueueStructuralLocked(ev, scope, request)
		sub.mu.Unlock()
		if remove {
			delete(r.subs, sub)
		}
	}
}

// publishProgressLocked enqueues one EventModelProgress to every subscriber,
// coalescing into unread tail slots and dropping any subscriber whose buffer
// overflows. r.mu must be held.
func (r *SessionRuntime) publishProgressLocked(ev Event) {
	for sub := range r.subs {
		sub.mu.Lock()
		remove := sub.enqueueProgressLocked(ev)
		sub.mu.Unlock()
		if remove {
			delete(r.subs, sub)
		}
	}
}

// publishCommitStatusLocked enqueues one EventCommitStatus to every subscriber,
// coalescing in place into the singleton unread tail slot and dropping any
// subscriber whose buffer overflows. r.mu must be held.
func (r *SessionRuntime) publishCommitStatusLocked(ev Event) {
	for sub := range r.subs {
		sub.mu.Lock()
		remove := sub.enqueueCommitStatusLocked(ev)
		sub.mu.Unlock()
		if remove {
			delete(r.subs, sub)
		}
	}
}

// wakeLocked signals a waiting Next without blocking.
func (s *Subscription) wakeLocked() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// markLaggedLocked marks s overflowed and releases its queued storage.
func (s *Subscription) markLaggedLocked() {
	s.lagged = true
	s.queue = nil
	s.head = 0
	s.count = 0
	s.tail = nil
	s.wakeLocked()
}

// pushLocked appends item to the ring buffer, growing up to s.buffer when
// needed, and returns the slot index where item was stored.
func (s *Subscription) pushLocked(item queuedEvent) int {
	if s.count == len(s.queue) {
		oldLen := len(s.queue)
		newCap := min(s.buffer, max(oldLen*2, initialRingCap))
		grown := make([]queuedEvent, newCap)
		if s.count > 0 {
			n := copy(grown, s.queue[s.head:])
			copy(grown[n:], s.queue[:s.head])
			for k, idx := range s.tail {
				s.tail[k] = (idx - s.head + oldLen) % oldLen
			}
		}
		s.queue = grown
		s.head = 0
	}
	idx := (s.head + s.count) % len(s.queue)
	s.queue[idx] = item
	s.count++
	return idx
}

// popLocked removes and returns the front event, zeroing its slot for GC and
// finalizing any coalesced text or argument buffer.
func (s *Subscription) popLocked() Event {
	idx := s.head
	item := s.queue[idx]
	s.queue[idx] = queuedEvent{}
	s.count--
	if s.count == 0 {
		s.head = 0
	} else {
		s.head = (s.head + 1) % len(s.queue)
	}
	if item.key != (progressKey{}) && s.tail[item.key] == idx {
		delete(s.tail, item.key)
	}
	if item.text != nil {
		item.ev.ModelProgress.Progress.ContentDelta.Text = item.text.String()
	}
	if item.key.kind == progressCall {
		item.ev.ModelProgress.Progress.CallDelta.Arguments = item.args
	}
	return item.ev
}

// pruneLocked removes queued ephemeral events selected by scope in place,
// preserving ring order and clearing tail coalescing state.
func (s *Subscription) pruneLocked(scope pruneScope, request session.ModelRequestID) {
	if s.count == 0 {
		clear(s.tail)
		return
	}
	capQ := len(s.queue)
	kept := 0
	for i := range s.count {
		src := (s.head + i) % capQ
		item := s.queue[src]
		if item.ev.prunedBy(scope, request) {
			continue
		}
		dst := (s.head + kept) % capQ
		if dst != src {
			s.queue[dst] = item
		}
		kept++
	}
	for i := kept; i < s.count; i++ {
		s.queue[(s.head+i)%capQ] = queuedEvent{}
	}
	s.count = kept
	if s.count == 0 {
		s.head = 0
	}
	clear(s.tail)
}

// removeSlotLocked removes the live ring-buffer entry at physical index
// removeIdx, shifting subsequent live entries left by one slot and updating
// any affected s.tail indices so ring order and tail pointers stay consistent.
func (s *Subscription) removeSlotLocked(removeIdx int) {
	capQ := len(s.queue)
	pos := (removeIdx - s.head + capQ) % capQ
	removed := s.queue[removeIdx]
	if removed.key != (progressKey{}) && s.tail[removed.key] == removeIdx {
		delete(s.tail, removed.key)
	}
	for i := pos + 1; i < s.count; i++ {
		src := (s.head + i) % capQ
		dst := (s.head + i - 1) % capQ
		item := s.queue[src]
		s.queue[dst] = item
		if item.key != (progressKey{}) && s.tail[item.key] == src {
			s.tail[item.key] = dst
		}
	}
	s.queue[(s.head+s.count-1)%capQ] = queuedEvent{}
	s.count--
	if s.count == 0 {
		s.head = 0
	}
}

// progressKeyFor derives the unread tail-coalescing key for p.
func progressKeyFor(p modelexec.Progress) progressKey {
	switch {
	case p.ContentDelta != nil:
		return progressKey{kind: progressContent, itemIndex: p.ContentDelta.ItemIndex, partIndex: p.ContentDelta.PartIndex}
	case p.CallDelta != nil:
		return progressKey{kind: progressCall, itemIndex: p.CallDelta.ItemIndex}
	case p.UsageSnapshot != nil:
		return progressKey{kind: progressUsage}
	default:
		return progressKey{kind: progressStatus}
	}
}

// enqueueProgressLocked coalesces ev into an existing unread tail slot for the
// same request and key when possible, or pushes a new subscriber-owned slot.
// When ev is a ContentDelta or CallDelta, any superseded unread progressStatus
// slot for the same request is removed first so causal clear ordering cannot
// invert across coalesced slots. On buffer overflow it marks s lagged and
// returns remove=true.
func (s *Subscription) enqueueProgressLocked(ev Event) (remove bool) {
	if s.closed || s.lagged || s.shutdown {
		return false
	}
	mp := ev.ModelProgress
	key := progressKeyFor(mp.Progress)
	if key.kind == progressContent || key.kind == progressCall {
		if statusIdx, ok := s.tail[progressKey{kind: progressStatus}]; ok &&
			s.queue[statusIdx].ev.ModelProgress.RequestID == mp.RequestID {
			s.removeSlotLocked(statusIdx)
		}
	}
	if s.coalesceTailLocked(key, mp) {
		return false
	}
	if s.count >= s.buffer {
		s.markLaggedLocked()
		return true
	}
	idx := s.pushLocked(newQueuedProgress(key, mp))
	if s.tail == nil {
		s.tail = map[progressKey]int{}
	}
	s.tail[key] = idx
	s.wakeLocked()
	return false
}

// coalesceTailLocked merges mp into an existing unread tail slot for the same
// request and key, returning true when coalesced in place.
func (s *Subscription) coalesceTailLocked(key progressKey, mp *ModelProgressEvent) bool {
	idx, ok := s.tail[key]
	if !ok {
		return false
	}
	slot := &s.queue[idx]
	if slot.ev.ModelProgress.RequestID != mp.RequestID {
		return false
	}
	switch key.kind {
	case progressContent:
		d := mp.Progress.ContentDelta
		if slot.ev.ModelProgress.Progress.ContentDelta.Kind != d.Kind {
			return false
		}
		slot.text.WriteString(d.Text)
		return true
	case progressCall:
		d := mp.Progress.CallDelta
		c := slot.ev.ModelProgress.Progress.CallDelta
		if d.ProviderCallID != "" {
			c.ProviderCallID = d.ProviderCallID
		}
		if d.Name != "" {
			c.Name = d.Name
		}
		slot.args = append(slot.args, d.Arguments...)
		return true
	case progressUsage:
		u := mp.Progress.UsageSnapshot.Clone()
		slot.ev.ModelProgress.Progress.UsageSnapshot = &u
		return true
	case progressStatus:
		st := mp.Progress.Status.Clone()
		slot.ev.ModelProgress.Progress.Status = &st
		return true
	default:
		return false
	}
}

// newQueuedProgress detaches mp into a subscriber-owned ring-buffer slot.
func newQueuedProgress(key progressKey, mp *ModelProgressEvent) queuedEvent {
	qe := queuedEvent{key: key}
	mpCopy := *mp
	switch key.kind {
	case progressContent:
		d := *mp.Progress.ContentDelta
		var b strings.Builder
		b.WriteString(d.Text)
		d.Text = ""
		mpCopy.Progress = modelexec.Progress{ContentDelta: &d}
		qe.text = &b
	case progressCall:
		d := *mp.Progress.CallDelta
		qe.args = bytes.Clone(d.Arguments)
		d.Arguments = nil
		mpCopy.Progress = modelexec.Progress{CallDelta: &d}
	case progressUsage:
		u := mp.Progress.UsageSnapshot.Clone()
		mpCopy.Progress = modelexec.Progress{UsageSnapshot: &u}
	case progressStatus:
		st := mp.Progress.Status.Clone()
		mpCopy.Progress = modelexec.Progress{Status: &st}
	}
	qe.ev = Event{Kind: EventModelProgress, ModelProgress: &mpCopy}
	return qe
}

// enqueueCommitStatusLocked coalesces ev into the singleton unread tail slot
// for EventCommitStatus when present, or pushes a new subscriber-owned slot.
// On buffer overflow it marks s lagged and returns remove=true.
func (s *Subscription) enqueueCommitStatusLocked(ev Event) (remove bool) {
	if s.closed || s.lagged || s.shutdown {
		return false
	}
	key := progressKey{kind: progressCommitStatus}
	cs := ev.CommitStatus.clone()
	if idx, ok := s.tail[key]; ok {
		s.queue[idx].ev = Event{Kind: EventCommitStatus, CommitStatus: &cs}
		return false
	}
	if s.count >= s.buffer {
		s.markLaggedLocked()
		return true
	}
	idx := s.pushLocked(queuedEvent{
		ev:  Event{Kind: EventCommitStatus, CommitStatus: &cs},
		key: key,
	})
	if s.tail == nil {
		s.tail = map[progressKey]int{}
	}
	s.tail[key] = idx
	s.wakeLocked()
	return false
}

// enqueueStructuralLocked first prunes progress made obsolete by ev, closes
// any open progress-coalescing tail, and then queues ev. If ev still does not
// fit, the subscriber is marked lagged and emptied, and remove reports that the
// caller must unregister it.
func (s *Subscription) enqueueStructuralLocked(ev Event, scope pruneScope, request session.ModelRequestID) (remove bool) {
	if s.closed || s.lagged || s.shutdown {
		return false
	}
	if scope != pruneNone {
		s.pruneLocked(scope, request)
	} else {
		clear(s.tail)
	}
	if s.count >= s.buffer {
		s.markLaggedLocked()
		return true
	}
	s.pushLocked(queuedEvent{ev: ev})
	s.wakeLocked()
	return false
}

// shutdownLocked ends delivery after Shutdown's drain; queued events remain
// readable. Caller holds SessionRuntime.mu.
func (s *Subscription) shutdownLocked() {
	s.mu.Lock()
	s.shutdown = true
	s.wakeLocked()
	s.mu.Unlock()
}

// tryNextLocked attempts one non-blocking dequeue or terminal check under s.mu.
// ready is true when ev or err settles Next without waiting.
func (s *Subscription) tryNextLocked(ctx, owned context.Context) (ev Event, ready bool, err error) {
	switch {
	case s.closed:
		return Event{}, true, ErrSubscriptionClosed
	case s.lagged:
		return Event{}, true, ErrSubscriberLagged
	}
	if s.count > 0 {
		return s.popLocked(), true, nil
	}
	switch {
	case s.shutdown:
		return Event{}, true, resourcegroup.ErrGroupShuttingDown
	case owned.Err() != nil:
		return Event{}, true, owned.Err()
	case ctx.Err() != nil:
		return Event{}, true, ctx.Err()
	}
	return Event{}, false, nil
}

// Next returns the next event, blocking until one is queued or ctx ends. It
// returns ErrSubscriptionClosed after Close and ErrSubscriberLagged after a
// buffer overflow, both before any queued event. Otherwise queued events drain
// first; then it returns resourcegroup.ErrGroupShuttingDown after Shutdown or
// the ownership context's error after lease loss. If ctx ends first it returns
// ctx.Err() and leaves the subscription open. A nil or zero receiver or nil ctx
// returns resourcegroup.ErrInvalid.
func (s *Subscription) Next(ctx context.Context) (Event, error) {
	if s == nil || s.rt == nil || ctx == nil {
		return Event{}, resourcegroup.ErrInvalid
	}
	owned := s.rt.handle.Context()
	for {
		s.mu.Lock()
		ev, ready, err := s.tryNextLocked(ctx, owned)
		s.mu.Unlock()
		if ready {
			if err != nil {
				return Event{}, err
			}
			// EventModelProgress and EventCommitStatus slots are already
			// subscriber-owned on enqueue.
			if ev.Kind == EventModelProgress || ev.Kind == EventCommitStatus {
				return ev, nil
			}
			return ev.clone(), nil
		}
		select {
		case <-s.notify:
		case <-owned.Done():
		case <-ctx.Done():
			return Event{}, ctx.Err()
		}
	}
}

// Close unregisters the subscription and discards its queue; Next then
// returns ErrSubscriptionClosed. It is idempotent, safe concurrently with
// Next, and a no-op on a nil or zero receiver.
func (s *Subscription) Close() {
	if s == nil || s.rt == nil {
		return
	}
	r := s.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs, s)
	s.mu.Lock()
	s.closed = true
	s.queue = nil
	s.head = 0
	s.count = 0
	s.tail = nil
	s.wakeLocked()
	s.mu.Unlock()
}
