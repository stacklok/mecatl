package server_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// countingEventLog wraps the in-memory event log, counts DeleteEvents calls, and
// can fail them.
type countingEventLog struct {
	*memstore.EventLog
	mu      sync.Mutex
	deletes []session.SessionID
	err     error
}

func (l *countingEventLog) DeleteEvents(ctx context.Context, id session.SessionID) error {
	l.mu.Lock()
	l.deletes = append(l.deletes, id)
	err := l.err
	l.mu.Unlock()
	if err != nil {
		return err
	}
	return l.EventLog.DeleteEvents(ctx, id)
}

func (l *countingEventLog) deleted() []session.SessionID {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.deletes)
}

// readOnlyEventLog is a separate event log that offers only the port.EventLog
// methods, hiding the optional deleter of what it wraps.
type readOnlyEventLog struct{ port.EventLog }

// grantRecordingLease records the highest token its inner lease granted per id.
type grantRecordingLease struct {
	port.SessionLease
	mu  sync.Mutex
	max map[session.SessionID]uint64
}

func (l *grantRecordingLease) Acquire(ctx context.Context, id session.SessionID, owner string) (port.Lease, error) {
	lease, err := l.SessionLease.Acquire(ctx, id, owner)
	if err == nil {
		l.mu.Lock()
		l.max[id] = max(l.max[id], lease.Token)
		l.mu.Unlock()
	}
	return lease, err
}

func (l *grantRecordingLease) highest(id session.SessionID) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.max[id]
}

// tickClock is a settable clock for the store's save stamps.
type tickClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tickClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *tickClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// failingDeleteStore fails the delete operations it is told to, so a test can
// prove the event log is not touched when the store delete did not succeed.
type failingDeleteStore struct {
	*memstore.Store
	err error
}

func (s *failingDeleteStore) Delete(context.Context, session.SessionID) error { return s.err }

func (s *failingDeleteStore) DeleteSessionIfUnchanged(context.Context, port.SessionDiscoveryMeta) (bool, error) {
	return false, s.err
}

// pairedStore is a store that is also the session's event log: its own Delete
// removes the events, directly on the in-memory log. The embedded counting
// wrapper sees only calls made through the pairedStore's DeleteEvents, which
// are the service's.
type pairedStore struct {
	*memstore.Store
	*countingEventLog
}

func (p *pairedStore) Delete(ctx context.Context, id session.SessionID) error {
	if err := p.Store.Delete(ctx, id); err != nil {
		return err
	}
	return p.EventLog.DeleteEvents(ctx, id)
}

func (p *pairedStore) DeleteSessionIfUnchanged(ctx context.Context, expected port.SessionDiscoveryMeta) (bool, error) {
	deleted, err := p.Store.DeleteSessionIfUnchanged(ctx, expected)
	if deleted {
		err = errors.Join(err, p.EventLog.DeleteEvents(ctx, expected.ID))
	}
	return deleted, err
}

type deleteEventsFixture struct {
	svc   *server.Service
	store port.SessionStore
	log   port.EventLog
	// deleter is the counting wrapper, when the log is one.
	deleter *countingEventLog
	lease   *grantRecordingLease
	diag    *recordingDiagnostics
	clock   *tickClock
}

// newDeleteEventsService builds a service whose store and event log are two
// values (the shape a host that embeds the server passes), recording a run's
// events into the log.
func newDeleteEventsService(t *testing.T, configure func(*server.Config, *deleteEventsFixture)) *deleteEventsFixture {
	t.Helper()
	fx := &deleteEventsFixture{diag: &recordingDiagnostics{}, clock: &tickClock{t: time.Unix(1, 0)}}
	store := memstore.New(memstore.WithNow(fx.clock.now))
	fx.store = store
	fx.deleter = &countingEventLog{EventLog: memstore.NewEventLog()}
	fx.log = fx.deleter
	fx.lease = &grantRecordingLease{SessionLease: memstore.NewLease(time.Hour, nil), max: map[session.SessionID]uint64{}}
	cfg := server.Config{
		Engine:       agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test", Store: store}),
		Store:        store,
		EventLog:     fx.log,
		Diagnostics:  fx.diag,
		Now:          func() time.Time { return time.Unix(1, 0) },
		SessionLease: fx.lease, LeaseOwner: "manager", LeaseTTL: time.Hour, LeaseRenewInterval: time.Hour,
		LocalStorageMaintenanceSingleWriter: true,
	}
	if configure != nil {
		configure(&cfg, fx)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	fx.svc = svc
	return fx
}

// completedSession creates an idle session whose earlier run took and released
// its lease, records events for it and reports how many.
func (fx *deleteEventsFixture) completedSession(t *testing.T) (session.SessionID, int) {
	t.Helper()
	return fx.completedSessionAs(t.Context(), t)
}

// completedSessionAs is completedSession for the caller in ctx.
func (fx *deleteEventsFixture) completedSessionAs(ctx context.Context, t *testing.T) (session.SessionID, int) {
	t.Helper()
	sess, err := fx.svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// An earlier owner's run held the lease and released it.
	held, err := fx.lease.Acquire(ctx, sess.ID, "earlier-owner")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := fx.lease.Release(ctx, held); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// The relay of a transport records a run's events; plant the same kind of
	// record here, as this test drives the service without a transport.
	for seq, text := range []string{"hello", "world"} {
		ev := session.Event{Type: session.EvMessageDelta, Seq: int64(seq) + 1, Text: text}
		if err := fx.log.Append(ctx, sess.ID, ev); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	return sess.ID, eventCount(t, fx.log, sess.ID)
}

func eventCount(t *testing.T, log port.EventLog, id session.SessionID) int {
	t.Helper()
	var n int
	for _, err := range log.Read(t.Context(), id) {
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		n++
	}
	return n
}

func candidateFor(t *testing.T, fx *deleteEventsFixture, id session.SessionID) port.SessionDiscoveryMeta {
	t.Helper()
	page, err := fx.store.(port.SessionMetadataPager).PageSessionMetadata(t.Context(), port.SessionMetadataPageRequest{Limit: 10})
	if err != nil {
		t.Fatalf("PageSessionMetadata: %v", err)
	}
	for _, row := range page.Sessions {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("session %q is not in the metadata page %+v", id, page)
	return port.SessionDiscoveryMeta{}
}

const eventDeleteFailedWarning = "event log delete after session delete failed"

// deletePaths are the server's three ways to delete a session, each taking the
// session's own id.
func deletePaths() map[string]func(*testing.T, *deleteEventsFixture, session.SessionID) error {
	return map[string]func(*testing.T, *deleteEventsFixture, session.SessionID) error{
		"DeleteSession": func(t *testing.T, fx *deleteEventsFixture, id session.SessionID) error {
			return fx.svc.DeleteSession(t.Context(), id)
		},
		"DeleteSessionForRetention": func(t *testing.T, fx *deleteEventsFixture, id session.SessionID) error {
			return fx.svc.DeleteSessionForRetention(t.Context(), id)
		},
		"DeleteSessionForRetentionCandidate": func(t *testing.T, fx *deleteEventsFixture, id session.SessionID) error {
			return fx.svc.DeleteSessionForRetentionCandidate(t.Context(), candidateFor(t, fx, id), "age")
		},
	}
}

// TestDeleteRemovesTheSessionsEventLog pins that every server delete path
// removes the events of a session from an event log that is a separate value
// from the store, and keeps the lease record's token counter: a later Acquire
// for the same id returns a strictly greater token.
func TestDeleteRemovesTheSessionsEventLog(t *testing.T) {
	for name, del := range deletePaths() {
		t.Run(name, func(t *testing.T) {
			fx := newDeleteEventsService(t, nil)
			id, _ := fx.completedSession(t)
			other, otherEvents := fx.completedSession(t)

			if err := del(t, fx, id); err != nil {
				t.Fatalf("delete: %v", err)
			}

			if _, err := fx.store.Load(t.Context(), id); !errors.Is(err, port.ErrSessionNotFound) {
				t.Fatalf("Load after delete = %v, want not found", err)
			}
			if n := eventCount(t, fx.log, id); n != 0 {
				t.Errorf("%d event(s) remain for the deleted session; the server must delete them through port.EventLogDeleter", n)
			}
			if n := eventCount(t, fx.log, other); n != otherEvents {
				t.Errorf("unrelated session has %d events, want %d", n, otherEvents)
			}
			// The lease record outlives the delete and its counter does not restart.
			granted := fx.lease.highest(id)
			if granted == 0 {
				t.Fatal("no lease was granted, so the test would prove nothing about its tokens")
			}
			after, err := fx.lease.SessionLease.Acquire(t.Context(), id, "a-later-owner")
			if err != nil {
				t.Fatalf("Acquire after delete: %v", err)
			}
			if after.Token <= granted {
				t.Errorf("token after delete = %d, want strictly greater than the %d granted before", after.Token, granted)
			}
		})
	}
}

// TestDeleteOfACandidateThatChangedKeepsTheEventLog pins that the event log is
// deleted only after the conditional delete returned true: a candidate that
// changed between planning and deletion keeps its snapshot and events, and the
// optional port is never called.
func TestDeleteOfACandidateThatChangedKeepsTheEventLog(t *testing.T) {
	fx := newDeleteEventsService(t, nil)
	id, events := fx.completedSession(t)
	stale := candidateFor(t, fx, id)
	fx.clock.advance(time.Second) // the store stamps saves with this clock
	if _, err := fx.svc.RenameSession(t.Context(), id, "changed after planning"); err != nil {
		t.Fatalf("RenameSession: %v", err)
	}

	err := fx.svc.DeleteSessionForRetentionCandidate(t.Context(), stale, "age")
	if !errors.Is(err, server.ErrFailedPrecondition) {
		t.Fatalf("delete of a changed candidate = %v, want ErrFailedPrecondition", err)
	}
	if _, err := fx.store.Load(t.Context(), id); err != nil {
		t.Errorf("the changed candidate's snapshot was lost: %v", err)
	}
	// The rename recorded one more event; none of the planted ones may be gone.
	if n := eventCount(t, fx.log, id); n < events {
		t.Errorf("events after a refused delete = %d, want at least the %d planted", n, events)
	}
	if got := fx.deleter.deleted(); len(got) != 0 {
		t.Errorf("DeleteEvents called for %v after a conditional delete that returned false", got)
	}
}

// TestDeleteSucceedsWhenTheEventLogCannotBeDeleted pins the documented outcome
// of a failed event-log delete on every delete path: the session is already
// gone, so the delete succeeds and the failure is logged for the operator.
func TestDeleteSucceedsWhenTheEventLogCannotBeDeleted(t *testing.T) {
	for name, del := range deletePaths() {
		t.Run(name, func(t *testing.T) {
			fx := newDeleteEventsService(t, nil)
			id, events := fx.completedSession(t)
			fx.deleter.err = errors.New("event backend unavailable")

			if err := del(t, fx, id); err != nil {
				t.Fatalf("delete = %v, want success: the session record is gone", err)
			}
			if _, err := fx.store.Load(t.Context(), id); !errors.Is(err, port.ErrSessionNotFound) {
				t.Fatalf("Load after delete = %v, want not found", err)
			}
			if n := eventCount(t, fx.log, id); n != events {
				t.Errorf("events = %d, want the %d the failed delete left", n, events)
			}
			if !fx.diag.contains(eventDeleteFailedWarning) {
				t.Errorf("the failed event-log delete was not logged; entries = %v", fx.diag.entries)
			}
		})
	}
}

// TestFailedStoreDeleteLeavesTheEventLogAlone pins the order: the event log is
// deleted only after the store delete succeeded, so a failed store delete keeps
// the session's events and never calls the optional port.
func TestFailedStoreDeleteLeavesTheEventLogAlone(t *testing.T) {
	for name, del := range deletePaths() {
		t.Run(name, func(t *testing.T) {
			var failing *failingDeleteStore
			fx := newDeleteEventsService(t, func(cfg *server.Config, fx *deleteEventsFixture) {
				failing = &failingDeleteStore{Store: fx.store.(*memstore.Store), err: errors.New("store unavailable")}
				fx.store, cfg.Store = failing, failing
			})
			id, events := fx.completedSession(t)

			if err := del(t, fx, id); !errors.Is(err, server.ErrInternal) {
				t.Fatalf("delete = %v, want ErrInternal from the failing store", err)
			}
			if _, err := fx.store.Load(t.Context(), id); err != nil {
				t.Errorf("the session was lost although the store delete failed: %v", err)
			}
			if n := eventCount(t, fx.log, id); n != events {
				t.Errorf("events = %d, want the %d kept when the store delete failed", n, events)
			}
			if got := fx.deleter.deleted(); len(got) != 0 {
				t.Errorf("DeleteEvents called for %v after a failed store delete", got)
			}
		})
	}
}

// TestDeleteOfAForeignOrAbsentSessionLeavesEventsAlone pins that the delete
// paths that answer a foreign owner or an unknown id with idempotent success do
// not reach the event log: another owner's events are untouched and the
// optional port is never called.
func TestDeleteOfAForeignOrAbsentSessionLeavesEventsAlone(t *testing.T) {
	fx := newDeleteEventsService(t, func(cfg *server.Config, _ *deleteEventsFixture) { cfg.OwnershipEnforced = true })
	alice := session.WithPrincipal(t.Context(), &session.Principal{Issuer: "issuer", Subject: "alice", GrantType: session.GrantTypeUser})
	bob := session.WithPrincipal(t.Context(), &session.Principal{Issuer: "issuer", Subject: "bob", GrantType: session.GrantTypeUser})
	id, events := fx.completedSessionAs(alice, t)
	// Events with no session record, as an earlier failed event delete leaves.
	const orphan session.SessionID = "orphaned-events"
	if err := fx.log.Append(t.Context(), orphan, session.Event{Type: session.EvMessageDelta, Seq: 1, Text: "orphan"}); err != nil {
		t.Fatal(err)
	}

	for name, del := range map[string]func() error{
		"foreign owner":                  func() error { return fx.svc.DeleteSession(bob, id) },
		"absent id":                      func() error { return fx.svc.DeleteSession(bob, orphan) },
		"retention of an absent session": func() error { return fx.svc.DeleteSessionForRetention(t.Context(), orphan) },
	} {
		if err := del(); err != nil {
			t.Fatalf("%s: delete = %v, want idempotent success", name, err)
		}
	}
	if n := eventCount(t, fx.log, id); n != events {
		t.Errorf("another owner's events = %d, want the %d left untouched", n, events)
	}
	if n := eventCount(t, fx.log, orphan); n != 1 {
		t.Errorf("events of an absent session = %d, want the 1 left (nothing rediscovers orphans)", n)
	}
	if got := fx.deleter.deleted(); len(got) != 0 {
		t.Errorf("DeleteEvents called for %v by a delete that removed nothing", got)
	}
}

// TestDeleteKeepsEventsOfALogWithoutADeleter pins the documented default: an
// event log that does not implement port.EventLogDeleter keeps its records.
func TestDeleteKeepsEventsOfALogWithoutADeleter(t *testing.T) {
	fx := newDeleteEventsService(t, func(cfg *server.Config, fx *deleteEventsFixture) {
		fx.log = readOnlyEventLog{EventLog: fx.deleter}
		cfg.EventLog = fx.log
	})
	id, events := fx.completedSession(t)
	if err := fx.svc.DeleteSession(t.Context(), id); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if n := eventCount(t, fx.log, id); n != events {
		t.Errorf("events = %d, want the %d the log keeps without a deleter", n, events)
	}
}

// TestDeleteLeavesAStoreThatIsTheEventLogToItsOwnDelete pins that when the event
// log is the store itself, the service does not call the optional port: the
// store's own Delete removes the events as a sidecar.
func TestDeleteLeavesAStoreThatIsTheEventLogToItsOwnDelete(t *testing.T) {
	var paired *pairedStore
	fx := newDeleteEventsService(t, func(cfg *server.Config, fx *deleteEventsFixture) {
		paired = &pairedStore{Store: memstore.New(), countingEventLog: fx.deleter}
		fx.store, fx.log = paired, paired
		cfg.Store, cfg.EventLog = paired, paired
		cfg.Engine = agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test", Store: paired})
	})
	id, _ := fx.completedSession(t)
	if err := fx.svc.DeleteSession(t.Context(), id); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if n := eventCount(t, fx.log, id); n != 0 {
		t.Errorf("%d event(s) remain: the store's own Delete removes them", n)
	}
	// The store removed the events itself, past the counting wrapper; a call
	// through the wrapper is the service deleting the log a second time.
	if got := fx.deleter.deleted(); len(got) != 0 {
		t.Errorf("the service called DeleteEvents for %v on a log that is the store", got)
	}
}
