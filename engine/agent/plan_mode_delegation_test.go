package agent_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// Delegation must not get around plan mode: subagents stay in plan mode "so
// that handing work to one doesn't get around reviewing the plan first". A
// plan-mode parent's child runs in plan mode, and a call that would write to the
// parent workspace through a delegate is refused.

// TestPlanModeParentRefusesWritableSubagent drives a plan-mode parent that asks
// for a mode:"read-write" Subagent with a writable child engine wired. The call
// must be refused with a plan-mode tool error before the writable child runs,
// on a headless engine and on an interactive one alike, and nothing may ask.
// A default-mode parent runs the same call, so the refusal is plan mode's.
func TestPlanModeParentRefusesWritableSubagent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        session.PermissionMode
		interactive bool
		refused     bool
	}{
		{name: "headless plan", mode: session.ModePlan, refused: true},
		{name: "interactive plan", mode: session.ModePlan, interactive: true, refused: true},
		{name: "default", mode: session.ModeDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wrote atomic.Int32
			writeTool := &fakeTool{name: "Write", readOnly: false,
				exec: func(_ context.Context, in session.ToolCall, _ tool.Workspace) (session.ToolResult, error) {
					wrote.Add(1)
					return session.NewToolResult(in.ID, "wrote"), nil
				}}
			writable := agent.NewEngine(agent.Deps{
				LLM: mockllm.New(
					mockllm.ToolCallTurn(toolCall("w1", "Write", `{"path":"x.txt","content":"hi"}`)),
					mockllm.TextTurn("writable child done"),
				),
				Catalog: catalogWith(t, writeTool),
				Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
				Model:   "child-model",
				Role:    "subagent",
			})
			task := newWritableSubagent(t, writable)
			e := newEngine(agent.Deps{
				LLM: mockllm.New(
					mockllm.ToolCallTurn(toolCall("p1", "Subagent", `{"prompt":"fix it","mode":"read-write"}`)),
					mockllm.TextTurn("parent done"),
				),
				Catalog:     catalogWith(t, task),
				Interactive: tc.interactive,
			})
			sess := newSession(t, session.Limits{})
			if err := sess.SetMode(tc.mode); err != nil {
				t.Fatal(err)
			}
			evs := drain(e.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "go"}))

			var res *session.ToolResult
			for _, ev := range evs {
				if ev.Type == session.EvPermissionAsk {
					t.Fatalf("the delegation raised an ask: %+v", ev.Ask)
				}
				if ev.Type == session.EvToolResult && ev.ToolResult != nil && ev.ToolResult.CallID == "p1" {
					res = ev.ToolResult
				}
			}
			if res == nil {
				t.Fatal("no result for the Subagent call")
			}
			if tc.refused {
				if !res.IsError || !strings.Contains(res.Content, "plan mode is active") || !strings.Contains(res.Content, "would write to the workspace") {
					t.Fatalf("plan-mode read-write Subagent result = %+v, want a plan-mode refusal", res)
				}
				if wrote.Load() != 0 {
					t.Fatalf("the writable child wrote %d time(s) under a plan-mode parent", wrote.Load())
				}
				if sess.Mode != session.ModePlan {
					t.Fatalf("parent mode = %q after the refusal, want plan", sess.Mode)
				}
				return
			}
			if res.IsError || wrote.Load() != 1 {
				t.Fatalf("default-mode read-write Subagent = (%+v, wrote %d), want it to run", res, wrote.Load())
			}
		})
	}
}

// TestPlanModeParentChildRunsInPlanMode drives a plan-mode parent's read-only
// Subagent and inspects the child's own request: the child runs in plan mode, so
// its catalogue keeps the read-only tool and hides Edit, and it is never offered
// PresentPlan, even when it inherits plan auto-approval, since a delegated child
// cannot leave plan mode. It gets the unattended read-only reminder instead.
func TestPlanModeParentChildRunsInPlanMode(t *testing.T) {
	var mu sync.Mutex
	var childReqs []port.LLMRequest
	var edited atomic.Int32
	editTool := &fakeTool{name: "Edit", readOnly: false,
		exec: func(_ context.Context, in session.ToolCall, _ tool.Workspace) (session.ToolResult, error) {
			edited.Add(1)
			return session.NewToolResult(in.ID, "edited"), nil
		}}
	child := agent.NewEngine(agent.Deps{
		LLM: mockllm.NewWith([]mockllm.Option{
			mockllm.WithRequestObserver(func(req port.LLMRequest) {
				mu.Lock()
				defer mu.Unlock()
				childReqs = append(childReqs, req)
			}),
		},
			// A stale Edit call is refused by plan mode's gate.
			mockllm.ToolCallTurn(toolCall("k1", "Edit", `{"path":"x.txt","old":"a","new":"b"}`)),
			mockllm.TextTurn("child findings"),
		),
		Catalog:             catalogWith(t, correlationTool{}, editTool, agent.NewPresentPlanTool()),
		Policy:              permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:               "child-model",
		Role:                "subagent",
		PlanModeAutoApprove: true,
	})
	task := agent.NewSubagentTool(child)
	e := newEngine(agent.Deps{
		LLM: mockllm.New(
			mockllm.ToolCallTurn(toolCall("p1", "Subagent", `{"prompt":"review"}`)),
			mockllm.TextTurn("parent report"),
		),
		Catalog:             catalogWith(t, task),
		PlanModeAutoApprove: true,
	})
	sess := newPlanSession(t)
	evs := drain(e.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "review"}))
	if res := lastResult(t, evs); res.Stop != session.StopEndTurn {
		t.Fatalf("parent stop = %q, want end_turn", res.Stop)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(childReqs) == 0 {
		t.Fatal("the child was not called")
	}
	names := map[string]bool{}
	for _, ts := range childReqs[0].Tools {
		names[ts.Name] = true
	}
	if !names["Echo"] || names["Edit"] || names["PresentPlan"] {
		t.Errorf("child tools = %v, want the plan-mode catalogue: Echo, no Edit, no PresentPlan", names)
	}
	if !strings.Contains(childReqs[0].System.VolatileSuffix, "this run is unattended") {
		t.Errorf("child prompt lacks the unattended plan-mode reminder:\n%s", childReqs[0].System.VolatileSuffix)
	}
	if edited.Load() != 0 {
		t.Fatalf("the plan-mode child's Edit ran %d time(s)", edited.Load())
	}
}
