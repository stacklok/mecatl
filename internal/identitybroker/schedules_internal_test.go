package identitybroker

import (
	"errors"
	"testing"
	"time"
)

var (
	testScheduleKey = scheduleKey{workload: Workload{Name: "mecak8s"}, id: "sch-nightly-7"}
	testAlice       = Owner{Issuer: "https://login.example.com", Subject: "alice-204"}
)

// beginPending is an update that begins a setup at now, as begin setup does.
func beginPending(id string, now time.Time) func(*scheduleState) error {
	return func(s *scheduleState) error {
		s.owner = testAlice
		s.pending = &pendingSetup{
			id:        id,
			grant:     scheduleGrant{refreshToken: NewToken("rt-" + id), horizon: now.Add(time.Hour), user: User{Owner: testAlice}},
			expiresAt: now.Add(pendingSetupLifetime),
		}
		return nil
	}
}

func TestMemorySchedulesDropAPendingSetupAtItsExpiry(t *testing.T) {
	m := newMemorySchedules()
	start := time.Unix(1_800_000_000, 0)
	if err := m.update(testScheduleKey, start, beginPending("su_1", start)); err != nil {
		t.Fatal(err)
	}
	if s := m.load(testScheduleKey, start.Add(pendingSetupLifetime-time.Second)); s.pending == nil || s.pending.id != "su_1" || s.owner != testAlice {
		t.Fatalf("state just before the pending setup's expiry = %+v, want it pending for Alice", s)
	}
	if s := m.load(testScheduleKey, start.Add(pendingSetupLifetime)); !s.empty() || s.owner != (Owner{}) {
		t.Fatalf("state at the pending setup's expiry = %+v, want nothing, owner included", s)
	}
	if len(m.states) != 0 || len(m.pendingOrder) != 0 {
		t.Fatalf("the store keeps %d schedules and %d expiries, want none", len(m.states), len(m.pendingOrder))
	}
}

// TestMemorySchedulesKeepTheStoredGrantPastAPendingSetup: a renewal's pending
// setup expiring leaves the stored grant and the owner, and an earlier
// setup's expiry never drops a later setup.
func TestMemorySchedulesKeepTheStoredGrantPastAPendingSetup(t *testing.T) {
	m := newMemorySchedules()
	start := time.Unix(1_800_000_000, 0)
	stored := &scheduleGrant{
		refreshToken: NewToken("rt-stored"), horizon: start.Add(time.Hour), sourceJTI: "jti-setup",
		definition: DefinitionRef{Source: SourceSystem, Name: BuiltinMain, Revision: "v1"},
		ceiling:    NewCeiling(CeilingServer{Server: "calendar"}), record: "rec_setup",
	}
	if err := m.update(testScheduleKey, start, func(s *scheduleState) error { s.owner, s.grant = testAlice, stored; return nil }); err != nil {
		t.Fatal(err)
	}
	_ = m.update(testScheduleKey, start, beginPending("su_1", start))
	later := start.Add(time.Minute)
	_ = m.update(testScheduleKey, later, beginPending("su_2", later))
	s := m.load(testScheduleKey, start.Add(pendingSetupLifetime))
	if s.pending == nil || s.pending.id != "su_2" || s.grant != stored {
		t.Fatalf("state at the first setup's expiry = %+v, want the second setup beside the stored grant", s)
	}
	s = m.load(testScheduleKey, later.Add(pendingSetupLifetime))
	if s.pending != nil || s.grant != stored || s.owner != testAlice {
		t.Fatalf("state at the second setup's expiry = %+v, want only the stored grant, for Alice", s)
	}
}

func TestMemorySchedulesKeepTheEndedMarkerForItsLifetime(t *testing.T) {
	m := newMemorySchedules()
	start := time.Unix(1_800_000_000, 0)
	_ = m.update(testScheduleKey, start, beginPending("su_1", start))
	end := func(s *scheduleState) error {
		*s = scheduleState{owner: s.owner, ended: ReasonScheduleEnded, endedAt: start}
		return nil
	}
	if err := m.update(testScheduleKey, start, end); err != nil {
		t.Fatal(err)
	}
	if s := m.load(testScheduleKey, start.Add(scheduleEndedLifetime-time.Second)); s.ended != ReasonScheduleEnded || s.owner != testAlice || s.pending != nil {
		t.Fatalf("state before the marker lapses = %+v, want Alice's ended schedule and no pending setup", s)
	}
	if s := m.load(testScheduleKey, start.Add(scheduleEndedLifetime)); !s.empty() {
		t.Fatalf("state once the marker lapses = %+v, want nothing", s)
	}
	if len(m.states) != 0 || len(m.endedOrder) != 0 || len(m.pendingOrder) != 0 {
		t.Fatalf("the store keeps %d schedules, %d ended and %d pending expiries, want none", len(m.states), len(m.endedOrder), len(m.pendingOrder))
	}
}

// TestMemorySchedulesKeepARevocationForAPendingSetupsLifetime: a revocation
// of a schedule holding nothing is kept, so a setup begun before it sees it,
// until pendingSetupLifetime after the latest revocation.
func TestMemorySchedulesKeepARevocationForAPendingSetupsLifetime(t *testing.T) {
	m := newMemorySchedules()
	start := time.Unix(1_800_000_000, 0)
	revoke := func(at time.Time) {
		_ = m.update(testScheduleKey, at, func(s *scheduleState) error {
			s.revocations, s.revokedAt = s.revocations+1, at
			return nil
		})
	}
	revoke(start)
	later := start.Add(time.Minute)
	revoke(later)
	if s := m.load(testScheduleKey, start.Add(pendingSetupLifetime)); s.revocations != 2 {
		t.Fatalf("state at the first revocation's expiry = %+v, want both revocations counted", s)
	}
	if s := m.load(testScheduleKey, later.Add(pendingSetupLifetime)); !s.empty() || s.revocations != 0 {
		t.Fatalf("state at the second revocation's expiry = %+v, want nothing", s)
	}
	if len(m.states) != 0 || len(m.revokedOrder) != 0 {
		t.Fatalf("the store keeps %d schedules and %d revocation expiries, want none", len(m.states), len(m.revokedOrder))
	}
}

func TestMemorySchedulesKeepTheStateWhenAnUpdateFails(t *testing.T) {
	m := newMemorySchedules()
	start := time.Unix(1_800_000_000, 0)
	_ = m.update(testScheduleKey, start, beginPending("su_1", start))
	refused := errors.New("refused")
	err := m.update(testScheduleKey, start, func(s *scheduleState) error {
		s.pending = nil
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("update = %v, want fn's error", err)
	}
	if s := m.load(testScheduleKey, start); s.pending == nil || s.pending.id != "su_1" {
		t.Fatalf("state after a failed update = %+v, want the pending setup kept", s)
	}
	other := scheduleKey{workload: Workload{Name: "mecak8s", Verified: true}, id: testScheduleKey.id}
	if s := m.load(other, start); !s.empty() {
		t.Fatalf("another workload's schedule of the same ID = %+v, want nothing", s)
	}
}
