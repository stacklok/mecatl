package serverintegration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/scheduler"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
)

// TestScheduleSharedCatalog_Scenario1_FireNowStatesPreserved pins AC1.4:
// FireNow still distinguishes its three states after the move, with the
// in-process scheduler late-set onto the MANAGER (not the Service) —
// (a) ErrNoScheduleStore when no store backs a ScheduleStore,
// (b) ErrSchedulerNotRunning when the store is present but no scheduler is
// wired, and (c) the mapped scheduler sentinels once one is late-set. The
// Service's delegating FireNow reports the identical sentinels.
func TestScheduleSharedCatalog_Scenario1_FireNowStatesPreserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)

	// (a) No ScheduleStore at all → ErrNoScheduleStore.
	noStoreMgr := server.NewScheduleManager(server.ScheduleManagerConfig{
		Store: memstore.New(),
		Now:   func() time.Time { return now },
	})
	if noStoreMgr != nil {
		t.Fatal("NewScheduleManager over memstore = non-nil, want nil")
	}
	noStoreSvc := newDelegatingScheduleService(t, memstore.New(), now, server.Config{})
	if _, err := noStoreSvc.FireNow(ctx, "x"); !errors.Is(err, server.ErrNoScheduleStore) {
		t.Errorf("svc.FireNow with no ScheduleStore: err=%v, want ErrNoScheduleStore", err)
	}

	// (b) Store present, no scheduler wired → ErrSchedulerNotRunning, on BOTH
	// the manager (the seam's new home) and the delegating Service.
	store, err := jsonlstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("jsonlstore.New: %v", err)
	}
	mgr := server.NewScheduleManager(server.ScheduleManagerConfig{
		Store: store,
		Now:   func() time.Time { return now },
	})
	if mgr == nil {
		t.Fatal("NewScheduleManager over jsonlstore = nil, want non-nil")
	}
	if _, err := mgr.FireNow(ctx, "x"); !errors.Is(err, server.ErrSchedulerNotRunning) {
		t.Errorf("mgr.FireNow with no scheduler wired: err=%v, want ErrSchedulerNotRunning", err)
	}
	svc := newDelegatingScheduleService(t, store, now, server.Config{ScheduleManager: mgr})
	if _, err := svc.FireNow(ctx, "x"); !errors.Is(err, server.ErrSchedulerNotRunning) {
		t.Errorf("svc.FireNow with no scheduler wired: err=%v, want ErrSchedulerNotRunning", err)
	}
	if svc.HasScheduler() {
		t.Error("svc.HasScheduler() = true before SetScheduler, want false")
	}

	// (c) The scheduler is LATE-SET onto the manager (SetScheduler), after
	// which the mapped scheduler sentinels surface through BOTH the manager and
	// the delegating Service: an unknown schedule → the store's not-found
	// sentinel; a paused schedule → ErrScheduleDisabled (the mapped
	// scheduler.ErrFireNowDisabled).
	sched := scheduler.New(scheduler.Config{
		Store:        store.ScheduleStore(),
		Clock:        wallclock.Clock{},
		Diagnostics:  port.NopDiagnostics{},
		TickInterval: time.Hour, // the tick never fires during the test
	})
	svc.SetScheduler(sched) // the delegating setter — late-sets onto the manager
	defer func() { _ = sched.Stop() }()
	if !svc.HasScheduler() {
		t.Error("svc.HasScheduler() = false after SetScheduler, want true")
	}
	if _, err := mgr.FireNow(ctx, "never-created"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Errorf("mgr.FireNow on an unknown schedule: err=%v, want ErrScheduleNotFound (the mapped scheduler sentinel)", err)
	}
	if _, err := svc.FireNow(ctx, "never-created"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Errorf("svc.FireNow on an unknown schedule: err=%v, want ErrScheduleNotFound", err)
	}
	if _, err := mgr.CreateSchedule(ctx, port.ScheduleSpec{
		Name:    "paused",
		Prompt:  "p",
		Trigger: port.TriggerSpec{Cron: "@every 1h"},
		Mode:    session.ModePlan,
	}); err != nil {
		t.Fatalf("mgr.CreateSchedule: %v", err)
	}
	if err := mgr.PauseSchedule(ctx, "paused"); err != nil {
		t.Fatalf("mgr.PauseSchedule: %v", err)
	}
	if _, err := mgr.FireNow(ctx, "paused"); !errors.Is(err, server.ErrScheduleDisabled) {
		t.Errorf("mgr.FireNow on a paused schedule: err=%v, want ErrScheduleDisabled", err)
	}
	if _, err := svc.FireNow(ctx, "paused"); !errors.Is(err, server.ErrScheduleDisabled) {
		t.Errorf("svc.FireNow on a paused schedule: err=%v, want ErrScheduleDisabled (delegation is byte-identical)", err)
	}
}

// newDelegatingScheduleService builds a Service over the given store with the
// given extra Config fields applied (mirroring composition: the manager is
// HANDED to the Service, not self-discovered).
func newDelegatingScheduleService(t *testing.T, store port.SessionStore, now time.Time, extra server.Config) *server.Service {
	t.Helper()
	llm := mockllm.New(mockllm.TextTurn("x"))
	engine := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:   "test-model",
		Store:   store,
	})
	cfg := server.Config{
		Engine:           engine,
		Store:            store,
		SharedEngineRoot: "/ws",

		Now:                 func() time.Time { return now },
		DefaultCapabilities: llm.Capabilities(),
		Diagnostics:         port.NopDiagnostics{},
		ScheduleManager:     extra.ScheduleManager,
	}
	svc, err := servertest.NewPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}
