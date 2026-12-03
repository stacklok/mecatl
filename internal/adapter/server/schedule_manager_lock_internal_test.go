package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/port"
)

// storeGate stops a store call on a schedule until released: entered is
// closed when a call reaches the gate, and the call returns once release is
// closed.
type storeGate struct {
	entered chan struct{}
	release chan struct{}
}

func newStoreGate() *storeGate {
	return &storeGate{entered: make(chan struct{}), release: make(chan struct{})}
}

// gatedScheduleStore holds the first Load, Save, Delete or BeginDelete of a
// named schedule at the gate set for that call. Other calls pass through.
type gatedScheduleStore struct {
	port.ScheduleStore
	mu    sync.Mutex
	gates map[string]*storeGate // "op/name" -> gate, used once
}

func (s *gatedScheduleStore) gateOn(op, name string) *storeGate {
	g := newStoreGate()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gates == nil {
		s.gates = map[string]*storeGate{}
	}
	s.gates[op+"/"+name] = g
	return g
}

func (s *gatedScheduleStore) pass(op, name string) {
	s.mu.Lock()
	g := s.gates[op+"/"+name]
	delete(s.gates, op+"/"+name)
	s.mu.Unlock()
	if g != nil {
		close(g.entered)
		<-g.release
	}
}

func (s *gatedScheduleStore) Load(ctx context.Context, name string) (port.Schedule, error) {
	s.pass("load", name)
	return s.ScheduleStore.Load(ctx, name)
}

func (s *gatedScheduleStore) Save(ctx context.Context, sched port.Schedule) error {
	s.pass("save", sched.Spec.Name)
	return s.ScheduleStore.Save(ctx, sched)
}

func (s *gatedScheduleStore) Delete(ctx context.Context, name string) error {
	s.pass("delete", name)
	return s.ScheduleStore.Delete(ctx, name)
}

func (s *gatedScheduleStore) BeginDelete(ctx context.Context, name, deletionID string) (port.Schedule, error) {
	s.pass("begindelete", name)
	return s.ScheduleStore.(port.ScheduleDeletionStore).BeginDelete(ctx, name, deletionID)
}

// Create passes through, so ownership-enforced creation finds the store's
// atomic create.
func (s *gatedScheduleStore) Create(ctx context.Context, sched port.Schedule) error {
	return s.ScheduleStore.(port.ScheduleCreator).Create(ctx, sched)
}

type lockFixture struct {
	*setupFixture
	gates *gatedScheduleStore
}

func newLockFixture(t *testing.T) *lockFixture {
	t.Helper()
	f := &lockFixture{setupFixture: newSetupFixture(t)}
	f.gates = &gatedScheduleStore{ScheduleStore: f.svc.schedMgr.schedStore}
	f.svc.schedMgr.schedStore = f.gates
	return f
}

func (f *lockFixture) physical(t *testing.T, name string) string {
	t.Helper()
	return f.svc.schedMgr.physicalScheduleName(as(t, setupAlice, ""), name)
}

// setupRecord is the record a setup of schedule name's current fields makes.
func (f *lockFixture) setupRecord(t *testing.T, name string) port.ScheduleSetup {
	t.Helper()
	stored, err := f.store.Load(t.Context(), f.physical(t, name))
	if err != nil {
		t.Fatal(err)
	}
	_, digest, err := ScheduleGrantRef(stored, "")
	if err != nil {
		t.Fatal(err)
	}
	return port.ScheduleSetup{Horizon: f.now.Add(time.Hour), DigestVersion: digest.Version, Digest: digest.Value}
}

// record runs recordScheduleSetup on alice's schedule name in a goroutine
// and delivers its error.
func (f *lockFixture) record(t *testing.T, name string, created time.Time, setup port.ScheduleSetup) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	physical := f.physical(t, name)
	go func() { done <- f.svc.schedMgr.recordScheduleSetup(t.Context(), physical, created, setup) }()
	return done
}

// edit changes alice's schedule name's prompt through UpdateSchedule in a
// goroutine and delivers its error.
func (f *lockFixture) edit(t *testing.T, name, prompt string) <-chan error {
	t.Helper()
	ctx := as(t, setupAlice, "")
	sched, err := f.svc.schedMgr.GetSchedule(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	sched.Spec.Prompt = prompt
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.schedMgr.UpdateSchedule(ctx, sched.Spec)
		done <- err
	}()
	return done
}

func waitEntered(t *testing.T, g *storeGate) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("store call never reached its gate")
	}
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("call did not complete")
		return nil
	}
}

// requirePending fails if done completes within a short while: the call is
// blocked behind a lock, which no event orders for the test to wait on.
func requirePending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("call completed while a write to the same schedule was in progress: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func (f *lockFixture) storedSchedule(t *testing.T, name string) (port.Schedule, error) {
	t.Helper()
	return f.store.Load(t.Context(), f.physical(t, name))
}

// An update that starts while a setup's record is being written waits for it,
// so the record does not overwrite the edit and the edit does not drop the
// record. The edited schedule then reads as needing setup.
func TestScheduleUpdateWaitsForSetupRecordWrite(t *testing.T) {
	f := newLockFixture(t)
	created := f.create(t, "nightly").Spec.CreatedAt
	setup := f.setupRecord(t, "nightly")
	gate := f.gates.gateOn("save", f.physical(t, "nightly"))

	recorded := f.record(t, "nightly", created, setup)
	waitEntered(t, gate)
	edited := f.edit(t, "nightly", "summarize the closed issues")
	requirePending(t, edited)

	close(gate.release)
	if err := waitDone(t, recorded); err != nil {
		t.Fatalf("recordScheduleSetup: %v", err)
	}
	if err := waitDone(t, edited); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	got, err := f.storedSchedule(t, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Prompt != "summarize the closed issues" {
		t.Fatalf("stored prompt = %q, want the edited one", got.Spec.Prompt)
	}
	if got.Spec.Setup.Digest != setup.Digest {
		t.Fatalf("stored setup digest = %q, want the one recorded %q", got.Spec.Setup.Digest, setup.Digest)
	}
	if st := f.status(t, "nightly"); st.State != ScheduleSetupChangedSinceSetup {
		t.Fatalf("status after the edit = %+v, want changed_since_setup", st)
	}
}

// A setup of the pre-edit schedule that records after the edit is refused and
// leaves the stored record as it was.
func TestScheduleSetupRecordRefusedWhenEditedMeanwhile(t *testing.T) {
	f := newLockFixture(t)
	created := f.create(t, "nightly").Spec.CreatedAt
	setup := f.setupRecord(t, "nightly")
	before, err := f.storedSchedule(t, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	gate := f.gates.gateOn("save", f.physical(t, "nightly"))

	edited := f.edit(t, "nightly", "summarize the closed issues")
	waitEntered(t, gate)
	recorded := f.record(t, "nightly", created, setup)
	requirePending(t, recorded)

	close(gate.release)
	if err := waitDone(t, edited); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	err = waitDone(t, recorded)
	if !errors.Is(err, ErrFailedPrecondition) {
		t.Fatalf("recordScheduleSetup = %v, want ErrFailedPrecondition", err)
	}
	got, err := f.storedSchedule(t, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Setup.Digest != before.Spec.Setup.Digest || got.Spec.Setup.Digest != "" {
		t.Fatalf("stored setup = %+v, want it unchanged", got.Spec.Setup)
	}
}

// A setup that records after a delete does not bring the schedule back.
func TestScheduleSetupRecordDoesNotResurrectADeletedSchedule(t *testing.T) {
	f := newLockFixture(t)
	created := f.create(t, "nightly").Spec.CreatedAt
	setup := f.setupRecord(t, "nightly")
	gate := f.gates.gateOn("delete", f.physical(t, "nightly"))

	deleted := make(chan error, 1)
	ctx := as(t, setupAlice, "")
	go func() { deleted <- f.svc.schedMgr.DeleteSchedule(ctx, "nightly") }()
	waitEntered(t, gate)
	recorded := f.record(t, "nightly", created, setup)
	requirePending(t, recorded)

	close(gate.release)
	if err := waitDone(t, deleted); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	if err := waitDone(t, recorded); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("recordScheduleSetup = %v, want ErrScheduleNotFound", err)
	}
	if _, err := f.storedSchedule(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("Load after delete = %v, want ErrScheduleNotFound", err)
	}
}

// A revocation records after an edit changed the digest.
func TestScheduleRevocationRecordsAfterAnEdit(t *testing.T) {
	f := newLockFixture(t)
	created := f.create(t, "nightly").Spec.CreatedAt
	if err := waitDone(t, f.record(t, "nightly", created, f.setupRecord(t, "nightly"))); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := waitDone(t, f.edit(t, "nightly", "summarize the closed issues")); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	if err := waitDone(t, f.record(t, "nightly", created, port.ScheduleSetup{Revoked: true})); err != nil {
		t.Fatalf("revocation: %v", err)
	}
	if got := f.stored(t, "nightly"); !got.Revoked {
		t.Fatalf("stored setup = %+v, want revoked", got)
	}
}

// A write held on one schedule does not hold up another schedule.
func TestScheduleWriteLockIsPerSchedule(t *testing.T) {
	f := newLockFixture(t)
	created := f.create(t, "nightly").Spec.CreatedAt
	f.create(t, "weekly")
	setup := f.setupRecord(t, "nightly")
	gate := f.gates.gateOn("save", f.physical(t, "nightly"))

	recorded := f.record(t, "nightly", created, setup)
	waitEntered(t, gate)
	if err := waitDone(t, f.edit(t, "weekly", "summarize the closed issues")); err != nil {
		t.Fatalf("UpdateSchedule of another schedule: %v", err)
	}

	close(gate.release)
	if err := waitDone(t, recorded); err != nil {
		t.Fatalf("recordScheduleSetup: %v", err)
	}
}
