package app

import (
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// TestSchedulerRecordsAScheduleGrantsExpiryAtItsHorizon: with the scheduler
// running and no runs or other broker calls, the broker records a schedule
// grant reaching its horizon within a tick of it. A renewal before the
// horizon moves the record to the new grant's horizon: nothing is recorded
// at the old one. The broker and the scheduler share a clock the test moves;
// the clock skew is zero, so the broker counts the horizon where the store
// holds it.
func TestSchedulerRecordsAScheduleGrantsExpiryAtItsHorizon(t *testing.T) {
	const tick = 20 * time.Millisecond
	clock := &offsetClock{}
	storeDir := t.TempDir()
	hb := buildWithHostedAS1Edited(t, nil, map[string]string{"id_jag_max_lifetime": "1h", "schedule_grant_max_lifetime": "3h", "clock_skew": "0s"}, clock.Now, func(cfg *Config) {
		cfg.StoreDir, cfg.SchedulerEnabled, cfg.SchedulerTickInterval, cfg.schedulerClock = storeDir, true, tick, clock
	})
	js, err := jsonlstore.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	store := js.ScheduleStore()
	ctx := t.Context()
	sched := port.Schedule{
		Spec: port.ScheduleSpec{
			Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 0 1 1 *"}, Mode: session.ModePlan,
			CreatedAt: time.Now(),
		},
		State: port.ScheduleState{Enabled: true, NextFireAt: time.Now().Add(365 * 24 * time.Hour)},
	}
	id, digest, err := server.ScheduleGrantRef(sched, server.ScheduleDigestVersion)
	if err != nil {
		t.Fatal(err)
	}
	// setUp sets the schedule up at the broker, asking for horizon, with a
	// fresh sign-in, and stores the setup as the server does.
	setUp := func(horizon time.Time) identitybroker.CompletedScheduleSetup {
		t.Helper()
		g := hb.signIn(t)
		setup, err := hb.built.IdentityBroker.BeginScheduleSetup(ctx, identitybroker.BeginScheduleSetupRequest{
			ScheduleID: id, Owner: g.owner(), AccessToken: g.access, Horizon: horizon, Definition: builtinMainRef(), Digest: digest,
		})
		if err != nil {
			t.Fatalf("BeginScheduleSetup: %v", err)
		}
		done, err := hb.built.IdentityBroker.CompleteScheduleSetup(ctx, identitybroker.CompleteScheduleSetupRequest{
			ScheduleID: id, SetupID: setup.SetupID, Owner: g.owner(),
		})
		if err != nil {
			t.Fatalf("CompleteScheduleSetup: %v", err)
		}
		sched.Spec.Setup = port.ScheduleSetup{Horizon: done.Horizon, DigestVersion: digest.Version, Digest: digest.Value}
		if err := store.Save(ctx, sched); err != nil {
			t.Fatal(err)
		}
		return done
	}
	expired := func() []auditEvent {
		return readAudit(t, hb.cfg.IdentityBrokerAuditFile, identitybroker.TypeScheduleExpired)
	}

	first := setUp(time.Now().Add(time.Hour))
	renewed := setUp(time.Now().Add(2 * time.Hour))
	if !renewed.Horizon.After(first.Horizon) {
		t.Fatalf("renewed horizon %v, want after the first %v", renewed.Horizon, first.Horizon)
	}

	for _, at := range []time.Time{first.Horizon.Add(time.Second), renewed.Horizon.Add(-time.Second)} {
		clock.Set(at)
		time.Sleep(10 * tick)
		if recs := expired(); len(recs) != 0 {
			t.Fatalf("expiry records %v at %v, before the renewed horizon %v", recs, at, renewed.Horizon)
		}
	}

	clock.Set(renewed.Horizon)
	deadline := time.Now().Add(10 * time.Second)
	for len(expired()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no expiry record after the horizon %v with the scheduler ticking every %v", renewed.Horizon, tick)
		}
		time.Sleep(tick)
	}
	recs := expired()
	if len(recs) != 1 || recs[0].data()["grant_record"] != renewed.Record || recs[0].data()["schedule_id"] != id {
		t.Fatalf("expiry records %v, want one ending the renewed grant %s of %s", recs, renewed.Record, id)
	}
}
