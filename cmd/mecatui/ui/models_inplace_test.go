package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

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
	for range 4 {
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
	want := client.ModelSelection{ReasoningEffort: "high"}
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
	mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: sel.ProviderID, ModelID: sel.ModelID}, "GPT-5 mini")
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

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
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

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = mm.(Model)
	m = feedModelSwitchBusiness(t, m, cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called against a server without the feature: %+v", conv.setModelCalls)
	}
	if m.sessionID != "sess-test-0002" || conv.carryoverCount != 1 {
		t.Fatalf("session = %q carryovers = %d, want the forked sess-test-0002 after one carryover", m.sessionID, conv.carryoverCount)
	}
}

// TestInPlaceSwitchKeepsServerWideCapabilities covers the capability merge after a
// switch: the SetModel snapshot carries only the session's own media and execution
// bits, so taking it whole would drop every server-wide feature (the next in-place
// switch and /effort among them) until a refetch.
func TestInPlaceSwitchKeepsServerWideCapabilities(t *testing.T) {
	caps := inPlaceCaps()
	caps.ModelEffortLevels = true
	caps.SessionPermissionModes = true
	m := newModelsModel(t, sampleModels(), &fakeStore{}, caps, client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high"}
	conv.setModelCaps = client.Capabilities{Image: true, SessionMediaPresent: true, Execution: []string{"shell"}}

	m, cmd := effortPicked(t, m)
	m = feedCmd(t, m, cmd)

	if !m.caps.SessionModelSwitch || !m.caps.ModelEffortLevels || !m.caps.SessionPermissionModes || !m.caps.ModelSelection {
		t.Fatalf("server-wide capabilities after the switch = %+v, want the known ones kept", m.caps)
	}
	if !m.caps.Image || !m.caps.SessionMediaPresent || !reflect.DeepEqual(m.caps.Execution, []string{"shell"}) {
		t.Fatalf("session capabilities after the switch = %+v, want the snapshot's media and execution", m.caps)
	}
	// A second pick still goes in place: the feature bit survived.
	if !m.canSwitchInPlace(client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}) {
		t.Fatal("the next switch no longer goes in place")
	}
}

// TestInPlaceRefusalForAgentBoundSessionForks covers the one refusal that falls
// back to the fork: the server refuses SetModel on an agent-bound session, which the
// client cannot tell apart up front, and /models and /effort used to fork there.
func TestInPlaceRefusalForAgentBoundSessionForks(t *testing.T) {
	t.Run("effort", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		m, cmd := effortPicked(t, m)
		m = feedCmd(t, m, cmd)

		conv.mu.Lock()
		forks := conv.forkCount
		conv.mu.Unlock()
		if forks != 1 {
			t.Fatalf("forks = %d, want the fork fallback to run once", forks)
		}
		if strings.Contains(stripANSIstr(m.View().Content), "could not switch") {
			t.Fatalf("the refusal was shown as an error instead of falling back:\n%s", stripANSIstr(m.View().Content))
		}
	})
	t.Run("models", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
		m = feedCmd(t, mm.(Model), cmd)

		conv.mu.Lock()
		carryovers := conv.carryoverCount
		conv.mu.Unlock()
		if carryovers != 1 {
			t.Fatalf("carryover creates = %d, want the /models fork fallback to run once", carryovers)
		}
		if strings.Contains(stripANSIstr(m.View().Content), "could not switch") {
			t.Fatalf("the refusal was shown as an error instead of falling back:\n%s", stripANSIstr(m.View().Content))
		}
	})
	t.Run("another refusal still shows the reason", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model "nope" is not listed`)

		m, cmd := effortPicked(t, m)
		m = feedCmd(t, m, cmd)

		conv.mu.Lock()
		forks := conv.forkCount
		conv.mu.Unlock()
		if forks != 0 {
			t.Fatalf("forks = %d, want none for a refusal that is not the agent-bound one", forks)
		}
		if !strings.Contains(stripANSIstr(m.View().Content), "not listed") {
			t.Fatalf("the refusal reason is not shown:\n%s", stripANSIstr(m.View().Content))
		}
	})
}

// TestEffortAutoIsSentAsTheAutoToken pins what the server doc says: an in-place
// switch to Auto sends "auto", which overrides the operator's setting and uses the
// provider default. An empty string would fall back to the operator's setting.
func TestEffortAutoIsSentAsTheAutoToken(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	mm, cmd, handled := m.switchEffort(client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: effortAuto})
	if !handled {
		t.Fatal("switchEffort should handle the pick")
	}
	_ = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || conv.setModelCalls[0].change.ReasoningEffort == nil || *conv.setModelCalls[0].change.ReasoningEffort != "auto" {
		t.Fatalf("SetModel calls = %+v, want one change carrying the \"auto\" token", conv.setModelCalls)
	}
}

// TestStaleResolvedModelRefetchIsDroppedAfterAnInPlaceSwitch covers the race that the
// unchanged session id opens: a resolved-model refetch started before the switch
// replies after it, and must not put the old model back.
func TestStaleResolvedModelRefetchIsDroppedAfterAnInPlaceSwitch(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.getSessionSnapshots = []client.SessionSnapshot{{ResolvedModel: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ContextWindow: 100000}}}
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ContextWindow: 128000}

	// The refetch starts, and replies, before the switch is applied: it names the old model.
	stale := runCmd(m.refreshResolvedModel(m.sessionID))
	if reply, ok := stale.(client.ResolvedModelMsg); !ok || reply.Resolved.ModelID != "gpt-5" {
		t.Fatalf("precondition: the refetch replied %+v, want a ResolvedModelMsg for gpt-5", stale)
	}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)
	if m.resolvedSessionModel.ModelID != "gpt-5-mini" {
		t.Fatalf("precondition: the switch left model %q, want gpt-5-mini", m.resolvedSessionModel.ModelID)
	}

	mm2, _ := m.Update(stale)
	m = mm2.(Model)
	if m.resolvedSessionModel.ModelID != "gpt-5-mini" {
		t.Fatalf("a refetch that started before the switch put the model back to %q, want it dropped", m.resolvedSessionModel.ModelID)
	}
	// A refetch started after the switch is applied.
	fresh := runCmd(m.refreshResolvedModel(m.sessionID))
	if reply, ok := fresh.(client.ResolvedModelMsg); !ok || reply.Epoch != m.resolvedEpoch {
		t.Fatalf("a refetch started after the switch carries epoch %v, want the current %d", fresh, m.resolvedEpoch)
	}
}

// TestModelsPickKeepsTheSessionsEffortInTheSavedSelection covers the effort that a
// /models pick does not send: the session keeps it, and so must the selection that
// seeds the next session and the saved workspace pick.
func TestModelsPickKeepsTheSessionsEffortInTheSavedSelection(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high"}
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high", RequestedReasoningEffort: "high", ContextWindow: 128000}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)

	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
	if store.lastSel != want || m.createModelSelection != want || m.pickedThisSession != want {
		t.Fatalf("saved %+v, next-session %+v, picked %+v; want all %+v", store.lastSel, m.createModelSelection, m.pickedThisSession, want)
	}
	if line := m.modelProvenanceLine(); !strings.Contains(line, "picked this session") {
		t.Fatalf("provenance line = %q, want the pick to still read as picked this session", line)
	}
}
