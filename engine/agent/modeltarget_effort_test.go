package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
)

func markerEngineWithEffort(marker, effort string) *Engine {
	return NewEngine(Deps{
		LLM:             mockllm.New(mockllm.TextTurn(marker), mockllm.TextTurn(marker)),
		Catalog:         tool.NewCatalog(),
		Policy:          allowAllInt(),
		Model:           marker,
		ReasoningEffort: effort,
	})
}

func TestModelTargetReasoningEffortForwardingAndResume(t *testing.T) {
	store := memstore.New()
	var built []ModelTarget
	factory := func(target ModelTarget) (*Engine, bool) {
		built = append(built, target)
		return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
	}

	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "auto"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentEngineFactory(factory)).(*SubagentTool)

	var childID session.SessionID
	res, err := st.ExecuteWithParent(t.Context(),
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
	res, err = st.ExecuteWithParent(t.Context(),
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
	parallelStore := memstore.New()
	var parallelBuilt []ModelTarget
	var branchChildID session.SessionID
	pt := NewParallelTool(markerEngineWithEffort("DEFAULT", "medium"), routerForker{},
		WithParallelStore(parallelStore),
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			parallelBuilt = append(parallelBuilt, target)
			return markerEngineWithEffort("BRANCH", target.ReasoningEffort), true
		})).(*ParallelTool)

	res, err := pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("p1", "Parallel", parallelArgsJSON("work")),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvParallelBranch && ev.Parallel != nil && ev.Parallel.ChildID != "" {
				branchChildID = session.SessionID(ev.Parallel.ChildID)
			}
		},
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
	if branchChildID == "" {
		t.Fatal("expected Parallel branch ChildID")
	}
	branchPersisted, err := parallelStore.Load(t.Context(), branchChildID)
	if err != nil {
		t.Fatalf("load parallel branch session: %v", err)
	}
	if branchPersisted.ReasoningEffort != "auto" {
		t.Fatalf("parallel branch persisted ReasoningEffort = %q, want %q", branchPersisted.ReasoningEffort, "auto")
	}

	teamStore := memstore.New()
	var teamBuilt ModelTarget
	teamTool := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		if spec.Selector != nil {
			teamBuilt = spec.Selector.Target
		}
		effort := ""
		if spec.Selector != nil {
			effort = spec.Selector.Target.ReasoningEffort
		}
		return MemberBuild{
			Engine:   markerEngineWithEffort("claude-opus-5-5", effort),
			Provider: "anthropic",
		}
	}, WithTeamToolStore(teamStore)).(*TeamTool)
	args, _ := json.Marshal(teamArgs{Goal: "goal", Members: []TeamMemberArg{{Name: "arch", Role: "design"}}})
	res, err = teamTool.ExecuteWithParent(t.Context(),
		session.NewToolCall("team1", "Team", args),
		memEnv(t.TempDir()),
		nil,
		parentCaps{
			children:          newChildRunRegistry(),
			parentSessionID:   "parent",
			parentIncarnation: session.NewIncarnationID(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{
					category:        "deep",
					provider:        "anthropic",
					model:           "claude-opus-5-5",
					reasoningEffort: "xhigh",
					ok:              true,
				}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("team failed: res=%+v err=%v", res, err)
	}
	wantTeam := ModelTarget{Provider: "anthropic", Model: "claude-opus-5-5", ReasoningEffort: "xhigh"}
	if teamBuilt != wantTeam {
		t.Fatalf("team routed target = %+v, want %+v", teamBuilt, wantTeam)
	}
	memberPersisted, err := teamStore.Load(t.Context(), "team-parent-team1-arch")
	if err != nil {
		t.Fatalf("load team member session: %v", err)
	}
	if memberPersisted.ReasoningEffort != "xhigh" {
		t.Fatalf("team member persisted ReasoningEffort = %q, want %q", memberPersisted.ReasoningEffort, "xhigh")
	}
}

func TestSubagentAgentModelPassesAliasEffortToFactory(t *testing.T) {
	var got []ModelTarget
	reviewer := markerEngineWithEffort("REVIEWER", "medium")
	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "auto"),
		WithSubagentStore(memstore.New()),
		WithSubagentSelectorResolver(func(_, _ string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{Target: ModelTarget{Model: "opus", ReasoningEffort: "max"}}, nil
		}),
		WithAgentEngines(map[string]*Engine{"reviewer": reviewer}, []AgentMeta{{Name: "reviewer"}}),
		WithAgentModelEngineFactory(func(_ string, target ModelTarget) (*Engine, bool) {
			got = append(got, target)
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		})).(*SubagentTool)
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-agent-model", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","model":"deep"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("agent+model failed: res=%+v err=%v", res, err)
	}
	want := ModelTarget{Model: "opus", ReasoningEffort: "max"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("agentModelFactory targets = %+v, want %+v", got, want)
	}
}

func TestSubagentEngineReasoningEffortStampedOnFreshChildren(t *testing.T) {
	store := memstore.New()
	reviewer := markerEngineWithEffort("REVIEWER", "max")
	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "high"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
		WithAgentEngines(map[string]*Engine{"reviewer": reviewer}, []AgentMeta{{Name: "reviewer"}})).(*SubagentTool)

	for _, tc := range []struct {
		name, args, want string
	}{
		{"default", `{"prompt":"x"}`, "high"},
		{"agent", `{"prompt":"x","agent":"reviewer"}`, "max"},
	} {
		var childID session.SessionID
		res, err := st.ExecuteWithParent(t.Context(),
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnv("/ws"),
			func(ev session.Event) {
				if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
					childID = session.SessionID(ev.Subagent.ChildID)
				}
			},
			parentCaps{children: newChildRunRegistry()})
		if err != nil || res.IsError || childID == "" {
			t.Fatalf("%s subagent failed: res=%+v err=%v", tc.name, res, err)
		}
		persisted, err := store.Load(t.Context(), childID)
		if err != nil {
			t.Fatalf("%s load: %v", tc.name, err)
		}
		if persisted.ReasoningEffort != tc.want {
			t.Fatalf("%s persisted ReasoningEffort = %q, want %q", tc.name, persisted.ReasoningEffort, tc.want)
		}
	}

	// Background child also stamps engine.ReasoningEffort().
	reg := newChildRunRegistry()
	var bgChildID session.SessionID
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-bg", "Subagent", json.RawMessage(`{"prompt":"x","background":true}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				bgChildID = session.SessionID(ev.Subagent.ChildID)
			}
		},
		parentCaps{children: reg})
	if err != nil || res.IsError || bgChildID == "" {
		t.Fatalf("background subagent failed: res=%+v err=%v", res, err)
	}
	if doneCh, ok := reg.doneChFor(string(bgChildID)); ok {
		<-doneCh
	}
	bgPersisted, err := store.Load(t.Context(), bgChildID)
	if err != nil {
		t.Fatalf("load background child: %v", err)
	}
	if bgPersisted.ReasoningEffort != "high" {
		t.Fatalf("background child persisted ReasoningEffort = %q, want %q", bgPersisted.ReasoningEffort, "high")
	}
}
