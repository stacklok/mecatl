package sessionruntime

import (
	"bytes"
	"context"
	"strings"
	"sync"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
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

// Subscription is one pull-based, bounded, session-scoped event stream from
// SessionRuntime.Subscribe. Events arrive in causal FIFO order. It is safe for
// concurrent use; Close may race Next. A nil or zero Subscription is inert.
type Subscription struct {
	rt     *SessionRuntime
	buffer int
	// notify is 1-buffered so wakeups never block publishers.
	notify chan struct{}

	// mu is a leaf lock; acquire only after SessionRuntime.mu.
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

// --- Package-internal caller surface ---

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

// shutdownLocked ends delivery after Shutdown's drain; queued events remain
// readable. Caller holds SessionRuntime.mu.
func (s *Subscription) shutdownLocked() {
	s.mu.Lock()
	s.shutdown = true
	s.wakeLocked()
	s.mu.Unlock()
}

// --- File-private state and helpers ---

const (
	// defaultSubscribeBuffer is SubscribeOptions.Buffer's zero-value default.
	defaultSubscribeBuffer = 256
	// initialRingCap caps initial ring-buffer allocation until demand grows.
	initialRingCap = 16
)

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

// enqueueProgressLocked coalesces ev into the unread tail or pushes a new slot,
// removing any superseded unread progressStatus slot for the same request first
// so clear ordering cannot invert across coalesced slots.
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

// enqueueStructuralLocked prunes obsolete ephemeral events, closes the
// coalescing tail, and queues ev (marking s lagged on overflow).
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
