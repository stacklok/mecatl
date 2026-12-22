package agent

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
)

// TestTeamModeCeilingCapsMemberDefinitionMode pins the team half of plan-mode
// delegation: under a plan-mode parent the Team tool caps every member at plan
// (withTeamModeCeiling), so a member whose agent definition pins a wider mode
// still runs in plan, while one that pins plan keeps it. Without the ceiling a
// member definition's mode overrides the team default, as before.
func TestTeamModeCeilingCapsMemberDefinitionMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ceiling bool
		defMode session.PermissionMode
		want    session.PermissionMode
	}{
		{name: "ceiling caps default", ceiling: true, defMode: session.ModeDefault, want: session.ModePlan},
		{name: "ceiling caps yolo", ceiling: true, defMode: session.ModeYolo, want: session.ModePlan},
		{name: "ceiling keeps plan", ceiling: true, defMode: session.ModePlan, want: session.ModePlan},
		{name: "ceiling caps team default", ceiling: true, want: session.ModePlan},
		{name: "no ceiling keeps definition mode", defMode: session.ModeAccept, want: session.ModeAccept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm := team.New("ceiling")
			factory := func(spec MemberSpec, _ string) MemberBuild {
				cat := tool.NewCatalog()
				for _, tl := range MemberTools(tm, spec.Name, nil) {
					cat.MustRegister(tl)
				}
				eng := NewEngine(Deps{LLM: mockllm.New(), Catalog: cat, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Model: "member-model"})
				return MemberBuild{Engine: eng, Mode: tc.defMode}
			}
			opts := []SupervisorOption{WithTeamGoal("review")}
			if tc.ceiling {
				opts = append(opts, WithTeamMode(session.ModePlan), withTeamModeCeiling(session.ModePlan))
			}
			sup := NewSupervisor(tm, memEnv("/ws"), factory, opts...)
			defer sup.cleanupAll()
			if err := sup.AddMember(context.Background(), MemberSpec{Name: "lead", Lead: true, InitialPrompt: "coordinate"}); err != nil {
				t.Fatalf("AddMember: %v", err)
			}
			if got := sup.members["lead"].sess.Mode; got != tc.want {
				t.Fatalf("member mode = %q, want %q", got, tc.want)
			}
		})
	}
}
