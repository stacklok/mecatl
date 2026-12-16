package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/syscaller"
)

// fireCountingLease counts the successful acquires and the releases that reach
// the backend, so a test can tell that every hold was given back.
type fireCountingLease struct {
	port.SessionLease
	mu                 sync.Mutex
	acquires, releases int
}

func (l *fireCountingLease) Acquire(ctx context.Context, id session.SessionID, owner string) (port.Lease, error) {
	got, err := l.SessionLease.Acquire(ctx, id, owner)
	if err == nil {
		l.mu.Lock()
		l.acquires++
		l.mu.Unlock()
	}
	return got, err
}

func (l *fireCountingLease) Release(ctx context.Context, held port.Lease) error {
	l.mu.Lock()
	l.releases++
	l.mu.Unlock()
	return l.SessionLease.Release(ctx, held)
}

func (l *fireCountingLease) counts() (acquires, releases int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquires, l.releases
}

// TestMakeFireFuncReleasesTheLeaseWhenIdle (#3193 AC 8): a scheduled fire runs
// through the real fire path (makeFireFunc) with LeaseReleaseWhenIdle on. After
// the fire function returns, no run is active and every lease hold was released
// (so no renewer is left), another replica can take the fired session's lease at
// once, the scheduler's EmitScheduleEvent records its lifecycle event, and
// CloseSession returns without releasing twice. (A fire closes its session at
// the end, so with the option off the lease is free afterwards too; this pins
// that the option's release on settle does not break the fire path.)
func TestMakeFireFuncReleasesTheLeaseWhenIdle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		release  bool
		wantFree bool
	}{
		{name: "option on", release: true, wantFree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := jsonlstore.New(t.TempDir())
			if err != nil {
				t.Fatalf("jsonlstore.New: %v", err)
			}
			lease := &fireCountingLease{SessionLease: memlease.New(wallclock.Clock{}, time.Minute)}
			llm := mockllm.New(mockllm.TextTurn("fired"))
			engine := agent.NewEngine(agent.Deps{
				LLM:     llm,
				Catalog: tool.NewCatalog(),
				Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
				Model:   "test-model",
				Store:   store,
			})
			svc, err := newTestServerService(server.Config{
				Engine:               engine,
				Store:                store,
				Now:                  time.Now,
				DefaultCapabilities:  llm.Capabilities(),
				EventLog:             store,
				Diagnostics:          port.NopDiagnostics{},
				SessionLease:         lease,
				LeaseOwner:           "replica-a",
				LeaseTTL:             time.Minute,
				LeaseReleaseWhenIdle: tc.release,
			})
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			t.Cleanup(svc.Close)

			fire := makeFireFunc(svc, store.ScheduleStore(), defaultFireTimeout, nil)
			result, err := fire(syscaller.Context(context.Background(), syscaller.RootScheduler), port.Schedule{
				Spec: port.ScheduleSpec{
					Name:           "idle-fire",
					Prompt:         "say done",
					EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: t.TempDir(), Revision: "in-tree-v1"},
					PlacementScope: "legacy-local",
				},
			}, time.Now())
			if err != nil {
				t.Fatalf("fire: %v", err)
			}
			if result.Stop != session.StopEndTurn || result.SessionID == "" {
				t.Fatalf("fire = stop %q session %q, want a successful fire", result.Stop, result.SessionID)
			}

			if n := svc.ActiveRuns(); n != 0 {
				t.Fatalf("active runs after the fire returned = %d, want 0", n)
			}
			if acquires, releases := lease.counts(); acquires == 0 || acquires != releases {
				t.Fatalf("after the fire: acquires=%d releases=%d, want every hold released (no renewer left)", acquires, releases)
			}

			// The singleton trial acquire another replica makes.
			other, err := lease.SessionLease.Acquire(context.Background(), result.SessionID, "replica-b")
			if free := err == nil; free != tc.wantFree {
				t.Fatalf("another replica acquiring the fired session's lease: err = %v, want free = %v", err, tc.wantFree)
			}
			if err == nil {
				_ = lease.SessionLease.Release(context.Background(), other)
			}

			// The scheduler reports the outcome after the fire returned.
			svc.EmitScheduleEvent(context.Background(), session.SchedulePayload{Kind: "fired", SessionID: result.SessionID, ScheduleName: "idle-fire"})
			recorded := 0
			for ev, rerr := range store.Read(context.Background(), result.SessionID) {
				if rerr != nil {
					t.Fatalf("read events: %v", rerr)
				}
				if ev.Schedule != nil && ev.Schedule.ScheduleName == "idle-fire" {
					recorded++
				}
			}
			if recorded != 1 {
				t.Fatalf("schedule lifecycle events recorded after the fire = %d, want 1", recorded)
			}

			svc.CloseSession(result.SessionID)
			if acquires, releases := lease.counts(); acquires != releases {
				t.Fatalf("after EmitScheduleEvent and CloseSession: acquires=%d releases=%d, want every hold released exactly once", acquires, releases)
			}
		})
	}
}
