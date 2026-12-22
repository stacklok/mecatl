package client

import (
	"testing"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

func TestDelegationSelectionProjection(t *testing.T) {
	subagent := subagentMsg(SubagentStart, &mecatlv1.Subagent{
		Provider: "anthropic", Model: "claude-opus-4-1", ExplicitRouterCategory: "deep",
		ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
	})
	if subagent.Provider != "anthropic" || subagent.Model != "claude-opus-4-1" || subagent.ExplicitRouterCategory != "deep" ||
		subagent.ReasoningEffort != "high" || subagent.RequestedReasoningEffort != "xhigh" {
		t.Fatalf("subagent selection = %#v", subagent)
	}

	parallel := parallelMsg(ParallelBranchStart, &mecatlv1.Parallel{
		Provider: "anthropic", Model: "claude-opus-4-1", ExplicitRouterCategory: "deep",
		ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
	})
	if parallel.Provider != "anthropic" || parallel.Model != "claude-opus-4-1" || parallel.ExplicitRouterCategory != "deep" ||
		parallel.ReasoningEffort != "high" || parallel.RequestedReasoningEffort != "xhigh" {
		t.Fatalf("parallel selection = %#v", parallel)
	}

	team := teamMsg(TeamStart, &mecatlv1.Team{Roster: []*mecatlv1.TeamMemberSpec{{
		Provider: "anthropic", Model: "claude-opus-4-1", ExplicitRouterCategory: "deep",
		ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
	}}})
	if len(team.Roster) != 1 || team.Roster[0].Provider != "anthropic" || team.Roster[0].Model != "claude-opus-4-1" || team.Roster[0].ExplicitRouterCategory != "deep" ||
		team.Roster[0].ReasoningEffort != "high" || team.Roster[0].RequestedReasoningEffort != "xhigh" {
		t.Fatalf("team selection = %#v", team.Roster)
	}
}
