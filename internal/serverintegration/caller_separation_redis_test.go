package serverintegration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/stacklok/mecatl/adapters/redisstore"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
	"github.com/stacklok/mecatl/serverkit/server/servertest"
)

// TestCallerSeparation_Scenario2_ScheduleNotFoundDoesNotLeakPhysicalKey pins
// the schedule half of the absence-shaped-error contract against a REAL
// owner-namespacing backend: redisstore.Load's not-found error embeds
// whatever key string it was handed (`%w: %q`), and the key the manager hands
// it is the OWNER-NAMESPACED PHYSICAL key, not the caller's literal name. An
// unnormalized not-found error therefore leaks the SHA-256 owner-namespace
// hash to the client — an internal-implementation-detail leak, not a
// cross-owner DATA leak, but still a regression against "absence-shaped, not
// a distinguishing error" (this is exactly what the live-cluster walkthrough
// in .scratch/caller-separation-walkthrough.md surfaced; memschedulestore's
// bare sentinel error can't reproduce it, so this test goes through the real
// redisstore backend instead).
func TestCallerSeparation_Scenario2_ScheduleNotFoundDoesNotLeakPhysicalKey(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rst, err := redisstore.New(mr.Addr())
	if err != nil {
		t.Fatalf("redisstore.New: %v", err)
	}
	sessions := memstore.New()
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine:           agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model"}),
		Store:            sessions,
		ScheduleManager:  server.NewScheduleManager(server.ScheduleManagerConfig{Store: sessions, ScheduleStore: rst.ScheduleStore(), OwnershipEnforced: true}),
		SharedEngineRoot: "/ws",

		OwnershipEnforced: true,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	alice := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser})
	bob := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "https://issuer.example", Subject: "bob", GrantType: session.GrantTypeUser})

	if _, err := svc.CreateSchedule(alice, callerSchedule("alice-only")); err != nil {
		t.Fatalf("Alice CreateSchedule: %v", err)
	}

	_, err = svc.GetSchedule(bob, "alice-only")
	if !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("Bob GetSchedule = %v, want ErrScheduleNotFound", err)
	}
	if !strings.Contains(err.Error(), "alice-only") {
		t.Fatalf("error %q does not name the literal schedule name", err.Error())
	}
	if strings.Contains(err.Error(), "schedule/") || strings.Contains(err.Error(), "\x00") {
		t.Fatalf("error %q leaks the owner-namespaced physical key", err.Error())
	}
}

func redisCallerScheduleFixture(t *testing.T) (*server.Service, port.ScheduleStore, context.Context, context.Context) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	rst, err := redisstore.New(mr.Addr())
	if err != nil {
		t.Fatalf("redisstore.New: %v", err)
	}
	sessions := memstore.New()
	schedules := rst.ScheduleStore()
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine:           agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model"}),
		Store:            sessions,
		ScheduleManager:  server.NewScheduleManager(server.ScheduleManagerConfig{Store: sessions, ScheduleStore: schedules, OwnershipEnforced: true}),
		SharedEngineRoot: "/ws",

		OwnershipEnforced: true,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	alice := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser})
	bob := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "https://issuer.example", Subject: "bob", GrantType: session.GrantTypeUser})
	return svc, schedules, alice, bob
}

func TestCallerSeparation_Scenario2_ScheduleQueryListFiltersForeignSchedules(t *testing.T) {
	svc, _, alice, bob := redisCallerScheduleFixture(t)
	if _, err := svc.CreateSchedule(alice, callerSchedule("alice-secret")); err != nil {
		t.Fatalf("Alice CreateSchedule: %v", err)
	}
	if _, err := svc.CreateSchedule(bob, callerSchedule("bob-visible")); err != nil {
		t.Fatalf("Bob CreateSchedule: %v", err)
	}

	query := agent.NewScheduleQueryTool(svc.ScheduleManager())
	result, err := query.Execute(bob, session.ToolCall{ID: "list", Name: agent.ScheduleQueryToolName, Args: []byte(`{"verb":"list"}`)}, callerSeparationTestEnv())
	if err != nil {
		t.Fatalf("ScheduleQuery list: %v", err)
	}
	if result.IsError {
		t.Fatalf("ScheduleQuery list error: %q", result.Content)
	}
	if !strings.Contains(result.Content, "bob-visible") {
		t.Fatalf("ScheduleQuery list = %q, want Bob's schedule", result.Content)
	}
	for _, forbidden := range []string{"alice-secret", "schedule/", "\x00"} {
		if strings.Contains(result.Content, forbidden) {
			t.Fatalf("ScheduleQuery list = %q, leaks %q", result.Content, forbidden)
		}
	}
}

func TestCallerSeparation_Scenario2_GetFireRejectsForeignPhysicalParent(t *testing.T) {
	svc, schedules, alice, bob := redisCallerScheduleFixture(t)
	if _, err := svc.CreateSchedule(alice, callerSchedule("alice-only")); err != nil {
		t.Fatalf("Alice CreateSchedule: %v", err)
	}
	stored, err := schedules.List(context.Background())
	if err != nil || len(stored) != 1 {
		t.Fatalf("raw schedule list = %+v, %v; want Alice physical schedule", stored, err)
	}
	physicalName := stored[0].Spec.Name
	if err := schedules.RecordFire(context.Background(), port.ScheduleFire{ID: "alice-fire", ScheduleName: physicalName, SessionID: "alice-fire-session", Stop: session.StopEndTurn}); err != nil {
		t.Fatalf("RecordFire: %v", err)
	}
	_, err = svc.GetFire(bob, "alice-fire")
	if !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("Bob GetFire without decoy = %v, want ErrScheduleNotFound", err)
	}
	for _, forbidden := range []string{physicalName, "schedule/", "\x00", "alice-only"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("Bob GetFire without decoy error %q leaks %q", err, forbidden)
		}
	}

	if _, err := svc.CreateSchedule(bob, callerSchedule(physicalName)); err != nil {
		t.Fatalf("Bob CreateSchedule decoy: %v", err)
	}

	_, err = svc.GetFire(bob, "alice-fire")
	if !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("Bob GetFire = %v, want ErrScheduleNotFound", err)
	}
	for _, forbidden := range []string{physicalName, "schedule/", "\x00", "alice-only"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("Bob GetFire error %q leaks %q", err, forbidden)
		}
	}

	fire, err := svc.GetFire(alice, "alice-fire")
	if err != nil {
		t.Fatalf("Alice GetFire: %v", err)
	}
	if fire.ScheduleName != "alice-only" {
		t.Fatalf("Alice fire schedule name = %q, want literal name", fire.ScheduleName)
	}
}
