package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
)

func TestModelTargetReasoningEffortForwardingAndResume(t *testing.T) {
	store := memstore.New()
	var built []ModelTarget
	factory := func(target ModelTarget) (*Engine, bool) {
		built = append(built, target)
		return markerEngine(target.Model), true
	}

	tool := NewSubagentTool(markerEngine("DEFAULT"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentEngineFactory(factory)).(*SubagentTool)

	var childID session.SessionID
	res, err := tool.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-route", "Subagent", json.RawMessage(`{"prompt":"quick lookup"}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				childID = session.SessionID(ev.Subagent.ChildID)
			}
		},
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{
					category:        "small",
					provider:        "anthropic",
					model:           "claude-haiku-5-5",
					reasoningEffort: "low",
					ok:              true,
				}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("routed subagent failed: res=%+v err=%v", res, err)
	}
	want := ModelTarget{Provider: "anthropic", Model: "claude-haiku-5-5", ReasoningEffort: "low"}
	if len(built) != 1 || built[0] != want {
		t.Fatalf("routed target = %+v, want %+v", built, want)
	}
	if childID == "" {
		t.Fatal("expected EvSubagentStart child session ID")
	}

	persisted, err := store.Load(t.Context(), childID)
	if err != nil {
		t.Fatalf("load child session: %v", err)
	}
	if persisted.ReasoningEffort != "low" {
		t.Fatalf("persisted child ReasoningEffort = %q, want %q", persisted.ReasoningEffort, "low")
	}

	// Resuming the persisted child must re-pass its persisted ReasoningEffort to the factory.
	resumeArgs, _ := json.Marshal(map[string]string{"prompt": "follow up", "resume": string(childID)})
	res, err = tool.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume", "Subagent", resumeArgs),
		memEnv("/ws"),
		nil,
		parentCaps{
			children: newChildRunRegistry(),
		})
	if err != nil || res.IsError {
		t.Fatalf("resumed subagent failed: res=%+v err=%v", res, err)
	}
	if len(built) != 2 || built[1] != want {
		t.Fatalf("resumed target = %+v, want %+v", built, want)
	}
}

func TestModelTargetReasoningEffortParallelAndTeam(t *testing.T) {
	var parallelBuilt []ModelTarget
	pt := NewParallelTool(markerEngine("DEFAULT"), routerForker{},
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			parallelBuilt = append(parallelBuilt, target)
			return markerEngine("BRANCH"), true
		})).(*ParallelTool)

	res, err := pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("p1", "Parallel", parallelArgsJSON("work")),
		memEnv("/ws"),
		nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{
					category:        "quick",
					provider:        "google",
					model:           "gemini-4-neon",
					reasoningEffort: "auto",
					ok:              true,
				}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("parallel failed: res=%+v err=%v", res, err)
	}
	want := ModelTarget{Provider: "google", Model: "gemini-4-neon", ReasoningEffort: "auto"}
	if len(parallelBuilt) != 1 || parallelBuilt[0] != want {
		t.Fatalf("parallel targets = %+v, want %+v", parallelBuilt, want)
	}

	var teamBuilt ModelTarget
	sup := &Supervisor{
		caps: parentCaps{
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{
					category:        "deep",
					provider:        "anthropic",
					model:           "claude-opus-5-5",
					reasoningEffort: "xhigh",
					ok:              true,
				}
			},
		},
	}
	cat, target, reason, _ := sup.maybeRouteMember(t.Context(), MemberSpec{Name: "arch", InitialPrompt: "design"})
	teamBuilt = target
	wantTeam := ModelTarget{Provider: "anthropic", Model: "claude-opus-5-5", ReasoningEffort: "xhigh"}
	if cat != "deep" || reason != "" || teamBuilt != wantTeam {
		t.Fatalf("team route = (%q, %+v, %q), want (deep, %+v, '')", cat, teamBuilt, reason, wantTeam)
	}
}
