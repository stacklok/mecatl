package server

import (
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// TestScheduleSetupReaderFollowsTheSchedule pins the setup status the
// Schedule tool reads to ask a new schedule's owner: the read's state and
// digest, the owner's own schedules only, and set_up once setup with that
// digest succeeds.
func TestScheduleSetupReaderFollowsTheSchedule(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	reader := port.ScheduleSetupReader(f.svc.schedMgr)

	got, available, err := reader.ScheduleSetupStatus(as(t, setupAlice, ""), "nightly")
	if err != nil || !available {
		t.Fatalf("status of a new schedule = %+v, %v, %v; want available", got, available, err)
	}
	if got.State != ScheduleSetupNotSetUp || got.Digest != f.digest(t, "nightly") {
		t.Fatalf("status of a new schedule = %+v, want not_set_up at the read's digest", got)
	}

	bob := &session.Principal{Issuer: setupAlice.Issuer, Subject: "bob-7", GrantType: session.GrantTypeUser}
	if _, _, err := reader.ScheduleSetupStatus(as(t, bob, ""), "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("bob's read of alice's schedule = %v, want not found", err)
	}

	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", got.Digest); err != nil {
		t.Fatalf("SetUpSchedule with the reader's digest: %v", err)
	}
	after, _, err := reader.ScheduleSetupStatus(as(t, setupAlice, ""), "nightly")
	if err != nil || after.State != port.ScheduleSetupSetUp || after.Digest != got.Digest {
		t.Fatalf("status after setup = %+v, %v; want set_up at the same digest", after, err)
	}
}

// TestScheduleSetupReaderUnavailableWithoutGrants: with schedule grants off,
// or no identity broker, the Schedule tool reads no setup status and asks no
// one.
func TestScheduleSetupReaderUnavailableWithoutGrants(t *testing.T) {
	t.Run("grants off", func(t *testing.T) {
		f := newSetupFixtureWith(t, false)
		f.create(t, "nightly")
		if _, available, err := f.svc.schedMgr.ScheduleSetupStatus(as(t, setupAlice, ""), "nightly"); available || err != nil {
			t.Fatalf("status with grants off: available %v, err %v; want unavailable", available, err)
		}
	})
	t.Run("no identity broker", func(t *testing.T) {
		store, err := jsonlstore.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(Config{Engine: brokerEngineResult().Engine, Store: store, PlacementProvider: brokerPlacementProvider{}, PlacementScope: "test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		if _, err := svc.CreateSchedule(t.Context(), port.ScheduleSpec{Name: "nightly", Prompt: "p", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mode: session.ModePlan}); err != nil {
			t.Fatal(err)
		}
		if _, available, err := svc.schedMgr.ScheduleSetupStatus(t.Context(), "nightly"); available || err != nil {
			t.Fatalf("status without the broker: available %v, err %v; want unavailable", available, err)
		}
	})
}

// TestToProtoAskCarriesTheScheduleSetupScope: a schedule-setup ask names its
// schedule and digest on the wire; an ordinary ask carries none, even with a
// stray scope.
func TestToProtoAskCarriesTheScheduleSetupScope(t *testing.T) {
	scope := &session.ScheduleSetupPendingScope{Name: "nightly", Digest: "1:abc"}
	got := toProtoAsk(session.PendingAsk{AskID: "a1", Tool: "Schedule", Call: "c1", Origin: session.ApprovalOriginScheduleSetup, ScheduleSetup: scope})
	if got.GetScheduleSetup().GetName() != "nightly" || got.GetScheduleSetup().GetDigest() != "1:abc" || got.GetTool() != "Schedule" {
		t.Fatalf("schedule-setup ask on the wire = %v", got)
	}
	if got := toProtoAsk(session.PendingAsk{AskID: "a2", Tool: "Schedule", Origin: session.ApprovalOriginPermission, ScheduleSetup: scope}); got.GetScheduleSetup() != nil {
		t.Fatalf("ordinary ask carries a schedule: %v", got)
	}
}

// TestPersistedScheduleSetupAskResolvesAsAnOrdinaryAsk: a schedule-setup ask
// restored after a restart is answered through the ordinary ask control, not
// refused as a plan.
func TestPersistedScheduleSetupAskResolvesAsAnOrdinaryAsk(t *testing.T) {
	f := newSetupFixture(t)
	for _, tc := range []struct {
		origin  session.ApprovalOrigin
		scope   *session.ScheduleSetupPendingScope
		wantErr error
	}{
		{origin: session.ApprovalOriginScheduleSetup, scope: &session.ScheduleSetupPendingScope{Name: "nightly", Digest: "1:abc"}},
		{origin: session.ApprovalOriginPlan, wantErr: ErrPlanResolutionRequired},
	} {
		sess := session.New("s1", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "r1"}, session.Limits{}, time.Unix(0, 0))
		sess.BeginRun("run-1")
		if err := sess.BeginTurn(); err != nil {
			t.Fatal(err)
		}
		ask := session.PendingAsk{AskID: "ask-1", Tool: "Schedule", Call: "c1", Origin: tc.origin, ScheduleSetup: tc.scope}
		if err := sess.PauseForApproval(ask); err != nil {
			t.Fatalf("%s: PauseForApproval: %v", tc.origin, err)
		}
		err := f.svc.validatePersistedRunAsk(sess, sess.RunID(), agent.ApprovalResolution{AskID: "ask-1", Verdict: session.VerdictAllowOnce}, false)
		if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
			t.Fatalf("%s: validatePersistedRunAsk = %v, want %v", tc.origin, err, tc.wantErr)
		}
	}
}
