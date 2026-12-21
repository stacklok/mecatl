package server

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

type releaseTallyLease struct {
	port.SessionLease
	releases atomic.Int64
	released chan struct{} // receives one value per release
}

func newReleaseTallyLease() *releaseTallyLease {
	return &releaseTallyLease{SessionLease: memlease.New(wallclock.Clock{}, time.Hour), released: make(chan struct{}, 16)}
}

func (l *releaseTallyLease) Release(ctx context.Context, held port.Lease) error {
	l.releases.Add(1)
	err := l.SessionLease.Release(ctx, held)
	l.released <- struct{}{}
	return err
}

// waitReleased waits for the next release.
func (l *releaseTallyLease) waitReleased(t *testing.T) {
	t.Helper()
	select {
	case <-l.released:
	case <-time.After(5 * time.Second):
		t.Fatal("the lease was not released")
	}
}

func (l *releaseTallyLease) free(t *testing.T, id session.SessionID) bool {
	t.Helper()
	got, err := l.Acquire(context.Background(), id, "probe")
	if errors.Is(err, port.ErrLeaseHeld) {
		return false
	}
	if err != nil {
		t.Fatalf("probe Acquire: %v", err)
	}
	if err := l.SessionLease.Release(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	return true
}

// leaseReleaseWhenIdleFixture builds the lifecycle fixture with a lease and
// LeaseReleaseWhenIdle in its Config, and takes the lease as run entry does.
func leaseReleaseWhenIdleFixture(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, factory AuthorizationTimerFactory, tweak ...func(*Config)) (lifecycleFixture, *releaseTallyLease, session.SessionID) {
	t.Helper()
	lease := newReleaseTallyLease()
	f := newLifecycleFixture(t, status, attachErr, now, factory, func(cfg *Config) {
		cfg.SessionLease = lease
		cfg.LeaseOwner = "idle-owner"
		cfg.LeaseTTL = time.Hour
		cfg.LeaseRenewInterval = time.Hour
		cfg.LeaseReleaseWhenIdle = true
		for _, one := range tweak {
			one(cfg)
		}
	})
	t.Cleanup(f.svc.Close)
	id := session.SessionID("authorization-session")
	if err := f.svc.acquireLease(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	return f, lease, id
}

// parkedForAuthorization settles a run that is parked for external authorization
// through FinishRun, as its relay does.
func parkedForAuthorization(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, factory AuthorizationTimerFactory, tweak ...func(*Config)) (lifecycleFixture, *releaseTallyLease, session.SessionID) {
	t.Helper()
	f, lease, id := leaseReleaseWhenIdleFixture(t, status, attachErr, now, factory, tweak...)
	parkingRun, parkingSession := parkingRunFor(t, f)
	f.svc.mu.Lock()
	f.svc.runs[id] = &runState{run: parkingRun, sess: parkingSession, settled: make(chan struct{})}
	f.svc.mu.Unlock()

	f.svc.FinishRun(id, parkingRun)

	if got := lease.releases.Load(); got != 0 {
		t.Fatalf("lease released %d times when the run parked for external authorization, want 0", got)
	}
	if lease.free(t, id) {
		t.Fatal("another replica could take the lease of a session parked for external authorization")
	}
	if !authorizationExpiryArmed(f.svc, id) {
		t.Fatal("precondition: the parked run should have armed its authorization expiry")
	}
	return f, lease, id
}

// parkingRunFor runs a turn that parks on the fixture's authorization and
// returns the finished run, the way its relay holds it just before FinishRun.
func parkingRunFor(t *testing.T, f lifecycleFixture) (*agent.Run, *session.Session) {
	t.Helper()
	parkingTool := &lifecycleParkingTool{lifecycleTool: &lifecycleTool{}, authorization: f.pending.Authorization}
	catalog := tool.NewCatalog()
	catalog.MustRegister(parkingTool)
	parkingEngine := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.ToolCallTurn(session.NewToolCall("parking-call", parkingTool.Spec().Name, json.RawMessage(`{}`)))),
		Catalog: catalog, Policy: lifecycleAllowPolicy{}, Store: f.store, Model: "mock",
	})
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/repo", Revision: "in-tree-v1"}
	parkingSession := session.New("parking-session", session.ModeDefault, ref, session.Limits{}, time.Unix(0, 0))
	parkingEnv := tool.MustEnvironment(ref, memfs.NewWorkspace("/repo"), memledger.New(), nil)
	parkingRun := parkingEngine.Run(t.Context(), parkingSession, parkingEnv, agent.RunRequest{Text: "park", CanPresentAuthorization: true})
	for range parkingRun.Events() {
	}
	if parkingRun.Outcome() != agent.RunOutcomeAuthorizationPending {
		t.Fatalf("parking outcome = %q", parkingRun.Outcome())
	}
	return parkingRun, parkingSession
}

func authorizationExpiryArmed(svc *Service, id session.SessionID) bool {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	_, armed := svc.authorizationExpiry[id]
	return armed
}

// expiryClock is a clock tests move by hand.
type expiryClock struct{ now atomic.Pointer[time.Time] }

func newExpiryClock() *expiryClock {
	c := &expiryClock{}
	start := time.Unix(1_700_000_000, 0)
	c.now.Store(&start)
	return c
}

func (c *expiryClock) Now() time.Time   { return *c.now.Load() }
func (c *expiryClock) set(at time.Time) { c.now.Store(&at) }

// timerRecorder is an AuthorizationTimerFactory whose timers a test fires.
type timerRecorder struct {
	created chan *manualAuthorizationTimer
}

func newTimerRecorder() *timerRecorder {
	return &timerRecorder{created: make(chan *manualAuthorizationTimer, 8)}
}

func (r *timerRecorder) factory(_ time.Duration, fn func()) AuthorizationTimer {
	timer := &manualAuthorizationTimer{fn: fn}
	r.created <- timer
	return timer
}

// TestLeaseReleaseWhenIdleKeepsLeaseWhileParkedForAuthorization: a run parked for
// external authorization keeps the lease until the authorization is resolved or
// expires. When it expires or is granted, the continuation that settles it
// releases.
func TestLeaseReleaseWhenIdleKeepsLeaseWhileParkedForAuthorization(t *testing.T) {
	t.Run("expires", func(t *testing.T) {
		clock, timers := newExpiryClock(), newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, nil, clock.Now, timers.factory)
		timer := <-timers.created
		clock.set(f.pending.Authorization.ExpiresAt)
		timer.Fire()

		lease.waitReleased(t)
		if !lease.free(t, id) {
			t.Fatal("lease still held after the authorization expired")
		}
	})
	t.Run("granted", func(t *testing.T) {
		f, lease, id := parkedForAuthorization(t, session.AuthorizationGranted, nil, newExpiryClock().Now, nil)
		control := MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
		result, err := f.svc.RecheckMCPAuthorization(t.Context(), id, control)
		if err != nil || result.Run == nil {
			t.Fatalf("recheck = %+v, %v", result, err)
		}
		if got := lease.releases.Load(); got != 0 {
			t.Fatalf("lease released %d times while the granted continuation was live, want 0", got)
		}
		drainLifecycleRun(t, f.svc, result)
		if got := lease.releases.Load(); got != 1 {
			t.Fatalf("lease releases after the granted continuation settled = %d, want 1", got)
		}
		if !lease.free(t, id) {
			t.Fatal("lease still held after the continuation settled")
		}
	})
	t.Run("pending poll", func(t *testing.T) {
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
		control := MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
		result, err := f.svc.RecheckMCPAuthorization(t.Context(), id, control)
		if err != nil || result.Status != session.AuthorizationPending || result.Run != nil {
			t.Fatalf("recheck = %+v, %v", result, err)
		}
		if got := lease.releases.Load(); got != 0 || !authorizationExpiryArmed(f.svc, id) {
			t.Fatalf("a still-pending authorization lost the lease or its expiry: releases=%d", got)
		}
	})
}

// TestLeaseReleaseWhenIdleReleasesWhenAuthorizationResolvesWithoutRun: an
// authorization that resolves without a continuation run leaves nothing to
// release the lease the parked run kept, so the control or expiry that resolved
// it does, and forgets the expiry timer.
func TestLeaseReleaseWhenIdleReleasesWhenAuthorizationResolvesWithoutRun(t *testing.T) {
	assertReleased := func(t *testing.T, f lifecycleFixture, lease *releaseTallyLease, id session.SessionID, timer *manualAuthorizationTimer) {
		t.Helper()
		if got := lease.releases.Load(); got != 1 {
			t.Fatalf("lease releases = %d, want 1", got)
		}
		if !lease.free(t, id) {
			t.Fatal("lease still held after the authorization resolved")
		}
		if authorizationExpiryArmed(f.svc, id) {
			t.Fatal("the expiry timer of a resolved authorization was left armed")
		}
		if timer != nil && !timer.stopped.Load() {
			t.Fatal("the expiry timer of a resolved authorization was not stopped")
		}
	}
	// The broker has lost the transaction, so a control settles it as interrupted
	// and starts no continuation.
	t.Run("cancel", func(t *testing.T) {
		timers := newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, brokercontract.ErrStateUnavailable, newExpiryClock().Now, timers.factory)
		timer := <-timers.created
		control := MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
		result, err := f.svc.CancelMCPAuthorization(t.Context(), id, control)
		if err != nil || result.Run != nil || result.Status != session.AuthorizationInterrupted {
			t.Fatalf("cancel = %+v, %v; want interrupted with no run", result, err)
		}
		assertReleased(t, f, lease, id, timer)
	})
	t.Run("recheck", func(t *testing.T) {
		timers := newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, brokercontract.ErrStateUnavailable, newExpiryClock().Now, timers.factory)
		timer := <-timers.created
		control := MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
		result, err := f.svc.RecheckMCPAuthorization(t.Context(), id, control)
		if err != nil || result.Run != nil || result.Status != session.AuthorizationInterrupted {
			t.Fatalf("recheck = %+v, %v; want interrupted with no run", result, err)
		}
		assertReleased(t, f, lease, id, timer)
	})
	t.Run("expiry with the authorization already settled", func(t *testing.T) {
		clock, timers := newExpiryClock(), newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, nil, clock.Now, timers.factory)
		timer := <-timers.created
		// Another replica settled it: the stored session no longer holds it.
		settled := session.New(id, session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/repo", Revision: "in-tree-v1"}, session.Limits{}, clock.Now())
		if err := f.store.Save(t.Context(), settled); err != nil {
			t.Fatal(err)
		}
		clock.set(f.pending.Authorization.ExpiresAt)
		timer.Fire()
		assertReleased(t, f, lease, id, nil) // the timer that fired has nothing left to stop
	})
	t.Run("expiry that settles without a continuation", func(t *testing.T) {
		clock, timers := newExpiryClock(), newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, brokercontract.ErrStateUnavailable, clock.Now, timers.factory)
		timer := <-timers.created
		clock.set(f.pending.Authorization.ExpiresAt)
		timer.Fire()
		assertReleased(t, f, lease, id, timer)
	})
	t.Run("expiry retries exhausted", func(t *testing.T) {
		clock, timers := newExpiryClock(), newTimerRecorder()
		f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, errors.New("broker retry"), clock.Now, timers.factory)
		clock.set(f.pending.Authorization.ExpiresAt)
		// The first expiry and each of the retries fail; the last failure gives up.
		for range maxAuthorizationExpiryRetries + 1 {
			if got := lease.releases.Load(); got != 0 {
				t.Fatalf("lease released after %d failed expiries, before retries ran out", got)
			}
			(<-timers.created).Fire()
		}
		assertReleased(t, f, lease, id, nil)
	})
}

// TestLeaseReleaseWhenIdleKeepsLeaseWhileAuthorizationExpiryArmed: the helper itself
// keeps the lease of a session whose authorization expiry is armed, whoever
// calls it, and releases once the expiry is gone.
func TestLeaseReleaseWhenIdleKeepsLeaseWhileAuthorizationExpiryArmed(t *testing.T) {
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
	f.svc.scheduleAuthorizationExpiry(id, f.pending, true)

	f.svc.releaseLeaseIfSettled(id)
	if got := lease.releases.Load(); got != 0 {
		t.Fatalf("lease released %d times under an armed authorization expiry, want 0", got)
	}
	f.svc.stopAuthorizationExpiry(id)
	f.svc.releaseLeaseIfSettled(id)
	if got := lease.releases.Load(); got != 1 {
		t.Fatalf("lease releases once the expiry was gone = %d, want 1", got)
	}
}

// finishedRun returns a registered, finished run whose turn ended with stop
// StopEndTurn, the way a relay holds it just before FinishRun.
func finishedRun(t *testing.T, f lifecycleFixture, id session.SessionID) (*agent.Run, *runState) {
	t.Helper()
	engine := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog(), Policy: lifecycleAllowPolicy{}, Store: f.store, Model: "mock"})
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/repo", Revision: "in-tree-v1"}
	sess := session.New(id, session.ModeDefault, ref, session.Limits{}, time.Unix(0, 0))
	env := tool.MustEnvironment(ref, memfs.NewWorkspace("/repo"), memledger.New(), nil)
	run := engine.Run(t.Context(), sess, env, agent.RunRequest{Text: "go"})
	for range run.Events() {
	}
	st := &runState{run: run, sess: sess, settled: make(chan struct{})}
	f.svc.mu.Lock()
	f.svc.runs[id] = st
	f.svc.mu.Unlock()
	return run, st
}

// TestLeaseReleaseWhenIdleFinishExactPlanRunWithoutContinuationReleases: a plan run
// that holds a reserved continuation but ends at any stop other than
// plan_approved starts no proceed run, so finishExactPlanRun releases the lease
// itself and does not hand the entry lock to a continuation worker. The reserved
// continuation is built by hand: no real flow ends a run with a reservation at
// another stop deterministically.
func TestLeaseReleaseWhenIdleFinishExactPlanRunWithoutContinuationReleases(t *testing.T) {
	f, lease, _ := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, nil)
	id := session.SessionID("plan-finish-session")
	if err := f.svc.acquireLease(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	run, st := finishedRun(t, f, id)
	if stop, ok := st.sess.RecordedStopReason(); ok && stop == session.StopPlanApproved {
		t.Fatalf("precondition: the run stopped at %q", stop)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	f.svc.detachedControlWG.Add(1)
	f.svc.mu.Lock()
	st.planContinuation = &planContinuation{ctx: ctx, stop: stop, planRunID: run.RunID(), askID: "ask"}
	f.svc.mu.Unlock()

	if !f.svc.finishExactPlanRun(t.Context(), id, run) {
		t.Fatal("finishExactPlanRun did not take the run with a reserved continuation")
	}
	if got := lease.releases.Load(); got != 1 {
		t.Fatalf("lease releases = %d, want 1", got)
	}
	if !lease.free(t, id) {
		t.Fatal("lease still held after a plan run settled without a continuation")
	}
}

// TestLeaseReleaseWhenIdleKeepsLeaseOfSessionWithLiveRun: the helper never releases
// the lease under a run that is registered, whoever calls it.
func TestLeaseReleaseWhenIdleKeepsLeaseOfSessionWithLiveRun(t *testing.T) {
	f, lease, _ := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, nil)
	id := session.SessionID("live-session")
	if err := f.svc.acquireLease(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	finishedRun(t, f, id) // registered: the session still has a run in the registry.

	f.svc.releaseLeaseIfSettled(id)
	if got := lease.releases.Load(); got != 0 {
		t.Fatalf("lease released %d times under a registered run, want 0", got)
	}
	f.svc.mu.Lock()
	delete(f.svc.runs, id)
	f.svc.mu.Unlock()
	f.svc.releaseLeaseIfSettled(id)
	if got := lease.releases.Load(); got != 1 {
		t.Fatalf("lease releases once the run left the registry = %d, want 1", got)
	}
}

// TestLeaseReleaseWhenIdleControlsThatSettleNothingDoNotPinLease: a control takes the
// lease before it knows what it will find. A late or replayed decision, a broker
// or status error and a poll of an authorization that is still pending settle
// nothing, and on a replica that parks nothing they must not leave the lease
// held with no run and no timer.
func TestLeaseReleaseWhenIdleControlsThatSettleNothingDoNotPinLease(t *testing.T) {
	staleControl := func(_ lifecycleFixture, id session.SessionID) MCPAuthorizationControl {
		return MCPAuthorizationControl{SessionID: id, AuthorizationID: "authorization:stale"}
	}
	validControl := func(f lifecycleFixture, id session.SessionID) MCPAuthorizationControl {
		return MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
	}
	cases := []struct {
		name      string
		attachErr error
		statusErr error
		wantErr   bool
		control   func(lifecycleFixture, session.SessionID) MCPAuthorizationControl
		act       func(*Service, context.Context, session.SessionID, MCPAuthorizationControl) error
	}{
		{"stale cancel", nil, nil, true, staleControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.CancelMCPAuthorization(ctx, id, c)
			return err
		}},
		{"stale recheck", nil, nil, true, staleControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.RecheckMCPAuthorization(ctx, id, c)
			return err
		}},
		{"stale presentation", nil, nil, true, staleControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.MCPAuthorizationPresentation(ctx, id, c)
			return err
		}},
		{"broker attachment error", errors.New("broker down"), nil, true, validControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.RecheckMCPAuthorization(ctx, id, c)
			return err
		}},
		{"broker status error", nil, errors.New("status down"), true, validControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.RecheckMCPAuthorization(ctx, id, c)
			return err
		}},
		{"still pending", nil, nil, false, validControl, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			result, err := s.RecheckMCPAuthorization(ctx, id, c)
			if err == nil && result.Status != session.AuthorizationPending {
				return errors.New("the poll did not find the authorization pending")
			}
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, tc.attachErr, newExpiryClock().Now, newTimerRecorder().factory)
			f.attach.statusErr = tc.statusErr
			// This replica holds nothing for the session: it gave its lease up.
			f.svc.releaseLease(id)
			if !lease.free(t, id) {
				t.Fatal("precondition: the lease should be free")
			}

			err := tc.act(f.svc, t.Context(), id, tc.control(f, id))
			if tc.wantErr && err == nil {
				t.Fatal("the control succeeded, want it refused")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("control = %v", err)
			}
			if !lease.free(t, id) {
				t.Fatal("a control that settled nothing left this replica holding the lease")
			}
		})
	}
}

// forgetOnLoadStore fails its Loads once armed, after forgetting the session's
// expiry timer, as a claim that failed midway would have.
type forgetOnLoadStore struct {
	port.SessionStore
	armed atomic.Bool
	svc   atomic.Pointer[Service]
}

func (s *forgetOnLoadStore) Load(ctx context.Context, id session.SessionID) (*session.Session, error) {
	if s.armed.Load() {
		if svc := s.svc.Load(); svc != nil {
			svc.stopAuthorizationExpiry(id)
		}
		return nil, errors.New("store down")
	}
	return s.SessionStore.Load(ctx, id)
}

// TestLeaseReleaseWhenIdleExpiryFailureAfterTimerForgottenReleases: an expiry that
// fails after something else forgot its timer neither retries (the retry sees
// another entry registered) nor may keep the lease.
func TestLeaseReleaseWhenIdleExpiryFailureAfterTimerForgottenReleases(t *testing.T) {
	clock, timers := newExpiryClock(), newTimerRecorder()
	store := &forgetOnLoadStore{}
	f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, nil, clock.Now, timers.factory, func(cfg *Config) {
		store.SessionStore = cfg.Store
		cfg.Store = store
	})
	store.svc.Store(f.svc)
	timer := <-timers.created
	clock.set(f.pending.Authorization.ExpiresAt)
	store.armed.Store(true)
	timer.Fire()

	if got := lease.releases.Load(); got != 1 {
		t.Fatalf("lease releases = %d, want 1", got)
	}
	if !lease.free(t, id) {
		t.Fatal("lease still held after an expiry failed with its timer forgotten")
	}
}

// TestLeaseReleaseWhenIdleSkippedExpiryReleases: a parked run whose session has no
// pending authorization to time out holds nothing here and arms no timer, so it
// gives the lease back.
func TestLeaseReleaseWhenIdleSkippedExpiryReleases(t *testing.T) {
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
	f.svc.scheduleAuthorizationExpiry(id, session.PendingAuthorization{}, false)
	if got := lease.releases.Load(); got != 1 {
		t.Fatalf("lease releases = %d, want 1", got)
	}
	if !lease.free(t, id) {
		t.Fatal("lease still held with no authorization to expire")
	}
}
