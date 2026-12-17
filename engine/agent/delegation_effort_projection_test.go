package agent

import (
	"testing"

	"github.com/stacklok/mecatl/engine/session"
)

func TestEngineDelegationReasoningEffort(t *testing.T) {
	cases := []struct {
		name          string
		deps          Deps
		wantApplied   string
		wantRequested string
	}{
		{
			name:          "no effort metadata",
			deps:          Deps{Model: "gpt-5"},
			wantApplied:   "",
			wantRequested: "",
		},
		{
			name:          "standalone deps effort without applied reporter",
			deps:          Deps{Model: "gpt-5", ReasoningEffort: "high"},
			wantApplied:   "high",
			wantRequested: "",
		},
		{
			name: "active tier matches applied",
			deps: Deps{
				Model:                  "claude-opus-4",
				ReasoningEffort:        "high",
				AppliedReasoningEffort: func(string) string { return "high" },
			},
			wantApplied:   "high",
			wantRequested: "",
		},
		{
			name: "auto effort reports auto with empty requested",
			deps: Deps{
				Model:                  "gpt-5",
				ReasoningEffort:        session.AppliedReasoningEffortNone,
				AppliedReasoningEffort: func(string) string { return "" },
			},
			wantApplied:   session.AppliedReasoningEffortNone,
			wantRequested: "",
		},
		{
			name: "stepped down to lower tier",
			deps: Deps{
				Model:                  "gpt-5",
				ReasoningEffort:        "xhigh",
				AppliedReasoningEffort: func(string) string { return "high" },
			},
			wantApplied:   "high",
			wantRequested: "xhigh",
		},
		{
			name: "stepped down to auto on no-effort model",
			deps: Deps{
				Model:                  "gpt-5-mini",
				ReasoningEffort:        "xhigh",
				AppliedReasoningEffort: func(string) string { return "" },
			},
			wantApplied:   session.AppliedReasoningEffortNone,
			wantRequested: "xhigh",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := NewEngine(tc.deps)
			gotApp, gotReq := eng.delegationReasoningEffort()
			if gotApp != tc.wantApplied || gotReq != tc.wantRequested {
				t.Fatalf("delegationReasoningEffort() = (%q, %q), want (%q, %q)", gotApp, gotReq, tc.wantApplied, tc.wantRequested)
			}
		})
	}
}
