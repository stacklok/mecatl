package ui

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

// TestMecatuiCardLayout_Scenario3_DynamicDetailsFitWidth verifies AC3.2: every
// server-derived detail row is terminal-sanitized and wrapped before its style
// and the centred card frame are applied.
func TestMecatuiCardLayout_Scenario3_DynamicDetailsFitWidth(t *testing.T) {
	const width = 32
	const maxCardWidth = 106 // cardTextWidth's 100-column cap plus askCard chrome
	long := strings.Repeat("dynamic-detail-value-", 8) + "\x1b[2J"
	th, hk := aztec(), defaultHelpKeys()
	assertFits := func(t *testing.T, name, out string) {
		t.Helper()
		plain := stripANSIstr(out)
		if strings.ContainsRune(plain, '\x1b') {
			t.Fatalf("%s retained a terminal escape: %q", name, plain)
		}
		if !strings.Contains(plain, "dynamic-detail") {
			t.Fatalf("%s omitted dynamic detail: %q", name, plain)
		}
		for row, line := range strings.Split(plain, "\n") {
			if strings.Contains(line, "dynamic-detail") && maxLineWidth(line) > maxCardWidth {
				t.Errorf("%s row %d width = %d, want <= %d: %q", name, row, maxLineWidth(line), maxCardWidth, line)
			}
		}
	}

	t.Run("skills and learned details", func(t *testing.T) {
		sk := &skillsState{view: skillsPanel, skills: []client.Skill{{Name: long, Description: long}}, filtered: []client.Skill{{Name: long, Description: long}}, learned: []client.LearnedSkill{{Name: long, State: long, OwnerAgent: long}}, deps: surfaceDeps{theme: th, caps: client.Capabilities{Skills: true}, marks: hk}}
		skillsOut, _ := sk.Render(width, 100)
		assertFits(t, "skills", skillsOut)
		assertFits(t, "learned skill", centerCard(th, renderLearnedSkillDetail(th, client.LearnedSkill{Name: long, OwnerAgent: long, State: long, Version: long, Revision: long, Description: long, Body: long, Evaluations: []client.SkillEvaluation{{Verdict: long, FixtureIDs: []string{long}}}, Receipts: []client.SkillChange{{Operation: long, FromState: long, ToState: long}}}, long, width), width, 40))
	})
	t.Run("agent definitions", func(t *testing.T) {
		assertFits(t, "agents", renderAgentsInvPanel(th, agentsInvState{agents: []client.Agent{{Name: long, Description: long, Model: long, PermissionMode: long, Tools: []string{long}}}}, client.Capabilities{Agents: true}, hk, width))
	})
	t.Run("connect and session details", func(t *testing.T) {
		s := &connectState{deps: surfaceDeps{theme: th, marks: hk}, targets: []ConnectTarget{{Target: long, Issuer: long, ClientID: long, Audience: long}}}
		s.syncItems()
		body, _ := s.Render(width, 40)
		assertFits(t, "connect", body)
		assertFits(t, "session details", renderSessionDetails(th, sessionDetailsView{ID: long, Title: long, State: long, Connection: long, Placement: client.Placement{Label: long}, ResolvedModel: client.ResolvedModel{ProviderID: long, ModelID: long}}, hk, width, 40))
	})
	t.Run("dream reflections soul and user model", func(t *testing.T) {
		plan := &client.DreamPlan{Operations: []client.DreamOperation{{Kind: long, Survivor: client.DreamParticipant{Key: long, Value: long, Description: long}, Sources: []client.DreamParticipant{{Key: long, Value: long, Description: long}}, Replacement: client.DreamReplacement{Value: long, Description: long}, Reason: long}}}
		stDream := &dreamState{view: dreamReview, plan: plan, deps: surfaceDeps{theme: th, marks: hk}}
		dreamBody, _ := stDream.Render(width-th.Style("askCard").GetHorizontalFrameSize(), 60-th.Style("askCard").GetVerticalFrameSize())
		assertFits(t, "dream", centerCard(th, dreamBody, width, 60))
		proposal := &client.LearningProposal{ID: long, Status: long, Version: long, Kind: long, Key: long, Value: long, Description: long, Body: long, Triggers: []string{long}, Evidence: []client.LearningEvidence{{Locator: long, SessionID: long, Digest: long, Preview: long}}}
		assertFits(t, "reflections", renderReflectionsFixture(th, reflectionsState{view: reflectionsDetail, detail: proposal}, client.Capabilities{LearningProposals: true}, hk, width, 60))
		st := &soulState{view: soulPanel, soul: client.Soul{Present: true, Content: long, SHA256: long}, deps: surfaceDeps{theme: th, caps: client.Capabilities{Soul: true}, marks: hk}}
		soulBody, _ := st.Render(width-th.Style("askCard").GetHorizontalFrameSize(), 40-th.Style("askCard").GetVerticalFrameSize())
		assertFits(t, "soul", centerCard(th, soulBody, width, 40))
		inventory := &userModelState{deps: surfaceDeps{theme: th, caps: client.Capabilities{UserModel: true}, marks: hk}, list: &bounded.List{}, viewport: &bounded.Viewport{}}
		inventory.setModel(client.UserModel{Entries: []client.UserModelEntry{{Key: long, Description: long}}})
		body, _ := inventory.Render(width, 40)
		assertFits(t, "user model inventory", body)
		detail := &userModelState{deps: inventory.deps, view: userModelDetail, viewport: &bounded.Viewport{}, detail: &client.UserModelDetail{Current: client.UserModelRevision{Key: long, Status: long, Version: long, Writer: long, Origin: long, SourceSessionID: long, SourceProposalID: long, Description: long, Value: long}}}
		body, _ = detail.Render(width, 40)
		assertFits(t, "user model", body)
	})
}
