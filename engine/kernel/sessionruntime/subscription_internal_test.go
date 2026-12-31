package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"time"
	"unsafe"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestSubscribeOptionsResolve(t *testing.T) {
	for _, tc := range []struct {
		opts   SubscribeOptions
		buffer int
	}{
		{SubscribeOptions{}, 256},
		{SubscribeOptions{Buffer: 1000}, 1000},
		{SubscribeOptions{Buffer: 10}, 10},
		{SubscribeOptions{Buffer: 1}, 1},
	} {
		buffer, err := tc.opts.resolve()
		if err != nil || buffer != tc.buffer {
			t.Errorf("%+v.resolve() = %d, %v; want %d", tc.opts, buffer, err, tc.buffer)
		}
	}
	for _, opts := range []SubscribeOptions{{Buffer: -1}, {Buffer: -100}} {
		if _, err := opts.resolve(); !errors.Is(err, resourcegroup.ErrInvalid) {
			t.Errorf("%+v.resolve() = %v, want resourcegroup.ErrInvalid", opts, err)
		}
	}
}

// ownershipLost returns a runtime whose zero Handle reports ended ownership,
// with sub registered directly because Subscribe refuses such a runtime.
func ownershipLost(buffer int) (*SessionRuntime, *Subscription) {
	r := &SessionRuntime{
		handle: &resourcegroup.Handle{}, sessionID: sessionid.NewSessionID(), gate: &sessiongate.Gate{},
		subs: map[*Subscription]struct{}{}, stateChanged: make(chan struct{}),
	}
	sub := &Subscription{rt: r, buffer: buffer, notify: make(chan struct{}, 1)}
	r.subs[sub] = struct{}{}
	return r, sub
}

func TestSubscriptionBufferOneCoalescesAndLags(t *testing.T) {
	buffer, err := SubscribeOptions{Buffer: 1}.resolve()
	if err != nil {
		t.Fatal(err)
	}
	r, sub := ownershipLost(buffer)
	run := &Run{rt: r}
	emit := func(p modelexec.Progress) {
		r.mu.Lock()
		r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Run: run, Progress: p}})
		r.mu.Unlock()
	}
	// Multiple deltas for the same part coalesce into the single slot.
	emit(output(0, 0, "a"))
	emit(output(0, 0, "b"))
	emit(output(0, 0, "c"))
	ev, err := sub.Next(context.Background())
	if err != nil || ev.ModelProgress == nil || ev.ModelProgress.Run != run || ev.ModelProgress.Progress.ContentDelta.Text != "abc" {
		t.Fatalf("Next() = %+v, %v; want coalesced abc", ev, err)
	}
	if _, ok := r.subs[sub]; !ok {
		t.Fatal("coalescing unregistered the subscriber")
	}
	// A second distinct key while slot 0 is unread overflows Buffer: 1.
	emit(output(0, 0, "x"))
	emit(output(0, 1, "y"))
	if _, err := sub.Next(context.Background()); !errors.Is(err, ErrSubscriberLagged) {
		t.Fatalf("Next() = %v, want ErrSubscriberLagged", err)
	}
	if _, ok := r.subs[sub]; ok {
		t.Fatal("lagged subscriber remained registered")
	}
}

func TestSubscriptionRingBufferWrapGrowthAndPrune(t *testing.T) {
	t.Run("steady-state wrap reuses backing without growth", func(t *testing.T) {
		r, sub := ownershipLost(4)
		pushStage := func(s RunStage) {
			r.mu.Lock()
			r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: s}}, pruneNone, session.ModelRequestID{})
			r.mu.Unlock()
		}
		// Fill to capacity (4), then hover at 3->4->3 across 50 wrap-arounds.
		for i := range 4 {
			pushStage(RunStage(i))
		}
		backing := unsafe.SliceData(sub.queue)
		for i := range 50 {
			ev, err := sub.Next(context.Background())
			if err != nil || ev.RunStage == nil || ev.RunStage.Stage != RunStage(i) {
				t.Fatalf("step %d Next() = %+v, %v", i, ev, err)
			}
			pushStage(RunStage(i + 4))
			if unsafe.SliceData(sub.queue) != backing || len(sub.queue) != 4 {
				t.Fatalf("step %d reallocated ring backing", i)
			}
		}
		for i := 50; i < 54; i++ {
			ev, err := sub.Next(context.Background())
			if err != nil || ev.RunStage == nil || ev.RunStage.Stage != RunStage(i) {
				t.Fatalf("drain %d Next() = %+v, %v", i, ev, err)
			}
		}
	})

	t.Run("growth remaps wrapped tail and preserves post-structural coalescing", func(t *testing.T) {
		r, sub := ownershipLost(40)
		pushStage := func(s RunStage) {
			r.mu.Lock()
			r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: s}}, pruneNone, session.ModelRequestID{})
			r.mu.Unlock()
		}
		pushProgress := func(p modelexec.Progress) {
			r.mu.Lock()
			r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Progress: p}})
			r.mu.Unlock()
		}
		// Advance head past 0 so the initial 16-slot ring wraps before growing.
		for range 10 {
			pushStage(RunStageRequestCommit)
			if _, err := sub.Next(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		// Pre-structural progress for key (0, 0), then a structural barrier,
		// then enough distinct keys to wrap and trigger 16 -> 32 growth while
		// (0, 0) is also live in the post-structural tail.
		pushProgress(output(0, 0, "pre"))
		pushStage(RunStageInvoke)
		pushProgress(output(0, 0, "post1"))
		for i := 1; i <= 16; i++ {
			pushProgress(output(i, 0, "k"))
		}
		// Popping the pre-structural (0, 0) must not remove the post-structural
		// (0, 0) from s.tail; a later delta for (0, 0) still coalesces into it.
		ev, err := sub.Next(context.Background())
		if err != nil || ev.ModelProgress == nil || ev.ModelProgress.Progress.ContentDelta.Text != "pre" {
			t.Fatalf("first Next() = %+v, %v; want pre", ev, err)
		}
		pushProgress(output(0, 0, "+post2"))
		ev, err = sub.Next(context.Background())
		if err != nil || ev.RunStage == nil || ev.RunStage.Stage != RunStageInvoke {
			t.Fatalf("second Next() = %+v, %v; want invoke stage", ev, err)
		}
		ev, err = sub.Next(context.Background())
		if err != nil || ev.ModelProgress == nil || ev.ModelProgress.Progress.ContentDelta.Text != "post1+post2" {
			t.Fatalf("third Next() = %+v, %v; want post1+post2", ev, err)
		}
		for i := 1; i <= 16; i++ {
			ev, err = sub.Next(context.Background())
			if err != nil || ev.ModelProgress == nil || ev.ModelProgress.Progress.ContentDelta.ItemIndex != i {
				t.Fatalf("part %d Next() = %+v, %v", i, ev, err)
			}
		}
	})

	t.Run("prune preserves order across wrap-around", func(t *testing.T) {
		r, sub := ownershipLost(4)
		pushStage := func(s RunStage) {
			r.mu.Lock()
			r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: s}}, pruneNone, session.ModelRequestID{})
			r.mu.Unlock()
		}
		pushProgress := func(p modelexec.Progress) {
			r.mu.Lock()
			r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Progress: p}})
			r.mu.Unlock()
		}
		// Advance head to 3 in a 4-slot ring, then fill across the wrap:
		// [slot3: stage1, slot0: progress, slot1: truncated, slot2: stage2]
		for range 3 {
			pushStage(RunStageInitial)
			if _, err := sub.Next(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		pushStage(RunStageRequestCommit)
		pushProgress(output(0, 0, "drop"))
		r.mu.Lock()
		r.publishLocked(Event{Kind: EventProvisionalTruncated, ProvisionalTruncated: &ProvisionalTruncatedEvent{}}, pruneNone, session.ModelRequestID{})
		r.mu.Unlock()
		pushStage(RunStageOutcomeCommit)
		// Pruning removes both progress and ProvisionalTruncated, freeing room
		// for Committed without lagging.
		r.mu.Lock()
		r.publishLocked(Event{Kind: EventCommitted, Committed: &CommittedEvent{}}, pruneAll, session.ModelRequestID{})
		r.mu.Unlock()
		for _, want := range []EventKind{EventRunStage, EventRunStage, EventCommitted} {
			ev, err := sub.Next(context.Background())
			if err != nil || ev.Kind != want {
				t.Fatalf("Next() = %v, %v; want %v", ev.Kind, err, want)
			}
		}
	})
}

func TestSubscriptionCommitStatusCoalescingAndPruning(t *testing.T) {
	t.Run("100+ updates coalesce into one unread slot in Buffer 2", func(t *testing.T) {
		r, sub := ownershipLost(2)
		r.mu.Lock()
		r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: RunStageRequestCommit}}, pruneNone, session.ModelRequestID{})
		for i := 2; i <= 120; i++ {
			r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
				Source: CommitSourceRun, Stage: RunStageRequestCommit,
				Status: CommitStatus{Phase: CommitStatusWaitingRetry, Attempt: i, Proposal: history.CommitRef{Sequence: 3}},
			}})
			r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
				Source: CommitSourceRun, Stage: RunStageRequestCommit,
				Status: CommitStatus{Phase: CommitStatusRetrying, Attempt: i, Proposal: history.CommitRef{Sequence: 3}},
			}})
		}
		r.mu.Unlock()
		if _, ok := r.subs[sub]; !ok {
			t.Fatal("coalescing lagged subscriber")
		}
		ev1, err := sub.Next(context.Background())
		if err != nil || ev1.Kind != EventRunStage {
			t.Fatalf("first Next() = %+v, %v; want EventRunStage", ev1, err)
		}
		ev2, err := sub.Next(context.Background())
		if err != nil || ev2.Kind != EventCommitStatus || ev2.CommitStatus.Status.Phase != CommitStatusRetrying || ev2.CommitStatus.Status.Attempt != 120 {
			t.Fatalf("second Next() = %+v, %v; want coalesced attempt 120 Retrying", ev2, err)
		}
	})

	t.Run("pruneCommitStatus prunes commit status while keeping model progress", func(t *testing.T) {
		r, sub := ownershipLost(3)
		r.mu.Lock()
		r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Progress: output(0, 0, "keep")}})
		r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
			Source: CommitSourceRun, Stage: RunStageOutcomeCommit,
			Status: CommitStatus{Phase: CommitStatusWaitingRetry, Attempt: 2},
		}})
		// EventRunPaused prunes EventCommitStatus only, preserving unread model progress.
		r.publishLocked(Event{Kind: EventRunPaused, RunPaused: &RunPausedEvent{Stage: RunStageOutcomeCommit}}, pruneCommitStatus, session.ModelRequestID{})
		r.mu.Unlock()
		ev1, err := sub.Next(context.Background())
		if err != nil || ev1.Kind != EventModelProgress || ev1.ModelProgress.Progress.ContentDelta.Text != "keep" {
			t.Fatalf("first Next() = %+v, %v; want preserved model progress", ev1, err)
		}
		ev2, err := sub.Next(context.Background())
		if err != nil || ev2.Kind != EventRunPaused {
			t.Fatalf("second Next() = %+v, %v; want EventRunPaused (commit status pruned)", ev2, err)
		}
	})

	t.Run("EventCommitted prunes unread commit status without lagging Buffer 2", func(t *testing.T) {
		r, sub := ownershipLost(2)
		r.mu.Lock()
		r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: RunStageRequestCommit}}, pruneNone, session.ModelRequestID{})
		r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &CommitStatusEvent{
			Source: CommitSourceRun, Stage: RunStageRequestCommit,
			Status: CommitStatus{Phase: CommitStatusRetrying, Attempt: 2},
		}})
		r.publishLocked(Event{Kind: EventCommitted, Committed: &CommittedEvent{}}, pruneCommitStatus, session.ModelRequestID{})
		r.mu.Unlock()
		ev1, err := sub.Next(context.Background())
		if err != nil || ev1.Kind != EventRunStage {
			t.Fatalf("first Next() = %+v, %v; want EventRunStage", ev1, err)
		}
		ev2, err := sub.Next(context.Background())
		if err != nil || ev2.Kind != EventCommitted {
			t.Fatalf("second Next() = %+v, %v; want EventCommitted", ev2, err)
		}
	})
}

func TestSubscriptionDrainsBeforeOwnershipError(t *testing.T) {
	r, sub := ownershipLost(4)
	r.mu.Lock()
	r.publishLocked(Event{Kind: EventCommitted, Committed: &CommittedEvent{}}, pruneNone, session.ModelRequestID{})
	r.mu.Unlock()
	if ev, err := sub.Next(context.Background()); err != nil || ev.Committed == nil {
		t.Fatalf("Next() = %+v, %v; want the queued event first", ev, err)
	}
	for range 2 {
		if _, err := sub.Next(context.Background()); !errors.Is(err, r.handle.Context().Err()) {
			t.Fatalf("Next() = %v, want the ownership context's error", err)
		}
	}
	// A shut-down subscription reports shutdown in preference.
	sub.shutdownLocked()
	if _, err := sub.Next(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Next() after shutdown = %v", err)
	}
}

// frozenClock never advances, so a live group's lease is neither renewed nor
// expired during a test.
type frozenClock struct{ now time.Time }

func (c frozenClock) Now() time.Time { return c.now }

func (c frozenClock) Wait(ctx context.Context, until time.Time) error {
	if !c.now.Before(until) {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// liveRuntime returns a runtime with a live group Handle, so its ownership
// context is open, and a zero Gate: only runtime-local publication may be
// exercised.
func liveRuntime(t *testing.T) *SessionRuntime {
	t.Helper()
	ctx := context.Background()
	clock := frozenClock{now: time.Unix(1_000_000, 0)}
	store := mem.New(clock.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			return store.OpenGroup(ctx, gid)
		},
		Clock:           clock,
		LeaseDuration:   10 * time.Second,
		RenewInterval:   4 * time.Second,
		AttemptTimeout:  time.Second,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(ctx) })
	g, err := m.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	r, err := resourcegroup.Create(ctx, g, sessionid.NewSessionID().ResourceID(), func(h *resourcegroup.Handle) (*SessionRuntime, error) {
		return &SessionRuntime{handle: h, gate: &sessiongate.Gate{}, subs: map[*Subscription]struct{}{}, stateChanged: make(chan struct{})}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestDiscardOnPreAppendOutcomeRejection drives discardIfUnpersisted directly:
// an outcome batch rejected before any append (zero Proposal) while ownership
// holds is not reachable through the public API once SessionRuntime owns the
// gate exclusively, because Shutdown ends subscriptions before closing the
// gate.
func TestDiscardOnPreAppendOutcomeRejection(t *testing.T) {
	attempted := session.CommitResult{Proposal: history.CommitRef{Sequence: 7}}
	for name, tc := range map[string]struct {
		res     session.CommitResult
		err     error
		discard bool
	}{
		"rejected before append":    {err: resourcegroup.ErrGroupShuttingDown, discard: true},
		"rejected after proposal":   {res: attempted, err: session.ErrConflict},
		"uncertain before proposal": {err: session.ErrAcceptanceUnknown},
		"accepted":                  {res: session.CommitResult{Proposal: attempted.Proposal, Accepted: true}},
	} {
		t.Run(name, func(t *testing.T) {
			r := liveRuntime(t)
			_, sub, err := r.Subscribe(SubscribeOptions{})
			if err != nil {
				t.Fatalf("Subscribe() = %v", err)
			}
			run := &Run{rt: r}
			prov := &provisionalBuilder{run: run, limits: roomyLimits()}
			p := output(0, 0, "x")
			prov.apply(p)
			r.mu.Lock()
			r.provisional = prov
			r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Run: run, Progress: p}})
			r.mu.Unlock()

			r.discardIfUnpersisted(run, modelexec.Result{Stage: modelexec.StageOutcomeCommit, OutcomeCommit: tc.res}, tc.err)
			r.mu.Lock()
			cleared := r.provisional == nil
			r.mu.Unlock()
			if cleared != tc.discard {
				t.Fatalf("provisional cleared = %v, want %v", cleared, tc.discard)
			}
			ev, err := sub.Next(context.Background())
			if err != nil {
				t.Fatalf("Next() = %v", err)
			}
			if tc.discard {
				// The discard pruned the unread progress.
				if ev.ProvisionalDiscarded == nil || ev.ProvisionalDiscarded.Run != run {
					t.Fatalf("Next() = %v %+v; want ProvisionalDiscarded", ev.Kind, ev)
				}
			} else if ev.ModelProgress == nil {
				t.Fatalf("Next() = %v %+v; want the retained progress", ev.Kind, ev)
			}
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if ev, err := sub.Next(canceled); !errors.Is(err, context.Canceled) {
				t.Fatalf("Next() = %v %+v, %v; want no further event", ev.Kind, ev, err)
			}
		})
	}
}

// stubInvoker returns a fixed outcome for internal runtime tests.
type stubInvoker struct {
	outcome modelexec.Outcome
}

func (s stubInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	return s.outcome, nil
}

func TestRunClearsDriverStateOnDone(t *testing.T) {
	ctx := context.Background()
	rt := frozenRuntime(t, func(cfg *Config) {
		// An invalid Outcome with active Usage populates run.pendingUsage before
		// closeCaptureFailed and driveStep transition run to RunStateDone.
		cfg.Invoker = stubInvoker{outcome: modelexec.Outcome{Usage: usage(7)}}
	})
	if _, err := rt.Commit(ctx, func(a *Authoring) error {
		return a.ReplaceModelBinding(session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"})
	}); err != nil {
		t.Fatalf("Commit() = %v", err)
	}
	run, err := rt.StartRun(RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hello")}}},
	})
	if err != nil {
		t.Fatalf("StartRun() = %v", err)
	}
	res, err := run.Wait(ctx)
	if !errors.Is(err, modelexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed {
		t.Fatalf("Wait() = %+v, %v", res, err)
	}
	rt.mu.Lock()
	in, it, pending := run.input, run.it, run.pendingUsage
	rt.mu.Unlock()
	if in.UserInput != nil || in.EffectiveInput != nil || it != nil || pending != nil {
		t.Fatalf("driver state retained after RunStateDone: input=%+v it=%v usage=%v", in, it, pending)
	}
	if got := run.Status(); got.State != RunStateDone || got.Result.EndReason != session.RunEndedCaptureFailed {
		t.Fatalf("Status() = %+v", got)
	}
}

// frozenRuntime creates a real SessionRuntime on in-memory storage under a
// frozenClock, applying tweak to its Config before Create.
func frozenRuntime(t *testing.T, tweak func(*Config)) *SessionRuntime {
	t.Helper()
	ctx := context.Background()
	clock := frozenClock{now: time.Unix(1_000_000, 0)}
	store := mem.New(clock.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			return store.OpenGroup(ctx, gid)
		},
		Clock:           clock,
		LeaseDuration:   10 * time.Second,
		RenewInterval:   4 * time.Second,
		AttemptTimeout:  time.Second,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(ctx) })
	g, err := m.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	limits := codec.Limits{
		MaxBytes: 4096, MaxDepth: 16, MaxNodes: 512,
		MaxCollectionElements: 128, MaxArrayElements: 64, MaxMapPairs: 64,
		MaxStringBytes: 1024, MaxByteStringBytes: 1024,
	}
	cfg := Config{
		History: history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2},
		Session: session.Config{
			Policy: session.Policy{
				CommitLimits: limits, PayloadLimits: limits,
				MaxRecordsPerCommit:    16,
				SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 65536, SoftMaxDecodedWork: 1 << 24,
				MaxRetainedRecords: 128, MaxPayloadBytes: 65536, MaxDecodedWork: 1 << 24,
			},
			InstanceID: 1,
			Now:        clock.Now,
		},
		Clock:             clock,
		CommitTimeout:     time.Second,
		SettlementTimeout: time.Hour,
	}
	tweak(&cfg)
	rt, _, err := Create(ctx, g, StaticConfig(cfg))
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	return rt
}

func TestSubscriptionStatusCoalescingAndCausalOrder(t *testing.T) {
	publish := func(r *SessionRuntime, run *Run, p modelexec.Progress) {
		r.mu.Lock()
		r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Run: run, Progress: p}})
		r.mu.Unlock()
	}
	drain := func(t *testing.T, sub *Subscription) []modelexec.Progress {
		t.Helper()
		var out []modelexec.Progress
		for {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			ev, err := sub.Next(ctx)
			if errors.Is(err, context.Canceled) {
				return out
			}
			if err != nil {
				t.Fatalf("Next() unexpected error: %v", err)
			}
			if ev.ModelProgress == nil {
				t.Fatalf("unexpected non-progress event: %v", ev.Kind)
			}
			out = append(out, ev.ModelProgress.Progress)
		}
	}

	t.Run("flooding status coalesces into one slot without lag", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		for i := 1; i <= 500; i++ {
			publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, i, "backing off"))
		}
		got := drain(t, sub)
		if len(got) != 1 || got[0].Status == nil || got[0].Status.Phase != modelexec.InvocationStatusWaitingRetry || got[0].Status.Attempt != 500 {
			t.Fatalf("drained = %+v, want single latest status attempt=500", got)
		}
		if _, ok := r.subs[sub]; !ok {
			t.Fatal("subscriber unexpectedly unregistered")
		}
	})

	t.Run("content delta removes superseded unread status preventing inversion 1", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		publish(r, run, output(0, 0, "a"))
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))
		publish(r, run, output(0, 0, "b"))
		got := drain(t, sub)
		if len(got) != 1 || got[0].ContentDelta == nil || got[0].ContentDelta.Text != "ab" {
			t.Fatalf("drained = %+v, want single ContentDelta(ab)", got)
		}
	})

	t.Run("content delta removes unread status preventing inversion 2", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "retry"))
		publish(r, run, output(0, 0, "a"))
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))
		got := drain(t, sub)
		if len(got) != 2 || got[0].ContentDelta == nil || got[0].ContentDelta.Text != "a" ||
			got[1].Status == nil || got[1].Status.Phase != modelexec.InvocationStatusWaitingUpstream {
			t.Fatalf("drained = %+v, want [ContentDelta(a), WaitingUpstream]", got)
		}
	})

	t.Run("call delta removes superseded unread status in both orders", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		publish(r, run, call(1, "id1", "read", `{"a":`))
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))
		publish(r, run, call(1, "", "", `1}`))
		got := drain(t, sub)
		if len(got) != 1 || got[0].CallDelta == nil || string(got[0].CallDelta.Arguments) != `{"a":1}` {
			t.Fatalf("drained = %+v, want merged CallDelta", got)
		}

		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "retry"))
		publish(r, run, call(2, "id2", "write", `{}`))
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall2"))
		got = drain(t, sub)
		if len(got) != 2 || got[0].CallDelta == nil || got[0].CallDelta.Name != "write" ||
			got[1].Status == nil || got[1].Status.Summary != "stall2" {
			t.Fatalf("drained = %+v, want [CallDelta, WaitingUpstream]", got)
		}
	})

	t.Run("cleared overwrites unread status in place", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "retry"))
		publish(r, run, clearedStatus())
		got := drain(t, sub)
		if len(got) != 1 || got[0].Status == nil || got[0].Status.Phase != modelexec.InvocationStatusCleared {
			t.Fatalf("drained = %+v, want single Cleared", got)
		}
	})

	t.Run("usage does not remove unread status", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "retry"))
		publish(r, run, modelexec.Progress{UsageSnapshot: usage(12)})
		got := drain(t, sub)
		if len(got) != 2 || got[0].Status == nil || got[0].Status.Phase != modelexec.InvocationStatusWaitingRetry ||
			got[1].UsageSnapshot == nil || *got[1].UsageSnapshot.Buckets[0].Counters.Input != 12 {
			t.Fatalf("drained = %+v, want [WaitingRetry, Usage(12)]", got)
		}
	})

	t.Run("buffer 1 removes superseded status before overflow check", func(t *testing.T) {
		r, sub := ownershipLost(1)
		run := &Run{rt: r}
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "retry"))
		publish(r, run, output(0, 0, "hello"))
		got := drain(t, sub)
		if len(got) != 1 || got[0].ContentDelta == nil || got[0].ContentDelta.Text != "hello" {
			t.Fatalf("drained = %+v, want single ContentDelta(hello) without lag", got)
		}
	})

	t.Run("wrapped ring buffer removal keeps tail indices consistent", func(t *testing.T) {
		r, sub := ownershipLost(4)
		run := &Run{rt: r}
		// Push 4 structural events to grow queue to cap 4, then pop 3 so head=3 and count=1.
		for i := range 4 {
			r.mu.Lock()
			r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: RunStage(i)}}, pruneNone, session.ModelRequestID{})
			r.mu.Unlock()
		}
		for range 3 {
			if _, err := sub.Next(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		sub.mu.Lock()
		head, count, capQ := sub.head, sub.count, len(sub.queue)
		sub.mu.Unlock()
		if head != 3 || count != 1 || capQ != 4 {
			t.Fatalf("ring pre-wrap state: head=%d count=%d cap=%d; want 3, 1, 4", head, count, capQ)
		}
		// Now head=3, count=1 (stage 3 at slot 3). Push Content@0, Status@1, Usage@2 (wraps!).
		publish(r, run, output(0, 0, "a"))
		publish(r, run, statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))
		publish(r, run, modelexec.Progress{UsageSnapshot: usage(10)})
		// Removing Status@1 must shift Usage from 2 -> 1 and update tail[progressUsage]=1.
		publish(r, run, output(0, 0, "b"))
		// Updating Usage again must coalesce into the shifted slot 1, not push a duplicate.
		publish(r, run, modelexec.Progress{UsageSnapshot: usage(20)})

		ev0, err := sub.Next(context.Background())
		if err != nil || ev0.RunStage == nil || ev0.RunStage.Stage != RunStage(3) {
			t.Fatalf("ev0 = %+v, %v; want stage 3", ev0, err)
		}
		got := drain(t, sub)
		if len(got) != 2 || got[0].ContentDelta == nil || got[0].ContentDelta.Text != "ab" ||
			got[1].UsageSnapshot == nil || *got[1].UsageSnapshot.Buckets[0].Counters.Input != 20 {
			t.Fatalf("drained after wrapped removal = %+v, want [ContentDelta(ab), Usage(20)]", got)
		}
	})
}
