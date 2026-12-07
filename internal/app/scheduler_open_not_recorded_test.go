package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/scheduler"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// openNotRecorded is the broker's refusal of a scheduled run's open whose
// record its audit sink did not accept.
func openNotRecorded() error {
	return identitybroker.NewError(identitybroker.CodeUnavailable, identitybroker.ReasonRecordNotAccepted, "the open's record was not accepted")
}

// openNotRecordedFixture is the real fire function and scheduler over the
// real identity broker, whose opens fail as not recorded while the
// fixture's errors last, and a schedule due now.
type openNotRecordedFixture struct {
	broker *countingIdentityBroker
	store  port.ScheduleStore
	sched  *scheduler.Scheduler
	llm    *mockllm.Provider
	name   string
}

// ownedSchedule is a schedule of Alice's under literal, due a moment ago,
// stored under its owner's namespace as the schedule manager stores it.
func ownedSchedule(t *testing.T, literal string, misfire port.MisfirePolicy) port.Schedule {
	t.Helper()
	owner := alicePrincipal
	digest := sha256.Sum256([]byte(owner.Issuer + "\x00" + owner.Subject))
	return port.Schedule{
		Spec: port.ScheduleSpec{
			Name: fmt.Sprintf("schedule/%x\x00%s", digest[:], literal), Prompt: "say hi", Mode: session.ModePlan, Owner: &owner, Misfire: misfire,
			Trigger:        port.TriggerSpec{Cron: "0 0 1 1 *"},
			EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: t.TempDir(), Revision: "in-tree-v1"},
			PlacementScope: "legacy-local",
		},
		State: port.ScheduleState{Enabled: true, NextFireAt: time.Now().Add(-time.Second)},
	}
}

// newOpenNotRecordedFixture saves a schedule with misfire policy misfire,
// due a moment ago, whose first len(openErrs) run opens fail with them in
// turn. waits stands in for the delay before a retry; nil waits not at all.
func newOpenNotRecordedFixture(t *testing.T, misfire port.MisfirePolicy, wait func(context.Context) bool, openErrs ...error) *openNotRecordedFixture {
	t.Helper()
	return newOpenNotRecordedFixtureWith(t, scheduler.Config{}, misfire, wait, openErrs...)
}

// newOpenNotRecordedFixtureWith is newOpenNotRecordedFixture with a
// scheduler configured from cfg, in which it sets the store, clock, fire
// function, diagnostics, and tick interval.
func newOpenNotRecordedFixtureWith(t *testing.T, cfg scheduler.Config, misfire port.MisfirePolicy, wait func(context.Context) bool, openErrs ...error) *openNotRecordedFixture {
	t.Helper()
	llm := mockllm.New(mockllm.TextTurn("fire done"), mockllm.TextTurn("must not run"))
	_, broker, fire, events := newBrokeredFireService(t, llm)
	broker.openErrs = openErrs
	if wait == nil {
		wait = func(context.Context) bool { return true }
	}
	prev := openNotRecordedRetryWait
	openNotRecordedRetryWait = wait
	t.Cleanup(func() { openNotRecordedRetryWait = prev })
	store := events.(*jsonlstore.Store).ScheduleStore()
	sched := ownedSchedule(t, "nightly", misfire)
	name := sched.Spec.Name
	if err := store.Save(t.Context(), sched); err != nil {
		t.Fatal(err)
	}
	cfg.Store, cfg.Clock, cfg.Fire, cfg.Diagnostics, cfg.TickInterval = store, wallclock.Clock{}, fire, port.NopDiagnostics{}, time.Hour
	s := scheduler.New(cfg)
	t.Cleanup(func() { _ = s.Stop() })
	return &openNotRecordedFixture{broker: broker, store: store, sched: s, llm: llm, name: name}
}

// fires returns the schedule's fire records, keyed by ID.
func (f *openNotRecordedFixture) fires(t *testing.T) map[string]port.ScheduleFire {
	t.Helper()
	listed, err := f.store.ListFires(t.Context(), f.name)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]port.ScheduleFire{}
	for _, fire := range listed {
		out[fire.ID] = fire
	}
	return out
}

// hosts returns the host sessions the fire's runs opened broker sessions
// for, in order.
func (f *openNotRecordedFixture) hosts() []string {
	f.broker.mu.Lock()
	defer f.broker.mu.Unlock()
	return append([]string(nil), f.broker.hosts...)
}

// TestScheduledFireWhoseOpenIsNotRecordedIsRetriedOnce: the timer's fire of
// a schedule whose misfire policy fires a missed slot, whose run's open the
// broker did not record, does not start; its fire record names the reason.
// The slot is retried once, as a new fire with its own session, marked as a
// retry of the first, which runs; the schedule's state ends on the retry.
func TestScheduledFireWhoseOpenIsNotRecordedIsRetriedOnce(t *testing.T) {
	f := newOpenNotRecordedFixture(t, port.MisfireFireOnceNow, nil, openNotRecorded())
	ctx := t.Context()
	// While the retry runs, the first attempt is already final, and the
	// retry holds the slot, so the schedule cannot be claimed again.
	var duringRetry struct {
		first    port.ScheduleFire
		state    port.ScheduleState
		host     string
		claimErr error
	}
	f.broker.onOpen = func(opens int, req identitybroker.OpenSessionRequest) {
		if opens != 2 {
			return
		}
		for _, fire := range f.fires(t) {
			if fire.RetryOf == "" {
				duringRetry.first = fire
			}
		}
		s, err := f.store.Load(ctx, f.name)
		if err != nil {
			t.Error(err)
			return
		}
		duringRetry.state, duringRetry.host = s.State, req.HostSessionID
		_, duringRetry.claimErr = f.store.ClaimNow(ctx, f.name, time.Now().Add(time.Minute), time.Time{})
	}
	f.sched.RunOnceForTest(ctx)
	if duringRetry.first.Stop != session.StopError || duringRetry.first.Authority != port.FireAuthorityOpenNotRecorded {
		t.Fatalf("during the retry the first attempt was %+v, want its final record", duringRetry.first)
	}
	if string(duringRetry.state.LastFireSessionID) != duringRetry.host || duringRetry.state.LastFireStartedAt.IsZero() || duringRetry.claimErr == nil {
		t.Fatalf("during the retry the state was %+v (claim %v), want the slot held in flight by the retry's session %s", duringRetry.state, duringRetry.claimErr, duringRetry.host)
	}

	fires := f.fires(t)
	if len(fires) != 2 {
		t.Fatalf("fires = %+v, want the first attempt and its retry", fires)
	}
	var first, retry port.ScheduleFire
	for _, fire := range fires {
		if fire.RetryOf == "" {
			first = fire
		} else {
			retry = fire
		}
	}
	if first.Authority != port.FireAuthorityOpenNotRecorded || first.Stop != session.StopError || !strings.Contains(first.Err, "audit sink") {
		t.Fatalf("first attempt = %+v, want a failed fire naming the open that was not recorded", first)
	}
	if !strings.HasPrefix(first.ID, "sched--nightly-") || !strings.HasPrefix(retry.ID, "sched--nightly-") {
		t.Fatalf("fire IDs %q and %q, want both named for the schedule", first.ID, retry.ID)
	}
	if retry.RetryOf != first.ID || retry.Stop != session.StopEndTurn || retry.Authority != port.FireAuthorityNoGrant ||
		!retry.FiredAt.Equal(first.FiredAt) || retry.SessionID == first.SessionID || retry.ID == first.ID {
		t.Fatalf("retry = %+v, want a run of the same slot in its own session, marked as a retry of %s", retry, first.ID)
	}
	if hosts := f.hosts(); len(hosts) != 2 || hosts[0] != string(first.SessionID) || hosts[1] != string(retry.SessionID) {
		t.Fatalf("broker opens for %v, want the first attempt's session then the retry's", hosts)
	}
	if n := f.llm.Calls(); n != 1 {
		t.Fatalf("the model was called %d times, want the retry's one turn", n)
	}
	state, err := f.store.Load(ctx, f.name)
	if err != nil {
		t.Fatal(err)
	}
	if state.State.LastFireSessionID != retry.SessionID || !state.State.LastFireStartedAt.IsZero() || state.State.FireCount != 1 {
		t.Fatalf("state = %+v, want the one claim settled on the retry", state.State)
	}
}

// TestScheduledFireIsRetriedOnlyOnce: a retry whose open is not recorded
// either is not retried again.
func TestScheduledFireIsRetriedOnlyOnce(t *testing.T) {
	f := newOpenNotRecordedFixture(t, port.MisfireFireOnceNow, nil, openNotRecorded(), openNotRecorded())
	f.sched.RunOnceForTest(t.Context())
	fires := f.fires(t)
	if len(fires) != 2 || len(f.hosts()) != 2 || f.llm.Calls() != 0 {
		t.Fatalf("fires = %+v after %d opens and %d model turns, want two attempts and no run", fires, len(f.hosts()), f.llm.Calls())
	}
	var retry port.ScheduleFire
	for _, fire := range fires {
		if fire.Authority != port.FireAuthorityOpenNotRecorded || fire.Stop != session.StopError {
			t.Fatalf("fire = %+v, want both attempts failed as not recorded", fire)
		}
		if fire.RetryOf != "" {
			retry = fire
		}
	}
	state, err := f.store.Load(t.Context(), f.name)
	if err != nil {
		t.Fatal(err)
	}
	if retry.SessionID == "" || state.State.LastFireSessionID != retry.SessionID || !state.State.LastFireStartedAt.IsZero() {
		t.Fatalf("state = %+v, want the slot settled on the retry %+v", state.State, retry)
	}
}

// TestScheduledFireWhoseOpenIsNotRecordedIsNotRetriedWhen: a schedule
// whose misfire policy skips missed slots, and a manual fire, are not
// retried: the one attempt's fire record names the reason.
func TestScheduledFireWhoseOpenIsNotRecordedIsNotRetriedWhen(t *testing.T) {
	for name, tc := range map[string]struct {
		misfire port.MisfirePolicy
		manual  bool
	}{
		"its schedule skips missed slots": {misfire: port.MisfireSkip},
		"it was fired by hand":            {misfire: port.MisfireFireOnceNow, manual: true},
	} {
		t.Run(name, func(t *testing.T) {
			waited := false
			f := newOpenNotRecordedFixture(t, tc.misfire, func(context.Context) bool { waited = true; return true }, openNotRecorded())
			if tc.manual {
				ctx := session.WithPrincipal(t.Context(), &alicePrincipal)
				if _, err := f.sched.FireNow(ctx, f.name, time.Now()); err == nil {
					t.Fatal("FireNow succeeded, want the open's failure")
				}
			} else {
				f.sched.RunOnceForTest(t.Context())
			}
			fires := f.fires(t)
			if len(fires) != 1 || waited || len(f.hosts()) != 1 {
				t.Fatalf("fires = %+v after %d opens, waited %v; want one attempt and no retry", fires, len(f.hosts()), waited)
			}
			for _, fire := range fires {
				if fire.Authority != port.FireAuthorityOpenNotRecorded || fire.RetryOf != "" {
					t.Fatalf("fire = %+v, want the one attempt naming the open that was not recorded", fire)
				}
			}
		})
	}
}

// TestScheduledFireRetryHoldsItsSlot: while the retry waits, the slot's
// claim stays unresolved, held by the first attempt as in flight, so the
// schedule cannot be claimed again. A schedule deleted or paused during the
// wait is not retried, nor is one whose in-flight first attempt was settled
// meanwhile, and one whose fire is cancelled during it ends with the
// first attempt, its claim still held by it, as a crash would leave it for
// stale-fire reconciliation to settle without running the slot again.
func TestScheduledFireRetryHoldsItsSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		// during runs during the wait, and reports whether it ends.
		during func(t *testing.T, f *openNotRecordedFixture) bool
	}{
		"its schedule is deleted": {during: func(t *testing.T, f *openNotRecordedFixture) bool {
			if err := f.store.Delete(t.Context(), f.name); err != nil {
				t.Fatal(err)
			}
			return true
		}},
		"its fire is cancelled": {during: func(*testing.T, *openNotRecordedFixture) bool { return false }},
		// Stale-fire reconciliation settles the in-flight first attempt,
		// as it does once its session's lease is free past the stale
		// window: the slot is resolved, and nothing runs it again.
		"its in-flight fire is settled": {during: func(t *testing.T, f *openNotRecordedFixture) bool {
			fires := f.fires(t)
			if len(fires) != 1 {
				t.Fatalf("fires during the wait = %+v, want the first attempt in flight", fires)
			}
			var settled port.ScheduleFire
			for _, fire := range fires {
				settled = fire
			}
			settled.Stop, settled.Err = session.StopError, "stale fire settled by reconciliation"
			if err := f.store.RecordFire(t.Context(), settled); err != nil {
				t.Fatal(err)
			}
			return true
		}},
		"its schedule is paused": {during: func(t *testing.T, f *openNotRecordedFixture) bool {
			if err := f.store.SetEnabled(t.Context(), f.name, false); err != nil {
				t.Fatal(err)
			}
			return true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			var f *openNotRecordedFixture
			var held port.ScheduleState
			var claimErr error
			f = newOpenNotRecordedFixture(t, port.MisfireFireOnceNow, func(ctx context.Context) bool {
				s, err := f.store.Load(ctx, f.name)
				if err != nil {
					t.Fatal(err)
				}
				held = s.State
				_, claimErr = f.store.ClaimNow(ctx, f.name, time.Now().Add(time.Minute), time.Time{})
				return tc.during(t, f)
			}, openNotRecorded())
			f.sched.RunOnceForTest(t.Context())

			hosts := f.hosts()
			if len(hosts) != 1 || f.llm.Calls() != 0 {
				t.Fatalf("%d opens and %d model turns, want the first attempt's open and no run", len(hosts), f.llm.Calls())
			}
			if string(held.LastFireSessionID) != hosts[0] || held.LastFireStartedAt.IsZero() {
				t.Fatalf("during the wait the state was %+v, want the slot held in flight by the first attempt", held)
			}
			if claimErr == nil {
				t.Fatal("the schedule was claimed again during the wait")
			}
		})
	}
}

// TestScheduledFireRetryWaitGivesBackItsCapacity: a fire waiting to retry
// does not hold the scheduler's fire capacity, so another schedule due
// meanwhile fires, on a scheduler that runs one fire at a time; the retry
// then runs.
func TestScheduledFireRetryWaitGivesBackItsCapacity(t *testing.T) {
	var f *openNotRecordedFixture
	other := ownedSchedule(t, "hourly", port.MisfireSkip)
	var otherFires []port.ScheduleFire
	f = newOpenNotRecordedFixtureWith(t, scheduler.Config{MaxConcurrentFires: 1}, port.MisfireFireOnceNow, func(ctx context.Context) bool {
		if err := f.store.Save(ctx, other); err != nil {
			t.Fatal(err)
		}
		f.sched.RunOnceForTest(ctx)
		fires, err := f.store.ListFires(ctx, other.Spec.Name)
		if err != nil {
			t.Fatal(err)
		}
		otherFires = fires
		return true
	}, openNotRecorded())
	f.sched.RunOnceForTest(t.Context())
	if len(otherFires) != 1 || otherFires[0].Stop != session.StopEndTurn {
		t.Fatalf("the other schedule's fires during the wait = %+v, want one that ran", otherFires)
	}
	fires := f.fires(t)
	if len(fires) != 2 || len(f.hosts()) != 3 {
		t.Fatalf("fires = %+v after %d opens, want the first attempt and its retry, and the other's run", fires, len(f.hosts()))
	}
}

// TestScheduledFireWhoseOpenIsNotRecordedIsNotDelivered: the owner is not
// notified of a fire whose open was not recorded: only the operator can
// fix that. Its record stays pull-able.
func TestScheduledFireWhoseOpenIsNotRecordedIsNotDelivered(t *testing.T) {
	env := newDeliveryTestEnv(t, mockllm.TextTurn("origin done"), mockllm.TextTurn("ack: noted"))
	originID := env.createOrigin(t, "hello")
	sched := port.Schedule{Spec: port.ScheduleSpec{Name: "test-sched", OriginSessionID: originID}}
	fire := fireRecord("sched--fire1", session.StopError)
	fire.Authority, fire.Err = port.FireAuthorityOpenNotRecorded, "the open was not recorded"
	env.deliver(context.Background(), sched, fire)
	pending, err := env.queue.Pending(context.Background(), originID)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := env.svc.GetSession(context.Background(), originID)
	if len(pending) != 0 || originHasNote(after, "sched--fire1") || env.originLLM.Calls() != 1 {
		t.Fatalf("pending %v, origin %+v; want nothing delivered to the owner", pending, after.Conversation.Messages)
	}
}
