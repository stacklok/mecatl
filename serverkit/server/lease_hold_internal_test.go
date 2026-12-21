package server

import (
	"context"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
)

// These tests cover the lease holds of Config.LeaseReleaseWhenIdle: the windows
// in which this replica needs the session lease while no run of its own is
// registered and the run-entry lock is free, and the rule that a control which
// starts no run gives back only a lease it took.

// holdEventually polls cond for up to five seconds.
func holdEventually(cond func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// TestLeaseHoldDefersReleaseUntilLastHoldEnds: a hold never releases by itself;
// a release asked for while holds are taken runs when the last one ends.
func TestLeaseHoldDefersReleaseUntilLastHoldEnds(t *testing.T) {
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, nil)
	first, second := f.svc.holdLease(id), f.svc.holdLease(id)

	first.end()
	if lease.free(t, id) {
		t.Fatal("ending a hold with no release asked for released the lease")
	}
	first = f.svc.holdLease(id)
	f.svc.releaseLeaseIfSettled(id)
	if lease.free(t, id) {
		t.Fatal("a release asked for under two holds released the lease")
	}
	first.end()
	first.end() // ending a hold twice does nothing
	if lease.free(t, id) {
		t.Fatal("the release ran while a hold was still taken")
	}
	second.end()
	if !lease.free(t, id) {
		t.Fatal("the release asked for under the holds did not run when the last one ended")
	}
}

// TestLeaseReleaseWhenIdleParkedRunHoldsLeaseUntilExpiryArmed: FinishRun of a run
// parked for external authorization removes the run from the registry before it
// takes the run-entry lock to arm the expiry timer. A control that gets the lock
// in between and asks for a release must not drop the lease of the parked run.
func TestLeaseReleaseWhenIdleParkedRunHoldsLeaseUntilExpiryArmed(t *testing.T) {
	timers := newTimerRecorder()
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, timers.factory)
	parkingRun, parkingSession := parkingRunFor(t, f)
	f.svc.mu.Lock()
	f.svc.runs[id] = &runState{run: parkingRun, sess: parkingSession, settled: make(chan struct{})}
	f.svc.mu.Unlock()

	// Take the entry lock as a concurrent control would, before FinishRun arms
	// the timer.
	unlock := f.svc.runEntryMu.lock(id)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		f.svc.FinishRun(id, parkingRun)
	}()
	if !holdEventually(func() bool {
		_, live := f.svc.LookupRun(id)
		return !live
	}) {
		unlock()
		t.Fatal("FinishRun did not remove the parked run")
	}
	if authorizationExpiryArmed(f.svc, id) {
		unlock()
		t.Fatal("precondition: the expiry was armed before FinishRun took the entry lock")
	}
	f.svc.releaseLeaseIfSettledLocked(id)
	freed := lease.free(t, id)
	unlock()
	<-finished
	if freed {
		t.Fatal("a release asked for before the parked run's expiry was armed dropped its lease")
	}
	<-timers.created
	if !authorizationExpiryArmed(f.svc, id) || lease.free(t, id) {
		t.Fatal("the parked run did not keep its lease and expiry")
	}
}

// TestLeaseReleaseWhenIdleGRPCPendingRecheckAppendsBeforeReleasing: a replica that
// holds no lease takes it for a gRPC recheck that finds the authorization still
// pending. The log does not hold the required event yet, so the relay appends
// it, and the lease the control took goes only after that append.
func TestLeaseReleaseWhenIdleGRPCPendingRecheckAppendsBeforeReleasing(t *testing.T) {
	log := memstore.NewEventLog()
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory, func(cfg *Config) {
		cfg.EventLog = log
	})
	diag := &lifecycleDiagnostics{}
	f.svc.cfg.Diagnostics = diag
	f.svc.releaseLease(id)

	err := NewHarnessServer(f.svc).RecheckMcpAuthorization(&recheckAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.RecheckMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: f.pending.Authorization.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if diag.contains("event log append failed") {
		t.Fatal("the relay's status append was refused: the lease was released before it")
	}
	if got := countAuthorizationEvents(t, log, id, session.EvAuthorizationRequired); got != 1 {
		t.Fatalf("required events in the log = %d, want 1", got)
	}
	if !lease.free(t, id) {
		t.Fatal("the lease the recheck took was not given back")
	}
}

// TestLeaseReleaseWhenIdleControlsKeepALeaseTheyDidNotTake: a control that starts
// no run gives back only a lease it took. A lease this replica already holds,
// with no run and no timer to show for it, stays held after an inspection, a
// refused or still-pending control, and a control refused by Drain before it
// could acquire.
func TestLeaseReleaseWhenIdleControlsKeepALeaseTheyDidNotTake(t *testing.T) {
	stale := func(lifecycleFixture, session.SessionID) MCPAuthorizationControl {
		return MCPAuthorizationControl{SessionID: "authorization-session", AuthorizationID: "authorization:stale"}
	}
	valid := func(f lifecycleFixture, id session.SessionID) MCPAuthorizationControl {
		return MCPAuthorizationControl{SessionID: id, AuthorizationID: f.pending.Authorization.ID}
	}
	cases := []struct {
		name    string
		drain   bool
		control func(lifecycleFixture, session.SessionID) MCPAuthorizationControl
		act     func(*Service, context.Context, session.SessionID, MCPAuthorizationControl) error
	}{
		{"presentation", false, valid, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.MCPAuthorizationPresentation(ctx, id, c)
			return err
		}},
		{"stale cancel", false, stale, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.CancelMCPAuthorization(ctx, id, c)
			return err
		}},
		{"still pending recheck", false, valid, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.RecheckMCPAuthorization(ctx, id, c)
			return err
		}},
		{"recheck refused by drain", true, valid, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.RecheckMCPAuthorization(ctx, id, c)
			return err
		}},
		{"presentation refused by drain", true, valid, func(s *Service, ctx context.Context, id session.SessionID, c MCPAuthorizationControl) error {
			_, err := s.MCPAuthorizationPresentation(ctx, id, c)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
			if tc.drain {
				f.svc.Drain()
			}
			_ = tc.act(f.svc, t.Context(), id, tc.control(f, id))
			if got := lease.releases.Load(); got != 0 || lease.free(t, id) {
				t.Fatalf("a control that took no lease released the one this replica holds (releases=%d)", got)
			}
		})
	}
}
