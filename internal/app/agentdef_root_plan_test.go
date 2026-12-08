package app

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestAgentDefRootPlanModePosture pins the plan-mode instruction for an
// agent-bound session, which buildAgentDefRootEngine builds rather than
// sessionEngineFactory. On a headless deployment without plan auto-approval
// the session's Role (StablePrefix) carries the unattended read-only note and
// PresentPlan is withheld; on an interactive one it carries the plan-approval
// contract. A wrong approvability value at that call site would pair "present a
// plan and stop" with a withheld PresentPlan.
func TestAgentDefRootPlanModePosture(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
	}{
		{name: "headless"},
		{name: "interactive", interactive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeAgentDefFrontmatterFile(t, dir, "reviewer", "tools: [Read, Grep]\n", "AGENT-ROOT-PLAN-MARKER")
			var requests []port.LLMRequest
			built, err := buildIsolated(t, t.Context(), Config{
				Workspace: t.TempDir(), NoSoul: true, AgentsDirs: []string{dir}, Interactive: tc.interactive,
				MockProvider: mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
					requests = append(requests, req)
				})}, mockllm.TextTurn("findings")),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer built.Close()
			sess, err := built.Service.CreateSessionWithProfile(t.Context(), session.ModePlan, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithAgentDefinitionName("reviewer"))
			if err != nil {
				t.Fatal(err)
			}
			if sess.Mode != session.ModePlan {
				t.Fatalf("session mode = %q, want plan", sess.Mode)
			}
			run, err := built.Service.StartRun(t.Context(), sess.ID, "review")
			if err != nil {
				t.Fatal(err)
			}
			drainRun(run)
			built.Service.FinishRun(sess.ID, run)
			if len(requests) == 0 {
				t.Fatal("the model was not called")
			}
			req := requests[0]
			if !strings.Contains(req.System.StablePrefix, "AGENT-ROOT-PLAN-MARKER") {
				t.Fatal("the request was not built by the agent definition's root engine")
			}
			unattended := strings.Contains(req.System.StablePrefix, "PLAN MODE in an UNATTENDED run")
			approval := strings.Contains(req.System.StablePrefix, "call the PresentPlan tool EXACTLY ONCE PER CURRENT PRESENTATION")
			if unattended == tc.interactive || approval != tc.interactive {
				t.Errorf("Role: unattended note %v, approval contract %v; want interactive=%v", unattended, approval, tc.interactive)
			}
			if !tc.interactive && requestHasTool(req, "PresentPlan") {
				t.Error("the headless agent-bound plan session advertised PresentPlan")
			}
		})
	}
}
