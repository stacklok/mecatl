package app

import (
	"context"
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

// TestMakeFireFuncReleasesTheLeaseWhenIdle (#3193 AC 8): a scheduled fire runs
// through the real fire path (makeFireFunc) with LeaseReleaseWhenIdle on. The
// fire succeeds and the fired session's lease is free once it has settled, so
// another replica can take it at once. (A fire closes its session at the end,
// so with the option off the lease is free afterwards too; this pins that the
// option's release on settle does not break the fire path.)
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
			lease := memlease.New(wallclock.Clock{}, time.Minute)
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

			other, err := lease.Acquire(context.Background(), result.SessionID, "replica-b")
			if free := err == nil; free != tc.wantFree {
				t.Fatalf("another replica acquiring the fired session's lease: err = %v, want free = %v", err, tc.wantFree)
			}
			if err == nil {
				_ = lease.Release(context.Background(), other)
			}
		})
	}
}
