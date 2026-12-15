package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestSubscribeOptionsResolve(t *testing.T) {
	for _, tc := range []struct {
		opts               SubscribeOptions
		buffer, maxPending int
	}{
		{SubscribeOptions{}, 256, 128},
		{SubscribeOptions{Buffer: 1000}, 1000, 128},
		{SubscribeOptions{Buffer: 10}, 10, 5},
		{SubscribeOptions{Buffer: 1}, 1, 0},
		{SubscribeOptions{Buffer: 10, MaxPendingProgress: 9}, 10, 9},
		{SubscribeOptions{MaxPendingProgress: 255}, 256, 255},
	} {
		buffer, maxPending, err := tc.opts.resolve()
		if err != nil || buffer != tc.buffer || maxPending != tc.maxPending {
			t.Errorf("%+v.resolve() = %d, %d, %v; want %d, %d", tc.opts, buffer, maxPending, err, tc.buffer, tc.maxPending)
		}
	}
	for _, opts := range []SubscribeOptions{
		{Buffer: -1}, {MaxPendingProgress: -1}, {Buffer: 4, MaxPendingProgress: 4}, {MaxPendingProgress: 256},
	} {
		if _, _, err := opts.resolve(); !errors.Is(err, resourcegroup.ErrInvalid) {
			t.Errorf("%+v.resolve() = %v, want resourcegroup.ErrInvalid", opts, err)
		}
	}
}

// ownershipLost returns a runtime whose zero Handle reports ended ownership,
// with sub registered directly because Subscribe refuses such a runtime.
func ownershipLost(buffer, maxPending int) (*SessionRuntime, *Subscription) {
	r := &SessionRuntime{
		handle: &resourcegroup.Handle{}, sessionID: sessionid.NewSessionID(), gate: &sessiongate.Gate{},
		subs: map[*Subscription]struct{}{}, stateChanged: make(chan struct{}),
	}
	sub := &Subscription{rt: r, buffer: buffer, maxPending: maxPending, notify: make(chan struct{}, 1)}
	r.subs[sub] = struct{}{}
	return r, sub
}

func TestSubscriptionWithoutProgressRoom(t *testing.T) {
	// Buffer 1 resolves MaxPendingProgress to 0: every update is shed, yet
	// structural events still fit one at a time.
	buffer, maxPending, err := SubscribeOptions{Buffer: 1}.resolve()
	if err != nil {
		t.Fatal(err)
	}
	r, sub := ownershipLost(buffer, maxPending)
	request := session.ModelRequestID{}
	prov := &provisionalBuilder{limits: roomyLimits()}
	progress := func() {
		p := output(0, 0, "x")
		prov.apply(p)
		r.mu.Lock()
		r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{Progress: p}}, prov)
		r.mu.Unlock()
	}
	structural := func(stage RunStage) {
		r.mu.Lock()
		r.publishLocked(Event{Kind: EventRunStage, RunStage: &RunStageEvent{Stage: stage}}, pruneNone, request)
		r.mu.Unlock()
	}
	for _, stage := range []RunStage{RunStageInvoke, RunStageOutcomeCommit} {
		progress()
		structural(stage)
		progress()
		if ev, err := sub.Next(context.Background()); err != nil || ev.RunStage == nil || ev.RunStage.Stage != stage {
			t.Fatalf("Next() = %+v, %v; want stage %v", ev, err, stage)
		}
		// Progress never gets a slot, even after the queue drains.
		progress()
		if ev, err := sub.Next(context.Background()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Next() = %+v, %v; want no progress, then the ownership error", ev, err)
		}
	}
	if _, ok := r.subs[sub]; !ok {
		t.Fatal("shedding unregistered the subscriber")
	}
}

func TestSubscriptionDrainsBeforeOwnershipError(t *testing.T) {
	r, sub := ownershipLost(4, 2)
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
			run := &Run{rt: r, launchID: 3}
			prov := &provisionalBuilder{launchID: run.launchID, limits: roomyLimits()}
			p := output(0, 0, "x")
			prov.apply(p)
			r.mu.Lock()
			r.provisional = prov
			r.publishProgressLocked(Event{Kind: EventModelProgress, ModelProgress: &ModelProgressEvent{LaunchID: run.launchID, Progress: p}}, prov)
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
				if ev.ProvisionalDiscarded == nil || ev.ProvisionalDiscarded.LaunchID != run.launchID {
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
