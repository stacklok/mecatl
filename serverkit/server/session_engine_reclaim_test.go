package server_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// reclaimClock is a settable clock shared by the replicas of one test.
type reclaimClock struct{ ns atomic.Int64 }

func (c *reclaimClock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *reclaimClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

// reclaimReplica is one mecak8s-like replica: its own Service over a store and
// session lease shared with its peers, building a per-session engine for every
// selector session and counting how many it closes.
type reclaimReplica struct {
	svc       *server.Service
	closed    atomic.Int32
	onClose   atomic.Int32
	onRelease atomic.Int32
}

const reclaimIdle = time.Minute

type factoryGateKey struct{}

func newReclaimReplica(t *testing.T, store port.SessionStore, lease port.SessionLease, owner string, maxEngines int, clock *reclaimClock) *reclaimReplica {
	t.Helper()
	r := &reclaimReplica{}
	shared := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("shared")),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	factory := func(ctx context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, _ session.PermissionMode) (server.SessionEngineResult, error) {
		if gate, ok := ctx.Value(factoryGateKey{}).(func()); ok && gate != nil {
			gate()
		}
		eng := agent.NewEngine(agent.Deps{
			LLM:     mockllm.New(mockllm.TextTurn("per-session"), mockllm.TextTurn("per-session"), mockllm.TextTurn("per-session")),
			Catalog: tool.NewCatalog(),
			Policy:  permpolicy.NewPolicy(nil, nil),
			Model:   "per-session-model",
		})
		return server.SessionEngineResult{Engine: eng, Close: func() error { r.closed.Add(1); return nil }}, nil
	}
	svc, err := newPlacementTestService(server.Config{
		Engine:                   shared,
		Store:                    store,
		DefaultLimits:            session.Limits{MaxTurns: 10},
		Now:                      clock.now,
		SessionEngine:            factory,
		MaxSessionEngines:        maxEngines,
		SessionEngineIdleTimeout: reclaimIdle,
		OnCloseSession:           func(session.SessionID) { r.onClose.Add(1) },
		OnReleaseSession:         func(session.SessionID) { r.onRelease.Add(1) },
		SessionLease:             lease,
		LeaseOwner:               owner,
		LeaseTTL:                 time.Minute,
		LeaseRenewInterval:       20 * time.Second,
	})
	if err != nil {
		t.Fatalf("new service %s: %v", owner, err)
	}
	t.Cleanup(svc.Close)
	r.svc = svc
	return r
}

type reclaimCluster struct {
	clock *reclaimClock
	a, b  *reclaimReplica
}

func newReclaimCluster(t *testing.T, maxEngines int) *reclaimCluster {
	t.Helper()
	clock := &reclaimClock{}
	clock.ns.Store(time.Unix(1_000_000, 0).UnixNano())
	store := memstore.New()
	lease := memlease.New(wallclock.Clock{}, time.Minute)
	return &reclaimCluster{
		clock: clock,
		a:     newReclaimReplica(t, store, lease, "replica-a", maxEngines, clock),
		b:     newReclaimReplica(t, store, lease, "replica-b", maxEngines, clock),
	}
}

var reclaimSelector = server.ProviderSelector{ProviderID: "openrouter", ModelID: "m"}

func createOn(t *testing.T, r *reclaimReplica) session.SessionID {
	t.Helper()
	sess, err := r.svc.CreateSessionWithProvider(context.Background(), session.ModeDefault, session.Limits{}, reclaimSelector)
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	return sess.ID
}

// turnOn runs one turn on r, which takes the session lease and, when r did not
// create the session, hydrates r's own engine for it.
func turnOn(t *testing.T, r *reclaimReplica, id session.SessionID) {
	t.Helper()
	run, err := r.svc.StartRun(context.Background(), id, "hi")
	if err != nil {
		t.Fatalf("StartRun %s: %v", id, err)
	}
	if got := drainServerRun(run); got != "per-session" {
		t.Fatalf("turn reply = %q, want the per-session engine's", got)
	}
	r.svc.FinishRun(id, run)
}

// TestUnownedCreatorEngineReleasedAfterIdle: replica A serves CreateSession,
// replica B owns the session (runs its turn) and serves CloseSession. A gets no
// close, yet its engine must not outlive the idle bound: the next engine
// registration on A after the bound releases it. B's own leased engine for a
// live session is never released for idleness.
func TestUnownedCreatorEngineReleasedAfterIdle(t *testing.T) {
	c := newReclaimCluster(t, 8)
	ctx := context.Background()

	id := createOn(t, c.a)
	turnOn(t, c.b, id)
	if !c.a.svc.HasSessionEngineForTest(id) || !c.b.svc.HasSessionEngineForTest(id) {
		t.Fatal("precondition: creator and owner should each hold an engine")
	}
	if err := c.b.svc.EndSession(ctx, id); err != nil {
		t.Fatalf("EndSession on owner: %v", err)
	}
	if c.b.svc.HasSessionEngineForTest(id) {
		t.Fatal("owner kept its engine after CloseSession")
	}

	// B also owns a live session it keeps.
	kept := createOn(t, c.b)
	turnOn(t, c.b, kept)

	// Inside the bound nothing is released.
	c.clock.advance(reclaimIdle / 2)
	_ = createOn(t, c.a)
	if !c.a.svc.HasSessionEngineForTest(id) {
		t.Fatal("creator released an engine before the idle bound")
	}

	// Only the first session's engine is now past the bound.
	c.clock.advance(reclaimIdle/2 + time.Second)
	fresh := createOn(t, c.a)
	if c.a.svc.HasSessionEngineForTest(id) {
		t.Fatal("creator engine outlived the closed session past the idle bound")
	}
	if c.a.closed.Load() != 1 {
		t.Fatalf("creator closed %d engines, want 1", c.a.closed.Load())
	}
	if !c.a.svc.HasSessionEngineForTest(fresh) {
		t.Fatal("the fresh session's engine was released")
	}

	_ = createOn(t, c.b)
	if !c.b.svc.HasSessionEngineForTest(kept) {
		t.Fatal("owner released the engine of a session it still holds the lease for")
	}
	turnOn(t, c.b, kept)
}

// TestUnownedEnginesDoNotExhaustCreatorCapacity reproduces the benchmark: every
// session is created on A, run and closed on B. Before the fix A filled its cap
// with engines no close reaches and refused creates with
// ErrTooManySessionEngines. The clock never moves, so only the release under
// capacity pressure can keep A serving.
func TestUnownedEnginesDoNotExhaustCreatorCapacity(t *testing.T) {
	const maxEngines = 2
	c := newReclaimCluster(t, maxEngines)
	ctx := context.Background()
	for i := 0; i < 10*maxEngines; i++ {
		id := createOn(t, c.a)
		turnOn(t, c.b, id)
		if err := c.b.svc.EndSession(ctx, id); err != nil {
			t.Fatalf("EndSession #%d: %v", i, err)
		}
		if n := c.a.svc.SessionEngineCountForTest(); n > maxEngines {
			t.Fatalf("creator holds %d engines, cap %d", n, maxEngines)
		}
	}
	if n := c.b.svc.SessionEngineCountForTest(); n != 0 {
		t.Fatalf("owner holds %d engines after closing every session", n)
	}
	if got, want := int(c.a.closed.Load()), 10*maxEngines-c.a.svc.SessionEngineCountForTest(); got != want {
		t.Fatalf("creator closed %d engines, want %d", got, want)
	}
}

// TestOwnedEnginesKeepCapSemantics: engines of sessions this replica holds the
// lease for are never released to make room, so the CWE-770 cap still refuses.
func TestOwnedEnginesKeepCapSemantics(t *testing.T) {
	const maxEngines = 2
	c := newReclaimCluster(t, maxEngines)
	ids := make([]session.SessionID, 0, maxEngines)
	for i := 0; i < maxEngines; i++ {
		id := createOn(t, c.a)
		turnOn(t, c.a, id)
		ids = append(ids, id)
	}
	c.clock.advance(10 * reclaimIdle)
	_, err := c.a.svc.CreateSessionWithProvider(context.Background(), session.ModeDefault, session.Limits{}, reclaimSelector)
	if !errors.Is(err, server.ErrTooManySessionEngines) {
		t.Fatalf("create past cap with owned engines: err = %v, want ErrTooManySessionEngines", err)
	}
	for _, id := range ids {
		if !c.a.svc.HasSessionEngineForTest(id) {
			t.Fatalf("owned engine %s released", id)
		}
	}
	if c.a.closed.Load() != 0 {
		t.Fatalf("closed %d owned engines", c.a.closed.Load())
	}
}

// TestCloseOnNonOwnerReleasesOnlyLocalState: CloseSession served by a replica
// that does not hold the lease releases that replica's engine at once and
// leaves the owner's engine and lease intact.
func TestCloseOnNonOwnerReleasesOnlyLocalState(t *testing.T) {
	c := newReclaimCluster(t, 8)
	ctx := context.Background()
	id := createOn(t, c.a)
	turnOn(t, c.b, id)

	if err := c.a.svc.EndSession(ctx, id); err != nil {
		t.Fatalf("EndSession on non-owner: %v", err)
	}
	if c.a.svc.HasSessionEngineForTest(id) || c.a.closed.Load() != 1 {
		t.Fatalf("non-owner kept its engine (closed=%d)", c.a.closed.Load())
	}
	if !c.b.svc.HasSessionEngineForTest(id) {
		t.Fatal("non-owner close released the owner's engine")
	}
	turnOn(t, c.b, id) // the owner still holds the lease.
	if _, err := c.a.svc.StartRun(ctx, id, "hi"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("non-owner run after close: err = %v, want ErrSessionLeasedElsewhere", err)
	}
	if err := c.b.svc.EndSession(ctx, id); err != nil {
		t.Fatalf("EndSession on owner: %v", err)
	}
	if c.b.svc.HasSessionEngineForTest(id) {
		t.Fatal("owner kept its engine after CloseSession")
	}
}

// TestUnownedEngineReclaimConcurrent drives create-on-A, run-and-close-on-B
// cycles from several goroutines against a small cap, so pressure releases race
// creates, hydrations, and closes. Run under -race.
func TestUnownedEngineReclaimConcurrent(t *testing.T) {
	const (
		workers    = 4
		cycles     = 12
		maxEngines = 4 * workers
	)
	c := newReclaimCluster(t, maxEngines)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < cycles; i++ {
				sess, err := c.a.svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, reclaimSelector)
				if err != nil {
					errs <- err
					return
				}
				run, err := c.b.svc.StartRun(ctx, sess.ID, "hi")
				if err != nil {
					errs <- err
					return
				}
				drainServerRun(run)
				c.b.svc.FinishRun(sess.ID, run)
				if err := c.b.svc.EndSession(ctx, sess.ID); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("cycle failed: %v", err)
	}
	if n := c.a.svc.SessionEngineCountForTest(); n > maxEngines {
		t.Fatalf("creator holds %d engines, cap %d", n, maxEngines)
	}
	if n := c.b.svc.SessionEngineCountForTest(); n != 0 {
		t.Fatalf("owner holds %d engines after closing every session", n)
	}
}

// TestUnownedReleaseDoesNotRunCloseCallback: releasing an unowned engine, by
// idleness or by a close served on a non-owner, runs OnReleaseSession and never
// OnCloseSession, which retires per-session bindings a later rehydration on
// this replica still needs. An explicit close on the owner still runs it.
func TestUnownedReleaseDoesNotRunCloseCallback(t *testing.T) {
	c := newReclaimCluster(t, 8)
	ctx := context.Background()

	idle := createOn(t, c.a)
	turnOn(t, c.b, idle)
	c.clock.advance(2 * reclaimIdle)
	createOn(t, c.a) // the next registration on A sweeps the idle unowned engine
	if c.a.svc.HasSessionEngineForTest(idle) {
		t.Fatal("precondition: idle unowned engine should be released")
	}
	if got := c.a.onRelease.Load(); got != 1 {
		t.Fatalf("OnReleaseSession calls after idle reclaim = %d, want 1", got)
	}
	if got := c.a.onClose.Load(); got != 0 {
		t.Fatalf("OnCloseSession calls after idle reclaim = %d, want 0", got)
	}

	closed := createOn(t, c.a)
	turnOn(t, c.b, closed)
	if err := c.a.svc.EndSession(ctx, closed); err != nil {
		t.Fatalf("EndSession on non-owner: %v", err)
	}
	if got := c.a.onClose.Load(); got != 0 {
		t.Fatalf("OnCloseSession calls after non-owner close = %d, want 0", got)
	}
	if got := c.a.onRelease.Load(); got != 2 {
		t.Fatalf("OnReleaseSession calls after non-owner close = %d, want 2", got)
	}

	if err := c.b.svc.EndSession(ctx, closed); err != nil {
		t.Fatalf("EndSession on owner: %v", err)
	}
	if got := c.b.onClose.Load(); got != 1 {
		t.Fatalf("OnCloseSession calls after owner close = %d, want 1", got)
	}
	if got := c.b.onRelease.Load(); got != 0 {
		t.Fatalf("OnReleaseSession calls on owner = %d, want 0", got)
	}
}

// TestUnownedEngineReclaimRetriesLostSlotRace aligns multiple creates right
// before authoritative registration while the registry is full of unowned
// engines (forced batch = 1). A create that frees a slot and loses s.mu to a
// peer must retry reclamation instead of returning ErrTooManySessionEngines
// while releasable unowned engines remain.
func TestUnownedEngineReclaimRetriesLostSlotRace(t *testing.T) {
	const (
		maxEngines = 8
		racers     = 4
		rounds     = 25
	)
	c := newReclaimCluster(t, maxEngines)
	ctx := context.Background()
	for range maxEngines {
		createOn(t, c.a)
	}

	for round := range rounds {
		entered := make(chan struct{}, racers)
		release := make(chan struct{})
		errs := make(chan error, racers)
		gateCtx := context.WithValue(ctx, factoryGateKey{}, func() {
			entered <- struct{}{}
			<-release
		})

		var wg sync.WaitGroup
		for range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := c.a.svc.CreateSessionWithProvider(gateCtx, session.ModeDefault, session.Limits{}, reclaimSelector); err != nil {
					errs <- err
				}
			}()
		}

		for range racers {
			select {
			case <-entered:
			case err := <-errs:
				close(release)
				wg.Wait()
				t.Fatalf("round %d: create failed before factory: %v", round, err)
			}
		}

		// Refill to the cap while every racer is past the pre-check, so all
		// racers collide at authoritative registration against a full registry.
		for c.a.svc.SessionEngineCountForTest() < maxEngines {
			createOn(t, c.a)
		}
		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: create failed at registration: %v", round, err)
		}
		if n := c.a.svc.SessionEngineCountForTest(); n > maxEngines {
			t.Fatalf("round %d: creator holds %d engines, cap %d", round, n, maxEngines)
		}
	}
}
