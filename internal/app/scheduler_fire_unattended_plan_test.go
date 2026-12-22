package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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

// repoReviewerBody is the agent definition's prompt; it marks the child's
// requests among the provider's.
const repoReviewerBody = "Review the repository and report."

// TestNonMutatingScheduleFireDelegatesWithoutPlanApproval is the regression
// for read-only schedules that stopped after their first turn: a non-mutating
// schedule fires in plan mode, and on a headless deployment without plan
// auto-approval every PresentPlan call is refused, so a model told to present
// a plan and stop reported that it needed approval and did no work. The fire's
// engine must instead withhold PresentPlan and tell the model to do its
// read-only work and report.
//
// In the read-only case the fire delegates to a read-only agent definition, the
// child reads a file, and the fire ends with the parent's report, all in plan
// mode with no approval. The child's own requests offer no Write, Edit or Shell.
// In the read-write case the model asks for a writable delegate from the
// plan-mode fire; the call is refused, no child runs, and the fire still ends
// with its report. Neither case changes the workspace.
func TestNonMutatingScheduleFireDelegatesWithoutPlanApproval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		writable  bool
		delegate  string
		turns     []mockllm.Turn
		childRuns bool
	}{
		{
			name:     "read-only delegate",
			delegate: `{"prompt":"review the repository","agent":"repo-reviewer"}`,
			turns: []mockllm.Turn{
				mockllm.ToolCallTurn(session.NewToolCall("read", "Read", []byte(`{"path":"README.md"}`))),
				mockllm.TextTurn("child findings"),
				mockllm.TextTurn("scheduled review report"),
			},
			childRuns: true,
		},
		{
			name:     "read-write delegate refused",
			writable: true,
			delegate: `{"prompt":"fix the README","agent":"repo-reviewer","mode":"read-write"}`,
			turns: []mockllm.Turn{
				mockllm.TextTurn("scheduled review report"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			workspace := t.TempDir()
			storeDir := t.TempDir()
			readme := filepath.Join(workspace, "README.md")
			if err := os.WriteFile(readme, []byte("readable\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			agentsDir := t.TempDir()
			definition := "---\nname: repo-reviewer\ndescription: read-only repository reviewer\nmodel: inherit\ntools: [Read, Grep]\n---\n" + repoReviewerBody + "\n"
			if err := os.WriteFile(filepath.Join(agentsDir, "repo-reviewer.md"), []byte(definition), 0o600); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var requests []port.LLMRequest
			turns := append([]mockllm.Turn{
				mockllm.ToolCallTurn(session.NewToolCall("delegate", "Subagent", []byte(tc.delegate))),
			}, tc.turns...)
			provider := mockllm.NewWith([]mockllm.Option{
				mockllm.WithRequestObserver(func(req port.LLMRequest) {
					mu.Lock()
					defer mu.Unlock()
					requests = append(requests, req)
				}),
			}, turns...)
			// Headless (Interactive false) with plan auto-approval off: the
			// default mecak8s posture.
			built, err := buildIsolated(t, ctx, Config{
				Workspace: workspace, StoreDir: storeDir, AgentsDirs: []string{agentsDir},
				NoSoul: true, UseMock: true, MockProvider: provider, Model: "main-model",
			})
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()
			before := workspaceListing(t, workspace)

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
			var delegation *session.ToolResult
			var report bool
			for _, msg := range fired.Conversation.Messages {
				if res := msg.ToolResult; res != nil && res.CallID == "delegate" {
					delegation = res
				}
				if msg.Role == session.RoleAssistant && strings.Contains(msg.Text, "scheduled review report") {
					report = true
				}
			}
			if delegation == nil || !report {
				t.Fatalf("fire delegation result %+v, reported %v; want both", delegation, report)
			}
			if tc.writable {
				if !delegation.IsError || !strings.Contains(delegation.Content, "plan mode is active") {
					t.Fatalf("read-write delegation from a plan-mode fire = %+v, want a plan-mode refusal", delegation)
				}
			} else if delegation.IsError || !strings.Contains(delegation.Content, "child findings") {
				t.Fatalf("read-only delegation = %+v, want the child's findings", delegation)
			}

			if got, err := os.ReadFile(readme); err != nil || string(got) != "readable\n" {
				t.Fatalf("README.md after the fire = %q (err %v), want it unchanged", got, err)
			}
			if after := workspaceListing(t, workspace); !slices.Equal(before, after) {
				t.Fatalf("workspace listing changed: before %v, after %v", before, after)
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

			var childRequests int
			for _, req := range requests[1:] {
				if !strings.Contains(req.System.Render(), repoReviewerBody) {
					continue
				}
				childRequests++
				for _, name := range []string{"Write", "Edit", "Shell", "PresentPlan"} {
					if requestHasTool(req, name) {
						t.Errorf("the delegated child advertised %s", name)
					}
				}
			}
			if tc.childRuns && childRequests == 0 {
				t.Error("no child request was observed")
			}
			if !tc.childRuns && childRequests != 0 {
				t.Errorf("the refused read-write delegation still ran a child (%d requests)", childRequests)
			}
		})
	}
}

// workspaceListing returns the sorted relative paths under root.
func workspaceListing(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk workspace: %v", err)
	}
	slices.Sort(paths)
	return paths
}
