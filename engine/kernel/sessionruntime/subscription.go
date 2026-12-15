package sessionruntime

import (
	"context"
	"strconv"
	"sync"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

const (
	// defaultSubscribeBuffer is SubscribeOptions.Buffer's zero-value default.
	defaultSubscribeBuffer = 256
	// defaultMaxPendingProgress caps the default MaxPendingProgress.
	defaultMaxPendingProgress = 128
)

// SubscribeOptions bounds one Subscription's in-memory queue.
type SubscribeOptions struct {
	// Buffer bounds queued events. Zero selects 256; negative is invalid.
	Buffer int
	// MaxPendingProgress bounds queued EventModelProgress and
	// EventProgressDropped events; beyond it the subscriber sheds progress
	// and later resynchronizes with one EventProgressDropped. Zero selects
	// min(128, Buffer/2); negative or a positive value >= Buffer is invalid,
	// so at least one slot is always reserved for structural events.
	MaxPendingProgress int
}

// resolve applies defaults and validates o.
func (o SubscribeOptions) resolve() (buffer, maxPending int, err error) {
	if o.Buffer < 0 || o.MaxPendingProgress < 0 {
		return 0, 0, resourcegroup.ErrInvalid
	}
	buffer = o.Buffer
	if buffer == 0 {
		buffer = defaultSubscribeBuffer
	}
	maxPending = o.MaxPendingProgress
	switch {
	case maxPending == 0:
		maxPending = min(defaultMaxPendingProgress, buffer/2)
	case maxPending >= buffer:
		return 0, 0, resourcegroup.ErrInvalid
	}
	return buffer, maxPending, nil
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
	// cache, or nil when no unresolved request has streamed progress.
	Provisional *ProvisionalResponse
}

// EventKind discriminates Event. It is a closed in-memory vocabulary.
type EventKind int

const (
	// EventCommitted reports one locally applied accepted commit.
	EventCommitted EventKind = iota
	// EventReloaded reports state replaced by an explicit Reload.
	EventReloaded
	// EventModelProgress delivers one provisional streamed update.
	EventModelProgress
	// EventProgressDropped replaces shed progress with a coalesced snapshot.
	EventProgressDropped
	// EventProvisionalDiscarded reports that the active request's provisional
	// output was proven not persisted.
	EventProvisionalDiscarded
	// EventRunStage reports a run entering a stage.
	EventRunStage
	// EventRunPaused reports a run paused on unknown acceptance.
	EventRunPaused
	// EventRunEnded reports a run launch terminating.
	EventRunEnded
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
	case EventProgressDropped:
		return "progress-dropped"
	case EventProvisionalDiscarded:
		return "provisional-discarded"
	case EventRunStage:
		return "run-stage"
	case EventRunPaused:
		return "run-paused"
	case EventRunEnded:
		return "run-ended"
	}
	return "EventKind(" + strconv.Itoa(int(k)) + ")"
}

// CommitSource attributes an EventCommitted. It is a closed in-memory
// vocabulary.
type CommitSource int

const (
	// CommitSourceOutOfBand is a commit not made by a run, such as
	// SessionRuntime.Commit or the creation record.
	CommitSourceOutOfBand CommitSource = iota
	// CommitSourceRun is a commit made by the run identified by LaunchID.
	CommitSourceRun
)

// String returns a stable lowercase label, or CommitSource(n) for unknown
// values.
func (s CommitSource) String() string {
	switch s {
	case CommitSourceOutOfBand:
		return "out-of-band"
	case CommitSourceRun:
		return "run"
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
	// ProgressDropped is set for EventProgressDropped.
	ProgressDropped *ProgressDroppedEvent
	// ProvisionalDiscarded is set for EventProvisionalDiscarded.
	ProvisionalDiscarded *ProvisionalDiscardedEvent
	// RunStage is set for EventRunStage.
	RunStage *RunStageEvent
	// RunPaused is set for EventRunPaused.
	RunPaused *RunPausedEvent
	// RunEnded is set for EventRunEnded.
	RunEnded *RunEndedEvent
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
	case e.ProgressDropped != nil:
		c := *e.ProgressDropped
		if c.Provisional != nil {
			p := c.Provisional.Clone()
			c.Provisional = &p
		}
		e.ProgressDropped = &c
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
	}
	return e
}

// progress reports whether e is provisional progress for request (any
// request when all is true).
func (e Event) progress(request session.ModelRequestID, all bool) bool {
	switch {
	case e.ModelProgress != nil:
		return all || e.ModelProgress.RequestID == request
	case e.ProgressDropped != nil:
		return all || e.ProgressDropped.RequestID == request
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
	// LaunchID is the committing run with CommitSourceRun, else zero.
	LaunchID LaunchID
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
type ModelProgressEvent struct {
	// LaunchID is the streaming run launch.
	LaunchID LaunchID
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the accepted request being answered.
	RequestID session.ModelRequestID
	// Progress is the detached update.
	Progress modelexec.Progress
}

// ProgressDroppedEvent replaces progress this subscriber shed while it lagged.
// The subscriber should replace, not extend, its provisional buffer with
// Provisional, which covers coalesced updates within Config.Session.Policy.PayloadLimits
// through the latest update covered by this resync; if Truncated, items are
// incomplete until the outcome commits.
type ProgressDroppedEvent struct {
	// LaunchID is the streaming run launch.
	LaunchID LaunchID
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the accepted request being answered.
	RequestID session.ModelRequestID
	// Count is the number of progress updates this event replaces.
	Count uint64
	// Provisional is the coalesced provisional snapshot; if Truncated, its
	// items are incomplete until the outcome commits.
	Provisional *ProvisionalResponse
}

// ProvisionalDiscardedEvent reports that the request's provisional output was
// proven not persisted: the invocation failed or was canceled, its outcome
// was uncapturable, or the outcome batch was rejected before any append. It
// is never sent when persistence is uncertain.
type ProvisionalDiscardedEvent struct {
	// LaunchID is the streaming run launch.
	LaunchID LaunchID
	// RunID is the accepted run.
	RunID session.RunID
	// RequestID is the request whose provisional output is discarded.
	RequestID session.ModelRequestID
}

// RunStageEvent reports a run entering Stage.
type RunStageEvent struct {
	// LaunchID is the run launch.
	LaunchID LaunchID
	// RunID is the accepted run, or zero before its request commit is accepted.
	RunID session.RunID
	// RequestID is the accepted request, or zero before acceptance.
	RequestID session.ModelRequestID
	// Stage is the stage entered.
	Stage RunStage
}

// RunPausedEvent reports a run paused on unknown acceptance; Run.Retry
// resumes it.
type RunPausedEvent struct {
	// LaunchID is the run launch.
	LaunchID LaunchID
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
// as after a failed request commit or ownership loss.
type RunEndedEvent struct {
	// LaunchID is the run launch.
	LaunchID LaunchID
	// RunID is the accepted run, or zero if its request commit was never
	// accepted.
	RunID session.RunID
	// Result is the detached final result.
	Result RunResult
	// Err is the run's primary error, or nil.
	Err error
}

// Subscription is one pull-based, bounded, session-scoped event stream from
// SessionRuntime.Subscribe. Events arrive in causal FIFO order. It is safe for
// concurrent use; Close may race Next. A nil or zero Subscription is inert.
//
// Lock order is SessionRuntime.mu before mu; mu is a leaf lock and its holder
// never acquires SessionRuntime.mu.
type Subscription struct {
	rt         *SessionRuntime
	buffer     int
	maxPending int
	// notify is 1-buffered so wakeups never block publishers.
	notify chan struct{}

	mu    sync.Mutex
	queue []Event
	// head is the index of the next unread event in queue; compacting on drain
	// or half-capacity avoids reallocating the backing slice during streaming.
	head int
	// closed is set by Close, lagged on structural overflow, and shutdown
	// once Shutdown finishes draining; each stops further enqueueing.
	closed, lagged, shutdown bool
	// pendingProgress counts queued progress and progress-dropped events.
	pendingProgress int
	// shedding drops progress for shedRequest, counting it in shedCount,
	// until a resync fits. shedWaitDrain defers that resync until Next has
	// made room after shedding began.
	shedding, shedWaitDrain bool
	shedRequest             session.ModelRequestID
	shedCount               uint64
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
	buffer, maxPending, err := opts.resolve()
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
	sub := &Subscription{rt: r, buffer: buffer, maxPending: maxPending, notify: make(chan struct{}, 1)}
	r.subs[sub] = struct{}{}
	return st, sub, nil
}

// pruneScope selects which queued progress a structural event makes obsolete.
type pruneScope int

const (
	pruneNone pruneScope = iota
	pruneRequest
	pruneAll
)

// publishLocked enqueues a structural event to every subscriber, dropping
// any that lag. r.mu must be held.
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

// publishProgressLocked enqueues provisional progress to every subscriber.
// prov is the cache that already includes ev's update; its snapshot is built at
// most once across all resynchronizing subscribers because Next clones on read.
// r.mu must be held.
func (r *SessionRuntime) publishProgressLocked(ev Event, prov *provisionalBuilder) {
	var snap *ProvisionalResponse
	snapshot := func() *ProvisionalResponse {
		if snap == nil {
			snap = prov.snapshot()
		}
		return snap
	}
	for sub := range r.subs {
		sub.mu.Lock()
		sub.enqueueProgressLocked(ev, snapshot)
		sub.mu.Unlock()
	}
}

// flushSheddingLocked emits one EventProgressDropped resync to any subscriber
// still shedding for prov's request before an outcome commit pauses, so
// existing subscribers see the same frozen provisional tip as a fresh Subscribe
// while the run waits for Run.Retry. r.mu must be held.
func (r *SessionRuntime) flushSheddingLocked(prov *provisionalBuilder) {
	var snap *ProvisionalResponse
	for sub := range r.subs {
		sub.mu.Lock()
		if !sub.closed && !sub.lagged && !sub.shutdown && sub.shedding && sub.shedRequest == prov.requestID && sub.progressRoomLocked() {
			if snap == nil {
				snap = prov.snapshot()
			}
			sub.pushLocked(Event{Kind: EventProgressDropped, ProgressDropped: &ProgressDroppedEvent{
				LaunchID: prov.launchID, RunID: prov.requestID.RunID(), RequestID: prov.requestID,
				Count: sub.shedCount, Provisional: snap,
			}})
			sub.pendingProgress++
			sub.resetShedLocked()
			sub.wakeLocked()
		}
		sub.mu.Unlock()
	}
}

// wakeLocked signals a waiting Next without blocking.
func (s *Subscription) wakeLocked() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// lenLocked returns the number of unread queued events.
func (s *Subscription) lenLocked() int { return len(s.queue) - s.head }

// progressRoomLocked reports whether one progress or resync event fits while
// preserving at least one slot for structural events.
func (s *Subscription) progressRoomLocked() bool {
	return s.pendingProgress < s.maxPending && s.lenLocked() < s.buffer-1
}

// pushLocked appends ev to the queue, compacting consumed head slots first when
// needed so steady-state streaming reuses its backing slice.
func (s *Subscription) pushLocked(ev Event) {
	if s.head > 0 && len(s.queue) == cap(s.queue) {
		n := copy(s.queue, s.queue[s.head:])
		clear(s.queue[n:])
		s.queue = s.queue[:n]
		s.head = 0
	}
	s.queue = append(s.queue, ev)
}

// popLocked removes and returns the front event, zeroing the slot for GC.
func (s *Subscription) popLocked() Event {
	ev := s.queue[s.head]
	s.queue[s.head] = Event{}
	s.head++
	if s.head == len(s.queue) {
		s.queue = s.queue[:0]
		s.head = 0
	}
	return ev
}

// resetShedLocked leaves shedding mode.
func (s *Subscription) resetShedLocked() {
	s.shedding, s.shedWaitDrain, s.shedCount, s.shedRequest = false, false, 0, session.ModelRequestID{}
}

// pruneLocked removes queued progress for request (or all progress) in place
// and returns how many updates the removed events represented.
func (s *Subscription) pruneLocked(request session.ModelRequestID, all bool) uint64 {
	var updates uint64
	kept := s.queue[:0]
	for _, ev := range s.queue[s.head:] {
		if !ev.progress(request, all) {
			kept = append(kept, ev)
			continue
		}
		s.pendingProgress--
		if ev.ProgressDropped != nil {
			updates += ev.ProgressDropped.Count
		} else {
			updates++
		}
	}
	clear(s.queue[len(kept):])
	s.queue = kept
	s.head = 0
	return updates
}

// enqueueProgressLocked queues one progress event, or enters shedding (pruning
// queued progress for that request, bounded by Buffer) and drops subsequent
// updates in O(1) while the subscriber lags, resynchronizing with one
// EventProgressDropped once room returns. It never blocks or fails the
// publisher.
func (s *Subscription) enqueueProgressLocked(ev Event, snapshot func() *ProvisionalResponse) {
	if s.closed || s.lagged || s.shutdown {
		return
	}
	mp := ev.ModelProgress
	request := mp.RequestID
	if s.shedding && s.shedRequest != request {
		s.resetShedLocked()
	}
	room := s.progressRoomLocked()
	switch {
	case s.shedding && !s.shedWaitDrain && room:
		s.pushLocked(Event{Kind: EventProgressDropped, ProgressDropped: &ProgressDroppedEvent{
			LaunchID: mp.LaunchID, RunID: mp.RunID, RequestID: request,
			Count: s.shedCount + 1, Provisional: snapshot(),
		}})
		s.pendingProgress++
		s.resetShedLocked()
		s.wakeLocked()
	case s.shedding:
		s.shedCount++
	case !room:
		s.shedCount = s.pruneLocked(request, false) + 1
		s.shedding, s.shedWaitDrain, s.shedRequest = true, true, request
	default:
		s.pushLocked(ev)
		s.pendingProgress++
		s.wakeLocked()
	}
}

// enqueueStructuralLocked first prunes progress made obsolete by ev, then
// queues it. If ev still does not fit, the subscriber is marked lagged and
// emptied, and remove reports that the caller must unregister it.
func (s *Subscription) enqueueStructuralLocked(ev Event, scope pruneScope, request session.ModelRequestID) (remove bool) {
	if s.closed || s.lagged || s.shutdown {
		return false
	}
	if scope != pruneNone {
		s.pruneLocked(request, scope == pruneAll)
		if scope == pruneAll || s.shedRequest == request {
			s.resetShedLocked()
		}
	}
	if s.lenLocked() >= s.buffer {
		s.lagged = true
		s.queue = nil
		s.head = 0
		s.pendingProgress = 0
		s.resetShedLocked()
		s.wakeLocked()
		return true
	}
	s.pushLocked(ev)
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
	if s.lenLocked() > 0 {
		ev = s.popLocked()
		if ev.ModelProgress != nil || ev.ProgressDropped != nil {
			s.pendingProgress--
		}
		if s.shedding && s.shedWaitDrain && s.progressRoomLocked() {
			s.shedWaitDrain = false
		}
		return ev, true, nil
	}
	if s.shedding && s.shedWaitDrain && s.progressRoomLocked() {
		s.shedWaitDrain = false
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
// structural overflow, both before any queued event. Otherwise queued events
// drain first; then it returns resourcegroup.ErrGroupShuttingDown after
// Shutdown or the ownership context's error after lease loss. If ctx ends
// first it returns ctx.Err() and leaves the subscription open. A nil or zero
// receiver or nil ctx returns resourcegroup.ErrInvalid.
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
	s.pendingProgress = 0
	s.resetShedLocked()
	s.wakeLocked()
	s.mu.Unlock()
}
