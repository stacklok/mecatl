package agent

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
)

// steppedDownEffortEngine builds an engine that was asked for "xhigh" but whose model
// applies "high": the start events must carry both the applied and requested tokens.
func steppedDownEffortEngine(marker string) *Engine {
	return NewEngine(Deps{
		LLM:                    mockllm.New(mockllm.TextTurn(marker), mockllm.TextTurn(marker)),
		Catalog:                tool.NewCatalog(),
		Policy:                 allowAllInt(),
		Model:                  marker,
		ReasoningEffort:        "xhigh",
		AppliedReasoningEffort: func(string) string { return "high" },
	})
}

func requireStartEffort(t *testing.T, site, applied, requested string) {
	t.Helper()
	if applied != "high" || requested != "xhigh" {
		t.Fatalf("%s start event effort = (applied %q, requested %q), want (high, xhigh)", site, applied, requested)
	}
}

// The delegation start events must read the effort off the engine that actually runs the
// child. One test per emission site: removing the projection at any of them fails here.
func TestSubagentForegroundStartCarriesDelegationEffort(t *testing.T) {
	st := NewSubagentTool(steppedDownEffortEngine("DEFAULT")).(*SubagentTool)
	var start *session.SubagentPayload
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("p1", "Subagent", json.RawMessage(`{"prompt":"lookup"}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				start = ev.Subagent
			}
		},
		parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("foreground subagent failed: res=%+v err=%v", res, err)
	}
	if start == nil || start.Background {
		t.Fatalf("foreground subagent.start = %+v, want a foreground start event", start)
	}
	requireStartEffort(t, "foreground subagent", start.ReasoningEffort, start.RequestedReasoningEffort)
}

func TestSubagentBackgroundStartCarriesDelegationEffort(t *testing.T) {
	st := NewSubagentTool(steppedDownEffortEngine("DEFAULT")).(*SubagentTool)
	reg := newChildRunRegistry()
	var start *session.SubagentPayload
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("p1", "Subagent", json.RawMessage(`{"prompt":"lookup","background":true}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				start = ev.Subagent
			}
		},
		parentCaps{children: reg})
	if err != nil || res.IsError {
		t.Fatalf("background subagent failed: res=%+v err=%v", res, err)
	}
	// The start event is emitted synchronously before the background goroutine spawns.
	if start == nil || !start.Background {
		t.Fatalf("background subagent.start = %+v, want a background start event", start)
	}
	requireStartEffort(t, "background subagent", start.ReasoningEffort, start.RequestedReasoningEffort)
	done, ok := reg.doneChFor("subagent-p1")
	if !ok {
		t.Fatal("background registry entry missing")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("background child did not finish")
	}
}

func TestParallelBranchStartCarriesDelegationEffort(t *testing.T) {
	pt := NewParallelTool(steppedDownEffortEngine("DEFAULT"), routerForker{}).(*ParallelTool)
	var (
		mu     sync.Mutex
		starts []*session.ParallelPayload
	)
	res, err := pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("p1", "Parallel", parallelArgsJSON("work")),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvParallelBranch && ev.Parallel != nil && ev.Parallel.Kind == session.ParallelBranchStart {
				mu.Lock()
				starts = append(starts, ev.Parallel)
				mu.Unlock()
			}
		},
		parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("parallel failed: res=%+v err=%v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 1 {
		t.Fatalf("branch_start events = %d, want 1", len(starts))
	}
	requireStartEffort(t, "parallel branch", starts[0].ReasoningEffort, starts[0].RequestedReasoningEffort)
}

func TestTeamStartRosterCarriesDelegationEffort(t *testing.T) {
	teamTool := NewTeamTool(func(_ *team.Team, _ MemberSpec, _ string) MemberBuild {
		return MemberBuild{Engine: steppedDownEffortEngine("claude-opus-5-5"), Provider: "anthropic"}
	}, WithTeamToolStore(memstore.New())).(*TeamTool)
	args, _ := json.Marshal(teamArgs{Goal: "goal", Members: []TeamMemberArg{{Name: "arch", Role: "design"}}})
	var roster []session.TeamMemberSpec
	res, err := teamTool.ExecuteWithParent(t.Context(),
		session.NewToolCall("team1", "Team", args),
		memEnv(t.TempDir()),
		func(ev session.Event) {
			if ev.Type == session.EvTeamStart && ev.Team != nil {
				roster = ev.Team.Roster
			}
		},
		parentCaps{
			children:          newChildRunRegistry(),
			parentSessionID:   "parent",
			parentIncarnation: session.NewIncarnationID(),
		})
	if err != nil || res.IsError {
		t.Fatalf("team failed: res=%+v err=%v", res, err)
	}
	if len(roster) != 1 || roster[0].Name != "arch" {
		t.Fatalf("team.start roster = %+v, want the single member %q", roster, "arch")
	}
	requireStartEffort(t, "team roster", roster[0].ReasoningEffort, roster[0].RequestedReasoningEffort)
}
