package scheduler_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/stacklok/mecatl/engine/adapter/memschedulestore"
	"github.com/stacklok/mecatl/engine/port"
)

// horizonCalls records ScheduleHorizonReached calls and answers with fail
// while it lasts.
type horizonCalls struct {
	mu    sync.Mutex
	calls []string
	fail  int
}

func (h *horizonCalls) reached(_ context.Context, sched port.Schedule) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, sched.Spec.Name)
	if h.fail > 0 {
		h.fail--
		return false
	}
	return true
}

// take returns the calls since the last take.
func (h *horizonCalls) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	got := h.calls
	h.calls = nil
	return got
}

// TestScheduleHorizonReachedAtTheFirstTickAtOrAfterTheHorizon: with no fires
// due, the tick calls ScheduleHorizonReached for a schedule at the first tick
// at or after its setup horizon, not before, and once per horizon; a call
// reporting failure is retried at the next tick; a renewal moves the call to
// the new horizon. Schedules never set up or revoked are not called for.
func TestScheduleHorizonReachedAtTheFirstTickAtOrAfterTheHorizon(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := memschedulestore.New()
	ctx := context.Background()
	save := func(name string, setup port.ScheduleSetup) {
		t.Helper()
		if err := store.Save(ctx, port.Schedule{
			Spec:  port.ScheduleSpec{Name: name, Prompt: "x", Trigger: port.TriggerSpec{Cron: "0 0 1 1 *"}, Setup: setup},
			State: port.ScheduleState{Enabled: true, NextFireAt: clk.Now().Add(365 * 24 * time.Hour)},
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	horizon := clk.Now().Add(time.Hour)
	save("nightly", port.ScheduleSetup{Horizon: horizon, DigestVersion: "1", Digest: "d"})
	save("never-set-up", port.ScheduleSetup{})
	save("revoked", port.ScheduleSetup{Revoked: true})

	calls := &horizonCalls{}
	fire := &fireStub{}
	s := newTestScheduler(t, store, clk, fire)
	s.SetScheduleHorizonReached(calls.reached)
	tick := func(want ...string) {
		t.Helper()
		s.RunOnceForTest(ctx)
		if got := calls.take(); !slices.Equal(got, want) {
			t.Fatalf("at %v the tick called for %v, want %v", clk.Now(), got, want)
		}
	}

	tick()
	clk.advance(time.Hour - time.Second)
	tick()
	clk.advance(time.Second)
	tick("nightly")
	tick()
	clk.advance(time.Minute)
	tick()

	// A failed call is retried at the next tick, and only until it succeeds.
	renewed := horizon.Add(2 * time.Hour)
	save("nightly", port.ScheduleSetup{Horizon: renewed, DigestVersion: "1", Digest: "d"})
	tick()
	clk.advance(renewed.Sub(clk.Now()))
	calls.fail = 1
	tick("nightly")
	tick("nightly")
	tick()

	// A renewal before the horizon: nothing at the old one, a call at the new.
	before, after := clk.Now().Add(time.Hour), clk.Now().Add(3*time.Hour)
	save("nightly", port.ScheduleSetup{Horizon: before, DigestVersion: "1", Digest: "d"})
	clk.advance(30 * time.Minute)
	tick()
	save("nightly", port.ScheduleSetup{Horizon: after, DigestVersion: "1", Digest: "d"})
	clk.advance(time.Hour)
	tick()
	clk.advance(after.Sub(clk.Now()))
	tick("nightly")

	if n := fire.count(); n != 0 {
		t.Fatalf("%d fires, want none", n)
	}
}
