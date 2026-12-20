package modelresilience

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

const testCooldown = 30 * time.Second

func newTestBreaker(t *testing.T, threshold int) (*Breaker, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	b, err := NewBreaker(BreakerConfig{Threshold: threshold, Cooldown: testCooldown, Clock: clock})
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	return b, clock
}

// snapshot reports the breaker's internal state.
func (b *Breaker) snapshot() (breakerState, int, time.Time, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state, b.consecutiveFailures, b.openUntil, b.generation
}

// mustLease admits one attempt or fails the test.
func mustLease(ctx context.Context, t *testing.T, b *Breaker) *breakerLease {
	t.Helper()
	a := b.allow(ctx)
	if a.lease == nil {
		t.Fatalf("allow() = %+v, want lease", a)
	}
	return a.lease
}

// mustReject asserts the breaker is open and returns the reported wait.
func mustReject(t *testing.T, b *Breaker) breakerAdmission {
	t.Helper()
	a := b.allow(context.Background())
	if a.lease != nil {
		t.Fatalf("allow() admitted lease (probe=%v), want rejection", a.lease.probe)
	}
	return a
}

func assertClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatalf("%s: changed not broadcast", what)
	}
}

func assertOpenCh(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s: unexpected broadcast", what)
	default:
	}
}

// waitBroadcast blocks until ch is closed, failing after testTimeout.
func waitBroadcast(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatalf("%s: timed out waiting for broadcast", what)
	}
}

// tripOpen drives a closed breaker open with threshold failures.
func tripOpen(t *testing.T, b *Breaker, threshold int) {
	t.Helper()
	for range threshold {
		mustLease(context.Background(), t, b).finish(breakerFailure)
	}
	if state, _, _, _ := b.snapshot(); state != breakerOpen {
		t.Fatalf("state = %v after %d failures, want open", state, threshold)
	}
}

func TestBreakerConfigValidate(t *testing.T) {
	valid := BreakerConfig{Threshold: 1, Cooldown: time.Nanosecond, Clock: newFakeClock()}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
	cases := map[string]func(*BreakerConfig){
		"zero threshold":     func(c *BreakerConfig) { c.Threshold = 0 },
		"negative threshold": func(c *BreakerConfig) { c.Threshold = -1 },
		"zero cooldown":      func(c *BreakerConfig) { c.Cooldown = 0 },
		"negative cooldown":  func(c *BreakerConfig) { c.Cooldown = -time.Second },
		"nil clock":          func(c *BreakerConfig) { c.Clock = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := valid
			mutate(&c)
			if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("Validate() = %v, want ErrInvalidConfig", err)
			}
			if b, err := NewBreaker(c); b != nil || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("NewBreaker() = %v, %v, want nil, ErrInvalidConfig", b, err)
			}
		})
	}
}

func TestBreakerTripsAfterThreshold(t *testing.T) {
	b, clock := newTestBreaker(t, 3)
	for i := range 2 {
		mustLease(context.Background(), t, b).finish(breakerFailure)
		if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != i+1 {
			t.Fatalf("after %d failures: state=%v failures=%d, want closed/%d", i+1, state, failures, i+1)
		}
	}
	a := b.allow(context.Background())
	if a.lease == nil {
		t.Fatal("closed breaker rejected attempt")
	}
	assertOpenCh(t, a.changed, "closed-state failures")
	a.lease.finish(breakerFailure)
	assertClosed(t, a.changed, "trip")
	a = mustReject(t, b)
	if a.probeActive || a.retryAfter != testCooldown {
		t.Fatalf("rejection = %+v, want retryAfter %v", a, testCooldown)
	}
	if _, _, openUntil, _ := b.snapshot(); !openUntil.Equal(clock.Now().Add(testCooldown)) {
		t.Fatalf("openUntil = %v, want now+cooldown", openUntil)
	}
}

func TestBreakerClosedNeutralAndSuccess(t *testing.T) {
	b, _ := newTestBreaker(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	mustLease(context.Background(), t, b).finish(breakerFailure)
	// Neutral outcomes and cancellation neither count nor reset.
	mustLease(context.Background(), t, b).finish(breakerNeutral)
	canceled := mustLease(ctx, t, b)
	cancel()
	canceled.finish(breakerNeutral)
	if _, failures, _, _ := b.snapshot(); failures != 1 {
		t.Fatalf("failures = %d after neutral outcomes, want 1", failures)
	}
	// Success resets the count, so one more failure does not trip.
	mustLease(context.Background(), t, b).finish(breakerSuccess)
	mustLease(context.Background(), t, b).finish(breakerFailure)
	if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != 1 {
		t.Fatalf("state=%v failures=%d, want closed/1", state, failures)
	}
	mustLease(context.Background(), t, b).finish(breakerFailure)
	if state, _, _, _ := b.snapshot(); state != breakerOpen {
		t.Fatalf("state = %v, want open", state)
	}
}

func TestBreakerOpenRetryAfterUntilCooldown(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	clock.Advance(10 * time.Second)
	if a := mustReject(t, b); a.retryAfter != 20*time.Second || a.probeActive {
		t.Fatalf("rejection = %+v, want retryAfter 20s", a)
	}
	clock.Advance(20*time.Second - time.Nanosecond)
	if a := mustReject(t, b); a.retryAfter != time.Nanosecond {
		t.Fatalf("rejection = %+v, want retryAfter 1ns", a)
	}
	clock.Advance(time.Nanosecond)
	probe := mustLease(context.Background(), t, b)
	if !probe.probe {
		t.Fatal("lease after cooldown is not a probe")
	}
	probe.finish(breakerSuccess)
}

func TestBreakerSingleProbeContention(t *testing.T) {
	for _, tc := range []struct {
		outcome   breakerOutcome
		wantState breakerState
	}{
		{breakerSuccess, breakerClosed},
		{breakerFailure, breakerOpen},
		{breakerNeutral, breakerOpen},
	} {
		t.Run(stateName(tc.wantState)+"/"+outcomeName(tc.outcome), func(t *testing.T) {
			const n = 16
			b, clock := newTestBreaker(t, 1)
			tripOpen(t, b, 1)
			clock.Advance(testCooldown)

			start := make(chan struct{})
			results := make([]breakerAdmission, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					<-start
					results[i] = b.allow(context.Background())
				})
			}
			close(start)
			wg.Wait()

			var probe *breakerLease
			var waiters []<-chan struct{}
			for _, a := range results {
				switch {
				case a.lease != nil && a.lease.probe:
					if probe != nil {
						t.Fatal("more than one probe admitted")
					}
					probe = a.lease
				case a.lease == nil && a.probeActive:
					waiters = append(waiters, a.changed)
				default:
					t.Fatalf("unexpected admission %+v", a)
				}
			}
			if probe == nil || len(waiters) != n-1 {
				t.Fatalf("probe=%v waiters=%d, want one probe and %d waiters", probe != nil, len(waiters), n-1)
			}

			// Waiters block until the probe finishes, then all wake.
			woke := make(chan struct{}, n)
			for _, ch := range waiters {
				go func() { <-ch; woke <- struct{}{} }()
			}
			for _, ch := range waiters {
				assertOpenCh(t, ch, "before probe finishes")
			}
			probe.finish(tc.outcome)
			for range waiters {
				select {
				case <-woke:
				case <-time.After(testTimeout):
					t.Fatal("waiter not woken by probe completion")
				}
			}

			state, _, openUntil, _ := b.snapshot()
			if state != tc.wantState {
				t.Fatalf("state = %v, want %v", state, tc.wantState)
			}
			a := b.allow(context.Background())
			switch tc.outcome {
			case breakerSuccess:
				if a.lease == nil || a.lease.probe {
					t.Fatalf("after success allow() = %+v, want closed lease", a)
				}
			case breakerFailure:
				if !openUntil.Equal(clock.Now().Add(testCooldown)) || a.lease != nil || a.retryAfter != testCooldown {
					t.Fatalf("after failure allow() = %+v openUntil=%v, want fresh cooldown", a, openUntil)
				}
			case breakerNeutral:
				// No new cooldown: the next caller probes at once.
				if a.lease == nil || !a.lease.probe {
					t.Fatalf("after neutral allow() = %+v, want immediate probe", a)
				}
				a.lease.finish(breakerNeutral)
			}
		})
	}
}

func TestBreakerProbeCancelReleasesSlot(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	clock.Advance(testCooldown)

	ctx, cancel := context.WithCancel(context.Background())
	probe := mustLease(ctx, t, b)
	if !probe.probe {
		t.Fatal("want probe lease")
	}
	waiter := b.allow(context.Background())
	if !waiter.probeActive {
		t.Fatalf("allow() = %+v, want probeActive", waiter)
	}

	// Cancellation releases the slot before finish is called.
	cancel()
	waitBroadcast(t, waiter.changed, "probe cancel")
	<-probe.cbDone
	next := mustLease(context.Background(), t, b)
	if !next.probe {
		t.Fatal("waiter did not get a fresh probe after cancellation")
	}

	// The cancelled probe's late finish is a no-op even with a failure outcome.
	_, _, _, gen := b.snapshot()
	probe.finish(breakerFailure)
	probe.finish(breakerSuccess)
	if state, _, _, got := b.snapshot(); state != breakerHalfOpen || got != gen {
		t.Fatalf("late finish changed state=%v gen=%d, want half-open gen=%d", state, got, gen)
	}
	next.finish(breakerSuccess)
	if state, _, _, _ := b.snapshot(); state != breakerClosed {
		t.Fatalf("state = %v, want closed", state)
	}
}

func TestBreakerProbeFinishBeforeCancel(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	clock.Advance(testCooldown)

	ctx, cancel := context.WithCancel(context.Background())
	probe := mustLease(ctx, t, b)
	probe.finish(breakerFailure)
	probe.finish(breakerSuccess) // idempotent
	state, _, openUntil, gen := b.snapshot()
	cancel()
	// The callback was unregistered by finish, so it never runs.
	select {
	case <-probe.cbDone:
		t.Fatal("cancellation callback ran after finish")
	default:
	}
	if s, _, u, g := b.snapshot(); s != state || !u.Equal(openUntil) || g != gen || s != breakerOpen {
		t.Fatalf("cancel after finish changed state: %v %v %d", s, u, g)
	}
}

func TestBreakerProbeConcurrentCancelAndFinish(t *testing.T) {
	for range 100 {
		b, clock := newTestBreaker(t, 1)
		tripOpen(t, b, 1)
		clock.Advance(testCooldown)
		ctx, cancel := context.WithCancel(context.Background())
		probe := mustLease(ctx, t, b)
		var wg sync.WaitGroup
		wg.Go(cancel)
		wg.Go(func() { probe.finish(breakerSuccess) })
		wg.Go(func() { probe.finish(breakerFailure) })
		wg.Wait()
		// Exactly one completion applied: the breaker left half-open.
		if state, _, _, _ := b.snapshot(); state == breakerHalfOpen {
			t.Fatal("probe slot leaked")
		}
	}
}

func TestBreakerGenerationFencing(t *testing.T) {
	b, clock := newTestBreaker(t, 2)
	ls := make([]*breakerLease, 5)
	for i := range ls {
		ls[i] = mustLease(context.Background(), t, b)
	}
	ls[0].finish(breakerFailure)
	ls[1].finish(breakerFailure)
	_, _, openUntil, gen := b.snapshot()

	clock.Advance(time.Second)
	ls[2].finish(breakerFailure) // must not extend the cooldown
	ls[3].finish(breakerSuccess) // must not close early
	state, failures, gotUntil, gotGen := b.snapshot()
	if state != breakerOpen || !gotUntil.Equal(openUntil) || gotGen != gen || failures != 2 {
		t.Fatalf("stale leases changed breaker: state=%v until=%v gen=%d failures=%d", state, gotUntil, gotGen, failures)
	}

	// A stale closed lease cannot close the breaker during a probe either.
	clock.Advance(testCooldown)
	probe := mustLease(context.Background(), t, b)
	if !probe.probe {
		t.Fatal("want probe")
	}
	ls[4].finish(breakerSuccess)
	if state, _, _, _ := b.snapshot(); state != breakerHalfOpen {
		t.Fatalf("stale success during probe: state = %v, want half-open", state)
	}
	probe.finish(breakerFailure)
	if a := mustReject(t, b); a.retryAfter != testCooldown {
		t.Fatalf("after probe failure retryAfter = %v, want %v", a.retryAfter, testCooldown)
	}
}

func stateName(s breakerState) string {
	return [...]string{"closed", "open", "half-open"}[s]
}

func outcomeName(o breakerOutcome) string {
	return [...]string{"neutral", "success", "failure"}[o]
}
