package ui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

type fakeSwitchLineageStore struct {
	records [][2]string
	err     error
}

func (f *fakeSwitchLineageStore) Record(sourceID, targetID string) error {
	f.records = append(f.records, [2]string{sourceID, targetID})
	return f.err
}

func TestCrossProviderSwitchMarksPredecessorInSessionsAndPersists(t *testing.T) {
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.caps = resetCaps()
	lineage := &fakeSwitchLineageStore{}
	m.deps.SwitchLineageStore = lineage

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
	m = feedModelSwitchBusiness(t, mm.(Model), cmd)

	if m.sessionID != "sess-test-0002" {
		t.Fatalf("sessionID = %q, want sess-test-0002", m.sessionID)
	}
	if got := m.supersededSessions["source"]; got != "sess-test-0002" {
		t.Fatalf("supersededSessions[source] = %q, want sess-test-0002", got)
	}
	if len(lineage.records) != 1 || lineage.records[0] != [2]string{"source", "sess-test-0002"} {
		t.Fatalf("lineage records = %v, want [[source sess-test-0002]]", lineage.records)
	}

	// Open /sessions with both predecessor and successor rows.
	m.deps.Sessions = &fakeSessionLister{sessions: []client.SessionListItem{
		{ID: "sess-test-0002", Title: "Bug investigation", Kind: client.SessionKindMain, State: "idle", ProviderID: "openrouter", ModelID: "anthropic/claude", ModifiedAt: 200},
		{ID: "source", Title: "Bug investigation", Kind: client.SessionKindMain, State: "completed", ProviderID: "openai", ModelID: "gpt-5", ModifiedAt: 100},
	}}
	m.deps.Transcript = &fakeSessionTranscriptLoader{}
	sm, openCmd := m.openSessions()
	m = feedCmd(t, sm.(Model), openCmd)

	out := stripANSIstr(m.View().Content)
	wantBadge := "[superseded by " + client.SessionHandle("sess-test-0002") + "]"
	if !strings.Contains(out, wantBadge) {
		t.Fatalf("/sessions output missing predecessor badge %q:\n%s", wantBadge, out)
	}
	// Successor row itself must not be badged as superseded.
	if strings.Count(out, "[superseded") != 1 {
		t.Fatalf("expected exactly 1 superseded badge, got:\n%s", out)
	}
}

func TestLegacyEffortForkRecordsPredecessor(t *testing.T) {
	lineage := &fakeSwitchLineageStore{}
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.deps.SwitchLineageStore = lineage

	mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)

	if m.sessionID != "sess-fork-1" {
		t.Fatalf("sessionID = %q, want sess-fork-1", m.sessionID)
	}
	if got := m.supersededSessions["sess-test-0001"]; got != "sess-fork-1" {
		t.Fatalf("supersededSessions[sess-test-0001] = %q, want sess-fork-1", got)
	}
	if len(lineage.records) != 1 || lineage.records[0] != [2]string{"sess-test-0001", "sess-fork-1"} {
		t.Fatalf("lineage records = %v, want [[sess-test-0001 sess-fork-1]]", lineage.records)
	}
}

func TestNonSwitchTransitionsDoNotMarkSuperseded(t *testing.T) {
	lineage := &fakeSwitchLineageStore{}
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
	m.deps.SwitchLineageStore = lineage
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini",
	}

	// 1. In-place SetModel keeps the same session and does not record supersession.
	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)
	if len(m.supersededSessions) != 0 || len(lineage.records) != 0 {
		t.Fatalf("in-place switch recorded supersession: mem=%v store=%v", m.supersededSessions, lineage.records)
	}

	// 2. Explicit user fork in /sessions driven through root Update adopts the fork
	// without marking the source session superseded.
	st := m.newSessionsSurface(false)
	st.actionID = "sess-test-0001"
	st.actionRequestToken = 1
	mm, _ = m.Update(sessionForkedMsg{
		sourceID:           "sess-test-0001",
		actionRequestToken: 1,
		newID:              "sess-user-fork",
		transcript:         client.SessionTranscript{SessionID: "sess-user-fork", Complete: true, Kind: client.SessionKindMain},
	})
	m = mm.(Model)
	if m.sessionID != "sess-user-fork" {
		t.Fatalf("sessionID after explicit fork = %q, want sess-user-fork", m.sessionID)
	}
	if len(m.supersededSessions) != 0 || len(lineage.records) != 0 {
		t.Fatalf("explicit user fork recorded supersession: mem=%v store=%v", m.supersededSessions, lineage.records)
	}

	// 3. /clear creates a fresh empty-history session without marking the old one superseded.
	m.clearPending = &clearHandoff{sourceID: "sess-user-fork", token: 1}
	mm, _ = m.Update(clearSessionReadyMsg{
		oldID: "sess-user-fork",
		token: 1,
		ready: client.SessionReadyMsg{SessionID: "sess-cleared", Capabilities: resetCaps()},
	})
	m = mm.(Model)
	if m.sessionID != "sess-cleared" {
		t.Fatalf("sessionID after /clear = %q, want sess-cleared", m.sessionID)
	}
	if len(m.supersededSessions) != 0 || len(lineage.records) != 0 {
		t.Fatalf("/clear recorded supersession: mem=%v store=%v", m.supersededSessions, lineage.records)
	}

	// 4. Failed and stale handoffs must not record supersession.
	m.phase = phaseConnecting
	m.modelSwitchRequestToken = 7
	mm, _ = m.Update(modelSwitchFailedMsg{token: 7, sourceID: "sess-cleared", model: "Claude", err: errors.New("boom")})
	m = mm.(Model)
	mm, _ = m.Update(effortHandoffFailedMsg{token: 7, sourceID: "sess-cleared", sel: client.ModelSelection{ReasoningEffort: "high"}, err: errors.New("boom")})
	m = mm.(Model)
	// Stale (wrong token) ready messages must be dropped without recording lineage.
	m.phase = phaseConnecting
	mm, _ = m.Update(modelSwitchReadyMsg{
		token: 6, sourceID: "sess-cleared",
		ready: client.SessionReadyMsg{SessionID: "sess-stale-model"},
	})
	m = mm.(Model)
	mm, _ = m.Update(effortHandoffReadyMsg{
		token: 6, sourceID: "sess-cleared", targetID: "sess-stale-effort",
	})
	m = mm.(Model)
	if len(m.supersededSessions) != 0 || len(lineage.records) != 0 {
		t.Fatalf("failed/stale handoffs recorded supersession: mem=%v store=%v", m.supersededSessions, lineage.records)
	}
}

func TestSessionResolveSupersededDeterminismAndCycles(t *testing.T) {
	raw := map[string]string{
		"a": "b",
		"b": "c",
		"c": "d",
		"e": "f",
		"f": "f", // self-loop on terminal node: e still resolves cleanly to f
		"g": "h",
		"h": "i",
		"i": "h", // cycle reached from g: g, h, i all suppressed
	}
	// Run multiple times to exercise randomized map iteration order.
	for range 20 {
		got := sessionResolveSuperseded(raw)
		if got["a"] != "d" || got["b"] != "d" || got["c"] != "d" {
			t.Fatalf("chain resolution = %v, want a/b/c -> d", got)
		}
		if got["e"] != "f" {
			t.Fatalf("self-loop terminal resolution = %v, want e -> f", got)
		}
		if _, ok := got["f"]; ok {
			t.Fatalf("self-loop node f should not appear as superseded: %v", got)
		}
		for _, cyc := range []string{"g", "h", "i"} {
			if _, ok := got[cyc]; ok {
				t.Fatalf("cyclic node %q should be suppressed: %v", cyc, got)
			}
		}
	}
}

func TestInitialSupersededMarksStartupSessionsBrowserAndResolvesChains(t *testing.T) {
	rows := []client.SessionListItem{
		{ID: "sess-c-latest", Title: "Refactor", Kind: client.SessionKindMain, State: "idle", ModifiedAt: 300},
		{ID: "sess-b-middle", Title: "Refactor", Kind: client.SessionKindMain, State: "completed", ModifiedAt: 200},
		{ID: "sess-a-oldest", Title: "Refactor", Kind: client.SessionKindMain, State: "completed", ModifiedAt: 100},
		{ID: "sess-cycle-1", Title: "Cycle A", Kind: client.SessionKindMain, State: "completed", ModifiedAt: 90},
		{ID: "sess-cycle-2", Title: "Cycle B", Kind: client.SessionKindMain, State: "completed", ModifiedAt: 80},
	}
	m := newTestModelFromDeps(Deps{
		BrowseSessions: true,
		Sessions:       &fakeSessionLister{sessions: rows},
		Transcript:     &fakeSessionTranscriptLoader{},
		InitialSuperseded: map[string]string{
			"sess-a-oldest": "sess-b-middle",
			"sess-b-middle": "sess-c-latest",
			"sess-cycle-1":  "sess-cycle-2",
			"sess-cycle-2":  "sess-cycle-1",
		},
		Theme:       testTheme(),
		Ctx:         context.Background(),
		NoAltScreen: true,
	})
	m = applyAll(m,
		tea.WindowSizeMsg{Width: 140, Height: 30},
		client.SessionInventoryPageMsg{Page: client.SessionInventoryPage{Sessions: rows}, RequestToken: sessionsSurface(&m).pageRequestToken},
	)

	out := stripANSIstr(m.View().Content)
	wantBadge := "[superseded by " + client.SessionHandle("sess-c-latest") + "]"
	if got := strings.Count(out, wantBadge); got != 2 {
		t.Fatalf("expected both chained predecessors to badge %q (2 times), got %d:\n%s", wantBadge, got, out)
	}
	// Corrupted cycle rows must not badge either participant.
	if strings.Contains(out, "[superseded by "+client.SessionHandle("sess-cycle-1")) ||
		strings.Contains(out, "[superseded by "+client.SessionHandle("sess-cycle-2")) {
		t.Fatalf("corrupted cycle produced a bogus superseded badge:\n%s", out)
	}

	// Filtering by "superseded" or the final successor handle matches the superseded predecessors.
	st := sessionsSurface(&m)
	matched := filterSessionsWithSuperseded(rows, sessionDisplayHandles(rows), st.superseded, "superseded", "", client.ResolvedModel{})
	if len(matched) != 2 || matched[0].ID != "sess-b-middle" || matched[1].ID != "sess-a-oldest" {
		t.Fatalf("filter 'superseded' matched %+v, want [sess-b-middle sess-a-oldest]", matched)
	}
	matchedByHandle := filterSessionsWithSuperseded(rows, sessionDisplayHandles(rows), st.superseded, client.SessionHandle("sess-c-latest"), "", client.ResolvedModel{})
	if len(matchedByHandle) != 3 {
		t.Fatalf("filter by successor handle matched %d rows, want 3 (successor + 2 predecessors)", len(matchedByHandle))
	}
}
