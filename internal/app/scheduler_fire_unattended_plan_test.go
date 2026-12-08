package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// TestNonMutatingScheduleFireDelegatesWithoutPlanApproval is the regression
// for read-only schedules that stopped after their first turn: a non-mutating
// schedule fires in plan mode, and on a headless deployment without plan
// auto-approval every PresentPlan call is refused, so a model told to present
// a plan and stop reported that it needed approval and did no work. The fire's
// engine must instead withhold PresentPlan and tell the model to do its
// read-only work and report. Here the fire delegates to a read-only agent
// definition, the child reads a file, and the fire ends with the parent's
// report, all in plan mode with no approval and nothing written.
func TestNonMutatingScheduleFireDelegatesWithoutPlanApproval(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	storeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("readable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agentsDir := t.TempDir()
	definition := "---\nname: repo-reviewer\ndescription: read-only repository reviewer\nmodel: inherit\ntools: [Read, Grep]\n---\nReview the repository and report.\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "repo-reviewer.md"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var requests []port.LLMRequest
	provider := mockllm.NewWith([]mockllm.Option{
		mockllm.WithRequestObserver(func(req port.LLMRequest) {
			mu.Lock()
			defer mu.Unlock()
			requests = append(requests, req)
		}),
	},
		mockllm.ToolCallTurn(session.NewToolCall("delegate", "Subagent", []byte(`{"prompt":"review the repository","agent":"repo-reviewer"}`))),
		mockllm.ToolCallTurn(session.NewToolCall("read", "Read", []byte(`{"path":"README.md"}`))),
		mockllm.TextTurn("child findings"),
		mockllm.TextTurn("scheduled review report"),
	)
	// Headless (Interactive false) with plan auto-approval off: the default
	// mecak8s posture.
	built, err := buildIsolated(t, ctx, Config{
		Workspace: workspace, StoreDir: storeDir, AgentsDirs: []string{agentsDir},
		NoSoul: true, UseMock: true, MockProvider: provider, Model: "main-model",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()

	client := dialScheduleService(t, built)
	if _, err := client.CreateSchedule(ctx, &mecatlv1.CreateScheduleRequest{Spec: &mecatlv1.ScheduleSpec{
		Name: "review", Prompt: "review the repository", Mutating: false,
		Mode:    mecatlv1.PermissionMode_PERMISSION_MODE_PLAN,
		Trigger: &mecatlv1.TriggerSpec{Cron: "@every 1h"},
	}}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	jstore, err := jsonlstore.New(storeDir)
	if err != nil {
		t.Fatalf("jsonlstore.New: %v", err)
	}
	sched, err := jstore.ScheduleStore().Load(ctx, "review")
	if err != nil {
		t.Fatalf("Load(review): %v", err)
	}

	fire, err := makeFireFunc(built.Service, jstore.ScheduleStore(), scheduleModeFireTimeout, nil)(ctx, sched, time.Now())
	if err != nil || fire.Stop != session.StopEndTurn {
		t.Fatalf("fire = (stop %q, err %v, %q), want end_turn", fire.Stop, err, fire.Err)
	}
	fired, err := built.Service.GetSession(ctx, fire.SessionID)
	if err != nil {
		t.Fatalf("GetSession(fire): %v", err)
	}
	if fired.Mode != session.ModePlan {
		t.Fatalf("fire session mode = %q, want plan (no approval flipped it)", fired.Mode)
	}
	var delegated, report bool
	for _, msg := range fired.Conversation.Messages {
		if res := msg.ToolResult; res != nil && res.CallID == "delegate" {
			if res.IsError {
				t.Fatalf("delegation failed: %q", res.Content)
			}
			delegated = strings.Contains(res.Content, "child findings")
		}
		if msg.Role == session.RoleAssistant && strings.Contains(msg.Text, "scheduled review report") {
			report = true
		}
	}
	if !delegated || !report {
		t.Fatalf("fire delegated %v, reported %v; want both", delegated, report)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) == 0 {
		t.Fatal("the model was not called")
	}
	parent := requests[0]
	if requestHasTool(parent, "PresentPlan") {
		t.Error("the unattended plan-mode fire advertised PresentPlan")
	}
	for _, name := range []string{"Write", "Edit"} {
		if requestHasTool(parent, name) {
			t.Errorf("the plan-mode fire advertised mutating tool %s", name)
		}
	}
	if !requestHasTool(parent, "Subagent") {
		t.Error("the plan-mode fire did not advertise Subagent")
	}
	system := parent.System.Render()
	if !strings.Contains(system, "PLAN MODE in an UNATTENDED run") || strings.Contains(system, "call the PresentPlan tool") {
		t.Errorf("fire system prompt lacks the unattended plan-mode instruction or still asks for PresentPlan:\n%s", firstN(system, 2000))
	}
}
