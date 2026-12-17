package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

func resetCaps() client.Capabilities {
	caps := inPlaceCaps()
	caps.SessionModelReset = true
	return caps
}

// TestModelsResetToServerDefaultInPlace proves picking "Server default" in
// /models resets the active session in place via SetModel{ResetModel: true},
// saves the zero selection (an explicit empty workspace entry), pins the
// workspace default provenance to the server default, and does NOT persist the server's inherited models.default alias
// effort as a workspace override.
func TestModelsResetToServerDefaultInPlace(t *testing.T) {
	store := &fakeStore{}
	picked := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), picked)
	m.modelCatalog.workspaceDefault = picked
	m.modelCatalog.workspaceDefaultSet = true
	conv := m.deps.Session.(*fakeConv)
	// Server's models.default alias resolves to openai/gpt-5 with alias effort "high".
	conv.setModelResolved = client.ResolvedModel{
		ProviderID:               "openai",
		ModelID:                  "gpt-5",
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "high",
		ContextWindow:            200000,
	}

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	// Cursor starts at row 0 ("Server default").
	if !modelsSurface(t, m).isDefaultChosen() {
		t.Fatal("initial cursor should be on Server default")
	}
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled {
		t.Fatal("enter on Server default should be handled")
	}
	m = feedCmd(t, mm.(Model), cmd)

	empty := ""
	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, client.ModelChange{ResetModel: true, ReasoningEffort: &empty}) {
		t.Fatalf("SetModel calls = %+v, want one ResetModel+clear-effort change", conv.setModelCalls)
	}
	assertNoSessionCreated(t, conv, 0)
	// Crucial #3208 invariant: even though the server echoed RequestedReasoningEffort="high"
	// from models.default's alias effort, the saved selection stays completely zero so
	// SelectionStore deletes the workspace entry instead of pinning effort="high".
	if !m.createModelSelection.IsZero() || !m.modelCatalog.active.IsZero() {
		t.Fatalf("selection after reset = %+v / %+v, want zero", m.createModelSelection, m.modelCatalog.active)
	}
	if store.saves != 1 || !store.lastSel.IsZero() {
		t.Fatalf("store saves=%d lastSel=%+v, want 1 zero save (clear workspace)", store.saves, store.lastSel)
	}
	if !m.modelCatalog.workspaceDefaultSet || !m.modelCatalog.workspaceDefault.IsZero() {
		t.Fatalf("workspace default = (%+v, set=%v) after reset, want an explicit empty entry (pinned to server default)",
			m.modelCatalog.workspaceDefault, m.modelCatalog.workspaceDefaultSet)
	}
	if m.resolvedSessionModel.ModelID != "gpt-5" || m.resolvedSessionModel.ReasoningEffort != "high" {
		t.Fatalf("resolvedSessionModel = %+v, want openai/gpt-5 at high", m.resolvedSessionModel)
	}
	if prov := m.modelProvenanceLine(); !strings.Contains(prov, "server default") {
		t.Fatalf("provenance = %q, want server default", prov)
	}
}

// TestModelsResetToServerDefaultCrossProviderFallsBackToFork proves that when
// SetModel refuses a reset because the session is on a different provider than
// the server default, mecatui transparently falls back to ForkSession
// (CreateSessionWithCarryover with empty provider/model -> reset_model: true).
func TestModelsResetToServerDefaultCrossProviderFallsBackToFork(t *testing.T) {
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.caps = resetCaps()
	m.createModelSelection = client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-opus"}
	m.modelCatalog.active = m.createModelSelection
	st, err := grpcstatus.New(codes.InvalidArgument,
		`resetting to server default would change provider from "anthropic" to "openai"; a provider change needs ForkSession`).
		WithDetails(&errdetails.ErrorInfo{Domain: "mecatl.stacklok.com", Reason: "model_reset_requires_fork"})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}
	conv.setModelErr = st.Err()

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = mm.(Model)
	// First command is switchInPlace (SetModel), whose provider-change refusal triggers
	// the fork fallback returning the carryover batch.
	batch := runCmd(cmd).(tea.BatchMsg)
	mm, fallbackCmd := m.Update(runCmd(batch[0]))
	m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

	if len(conv.setModelCalls) != 1 || !conv.setModelCalls[0].change.ResetModel {
		t.Fatalf("SetModel calls = %+v, want one ResetModel attempt before fork fallback", conv.setModelCalls)
	}
	if conv.resetModelCarryover != 1 || conv.carryoverCalls() != 1 || m.sessionID != "sess-test-0002" {
		t.Fatalf("resetModelCarryover=%d carryovers=%d session=%q, want 1/1/sess-test-0002", conv.resetModelCarryover, conv.carryoverCalls(), m.sessionID)
	}
	if !conv.createdSel.IsZero() || !m.createModelSelection.IsZero() {
		t.Fatalf("carryover sel=%+v createModelSelection=%+v, want zero", conv.createdSel, m.createModelSelection)
	}
	if strings.Contains(stripANSIstr(m.statusMsg), "could not switch") {
		t.Fatalf("provider-change refusal should fall back, not error: %q", stripANSIstr(m.statusMsg))
	}
}

// TestModelsResetToServerDefaultOlderServerRestarts proves that on an older
// server without session_model_reset, resetting to Server default restarts onto
// a fresh session with the zero selector instead of sending an unsupported
// SetModel(model_id: "") or ForkSession(reset_model: true).
func TestModelsResetToServerDefaultOlderServerRestarts(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"})
	conv := m.deps.Session.(*fakeConv)

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = feedModelSwitchBusiness(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called without session_model_reset: %+v", conv.setModelCalls)
	}
	if conv.carryoverCalls() != 0 || conv.createCount != 1 {
		t.Fatalf("carryovers=%d creates=%d, want 0/1 plain create on older server", conv.carryoverCalls(), conv.createCount)
	}
	if !conv.createdSel.IsZero() || !store.lastSel.IsZero() {
		t.Fatalf("createdSel=%+v saved=%+v, want zero", conv.createdSel, store.lastSel)
	}
}

// TestModelsClearGlobalDefaultViaCtrlG proves both ways to clear a persisted
// global default in /models: pressing ctrl+g on "Server default" and pressing
// ctrl+g again on the already-starred model row.
func TestModelsClearGlobalDefaultViaCtrlG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		downs int
	}{
		{"ctrl+g on Server default row", 0},
		{"ctrl+g toggles already-starred model row", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			gd := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
			m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
			m.modelCatalog.globalDefault = gd
			m.deps.GlobalDefault = gd

			mm, cmd := m.runModels()
			m = feedCmd(t, mm.(Model), cmd)
			for range tc.downs {
				m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
			}
			mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
			m = feedCmd(t, mm.(Model), cmd)

			if !m.modelCatalog.globalDefault.IsZero() || !m.deps.GlobalDefault.IsZero() {
				t.Fatalf("globalDefault not cleared: catalog=%+v deps=%+v", m.modelCatalog.globalDefault, m.deps.GlobalDefault)
			}
			if store.globalSaves != 1 || !store.lastGlobalSel.IsZero() {
				t.Fatalf("store globalSaves=%d lastGlobalSel=%+v, want 1 zero save", store.globalSaves, store.lastGlobalSel)
			}
			if !strings.Contains(stripANSIstr(m.statusMsg), "global default cleared") {
				t.Fatalf("status = %q, want 'global default cleared'", stripANSIstr(m.statusMsg))
			}
			if strings.Contains(stripANSIstr(m.View().Content), "★ openrouter") {
				t.Fatalf("★ marker remained on model row after clearing global default:\n%s", stripANSIstr(m.View().Content))
			}
		})
	}
}

// TestEffortDefaultVsAutoDistinctlyClearsOrPins proves the core #3208 /effort
// distinction:
//   - "auto" sends "auto" (pinning provider default), marks ● on auto on reopen,
//     and keeps model unpinned when no /models override exists.
//   - "default" sends "" (unset), clears the persisted override even when the
//     server's SetModel response echoes an inherited alias/slot effort ("high"),
//     and restores ● on the server's effective tier without saving "high".
func TestEffortDefaultVsAutoDistinctlyClearsOrPins(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)

	// (1) Pick "auto" (index 1): pins "auto" without pinning provider/model.
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", OverrideReasoningEffort: "auto"}
	mm, _ := m.runEffort()
	m = pressEffortKey(t, mm.(Model), tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.modal.(*effortState).list.CursorID(); got != effortAuto {
		t.Fatalf("cursor = %q, want %q", got, effortAuto)
	}
	mm, cmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 1 || conv.setModelCalls[0].change.ReasoningEffort == nil || *conv.setModelCalls[0].change.ReasoningEffort != "auto" {
		t.Fatalf("SetModel(auto) calls = %+v, want pointer to \"auto\"", conv.setModelCalls)
	}
	wantAuto := client.ModelSelection{ReasoningEffort: "auto"}
	if m.createModelSelection != wantAuto || store.lastSel != wantAuto {
		t.Fatalf("auto selection = %+v / saved %+v, want %+v (no model pinned)", m.createModelSelection, store.lastSel, wantAuto)
	}

	// Reopening /effort shows ● on "auto" (NOT on "default").
	mm, _ = m.runEffort()
	m = mm.(Model)
	if got := m.modal.(*effortState).list.CursorID(); got != effortAuto {
		t.Fatalf("reopened cursor after auto = %q, want %q", got, effortAuto)
	}

	// (2) Move up to "default" (index 0) and press Enter: sends "", server returns
	// inherited alias/slot effort "high", yet saved selection stays zero (clears workspace).
	conv.setModelResolved = client.ResolvedModel{
		ProviderID:               "openai",
		ModelID:                  "gpt-5",
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "high",
	}
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.modal.(*effortState).list.CursorID(); got != effortDefault {
		t.Fatalf("cursor = %q, want %q", got, effortDefault)
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 2 || conv.setModelCalls[1].change.ReasoningEffort == nil || *conv.setModelCalls[1].change.ReasoningEffort != "" {
		t.Fatalf("SetModel(default) calls = %+v, want second call with pointer to \"\"", conv.setModelCalls)
	}
	if !m.createModelSelection.IsZero() || !store.lastSel.IsZero() {
		t.Fatalf("selection after default = %+v / saved %+v, want zero (alias effort must not be persisted)", m.createModelSelection, store.lastSel)
	}
	if m.resolvedSessionModel.ReasoningEffort != "high" {
		t.Fatalf("resolved effort = %q, want inherited alias high", m.resolvedSessionModel.ReasoningEffort)
	}
}

// TestEffortPreservesExplicitModelPickWhenClearingEffort proves that when the
// user previously picked an explicit model via /models, clearing effort back to
// "default" preserves their explicit model selection while clearing effort.
func TestEffortPreservesExplicitModelPickWhenClearingEffort(t *testing.T) {
	store := &fakeStore{}
	picked := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "low"}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), picked)
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini"}

	mm, cmd, _ := m.switchEffort(m.effortSelection(""))
	m = feedCmd(t, mm.(Model), cmd)

	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	if m.createModelSelection != want || store.lastSel != want {
		t.Fatalf("selection = %+v / saved %+v, want %+v (explicit model kept, effort cleared)", m.createModelSelection, store.lastSel, want)
	}
}

// TestEffortDefaultOnOlderServerClearsPersistedHonestly proves that on an older
// server with neither session_model_switch nor session_model_reset, picking
// "default" clears the saved override without calling ForkSession (which would
// silently inherit the old effort on that server).
func TestEffortDefaultOnOlderServerClearsPersistedHonestly(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{ReasoningEffort: "auto"})
	conv := m.deps.Session.(*fakeConv)

	mm, cmd, _ := m.switchEffort(m.effortSelection(""))
	m = feedCmd(t, mm.(Model), cmd)

	if conv.forkCount != 0 || len(conv.setModelCalls) != 0 {
		t.Fatalf("older server should neither fork (%d) nor SetModel (%d)", conv.forkCount, len(conv.setModelCalls))
	}
	if !m.createModelSelection.IsZero() || !store.lastSel.IsZero() {
		t.Fatalf("selection=%+v saved=%+v, want zero", m.createModelSelection, store.lastSel)
	}
	if !strings.Contains(stripANSIstr(m.statusMsg), "saved effort override cleared") {
		t.Fatalf("status = %q, want honest notice about clearing saved override", stripANSIstr(m.statusMsg))
	}
}

// TestEffortDefaultAgentBoundRefusalOnOlderServerClearsWithoutFork proves the
// /effort default fallback on a server that has session_model_switch but not
// session_model_reset: when SetModel refuses an agent-bound session, the fallback
// must not fork (an older ForkSession treats an empty effort as inherit and would
// keep the old effort), and instead clears the saved override with the honest
// notice.
func TestEffortDefaultAgentBoundRefusalOnOlderServerClearsWithoutFork(t *testing.T) {
	store := &fakeStore{}
	caps := inPlaceCaps()
	caps.SessionModelReset = false
	m := newModelsModel(t, sampleModels(), store, caps, client.ModelSelection{ReasoningEffort: "high"})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

	mm, cmd, _ := m.switchEffort(m.effortSelection(""))
	m = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 1 {
		t.Fatalf("SetModel calls = %d, want the one in-place attempt before the fallback", len(conv.setModelCalls))
	}
	assertNoSessionCreated(t, conv, 0)
	if !m.createModelSelection.IsZero() || !store.lastSel.IsZero() {
		t.Fatalf("selection=%+v saved=%+v, want zero", m.createModelSelection, store.lastSel)
	}
	status := stripANSIstr(m.statusMsg)
	if !strings.Contains(status, "saved effort override cleared") {
		t.Fatalf("status = %q, want the cleared-override notice", status)
	}
	if strings.Contains(status, "could not switch") {
		t.Fatalf("status = %q, the agent-bound refusal should fall back, not error", status)
	}
}

// TestEffortSelectionOmitsAgentDefinitionModel proves an effort pick on an
// agent-bound session, whose server-reported override_* fields are empty because
// the agent definition owns its model, names no provider or model. The /effort
// fallback therefore cannot persist the agent's model into models.yaml.
func TestEffortSelectionOmitsAgentDefinitionModel(t *testing.T) {
	caps := inPlaceCaps()
	caps.SessionModelReset = true
	m := newModelsModel(t, sampleModels(), &fakeStore{}, caps, client.ModelSelection{})
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "def-model", ReasoningEffort: "high", RequestedReasoningEffort: "auto"}

	got := m.effortSelection("high")
	want := client.ModelSelection{ReasoningEffort: "high"}
	if got != want {
		t.Fatalf("effortSelection = %+v, want %+v (no agent definition model)", got, want)
	}
}

// TestEffortSelectionFollowsSessionProviderOnMismatch proves an effort-only pick
// names the model the session runs when the launch-time pick is on another
// provider (a resumed session), so it can still switch in place, and keeps the
// pick when the providers agree.
func TestEffortSelectionFollowsSessionProviderOnMismatch(t *testing.T) {
	picked := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
	m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), picked)

	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "anthropic", ModelID: "claude-sonnet"}
	got := m.effortSelection("high")
	want := client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-sonnet", ReasoningEffort: "high"}
	if got != want {
		t.Fatalf("selection on a resumed session = %+v, want %+v", got, want)
	}
	if !m.canSwitchInPlace(got) {
		t.Fatalf("selection %+v should switch in place on the session's provider", got)
	}

	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini"}
	got = m.effortSelection("high")
	want = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
	if got != want {
		t.Fatalf("selection on the same provider = %+v, want the pick kept: %+v", got, want)
	}
}

// TestResumedSessionModelSwitchPrefersSnapshotEffortOverStaleWorkspace proves
// that after resuming a session running at "high" while the workspace has "low"
// saved, an in-place /models switch saves "high" (from the server snapshot)
// rather than overwriting it with the stale workspace effort "low".
func TestResumedSessionModelSwitchPrefersSnapshotEffortOverStaleWorkspace(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
	}
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high", RequestedReasoningEffort: "high", ContextWindow: 128000,
		OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini", OverrideReasoningEffort: "high",
	}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)

	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
	if m.createModelSelection != want || store.lastSel != want {
		t.Fatalf("selection = %+v / saved %+v, want %+v (server snapshot effort beats stale workspace effort)", m.createModelSelection, store.lastSel, want)
	}
	if m.sessionSelectionAdopted {
		t.Fatal("sessionSelectionAdopted should clear after an explicit model switch")
	}
}

// TestResumedSessionResetClearsBothModelAndEffort proves that resetting a
// resumed session via "Server default" sends both ResetModel and empty effort
// so server state and persisted state stay aligned instead of drifting on stale
// workspace effort.
func TestResumedSessionResetClearsBothModelAndEffort(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"})
	m.sessionSelectionAdopted = true
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
	}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 1 {
		t.Fatalf("SetModel calls = %+v, want 1", conv.setModelCalls)
	}
	ch := conv.setModelCalls[0].change
	if !ch.ResetModel || ch.ReasoningEffort == nil || *ch.ReasoningEffort != "" {
		t.Fatalf("SetModel change on resumed reset = %+v, want ResetModel=true and ReasoningEffort=\"\"", ch)
	}
	if !m.createModelSelection.IsZero() || !store.lastSel.IsZero() {
		t.Fatalf("selection=%+v saved=%+v, want zero", m.createModelSelection, store.lastSel)
	}
}

// TestResumedSessionEffortMarkerIgnoresStaleWorkspaceAuto proves that on a
// resumed session with unset effort, /effort does not falsely mark "auto" just
// because the workspace's saved createModelSelection had "auto".
func TestResumedSessionEffortMarkerIgnoresStaleWorkspaceAuto(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{ReasoningEffort: effortAuto})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"}

	mm, _ := m.runEffort()
	m = mm.(Model)
	if got := m.modal.(*effortState).list.CursorID(); got != effortDefault {
		t.Fatalf("resumed session /effort cursor = %q, want %q (not stale workspace auto)", got, effortDefault)
	}
}

// TestEffortShowsInheritedServerAliasHint proves /effort visually distinguishes
// a concrete tier inherited from server/alias config from a pinned override.
func TestEffortShowsInheritedServerAliasHint(t *testing.T) {
	// Inherited: no client effort override, server resolved "medium".
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "medium"}
	mm, _ := m.runEffort()
	if out := stripANSIstr(mm.(Model).View().Content); !strings.Contains(out, "medium  (server/alias)") {
		t.Fatalf("inherited tier should show (server/alias) hint:\n%s", out)
	}

	// Pinned: client explicitly selected "medium".
	m2 := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{ReasoningEffort: "medium"})
	m2.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "medium", OverrideReasoningEffort: "medium"}
	mm2, _ := m2.runEffort()
	if out := stripANSIstr(mm2.(Model).View().Content); strings.Contains(out, "medium  (server/alias)") {
		t.Fatalf("pinned tier must not show (server/alias) hint:\n%s", out)
	}
}

// TestModelsShowsServerDefaultRowWhenCatalogEmptyButOverrideExists proves that
// when providers list zero models, a user with a persisted workspace or global
// override still gets the Server default row so they can clear it.
func TestModelsShowsServerDefaultRowWhenCatalogEmptyButOverrideExists(t *testing.T) {
	empty := &fakeModels{models: nil}
	m := newModelsModel(t, empty, &fakeStore{}, resetCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	// Also test with a global default when active was reconciled away.
	m.modelCatalog.globalDefault = client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
	m.closeModal()
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	s := modelsSurface(t, m)
	if !s.includeDefault || !s.isDefaultChosen() {
		t.Fatalf("Server default row should be available to clear stale global default on empty catalog: includeDefault=%v", s.includeDefault)
	}
}

// TestModelsResetOnServerDefaultSessionKeepsConversationOnOlderServer proves a
// bare Enter on the Server default row does not discard the conversation when
// the session already runs the server default and the server cannot reset in
// place: only the cleared pick is persisted.
func TestModelsResetOnServerDefaultSessionKeepsConversationOnOlderServer(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	id := m.sessionID

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = mm.(Model)
	if msg, ok := runCmd(cmd).(selectionSavedMsg); !ok || msg.err != nil {
		t.Fatalf("command result = %T, want a clean selectionSavedMsg", msg)
	}

	if m.sessionID != id || conv.createCount != 0 || len(conv.closedIDs) != 0 {
		t.Fatalf("sessionID=%q creates=%d closes=%v, want the session kept (%q)", m.sessionID, conv.createCount, conv.closedIDs, id)
	}
	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called without session_model_reset: %+v", conv.setModelCalls)
	}
	if store.saves != 1 || !store.lastSel.IsZero() {
		t.Fatalf("saves=%d lastSel=%+v, want one zero save", store.saves, store.lastSel)
	}
}

// TestModelsEmptyCatalogKeepsCauseWithServerDefaultRow proves the empty-catalog
// cause stays visible when a saved pick makes the Server default row appear.
func TestModelsEmptyCatalogKeepsCauseWithServerDefaultRow(t *testing.T) {
	m := newModelsModel(t, &fakeModels{models: nil}, &fakeStore{}, modelsCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	out := stripANSIstr(m.View().Content)
	if !strings.Contains(out, "No selectable models advertised.") {
		t.Errorf("empty-catalog cause missing while the Server default row is offered:\n%s", out)
	}
	if !strings.Contains(out, "Server default") {
		t.Errorf("Server default row missing on an empty catalog with a saved pick:\n%s", out)
	}
}

// TestModelsResetRestartsWhenReconcileClearedLivePickOnOlderServer proves the
// "already on server default" shortcut is not taken when a catalog reconcile
// cleared the saved pick while the live session still runs it.
func TestModelsResetRestartsWhenReconcileClearedLivePickOnOlderServer(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, &fakeModels{models: nil}, store, modelsCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"})
	id := m.sessionID

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	if !m.createModelSelection.IsZero() {
		t.Fatalf("createModelSelection = %+v, want it cleared by the catalog reconcile", m.createModelSelection)
	}

	// A /clear successor inherits the source session's model, so rebinding to a
	// new session id must not re-enable the shortcut.
	m.sessionID = id + "-successor"

	mm, _, _ = m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = mm.(Model)
	if m.phase != phaseConnecting {
		t.Fatalf("phase = %v (status %q), want a restart onto a fresh session, not the already-on-default shortcut (session %q)", m.phase, m.statusMsg, id)
	}
}

// TestModelsResetRestartsAfterEffortChangeOnResumedSessionOnOlderServer proves an
// /effort change on a resumed session does not make a later Server default pick
// report "already on server default": the resumed session still runs its own
// model, which the empty effort-only pick does not name.
func TestModelsResetRestartsAfterEffortChangeOnResumedSessionOnOlderServer(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "anthropic", ModelID: "claude-opus"}

	mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if m.sessionSelectionAdopted {
		t.Fatal("sessionSelectionAdopted should clear after the effort change")
	}

	mm, _, _ = m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = mm.(Model)
	if m.phase != phaseConnecting {
		t.Fatalf("phase = %v (status %q), want a restart, not the already-on-default shortcut", m.phase, m.statusMsg)
	}
}

// TestReconcileKeepsEffortOnlyPick proves a catalog listing does not clear a saved
// effort-only pick (no provider or model): it names nothing the catalog can lack.
func TestReconcileKeepsEffortOnlyPick(t *testing.T) {
	fm := &fakeModels{models: []client.ModelInfo{
		{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", ContextLimit: 200000},
	}}
	pick := client.ModelSelection{ReasoningEffort: "high"}
	m := newModelsModel(t, fm, &fakeStore{}, modelsCaps(), pick)
	mm, _, _ := m.updateModelsMsg(client.ModelsMsg{Models: fm.models})
	m = mm.(Model)
	if m.createModelSelection != pick {
		t.Fatalf("createModelSelection = %+v, want the effort-only pick kept", m.createModelSelection)
	}
	if st := stripANSIstr(m.statusMsg); strings.Contains(st, "no longer available") {
		t.Fatalf("status = %q, want no unavailable-model warning for an effort-only pick", st)
	}
}

// TestPlanModeModelSwitchDoesNotLeakSlotEffortIntoWorkspace proves that an
// ordinary /models pick while plan mode (or CLI --reasoning-effort) supplies an
// effective/requested effort (e.g. models.slots.plan at xhigh) does NOT persist
// that inherited effort into models.yaml when the server reports
// OverrideReasoningEffort == "" under session_model_reset.
func TestPlanModeModelSwitchDoesNotLeakSlotEffortIntoWorkspace(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID:               "openai",
		ModelID:                  "gpt-5-mini",
		ReasoningEffort:          "xhigh",
		RequestedReasoningEffort: "xhigh",
		ContextWindow:            128000,
		OverrideProviderID:       "openai",
		OverrideModelID:          "gpt-5-mini",
		OverrideReasoningEffort:  "", // inherited from models.slots.plan, not a session override
	}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)

	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	if m.createModelSelection != want || store.lastSel != want {
		t.Fatalf("selection = %+v / saved %+v, want %+v (plan-slot xhigh must not leak into saved effort)", m.createModelSelection, store.lastSel, want)
	}
}

// TestResumedAutoSessionMarksAutoInEffortPicker proves that a resumed session
// explicitly pinned to "auto" marks ● on "auto" (not "default") in /effort when
// the server reports OverrideReasoningEffort == "auto".
func TestResumedAutoSessionMarksAutoInEffortPicker(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:              "openai",
		ModelID:                 "gpt-5",
		ReasoningEffort:         "",
		OverrideReasoningEffort: effortAuto,
	}

	mm, _ := m.runEffort()
	m = mm.(Model)
	if got := m.modal.(*effortState).list.CursorID(); got != effortAuto {
		t.Fatalf("resumed auto session /effort cursor = %q, want %q", got, effortAuto)
	}
}

// TestResumedSessionEffortShowsInheritedAliasHintFromOverride proves that on a
// resumed session under session_model_reset, /effort labels inherited concrete
// effort with "(server/alias)" when OverrideReasoningEffort is empty, and omits
// the label when OverrideReasoningEffort is explicitly set.
func TestResumedSessionEffortShowsInheritedAliasHintFromOverride(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{ReasoningEffort: "low"})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:              "openai",
		ModelID:                 "gpt-5",
		ReasoningEffort:         "medium",
		OverrideReasoningEffort: "",
	}
	mm, _ := m.runEffort()
	if out := stripANSIstr(mm.(Model).View().Content); !strings.Contains(out, "medium  (server/alias)") {
		t.Fatalf("resumed inherited effort should show (server/alias) hint:\n%s", out)
	}

	m2 := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
	m2.sessionSelectionAdopted = true
	m2.resolvedSessionModel = client.ResolvedModel{
		ProviderID:              "openai",
		ModelID:                 "gpt-5",
		ReasoningEffort:         "medium",
		OverrideReasoningEffort: "medium",
	}
	mm2, _ := m2.runEffort()
	if out := stripANSIstr(mm2.(Model).View().Content); strings.Contains(out, "medium  (server/alias)") {
		t.Fatalf("resumed pinned effort must not show (server/alias) hint:\n%s", out)
	}
}

// TestResumedSessionModelsPickerMarksServerReportedOverride proves /models marks
// the resumed session's authoritative model override from the server snapshot
// rather than the workspace's launch-time pick.
func TestResumedSessionModelsPickerMarksServerReportedOverride(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:         "openai",
		ModelID:            "gpt-5",
		OverrideProviderID: "",
		OverrideModelID:    "",
	}
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	if !modelsSurface(t, m).catalog.active.IsZero() {
		t.Fatalf("picker active = %+v, want zero (resumed session runs server default)", modelsSurface(t, m).catalog.active)
	}

	m.closeModal()
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:         "anthropic",
		ModelID:            "claude-opus",
		OverrideProviderID: "anthropic",
		OverrideModelID:    "claude-opus",
	}
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	want := client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-opus"}
	if got := modelsSurface(t, m).catalog.active; got != want {
		t.Fatalf("picker active = %+v, want %+v", got, want)
	}
}

// TestCarryoverModelSwitchPreservesExplicitEffort proves that a non-in-place
// /models switch (cross-provider fork or server without session_model_switch)
// commits once on modelSwitchReadyMsg:
//   - sends an empty effort on ForkSession so the server inherits cleanly;
//   - preserves explicit effort (including "auto") in client state and models.yaml
//     with exactly one SelectionStore.Save;
//   - never leaks inherited plan-slot effort (OverrideReasoningEffort == "");
//   - reconciles from the target snapshot on both hydrated and unhydrated resumed
//     sessions as well as legacy servers without session_model_reset.
func TestCarryoverModelSwitchPreservesExplicitEffort(t *testing.T) {
	for _, tc := range []struct {
		name     string
		caps     client.Capabilities
		adopted  bool
		initial  client.ModelSelection
		resolved client.ResolvedModel
		target   client.ResolvedModel
		wantEff  string
	}{
		{
			name:    "cross-provider switch under session_model_reset preserves high",
			caps:    resetCaps(),
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
			},
			wantEff: "high",
		},
		{
			name:    "cross-provider switch under session_model_reset preserves auto",
			caps:    resetCaps(),
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: effortAuto},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5", OverrideReasoningEffort: effortAuto,
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude", OverrideReasoningEffort: effortAuto,
			},
			wantEff: effortAuto,
		},
		{
			name: "plan-slot effort does not leak on cross-provider switch",
			caps: resetCaps(),
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "xhigh", RequestedReasoningEffort: "xhigh", OverrideReasoningEffort: "",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "xhigh", RequestedReasoningEffort: "xhigh", OverrideReasoningEffort: "",
			},
			wantEff: "",
		},
		{
			name:     "resumed session reconciles effort from target snapshot when source was unloaded",
			caps:     resetCaps(),
			adopted:  true,
			initial:  client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			resolved: client.ResolvedModel{},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
			},
			wantEff: "high",
		},
		{
			name:     "unloaded resumed session with empty target override still saves once",
			caps:     resetCaps(),
			adopted:  true,
			initial:  client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			resolved: client.ResolvedModel{},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				OverrideReasoningEffort: "",
			},
			wantEff: "",
		},
		{
			name:    "hydrated source whose target reports a different override writes once without race",
			caps:    resetCaps(),
			adopted: true,
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "low", RequestedReasoningEffort: "low", OverrideReasoningEffort: "low",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
			},
			wantEff: "high",
		},
		{
			name:    "older server without session_model_switch preserves high",
			caps:    modelsCaps(),
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "high", RequestedReasoningEffort: "high",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "high", RequestedReasoningEffort: "high",
			},
			wantEff: "high",
		},
		{
			name:    "older server without session_model_switch reconciles target RequestedReasoningEffort when source was empty",
			caps:    modelsCaps(),
			adopted: true,
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
				ReasoningEffort: "high", RequestedReasoningEffort: "high",
			},
			wantEff: "high",
		},
		{
			name:    "older server without session_model_switch preserves local auto",
			caps:    modelsCaps(),
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: effortAuto},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
			},
			wantEff: effortAuto,
		},
		{
			name:    "older server echoing no effort fields preserves non-adopted local effort",
			caps:    modelsCaps(),
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"},
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
			},
			target: client.ResolvedModel{
				ProviderID: "openrouter", ModelID: "anthropic/claude",
			},
			wantEff: "high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
			m, conv := newModelSwitchHandoff(t, loader)
			loader.conv = conv
			m.deps.SelectionStore = store
			m.caps = tc.caps
			m.sessionSelectionAdopted = tc.adopted
			m.createModelSelection = tc.initial
			m.modelCatalog.active = tc.initial
			m.resolvedSessionModel = tc.resolved
			conv.echoSelAsResolved = false
			conv.resolvedModel = tc.target
			conv.caps = tc.caps

			pick := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
			mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: pick.ProviderID, ModelID: pick.ModelID}, "Claude")
			if !handled {
				t.Fatal("chooseModelChange was not handled")
			}
			// Commit-on-ready: pre-RPC state and store are untouched until modelSwitchReadyMsg.
			if store.saves != 0 {
				t.Fatalf("pre-commit saves = %d, want 0", store.saves)
			}
			m = feedModelSwitchBusiness(t, mm.(Model), cmd)

			if conv.carryoverCalls() != 1 {
				t.Fatalf("carryoverCalls = %d, want 1", conv.carryoverCalls())
			}
			if conv.createdSel != pick {
				t.Fatalf("ForkSession sel = %+v, want %+v (empty effort lets server inherit)", conv.createdSel, pick)
			}
			want := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: tc.wantEff}
			if store.saves != 1 || store.lastSel != want || m.createModelSelection != want || m.pickedThisSession != want || m.modelCatalog.active != want {
				t.Fatalf("saves=%d saved=%+v create=%+v picked=%+v active=%+v, want 1 / all %+v",
					store.saves, store.lastSel, m.createModelSelection, m.pickedThisSession, m.modelCatalog.active, want)
			}
			if m.sessionSelectionAdopted {
				t.Fatal("sessionSelectionAdopted should clear once carryover commits")
			}
		})
	}
}

// TestCarryoverModelSwitchFailurePreservesSourceState proves that a failed
// carryover leaves the live source session's selection, adoption flag, and
// workspace persistence completely untouched, so a subsequent retry succeeds
// cleanly with a single write.
func TestCarryoverModelSwitchFailurePreservesSourceState(t *testing.T) {
	store := &fakeStore{}
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.deps.SelectionStore = store
	m.caps = resetCaps()
	initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
	m.sessionSelectionAdopted = true
	m.createModelSelection = initial
	m.modelCatalog.active = initial
	m.resolvedSessionModel = client.ResolvedModel{}
	conv.echoSelAsResolved = false
	conv.caps = resetCaps()
	conv.createErr = errors.New("temporary fork error")

	pick := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: pick.ProviderID, ModelID: pick.ModelID}, "Claude")
	m = feedModelSwitchBusiness(t, mm.(Model), cmd)

	if !m.sessionSelectionAdopted || m.createModelSelection != initial || m.modelCatalog.active != initial || store.saves != 0 {
		t.Fatalf("failed carryover mutated source state: adopted=%v create=%+v active=%+v saves=%d, want true / %+v / %+v / 0",
			m.sessionSelectionAdopted, m.createModelSelection, m.modelCatalog.active, store.saves, initial, initial)
	}

	// Retrying after the transient failure succeeds and commits the target's effort once.
	conv.createErr = nil
	loader.transcript.SessionID = "sess-test-0003"
	conv.resolvedModel = client.ResolvedModel{
		ProviderID: "openrouter", ModelID: "anthropic/claude",
		ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
	}
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: pick.ProviderID, ModelID: pick.ModelID}, "Claude")
	m = feedModelSwitchBusiness(t, mm.(Model), cmd)

	want := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
	if m.sessionSelectionAdopted || store.saves != 1 || store.lastSel != want || m.createModelSelection != want {
		t.Fatalf("retry result: adopted=%v saves=%d saved=%+v create=%+v, want false / 1 / %+v",
			m.sessionSelectionAdopted, store.saves, store.lastSel, m.createModelSelection, want)
	}
}

// TestModelsResetCarryoverClearsAdoptedEffort proves that a cross-provider
// "Server default" reset (reset.model == true, reset.effort == true) on a
// resumed session carrying a non-empty OverrideReasoningEffort clears the saved
// selection to zero instead of preserving the source effort.
func TestModelsResetCarryoverClearsAdoptedEffort(t *testing.T) {
	store := &fakeStore{}
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.deps.SelectionStore = store
	m.caps = resetCaps()
	m.sessionSelectionAdopted = true
	m.createModelSelection = client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-opus", ReasoningEffort: "low"}
	m.modelCatalog.active = m.createModelSelection
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "anthropic", ModelID: "claude-opus",
		ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
	}
	st, err := grpcstatus.New(codes.InvalidArgument,
		`resetting to server default would change provider from "anthropic" to "openai"; a provider change needs ForkSession`).
		WithDetails(&errdetails.ErrorInfo{Domain: "mecatl.stacklok.com", Reason: "model_reset_requires_fork"})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}
	conv.setModelErr = st.Err()
	conv.echoSelAsResolved = false
	conv.caps = resetCaps()
	conv.resolvedModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "high", RequestedReasoningEffort: "high", OverrideReasoningEffort: "high",
	}

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, "server default")
	m = mm.(Model)
	batch := runCmd(cmd).(tea.BatchMsg)
	mm, fallbackCmd := m.Update(runCmd(batch[0]))
	m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

	if conv.resetModelCarryover != 1 || conv.resetEffortCarryover != 1 {
		t.Fatalf("resetModel=%d resetEffort=%d, want 1/1", conv.resetModelCarryover, conv.resetEffortCarryover)
	}
	if store.saves != 1 || !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
		t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / zero / zero", store.saves, store.lastSel, m.createModelSelection)
	}
}

// TestAgentBoundModelSwitchFallbackPreservesEffort exercises the real server
// contract for agent-bound sessions: internal/adapter/server/service.go always
// leaves Override* fields empty on agent-bound sessions (and ForkSession keeps
// AgentDefinitionName). A client with an explicit workspace override preserves
// its effort, while an agent-definition effort never leaks into models.yaml.
func TestAgentBoundModelSwitchFallbackPreservesEffort(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initial      client.ModelSelection
		adopted      bool
		targetReqEff string
		wantEff      string
	}{
		{
			name:         "preserves explicit workspace effort when OverrideReasoningEffort is empty",
			initial:      client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"},
			targetReqEff: "high",
			wantEff:      "high",
		},
		{
			name:         "does not leak agent-definition effort when workspace has no override",
			initial:      client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"},
			targetReqEff: "xhigh",
			wantEff:      "",
		},
		{
			name:         "does not persist stale workspace effort on adopted agent-bound session",
			initial:      client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			adopted:      true,
			targetReqEff: "xhigh",
			wantEff:      "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
			m, conv := newModelSwitchHandoff(t, loader)
			loader.conv = conv
			m.deps.SelectionStore = store
			m.caps = resetCaps()
			m.sessionSelectionAdopted = tc.adopted
			m.createModelSelection = tc.initial
			m.modelCatalog.active = tc.initial
			// Real agent-bound server contract: Override* fields are always empty.
			m.resolvedSessionModel = client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: tc.targetReqEff, RequestedReasoningEffort: tc.targetReqEff,
			}
			conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "source"`)
			conv.echoSelAsResolved = false
			conv.resolvedModel = client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5-mini",
				ReasoningEffort: tc.targetReqEff, RequestedReasoningEffort: tc.targetReqEff,
			}
			conv.caps = resetCaps()

			mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
			m = mm.(Model)
			batch := runCmd(cmd).(tea.BatchMsg)
			mm, fallbackCmd := m.Update(runCmd(batch[0]))
			m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

			if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 1 {
				t.Fatalf("setModelCalls=%d carryoverCalls=%d, want 1/1", len(conv.setModelCalls), conv.carryoverCalls())
			}
			want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: tc.wantEff}
			if store.saves != 1 || store.lastSel != want || m.createModelSelection != want {
				t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, want)
			}
		})
	}
}

// TestNoSessionModelSwitchPreservesSavedEffort proves that picking a model in
// /models before a session is bound keeps the workspace's saved effort on both
// CreateSession and the persisted workspace selection unless the selection was
// adopted from another session.
func TestNoSessionModelSwitchPreservesSavedEffort(t *testing.T) {
	t.Run("non-adopted preserves workspace effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), initial)
		m.sessionID = ""
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
		if !handled {
			t.Fatal("chooseModelChange was not handled")
		}
		m = feedCmd(t, mm.(Model), cmd)

		want := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
		if conv.createdSel != want || store.lastSel != want || m.createModelSelection != want {
			t.Fatalf("createdSel=%+v saved=%+v create=%+v, want all %+v", conv.createdSel, store.lastSel, m.createModelSelection, want)
		}
	})

	t.Run("adopted omits stale workspace effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), initial)
		m.sessionID = ""
		m.sessionSelectionAdopted = true
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
		if !handled {
			t.Fatal("chooseModelChange was not handled")
		}
		m = feedCmd(t, mm.(Model), cmd)

		want := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
		if conv.createdSel != want || store.lastSel != want || m.createModelSelection != want {
			t.Fatalf("createdSel=%+v saved=%+v create=%+v, want all %+v", conv.createdSel, store.lastSel, m.createModelSelection, want)
		}
	})
}

// TestInPlaceModelSwitchOnOlderServerWithoutResetPreservesLocalEffort covers
// the modelSetReadyMsg path on a server with session_model_switch but without
// session_model_reset: when the SetModel snapshot echoes no effort fields, a
// non-adopted session preserves its explicit local effort (concrete tier or
// "auto"), while an adopted session does not persist stale workspace effort.
func TestInPlaceModelSwitchOnOlderServerWithoutResetPreservesLocalEffort(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initial  client.ModelSelection
		adopted  bool
		snapshot client.ResolvedModel
		wantEff  string
	}{
		{
			name:     "non-adopted concrete effort preserved when snapshot echoes no effort",
			initial:  client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"},
			snapshot: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ContextWindow: 128000},
			wantEff:  "high",
		},
		{
			name:     "non-adopted auto preserved when snapshot echoes no effort",
			initial:  client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: effortAuto},
			snapshot: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ContextWindow: 128000},
			wantEff:  effortAuto,
		},
		{
			name:     "adopted session does not persist stale workspace effort when snapshot echoes no effort",
			initial:  client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			adopted:  true,
			snapshot: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ContextWindow: 128000},
			wantEff:  "",
		},
		{
			name:    "snapshot RequestedReasoningEffort wins over stale workspace effort",
			initial: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"},
			adopted: true,
			snapshot: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5-mini",
				ReasoningEffort: "high", RequestedReasoningEffort: "high", ContextWindow: 128000,
			},
			wantEff: "high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			m := newModelsModel(t, sampleModels(), store, inPlaceCaps(), tc.initial)
			m.sessionSelectionAdopted = tc.adopted
			conv := m.deps.Session.(*fakeConv)
			conv.setModelResolved = tc.snapshot

			mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
			if !handled {
				t.Fatal("chooseModelChange was not handled")
			}
			m = feedCmd(t, mm.(Model), cmd)

			if len(conv.setModelCalls) != 1 || conv.setModelCalls[0].change.ReasoningEffort != nil {
				t.Fatalf("SetModel calls = %+v, want 1 in-place model-only call", conv.setModelCalls)
			}
			want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: tc.wantEff}
			if store.saves != 1 || store.lastSel != want || m.createModelSelection != want || m.pickedThisSession != want {
				t.Fatalf("saves=%d saved=%+v create=%+v picked=%+v, want 1 / all %+v",
					store.saves, store.lastSel, m.createModelSelection, m.pickedThisSession, want)
			}
		})
	}
}
