package memstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/eventlogconformance"
	"github.com/stacklok/mecatl/engine/adapter/leaseconformance"
	"github.com/stacklok/mecatl/engine/adapter/lineageconformance"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/storeconformance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// TestMemstoreConformance runs the shared SessionStore conformance table
// against the in-memory reference store. This run IS the suite's in-engine
// validation (there is deliberately no separate self-test fake).
func TestMemstoreConformance(t *testing.T) {
	storeconformance.Run(t, func(*testing.T) port.SessionStore {
		return memstore.New()
	})
}

// TestResumableSessionStatusMetrics_Scenario1_StoreRoundTripAndFailure names the
// shared conformance proof every session store must pass. The reference in-memory
// store exercises populated and absent occupancy round trips; every durable adapter
// runs the same shared suite through its own conformance entry point.
func TestResumableSessionStatusMetrics_Scenario1_StoreRoundTripAndFailure(t *testing.T) {
	storeconformance.Run(t, func(*testing.T) port.SessionStore {
		return memstore.New()
	})
}

func TestMemstoreLineageConformance(t *testing.T) {
	lineageconformance.Run(t, memstore.New())
}

func TestMemstoreSessionCreatorConformance(t *testing.T) {
	storeconformance.RunSessionCreator(t, func(*testing.T) (port.SessionStore, port.SessionStore) {
		st := memstore.New()
		return st, st
	})
}

// TestMemstorePrunableConformance runs the shared PrunableStore (retention
// seam) table against the in-memory reference store.
func TestMemstorePrunableConformance(t *testing.T) {
	storeconformance.RunPrunable(t, func(*testing.T) port.SessionStore {
		return memstore.New()
	})
}

func TestSessionContinuityUX_Scenario3_PagerConformance(t *testing.T) {
	storeconformance.RunMetadataPager(t, func(*testing.T) port.SessionStore {
		return memstore.New()
	})
}

func TestMemstoreConditionalPrunableConformance(t *testing.T) {
	storeconformance.RunConditionalPrunable(t, func(*testing.T) port.SessionStore {
		return memstore.New()
	})
}

// TestMemstoreEventLogConformance runs the shared EventLog conformance table
// against the in-memory reference event log (the no-store-dir offline default).
func TestMemstoreEventLogConformance(t *testing.T) {
	eventlogconformance.Run(t, func(*testing.T) port.EventLog {
		return memstore.NewEventLog()
	})
}

// TestMemstoreEventLogDeleterConformance runs the shared port.EventLogDeleter
// table against the in-memory log, the optional seam the server calls after the
// in-memory Store deleted a session.
func TestMemstoreEventLogDeleterConformance(t *testing.T) {
	eventlogconformance.RunDeleter(t, func(*testing.T) port.EventLog {
		return memstore.NewEventLog()
	})
}

// TestMemstoreDeleteEventsWakesAParkedFollower pins that DeleteEvents wakes a
// follower parked at the tail of the deleted log, which then reports its cursor
// expired, instead of leaving it blocked until its context ends.
func TestMemstoreDeleteEventsWakesAParkedFollower(t *testing.T) {
	log := memstore.NewEventLog()
	const id session.SessionID = "follower-delete"
	if err := log.Append(t.Context(), id, session.Event{Type: session.EvMessageDelta, Seq: 1, Text: "old"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	type outcome struct {
		err      error
		timedOut bool
	}
	caughtUp := make(chan struct{})
	done := make(chan outcome, 1)
	go func() {
		var seen int
		for rec, err := range log.ReadAfter(ctx, id, "", port.ReadOptions{Follow: true}) {
			if err != nil {
				done <- outcome{err: err}
				return
			}
			if seen++; seen == 1 && rec.Event.Text == "old" {
				close(caughtUp)
			}
		}
		done <- outcome{timedOut: ctx.Err() != nil}
	}()
	select {
	case <-caughtUp:
	case <-ctx.Done():
		t.Fatal("the follower never read the recorded event")
	}
	// The follower now parks on the tail. This external test package cannot see
	// when it has parked, so it gives the follower a moment to do so. On a slow
	// runner the delete can land first, and the follower then meets the delete
	// through its next read instead of the wake-up. Both end in ErrCursorExpired,
	// so the test cannot fail for that reason; it only pins the wake-up path when
	// the follower is parked in time.
	time.Sleep(50 * time.Millisecond)
	if err := log.DeleteEvents(t.Context(), id); err != nil {
		t.Fatalf("DeleteEvents: %v", err)
	}
	select {
	case got := <-done:
		if !errors.Is(got.err, port.ErrCursorExpired) {
			t.Fatalf("follower ended with (%v, timed out %v), want ErrCursorExpired once its log was deleted", got.err, got.timedOut)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the parked follower was not woken by DeleteEvents")
	}
}

// TestMemstoreCursorEventLogConformance runs the shared CursorEventLog table
// against the in-memory reference log.
//
// This run is the suite's OWN validation: memstore is the only backend with no
// I/O, no encoding, and no migration, so a failure here is a failure of the
// contract or of the suite, never of a storage detail. Cross-process delivery is
// skipped because a second process shares no memory with this log — the
// obligation is meaningless here rather than unmet, and it is proved against
// Redis and JSONL instead.
func TestMemstoreCursorEventLogConformance(t *testing.T) {
	eventlogconformance.RunCursor(t, eventlogconformance.CursorSuite{
		New: func(*testing.T) port.CursorEventLog {
			return memstore.NewEventLog()
		},
		Reset: func(t *testing.T, log port.CursorEventLog, id session.SessionID) {
			t.Helper()
			log.(*memstore.EventLog).Reset(id)
		},
		SkipCrossProcess: true,
	})
}

// leaseClock is an advanceable now-func source the lease conformance suite drives
// past the TTL without real sleeps.
type leaseClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *leaseClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *leaseClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// TestMemstoreLeaseConformance runs the shared SessionLease conformance table
// against the in-memory lease sibling — the type-assert-discovered seam a
// memstore deployment opts into by flag.
func TestMemstoreLeaseConformance(t *testing.T) {
	leaseconformance.Run(t, func(*testing.T) (port.SessionLease, func(time.Duration)) {
		clk := &leaseClock{t: time.Unix(1_700_000_000, 0)}
		return memstore.NewLease(leaseconformance.TTL, clk.now), clk.advance
	})
}
