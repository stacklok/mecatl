package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

func inPlaceCaps() client.Capabilities {
	caps := modelsCaps()
	caps.SessionModelSwitch = true
	return caps
}

// effortPicked opens /effort, moves to "high" and presses enter.
func effortPicked(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()
	mm, _ := m.runEffort()
	m = mm.(Model)
	for range 3 {
		m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled {
		t.Fatal("enter should be handled by the open picker")
	}
	return mm.(Model), cmd
}

func assertNoSessionCreated(t *testing.T, conv *fakeConv, wantClosed int) {
	t.Helper()
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.forkCount != 0 || conv.carryoverCount != 0 || conv.createCount != 0 {
		t.Fatalf("a session was created: forks=%d carryovers=%d creates=%d, want none", conv.forkCount, conv.carryoverCount, conv.createCount)
	}
	if len(conv.closedIDs) != wantClosed {
		t.Fatalf("closed sessions = %v, want %d", conv.closedIDs, wantClosed)
	}
}

// TestEffortSwitchesInPlaceWhenServerAdvertisesIt proves acceptance criterion 7
// for /effort: the pick goes to SetModel on the bound session, creates and
// closes no session, keeps the session id and the transcript, and refreshes the
// effort from the server's snapshot.
func TestEffortSwitchesInPlaceWhenServerAdvertisesIt(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high"}
	m.conv.addUser("kept turn")
	m.refreshView()

	m, cmd := effortPicked(t, m)
	if m.phase != phaseConnecting || m.sessionID != "sess-test-0001" {
		t.Fatalf("in-flight state = phase:%v session:%q, want connecting on the same session", m.phase, m.sessionID)
	}
	m = feedCmd(t, m, cmd)

	effort := "high"
	if len(conv.setModelCalls) != 1 || conv.setModelCalls[0].id != "sess-test-0001" ||
		!reflect.DeepEqual(conv.setModelCalls[0].change, client.ModelChange{ReasoningEffort: &effort}) {
		t.Fatalf("SetModel calls = %+v, want one effort-only change to high on sess-test-0001", conv.setModelCalls)
	}
	if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
		t.Fatalf("settled state = phase:%v session:%q, want idle on the same session", m.phase, m.sessionID)
	}
	assertNoSessionCreated(t, conv, 0)
	if m.resolvedSessionModel.ReasoningEffort != "high" {
		t.Fatalf("resolved effort = %q, want the snapshot's high", m.resolvedSessionModel.ReasoningEffort)
	}
	if !strings.Contains(stripANSIstr(m.View().Content), "kept turn") {
		t.Fatal("the transcript must survive an in-place switch")
	}
	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
	if m.createModelSelection != want || m.pickedThisSession != want {
		t.Fatalf("selection = %+v / %+v, want %+v", m.createModelSelection, m.pickedThisSession, want)
	}
}

// TestEffortInPlaceRefusalChangesNothing covers a server that refuses the
// switch: the session stays bound and idle, no fork is attempted as a fallback,
// and the selection is not recorded.
func TestEffortInPlaceRefusalChangesNothing(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelErr = errors.New("session is running")
	before := m.createModelSelection

	m, cmd := effortPicked(t, m)
	m = feedCmd(t, m, cmd)

	if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
		t.Fatalf("state after refusal = phase:%v session:%q, want idle on the same session", m.phase, m.sessionID)
	}
	if m.createModelSelection != before || m.pickedThisSession != (client.ModelSelection{}) {
		t.Fatalf("a refused switch recorded a selection: %+v / %+v", m.createModelSelection, m.pickedThisSession)
	}
	if !strings.Contains(stripANSIstr(m.View().Content), "session is running") {
		t.Fatalf("the refusal reason is not shown:\n%s", stripANSIstr(m.View().Content))
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.forkCount != 0 || len(conv.closedIDs) != 0 {
		t.Fatalf("a refusal forked (%d) or closed (%v)", conv.forkCount, conv.closedIDs)
	}
}

// TestEffortForksOnServerWithoutTheFeature proves acceptance criterion 6 for
// /effort: a server that does not advertise session_model_switch keeps today's
// fork, and SetModel is never called.
func TestEffortForksOnServerWithoutTheFeature(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)

	m, cmd := effortPicked(t, m)
	_ = feedCmd(t, m, cmd)

	if conv.forkCount != 1 || conv.forkedFrom != "sess-test-0001" || conv.forkedEffort != "high" {
		t.Fatalf("fork = count %d from %q effort %q, want one fork of sess-test-0001 at high", conv.forkCount, conv.forkedFrom, conv.forkedEffort)
	}
	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called against a server without the feature: %+v", conv.setModelCalls)
	}
}

// TestModelsPickOnSameProviderSwitchesInPlace proves acceptance criterion 7 for
// /models: a model of the session's own provider goes to SetModel with the
// provider and model only, and creates no session.
func TestModelsPickOnSameProviderSwitchesInPlace(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ContextWindow: 128000}
	m.conv.addUser("kept turn")

	sel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	mm, cmd, handled := m.chooseModel(sel, "GPT-5 mini")
	m = mm.(Model)
	if !handled || m.phase != phaseConnecting || m.pendingModelSwitchNote != "" {
		t.Fatalf("state = handled:%v phase:%v note:%q, want an in-flight in-place switch with no fork note", handled, m.phase, m.pendingModelSwitchNote)
	}
	m = feedCmd(t, m, cmd)

	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0], setModelCall{id: "sess-test-0001", change: client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}}) {
		t.Fatalf("SetModel calls = %+v, want one change to openai/gpt-5-mini", conv.setModelCalls)
	}
	assertNoSessionCreated(t, conv, 0)
	if m.phase != phaseIdle || m.sessionID != "sess-test-0001" || m.resolvedSessionModel.ModelID != "gpt-5-mini" {
		t.Fatalf("settled = phase:%v session:%q model:%q, want idle, same session, gpt-5-mini", m.phase, m.sessionID, m.resolvedSessionModel.ModelID)
	}
	if !strings.Contains(stripANSIstr(m.View().Content), "kept turn") {
		t.Fatal("the transcript must survive an in-place switch")
	}
	if store.lastSel != sel {
		t.Fatalf("persisted selection = %+v, want %+v", store.lastSel, sel)
	}
}

// TestModelsPickOnOtherProviderStillForks proves that a provider change keeps
// the fork even when the server advertises the in-place switch.
func TestModelsPickOnOtherProviderStillForks(t *testing.T) {
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.caps = inPlaceCaps()

	mm, cmd, _ := m.chooseModel(client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
	m = mm.(Model)
	m = feedModelSwitchBusiness(t, m, cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called for a provider change: %+v", conv.setModelCalls)
	}
	if m.sessionID != "sess-test-0002" || conv.carryoverCount != 1 {
		t.Fatalf("session = %q carryovers = %d, want the forked sess-test-0002 after one carryover", m.sessionID, conv.carryoverCount)
	}
}

// TestModelsPickForksOnServerWithoutTheFeature proves acceptance criterion 6
// for /models: even on the session's own provider, a server without the feature
// gets today's carryover fork.
func TestModelsPickForksOnServerWithoutTheFeature(t *testing.T) {
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv

	mm, cmd, _ := m.chooseModel(client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = mm.(Model)
	m = feedModelSwitchBusiness(t, m, cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called against a server without the feature: %+v", conv.setModelCalls)
	}
	if m.sessionID != "sess-test-0002" || conv.carryoverCount != 1 {
		t.Fatalf("session = %q carryovers = %d, want the forked sess-test-0002 after one carryover", m.sessionID, conv.carryoverCount)
	}
}
