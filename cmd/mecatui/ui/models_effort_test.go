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

func effortLevelsCaps() client.Capabilities {
	caps := resetCaps()
	caps.ModelEffortLevels = true
	return caps
}

func effortSampleModels() *fakeModels {
	return &fakeModels{
		models: []client.ModelInfo{
			{
				ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5",
				Image: true, Reasoning: true, ContextLimit: 200000, PromptCached: true,
				EffortLevels: []string{"low", "medium", "high", "xhigh"}, EffortLevelsKnown: true,
			},
			{
				ID: "gpt-5-mini", ProviderID: "openai", DisplayName: "GPT-5 mini",
				Reasoning: true, ContextLimit: 128000, PromptCached: true,
				EffortLevels: []string{"low", "medium", "high"}, EffortLevelsKnown: true,
			},
			{
				ID: "text-embed", ProviderID: "openai", DisplayName: "text-embed",
				Reasoning: false, PromptCached: true,
				EffortLevels: nil, EffortLevelsKnown: true,
			},
			{
				ID: "anthropic/claude", ProviderID: "openrouter", DisplayName: "Claude",
				Image: true, Reasoning: true, ContextLimit: 1000000, PromptCached: true,
				EffortLevels: []string{"low", "medium", "high", "xhigh", "max"}, EffortLevelsKnown: true,
			},
			{
				ID: "unknown/model", ProviderID: "openrouter", DisplayName: "Unknown Effort",
				Reasoning: true, ContextLimit: 128000, PromptCached: true,
				EffortLevelsKnown: false,
			},
		},
	}
}

func modelsEffortPillHit(t *testing.T, m Model, tier string) renderedHitRegion {
	t.Helper()
	s := modelsSurface(t, m)
	hit, ok := currentFrameHit(m, func(region renderedHitRegion) bool {
		target, ok := s.hitEfforts[region.id]
		return ok && target.tier == tier
	})
	if !ok {
		t.Fatalf("missing effort pill %q in %d current-frame regions", tier, len(m.hits.frame))
	}
	return hit
}

// TestModelsEffortSupportedTiersAndNonConfigurableIndicator verifies that /models
// displays per-model effort tiers as the cursor moves, clearly indicates models
// with no configurable effort tiers, warns on unknown levels, and shows the
// inherited server/alias tier on Server default (not on explicit model rows that
// would drop models.default's alias effort) or on an explicitly active model row.
func TestModelsEffortSupportedTiersAndNonConfigurableIndicator(t *testing.T) {
	m := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
	}

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	// Row 0: Server default inherits models.default alias effort -> shows "(currently medium)".
	out := stripANSIstr(m.View().Content)
	if !strings.Contains(out, "inherits server/alias (currently medium)") {
		t.Fatalf("Server default row should show inherited models.default tier:\n%s", out)
	}

	// Row 1: explicit GPT-5 row (low..xhigh, no max) must NOT claim "(currently medium)"
	// when the active session is on Server default (picking it drops models.default alias effort).
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out = stripANSIstr(m.View().Content)
	if !strings.Contains(out, "Effort: [default] auto low medium high xhigh") {
		t.Fatalf("GPT-5 effort strip wrong:\n%s", out)
	}
	if strings.Contains(out, "xhigh max") {
		t.Fatalf("GPT-5 must not offer unsupported max tier:\n%s", out)
	}
	if strings.Contains(out, "currently medium") {
		t.Fatalf("explicit GPT-5 row on a Server default session must not claim inherited alias tier:\n%s", out)
	}

	// Row 3: text-embed (known no effort levels — agrees with /effort: [default, auto] + effortNoLevels).
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out = stripANSIstr(m.View().Content)
	if !strings.Contains(out, "Effort: [default] auto") || strings.Contains(out, "auto low") {
		t.Fatalf("no-levels model should offer only [default, auto]:\n%s", out)
	}
	if !strings.Contains(out, effortNoLevels) {
		t.Fatalf("no-levels model missing effortNoLevels caption:\n%s", out)
	}
	// Cycling effort on a no-levels model toggles only between default and auto.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := modelsSurface(t, m).effortPanel(); got.activeTier != effortAuto {
		t.Fatalf("tab on no-levels model = %+v, want auto", got)
	}
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := modelsSurface(t, m).effortPanel(); got.activeTier != effortDefault {
		t.Fatalf("second tab on no-levels model = %+v, want default", got)
	}

	// Row 5: Unknown Effort (EffortLevelsKnown == false).
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out = stripANSIstr(m.View().Content)
	if !strings.Contains(out, "Effort: [default] auto low medium high xhigh max") {
		t.Fatalf("unknown-levels model should offer all tiers:\n%s", out)
	}
	if !strings.Contains(out, effortUnknownLevels) {
		t.Fatalf("unknown-levels model missing warning note:\n%s", out)
	}

	// When the session ALREADY has an explicit model override on GPT-5 (with inherited
	// plan-slot or CLI effort "xhigh" and OverrideReasoningEffort == ""), GPT-5 DOES show it.
	m.closeModal()
	m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
	m.modelCatalog.active = m.createModelSelection
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "xhigh", RequestedReasoningEffort: "xhigh",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "",
	}
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out = stripANSIstr(m.View().Content)
	if !strings.Contains(out, "inherits server/alias config (currently xhigh)") {
		t.Fatalf("explicitly active GPT-5 row should show inherited effort:\n%s", out)
	}
}

// TestModelsEffortCombinedPickAtomicInPlace proves picking a model and cycling
// its reasoning effort with tab/shift+tab/left/right in /models applies both
// atomically in a single SetModel RPC and persists them once to SelectionStore.
func TestModelsEffortCombinedPickAtomicInPlace(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini",
		ReasoningEffort: "high", RequestedReasoningEffort: "high",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini", OverrideReasoningEffort: "high",
	}

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	// Move to GPT-5 mini (row 2: Server default -> GPT-5 -> GPT-5 mini).
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	// Verify KeyLeft wraps default -> high on empty filter, then KeyRight wraps back to default.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyLeft})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("KeyLeft wrap from default = %q, want high", got)
	}
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyLeft})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "medium" {
		t.Fatalf("KeyLeft from high = %q, want medium", got)
	}
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyRight}) // high
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("KeyRight to high = %q, want high", got)
	}
	// Verify Tab wraps high -> default and Shift+Tab wraps default -> high.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != effortDefault {
		t.Fatalf("Tab wrap forward = %q, want default", got)
	}
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("Shift+Tab wrap back = %q, want high", got)
	}

	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled {
		t.Fatal("Enter not handled")
	}
	m = feedCmd(t, mm.(Model), cmd)

	high := "high"
	wantChange := client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: &high}
	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
		t.Fatalf("SetModel calls = %+v, want one atomic change %+v", conv.setModelCalls, wantChange)
	}
	wantSel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
	if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel || m.modelCatalog.active != wantSel {
		t.Fatalf("saves=%d saved=%+v create=%+v active=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, m.modelCatalog.active, wantSel)
	}
	if !strings.Contains(stripANSIstr(m.statusMsg), "openai/gpt-5-mini (high)") {
		t.Fatalf("status = %q, want model+effort receipt", stripANSIstr(m.statusMsg))
	}
}

// TestModelsEffortCombinedPickExplicitDefaultAndCarryover covers explicitly
// selecting "default" effort or a concrete tier across in-place SetModel,
// cross-provider carryover ForkSession (both with and without session_model_reset),
// and no-session CreateSession.
func TestModelsEffortCombinedPickExplicitDefaultAndCarryover(t *testing.T) {
	t.Run("same-provider explicit default clears effort override in place", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)
		// Server echoes inherited alias effort "medium" with empty OverrideReasoningEffort.
		conv.setModelResolved = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5-mini",
			ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini", OverrideReasoningEffort: "",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 mini (starts on high)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})  // wraps from high -> default
		if got := modelsSurface(t, m).effortPanel().activeTier; got != effortDefault {
			t.Fatalf("staged tier = %q, want default", got)
		}
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		empty := ""
		wantChange := client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: &empty}
		if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
			t.Fatalf("SetModel calls = %+v, want %+v", conv.setModelCalls, wantChange)
		}
		wantSel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
		if !strings.Contains(stripANSIstr(m.statusMsg), "switched to openai/gpt-5-mini (medium) — same session") {
			t.Fatalf("status = %q, want resolved tuple receipt", stripANSIstr(m.statusMsg))
		}
	})

	t.Run("cross-provider explicit default sends reset_reasoning_effort on carryover", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.Models = effortSampleModels()
		m.deps.SelectionStore = store
		m.caps = effortLevelsCaps()
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.createModelSelection = initial
		m.modelCatalog.active = initial
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
		}
		conv.echoSelAsResolved = false
		conv.caps = effortLevelsCaps()
		conv.resolvedModel = client.ResolvedModel{
			ProviderID: "openrouter", ModelID: "anthropic/claude",
			ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
			OverrideProviderID: "openrouter", OverrideModelID: "anthropic/claude", OverrideReasoningEffort: "",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		for range 4 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // Claude (row 4)
		}
		for range 3 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
		}
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if store.saves != 0 {
			t.Fatalf("pre-commit saves = %d, want 0", store.saves)
		}
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)

		wantSel := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
		wantChange := client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("")}
		gotChange, ok := conv.lastCarryoverChange()
		if conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) || conv.createdSel != wantSel {
			t.Fatalf("carryover=%d change=%+v createdSel=%+v, want 1/%+v/%+v", conv.carryoverCalls(), gotChange, conv.createdSel, wantChange, wantSel)
		}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
	})

	t.Run("cross-provider explicit default on older server without session_model_reset does not send reset flag and reports honestly", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.Models = effortSampleModels()
		m.deps.SelectionStore = store
		caps := modelsCaps() // SessionModelReset == false, SessionModelSwitch == false
		m.caps = caps
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.createModelSelection = initial
		m.modelCatalog.active = initial
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
		}
		conv.echoSelAsResolved = false
		conv.caps = caps
		conv.resolvedModel = client.ResolvedModel{
			ProviderID: "openrouter", ModelID: "anthropic/claude",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		for range 4 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // Claude
		}
		for range 3 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab}) // high -> default
		}
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if store.saves != 0 {
			t.Fatalf("pre-commit saves = %d, want 0", store.saves)
		}
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)

		wantChange := client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}
		gotChange, ok := conv.lastCarryoverChange()
		if conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) {
			t.Fatalf("older server without session_model_reset must not send reset_reasoning_effort: carryover=%d change=%+v", conv.carryoverCalls(), gotChange)
		}
		wantSel := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
		status := stripANSIstr(m.statusMsg)
		if !strings.Contains(status, "server kept active effort") || strings.Contains(status, "(default effort)") {
			t.Fatalf("older-server status should honestly report active effort was kept, got %q", status)
		}
	})

	t.Run("cross-provider explicit tier applies model and effort atomically", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.Models = effortSampleModels()
		m.deps.SelectionStore = store
		m.caps = effortLevelsCaps()
		conv.caps = effortLevelsCaps()

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		for range 4 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // Claude
		}
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}) // max
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if store.saves != 0 {
			t.Fatalf("pre-commit saves = %d, want 0", store.saves)
		}
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)

		wantSel := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "max"}
		wantChange := client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("max")}
		gotChange, ok := conv.lastCarryoverChange()
		if conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) || conv.createdSel != wantSel {
			t.Fatalf("carryover=%d change=%+v createdSel=%+v, want 1/%+v/%+v", conv.carryoverCalls(), gotChange, conv.createdSel, wantChange, wantSel)
		}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
	})

	t.Run("no-session restart honors explicit default without copying stale workspace effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		m.sessionID = ""
		conv := m.deps.Session.(*fakeConv)

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 mini (starts high)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})  // default
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		wantSel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
		if conv.createCount != 1 || conv.carryoverCalls() != 0 || len(conv.setModelCalls) != 0 || store.saves != 1 {
			t.Fatalf("creates=%d carryovers=%d setModel=%d saves=%d, want 1/0/0/1",
				conv.createCount, conv.carryoverCalls(), len(conv.setModelCalls), store.saves)
		}
		if conv.createdSel != wantSel || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("createdSel=%+v saved=%+v create=%+v, want all %+v", conv.createdSel, store.lastSel, m.createModelSelection, wantSel)
		}
	})
}

// TestModelsEffortAgentBoundFallbackAndFailureRollback covers agent-bound
// SetModel fallbacks with combined (model, effort), explicit default /
// non-configurable models, and Server default + explicit effort, plus rollback
// on SetModel and carryover failures.
func TestModelsEffortAgentBoundFallbackAndFailureRollback(t *testing.T) {
	t.Run("agent-bound fallback preserves explicit tier", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.Models = effortSampleModels()
		m.deps.SelectionStore = store
		m.caps = effortLevelsCaps()
		conv.caps = effortLevelsCaps()
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "source"`)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: new("high")}, "GPT-5 mini")
		m = mm.(Model)
		batch := runCmd(cmd).(tea.BatchMsg)
		mm, fallbackCmd := m.Update(runCmd(batch[0]))
		m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

		want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 1 || conv.createdSel != want {
			t.Fatalf("setModel=%d carryover=%d createdSel=%+v, want 1/1/%+v", len(conv.setModelCalls), conv.carryoverCalls(), conv.createdSel, want)
		}
		if store.saves != 1 || store.lastSel != want || m.createModelSelection != want {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, want)
		}
	})

	t.Run("agent-bound fallback with explicit default clears effort via ForkWithCarryover", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		m.caps = effortLevelsCaps()
		m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.modelCatalog.active = m.createModelSelection
		conv.caps = effortLevelsCaps()
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "source"`)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: new("")}, "GPT-5 mini")
		m = mm.(Model)
		batch := runCmd(cmd).(tea.BatchMsg)
		mm, fallbackCmd := m.Update(runCmd(batch[0]))
		m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

		want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
		wantChange := client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: new("")}
		gotChange, ok := conv.lastCarryoverChange()
		if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) || conv.createdSel != want || store.saves != 1 || store.lastSel != want || m.createModelSelection != want {
			t.Fatalf("setModel=%d carryover=%d change=%+v created=%+v saves=%d saved=%+v create=%+v, want 1/1/%+v/%+v",
				len(conv.setModelCalls), conv.carryoverCalls(), gotChange, conv.createdSel, store.saves, store.lastSel, m.createModelSelection, wantChange, want)
		}
	})

	t.Run("SetModel and carryover failure leave selection and store untouched", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = errors.New("backend unavailable")

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: new("high")}, "GPT-5 mini")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 0 || store.saves != 0 || m.createModelSelection != initial || m.modelCatalog.active != initial {
			t.Fatalf("SetModel failure mutated state: setModel=%d carryover=%d saves=%d create=%+v active=%+v",
				len(conv.setModelCalls), conv.carryoverCalls(), store.saves, m.createModelSelection, m.modelCatalog.active)
		}

		// Carryover failure rollback on cross-provider explicit default.
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m2, conv2 := newModelSwitchHandoff(t, loader)
		loader.conv = conv2
		m2.deps.SelectionStore = store
		m2.caps = effortLevelsCaps()
		m2.createModelSelection = initial
		m2.modelCatalog.active = initial
		conv2.createErr = errors.New("temporary fork error")
		mm, cmd, _ = m2.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("")}, "Claude")
		m2 = feedModelSwitchBusiness(t, mm.(Model), cmd)
		if conv2.carryoverCalls() != 1 || len(conv2.setModelCalls) != 0 || store.saves != 0 || m2.createModelSelection != initial || m2.modelCatalog.active != initial {
			t.Fatalf("carryover failure mutated state: carryover=%d setModel=%d saves=%d create=%+v active=%+v",
				conv2.carryoverCalls(), len(conv2.setModelCalls), store.saves, m2.createModelSelection, m2.modelCatalog.active)
		}
	})
}

// TestModelsEffortAdoptedAndUntouchedThroughSurface exercises openModels() and
// modelsState.selectModel() on adopted/resumed sessions and untouched compatible
// switches (preserving PR #3281 invariants through the full UI surface).
func TestModelsEffortAdoptedAndUntouchedThroughSurface(t *testing.T) {
	t.Run("adopted session under session_model_reset seeds OverrideReasoningEffort and untouched Enter preserves it", func(t *testing.T) {
		store := &fakeStore{}
		staleWorkspace := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), staleWorkspace)
		m.sessionSelectionAdopted = true
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)
		conv.setModelResolved = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5-mini",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini", OverrideReasoningEffort: "high",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 mini
		if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
			t.Fatalf("adopted session seeded %q, want server override high (not stale workspace low)", got)
		}

		// Untouched compatible pick sends ReasoningEffort == nil on SetModel and preserves "high".
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 1 || conv.setModelCalls[0].change.ReasoningEffort != nil {
			t.Fatalf("untouched compatible pick sent explicit effort: %+v", conv.setModelCalls)
		}
		want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		if store.saves != 1 || store.lastSel != want || m.createModelSelection != want {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, want)
		}
	})

	t.Run("adopted session on pre-session_model_reset server seeds RequestedReasoningEffort and previews step-down", func(t *testing.T) {
		caps := inPlaceCaps()
		caps.ModelEffortLevels = true // no SessionModelReset
		m := newModelsModel(t, effortSampleModels(), &fakeStore{}, caps, client.ModelSelection{})
		m.sessionSelectionAdopted = true
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "xhigh", RequestedReasoningEffort: "max",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 (max -> xhigh)
		out := stripANSIstr(m.View().Content)
		if !strings.Contains(out, "[xhigh]") || !strings.Contains(out, "This model doesn't accept max; requests use xhigh") {
			t.Fatalf("pre-reset adopted session should seed RequestedReasoningEffort and preview step-down:\n%s", out)
		}
	})
}

// TestModelsEffortUnsupportedTierStepsDownLosslessly proves that when the
// session's current effort exceeds a candidate model's supported tiers:
//   - /models previews the stepped-down tier with /effort's "requests use ..." wording;
//   - browsing past a no-levels model does not clobber desiredEffort;
//   - pressing Enter without touching effort sends ReasoningEffort == nil so the
//     server preserves the requested override losslessly (both on stepped-down
//     models and on no-levels models);
//   - explicitly touching effort (cycling/clicking) before Enter DOES send the
//     explicit effort (or explicit default clear).
func TestModelsEffortUnsupportedTierStepsDownLosslessly(t *testing.T) {
	store := &fakeStore{}
	initial := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "max"}
	m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "xhigh", RequestedReasoningEffort: "max",
		OverrideProviderID: "openrouter", OverrideModelID: "anthropic/claude", OverrideReasoningEffort: "max",
	}
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "xhigh", RequestedReasoningEffort: "max",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "max",
	}

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	// Row 1: GPT-5 accepts up to xhigh -> previews xhigh with /effort wording.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out := stripANSIstr(m.View().Content)
	if !strings.Contains(out, "[xhigh]") || !strings.Contains(out, "This model doesn't accept max; requests use xhigh") {
		t.Fatalf("expected step-down preview to xhigh:\n%s", out)
	}

	// Row 3: text-embed has no effort levels -> previews provider default without claiming override will be cleared.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	out = stripANSIstr(m.View().Content)
	if !strings.Contains(out, effortNoLevels+"; requests use the provider default") {
		t.Fatalf("expected no-levels lossless preview caption on text-embed:\n%s", out)
	}

	// Row 4: Claude supports max -> desiredEffort "max" survived browsing past text-embed!
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "max" {
		t.Fatalf("browsing past text-embed clobbered desiredEffort: got %q, want max", got)
	}

	// Go back up to GPT-5 (row 1) and press Enter WITHOUT touching effort -> sends
	// ReasoningEffort == nil so server and models.yaml preserve "max" losslessly.
	for range 3 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = feedCmd(t, mm.(Model), cmd)
	wantUntouched := client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}
	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantUntouched) {
		t.Fatalf("untouched SetModel calls = %+v, want nil effort %+v", conv.setModelCalls, wantUntouched)
	}
	wantPreserved := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "max"}
	if store.lastSel != wantPreserved || m.createModelSelection != wantPreserved {
		t.Fatalf("saved=%+v create=%+v, want preserved %+v", store.lastSel, m.createModelSelection, wantPreserved)
	}

	// Reopen /models and pick text-embed (row 3) untouched -> still sends nil effort, preserving "max".
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "text-embed",
		RequestedReasoningEffort: "max",
		OverrideProviderID:       "openai", OverrideModelID: "text-embed", OverrideReasoningEffort: "max",
	}
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	for range 3 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = feedCmd(t, mm.(Model), cmd)
	wantEmbedUntouched := client.ModelChange{ProviderID: "openai", ModelID: "text-embed"}
	if len(conv.setModelCalls) != 2 || !reflect.DeepEqual(conv.setModelCalls[1].change, wantEmbedUntouched) {
		t.Fatalf("untouched text-embed SetModel[1] = %+v, want nil effort %+v", conv.setModelCalls[1].change, wantEmbedUntouched)
	}
	wantEmbedPreserved := client.ModelSelection{ProviderID: "openai", ModelID: "text-embed", ReasoningEffort: "max"}
	if store.lastSel != wantEmbedPreserved || m.createModelSelection != wantEmbedPreserved {
		t.Fatalf("saved=%+v create=%+v, want preserved %+v", store.lastSel, m.createModelSelection, wantEmbedPreserved)
	}

	// Reopen /models on text-embed and EXPLICITLY click "default" -> clears the override.
	m.deps.NoAltScreen = false
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "text-embed",
		OverrideProviderID: "openai", OverrideModelID: "text-embed",
	}
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	for range 3 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	_ = m.View()
	m, _ = clickFrameHit(m, modelsEffortPillHit(t, m, effortDefault), false)
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = feedCmd(t, mm.(Model), cmd)
	wantEmbedClear := client.ModelChange{ProviderID: "openai", ModelID: "text-embed", ReasoningEffort: new("")}
	if len(conv.setModelCalls) != 3 || !reflect.DeepEqual(conv.setModelCalls[2].change, wantEmbedClear) {
		t.Fatalf("touched text-embed SetModel[2] = %+v, want explicit clear %+v", conv.setModelCalls[2].change, wantEmbedClear)
	}
	wantEmbedCleared := client.ModelSelection{ProviderID: "openai", ModelID: "text-embed"}
	if store.lastSel != wantEmbedCleared || m.createModelSelection != wantEmbedCleared {
		t.Fatalf("saved=%+v create=%+v, want cleared %+v", store.lastSel, m.createModelSelection, wantEmbedCleared)
	}
}

// TestStepDownEffortForTiersEdgeCases covers stepping down to "" when no lower
// concrete tier exists, stepping across a gap, and rejecting unrecognized tokens.
func TestStepDownEffortForTiersEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tiers    []string
		desired  string
		wantEff  string
		wantStep bool
	}{
		{"lower than min accepted falls back to default", []string{effortDefault, effortAuto, "high", "xhigh"}, "low", "", true},
		{"steps across gap medium -> low", []string{effortDefault, effortAuto, "low", "high"}, "medium", "low", true},
		{"unrecognized token falls back to default", []string{effortDefault, effortAuto, "low", "high"}, "\x1b[31mbogus", "", true},
		{"auto passes through unchanged", []string{effortDefault, effortAuto, "low"}, effortAuto, effortAuto, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotEff, gotStep := stepDownEffortForTiers(tc.tiers, tc.desired)
			if gotEff != tc.wantEff || gotStep != tc.wantStep {
				t.Fatalf("stepDownEffortForTiers(%v, %q) = (%q, %v), want (%q, %v)",
					tc.tiers, tc.desired, gotEff, gotStep, tc.wantEff, tc.wantStep)
			}
		})
	}
}

// TestModelsServerDefaultResetClearsBothModelAndEffort proves alignment with
// #3208: choosing "Server default" with default effort clears both model and
// effort overrides (even on a non-adopted session with an explicit effort),
// while choosing an explicit effort on "Server default" keeps/resets the model
// to server default and applies that effort atomically.
func TestModelsServerDefaultResetClearsBothModelAndEffort(t *testing.T) {
	t.Run("non-adopted session with effort override clears both cleanly", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5-mini",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini", OverrideReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)
		conv.setModelResolved = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
		}

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		out := stripANSIstr(m.View().Content)
		if !strings.Contains(out, "[enter Reset]") || !strings.Contains(out, "Effort: [default]") {
			t.Fatalf("Server default row should default to [default] and [enter Reset]:\n%s", out)
		}
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		empty := ""
		wantChange := client.ModelChange{ResetModel: true, ReasoningEffort: &empty}
		if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
			t.Fatalf("SetModel calls = %+v, want %+v", conv.setModelCalls, wantChange)
		}
		if store.saves != 1 || !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / zero / zero", store.saves, store.lastSel, m.createModelSelection)
		}
	})

	t.Run("Server default with explicit effort applies server-default model + effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		conv := m.deps.Session.(*fakeConv)

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		for range 4 {
			m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
		}
		out := stripANSIstr(m.View().Content)
		if !strings.Contains(out, "[enter Use default]") || !strings.Contains(out, "[high]") {
			t.Fatalf("Server default with explicit effort should show [enter Use default] and [high]:\n%s", out)
		}
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		high := "high"
		wantChange := client.ModelChange{ResetModel: true, ReasoningEffort: &high}
		if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
			t.Fatalf("SetModel calls = %+v, want %+v", conv.setModelCalls, wantChange)
		}
		wantSel := client.ModelSelection{ReasoningEffort: "high"}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
	})

	t.Run("cross-provider Server default fallback with explicit effort keeps that effort on RPC and store", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		m.caps = effortLevelsCaps()
		m.createModelSelection = client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-opus"}
		m.modelCatalog.active = m.createModelSelection
		st, err := grpcstatus.New(codes.InvalidArgument, "provider change needs ForkSession").
			WithDetails(&errdetails.ErrorInfo{Domain: "mecatl.stacklok.com", Reason: "model_reset_requires_fork"})
		if err != nil {
			t.Fatalf("WithDetails: %v", err)
		}
		conv.setModelErr = st.Err()
		conv.caps = effortLevelsCaps()

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("high")}, serverDefaultLabel)
		m = mm.(Model)
		batch := runCmd(cmd).(tea.BatchMsg)
		mm, fallbackCmd := m.Update(runCmd(batch[0]))
		m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

		wantSel := client.ModelSelection{ReasoningEffort: "high"}
		wantChange := client.ModelChange{ResetModel: true, ReasoningEffort: new("high")}
		gotChange, ok := conv.lastCarryoverChange()
		if conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) || conv.createdSel != wantSel {
			t.Fatalf("carryover=%d change=%+v createdSel=%+v, want 1/%+v/%+v", conv.carryoverCalls(), gotChange, conv.createdSel, wantChange, wantSel)
		}
		if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
		}
	})

	t.Run("SessionModelReset without SessionModelSwitch uses ForkWithCarryover", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		caps := modelsCaps()
		caps.SessionModelReset = true // no SessionModelSwitch
		m.caps = caps
		conv.caps = caps
		m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		m.modelCatalog.active = m.createModelSelection

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)

		wantChange := client.ModelChange{ResetModel: true, ReasoningEffort: new("")}
		gotChange, ok := conv.lastCarryoverChange()
		if len(conv.setModelCalls) != 0 || conv.carryoverCalls() != 1 || !ok || !reflect.DeepEqual(gotChange, wantChange) {
			t.Fatalf("setModel=%d carryover=%d change=%+v, want 0/1/%+v", len(conv.setModelCalls), conv.carryoverCalls(), gotChange, wantChange)
		}
		if store.saves != 1 || !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1/zero/zero", store.saves, store.lastSel, m.createModelSelection)
		}
	})

	t.Run("older-server restart clears both explicit model and saved effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		m := newModelsModel(t, effortSampleModels(), store, modelsCaps(), initial)
		conv := m.deps.Session.(*fakeConv)

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		if conv.createCount != 1 || conv.carryoverCalls() != 0 || len(conv.setModelCalls) != 0 || !conv.createdSel.IsZero() {
			t.Fatalf("creates=%d carryovers=%d setModel=%d createdSel=%+v, want 1/0/0/zero",
				conv.createCount, conv.carryoverCalls(), len(conv.setModelCalls), conv.createdSel)
		}
		if store.saves != 1 || !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1/zero/zero", store.saves, store.lastSel, m.createModelSelection)
		}
	})

	t.Run("no-session reset clears both explicit model and saved effort", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
		m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
		m.sessionID = ""
		conv := m.deps.Session.(*fakeConv)

		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)

		if conv.createCount != 1 || conv.carryoverCalls() != 0 || len(conv.setModelCalls) != 0 || !conv.createdSel.IsZero() {
			t.Fatalf("creates=%d carryovers=%d setModel=%d createdSel=%+v, want 1/0/0/zero",
				conv.createCount, conv.carryoverCalls(), len(conv.setModelCalls), conv.createdSel)
		}
		if store.saves != 1 || !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
			t.Fatalf("saves=%d saved=%+v create=%+v, want 1/zero/zero", store.saves, store.lastSel, m.createModelSelection)
		}
	})

	t.Run("older server already on server default model switches or clears effort without restarting", func(t *testing.T) {
		// (a) "" -> "high" on inPlaceCaps()
		store := &fakeStore{}
		m := newModelsModel(t, effortSampleModels(), store, inPlaceCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("high")}, serverDefaultLabel)
		m = feedCmd(t, mm.(Model), cmd)

		high := "high"
		if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, client.ModelChange{ReasoningEffort: &high}) {
			t.Fatalf("SetModel calls = %+v, want effort-only in-place switch", conv.setModelCalls)
		}
		if conv.createCount != 0 {
			t.Fatalf("createCount = %d, want 0 (kept session)", conv.createCount)
		}

		// (b) "high" -> "" on inPlaceCaps() clears effort in place via SetModel without restarting.
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
		m = feedCmd(t, mm.(Model), cmd)
		empty := ""
		if len(conv.setModelCalls) != 2 || !reflect.DeepEqual(conv.setModelCalls[1].change, client.ModelChange{ReasoningEffort: &empty}) {
			t.Fatalf("SetModel[1] = %+v, want effort-only clear in place", conv.setModelCalls)
		}
		if !store.lastSel.IsZero() || !m.createModelSelection.IsZero() {
			t.Fatalf("saved=%+v create=%+v, want zero", store.lastSel, m.createModelSelection)
		}

		// (c) "high" -> "" on modelsCaps() (neither SessionModelSwitch nor SessionModelReset)
		// clears persisted override honestly without discarding the conversation.
		storeOld := &fakeStore{}
		mOld := newModelsModel(t, effortSampleModels(), storeOld, modelsCaps(), client.ModelSelection{ReasoningEffort: "high"})
		convOld := mOld.deps.Session.(*fakeConv)
		mm, cmd, _ = mOld.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
		mOld = feedCmd(t, mm.(Model), cmd)
		if convOld.createCount != 0 || !storeOld.lastSel.IsZero() || !strings.Contains(stripANSIstr(mOld.statusMsg), "saved effort override cleared") {
			t.Fatalf("older server clear: creates=%d saved=%+v status=%q", convOld.createCount, storeOld.lastSel, stripANSIstr(mOld.statusMsg))
		}
	})

	t.Run("resetModelToDefault sanitizes control sequences at status sink", func(t *testing.T) {
		m := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
		mm, _, _ := m.resetModelToDefault("\x1b]52;c;abc\x07high")
		m = mm.(Model)
		if strings.ContainsRune(stripANSIstr(m.pendingModelSwitchNote), '\x1b') || strings.ContainsRune(stripANSIstr(m.statusMsg), '\x07') {
			t.Fatalf("unsanitized control byte in note/status: %q / %q", m.pendingModelSwitchNote, m.statusMsg)
		}
	})
}

// TestModelsEffortMousePillClickFilterArrowsAndStaleRejection verifies mouse
// clicking effort pills (including wrapped continuation-line pills and inert
// gaps), stale hit rejection, narrow-width vertical stability, tight-height
// degradation, and left/right arrow precedence.
func TestModelsEffortMousePillClickFilterArrowsAndStaleRejection(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), client.ModelSelection{})
	m.deps.NoAltScreen = false
	conv := m.deps.Session.(*fakeConv)

	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
	view := m.View().Content

	// Exact pill rect matches rendered glyph and gap between pills is inert.
	staleUse := modelsMouseControl(t, m, true).id
	highPill := modelsEffortPillHit(t, m, "high")
	assertFrameHitLabel(t, view, *m.metrics, highPill, "high")
	gapX, gapY := m.metrics.localToGlobal(highPill.rect.x1, highPill.rect.y0)
	updated, gapCmd := m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: gapX, Y: gapY})
	m = updated.(Model)
	if gapCmd != nil || modelsSurface(t, m).effortPanel().activeTier != effortDefault {
		t.Fatal("click in effort pill gap mutated effort")
	}

	_ = m.View()
	m, clickCmd := clickFrameHit(m, modelsEffortPillHit(t, m, "high"), false)
	if clickCmd != nil || m.modal == nil || modelsSurface(t, m).effortPanel().activeTier != "high" {
		t.Fatalf("effort pill click did not stage high without closing: modal=%T tier=%q", m.modal, modelsSurface(t, m).effortPanel().activeTier)
	}

	// Stale primary button from before effort changed must be rejected.
	updated, staleCmd := m.Update(surfaceHitMsg{ID: staleUse})
	m = updated.(Model)
	if staleCmd != nil || m.modal == nil {
		t.Fatal("stale Use model button acted after effort changed")
	}

	// Stale effort pill hit after row change, wheel, filter, and resize must be rejected.
	_ = m.View()
	lowPill := modelsEffortPillHit(t, m, "low").id
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 mini
	updated, _ = m.Update(surfaceHitMsg{ID: lowPill})
	m = updated.(Model)
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("stale effort pill mutated staged tier: got %q, want high", got)
	}

	// With filter populated, both left and right stay with filter input while tab cycles effort.
	m = typeFilter(t, m, "mini")
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyRight})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("left/right arrow with non-empty filter cycled effort: got %q, want high", got)
	}
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := modelsSurface(t, m).effortPanel().activeTier; got != effortDefault {
		t.Fatalf("tab with non-empty filter did not cycle effort: got %q, want default", got)
	}

	// Narrow width (24 cells): wrapped continuation-line pills click cleanly and
	// vertical card/footer geometry stays locked across 7-tier, 5-tier, and non-configurable rows.
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyEsc}) // clear filter
	m = offerCardBody(m, 24, 24)
	view = m.View().Content
	narrowBounds := m.metrics.outerBounds
	narrowPrimary := modelsMouseControl(t, m, true).rect
	// Walk across Server default (7 tiers) -> GPT-5 (6) -> GPT-5 mini (5) -> text-embed (non-configurable) -> Claude (7).
	for step := range 4 {
		m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyDown})
		view = m.View().Content
		if m.metrics.outerBounds != narrowBounds || modelsMouseControl(t, m, true).rect != narrowPrimary {
			t.Fatalf("step %d shifted narrow card/footer geometry: bounds %+v->%+v primary %+v->%+v",
				step, narrowBounds, m.metrics.outerBounds, narrowPrimary, modelsMouseControl(t, m, true).rect)
		}
	}
	// Click wrapped "max" pill on Claude at width 24.
	maxPill := modelsEffortPillHit(t, m, "max")
	assertFrameHitLabel(t, view, *m.metrics, maxPill, "max")
	m, _ = clickFrameHit(m, maxPill, false)
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "max" {
		t.Fatalf("wrapped narrow pill click got %q, want max", got)
	}

	// Tight height drops effort section cleanly with zero ghost hitEfforts.
	m = offerCardBody(m, 80, 9)
	_ = m.View()
	if len(modelsSurface(t, m).hitEfforts) != 0 {
		t.Fatalf("tight height published ghost effort hits: %v", modelsSurface(t, m).hitEfforts)
	}

	// Restore roomy height, click medium on GPT-5 mini, and commit via Use model button.
	m = offerCardBody(m, 80, 30)
	m = typeFilter(t, m, "mini")
	_ = m.View()
	m, _ = clickFrameHit(m, modelsEffortPillHit(t, m, "medium"), false)
	_ = m.View()
	m, cmd = clickFrameHit(m, modelsMouseControl(t, m, true), false)
	if m.modal != nil || cmd == nil {
		t.Fatal("Use model click did not trigger atomic switch")
	}
	m = feedCmd(t, m, cmd)

	medium := "medium"
	wantChange := client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: &medium}
	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
		t.Fatalf("SetModel calls = %+v, want %+v", conv.setModelCalls, wantChange)
	}
}

// TestModelsEffortUnavailableStatesAndDisabledNextTab verifies that effort hints
// and hitEfforts are withheld when the picker has no selectable rows (loading,
// error, empty, nomatch, disabled) and that disabling NextTab omits "tab/".
func TestModelsEffortUnavailableStatesAndDisabledNextTab(t *testing.T) {
	for _, state := range []string{"loading", "error", "empty", "nomatch"} {
		t.Run(state, func(t *testing.T) {
			m := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
			mm, cmd := m.runModels()
			m = feedCmd(t, mm.(Model), cmd)
			s := modelsSurface(t, m)
			switch state {
			case "loading":
				s.loading = true
			case "error":
				s.err = errors.New("offline")
			case "empty":
				s.catalog.models = nil
				s.syncFilter()
			case "nomatch":
				m = typeFilter(t, m, "zzzz")
			}
			out := stripANSIstr(m.View().Content)
			if strings.Contains(out, "effort") || len(s.hitEfforts) != 0 {
				t.Fatalf("state %s leaked effort hint or hits (hits=%d):\n%s", state, len(s.hitEfforts), out)
			}
		})
	}

	m := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
	m.keys.NextTab.SetEnabled(false)
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	out := stripANSIstr(m.View().Content)
	if strings.Contains(out, "tab/←→ effort") || !strings.Contains(out, "←→ effort") {
		t.Fatalf("disabled NextTab should advertise '←→ effort' without 'tab/':\n%s", out)
	}
}

// TestModelsEffortGlobalDefaultSyncsEffortAndProvenance proves ctrl+g persists
// staged effort alongside the model as the global default, updates on explicit
// effort changes, toggles off cleanly on an untouched starred row (no surprise
// overwrite), saves empty effort for non-configurable models, and preserves
// "(global default)" / "(workspace default)" provenance when effort is set.
func TestModelsEffortGlobalDefaultSyncsEffortAndProvenance(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), client.ModelSelection{})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	// Move to Claude (row 4) and stage "high".
	for range 4 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	for range 4 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	}

	// First ctrl+g saves Claude @ high as global default.
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	wantHigh := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
	if store.globalSaves != 1 || store.lastGlobalSel != wantHigh || m.modelCatalog.globalDefault != wantHigh {
		t.Fatalf("global default = %+v (saves=%d), want %+v", store.lastGlobalSel, store.globalSaves, wantHigh)
	}
	if st := stripANSIstr(m.statusMsg); !strings.Contains(st, "global default set: openrouter/anthropic/claude (high)") {
		t.Fatalf("global default receipt = %q, want provider/model (effort) tuple", st)
	}

	// Provenance line still recognizes "global default" with the full provider/model (effort) tuple.
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
	if prov := m.modelProvenanceLine(); !strings.Contains(prov, "openrouter/anthropic/claude (high) · global default") {
		t.Fatalf("provenance = %q, want full tuple with global default when effort is saved on global default", prov)
	}

	// Change staged effort to "xhigh" and press ctrl+g -> updates global default instead of clearing.
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	wantXHigh := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "xhigh"}
	if store.globalSaves != 2 || store.lastGlobalSel != wantXHigh || m.modelCatalog.globalDefault != wantXHigh {
		t.Fatalf("updated global default = %+v (saves=%d), want %+v", store.lastGlobalSel, store.globalSaves, wantXHigh)
	}

	// Second ctrl+g at the exact same (model, effort) toggles global default off.
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	if store.globalSaves != 3 || !store.lastGlobalSel.IsZero() || !m.modelCatalog.globalDefault.IsZero() {
		t.Fatalf("toggled global default = %+v (saves=%d), want zero", store.lastGlobalSel, store.globalSaves)
	}

	// Provenance line recognizes "(workspace default)" when ReasoningEffort is set
	// on the workspace selection (proving SameModel ignores effort mismatch).
	mWS := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
	mWS.resolvedSessionModel = client.ResolvedModel{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
	mWS.modelCatalog.workspaceDefault = client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: "high"}
	mWS.modelCatalog.workspaceDefaultSet = true
	if prov := mWS.modelProvenanceLine(); !strings.Contains(prov, "openrouter/anthropic/claude (high) · workspace default") {
		t.Fatalf("provenance = %q, want full tuple with workspace default when effort is saved on workspace default", prov)
	}

	// Untouched non-starred row (even when session has "high" effort) saves model-only.
	m.closeModal()
	m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
	m.modelCatalog.active = m.createModelSelection
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "high", RequestedReasoningEffort: "high",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
	}
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5 mini (untouched)
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("precondition failed: untouched row activeTier = %q, want high", got)
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	wantModelOnly := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	if m.modelCatalog.globalDefault != wantModelOnly {
		t.Fatalf("ctrl+g on untouched non-starred row leaked session effort: got %+v, want %+v", m.modelCatalog.globalDefault, wantModelOnly)
	}

	// Untouched starred row with different session effort still toggles OFF on first ctrl+g.
	m.closeModal()
	m.modelCatalog.globalDefault = client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
	m.deps.GlobalDefault = m.modelCatalog.globalDefault
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	for range 4 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // Claude (★, untouched)
	}
	if got := modelsSurface(t, m).effortPanel().activeTier; got != "high" {
		t.Fatalf("precondition failed: starred row activeTier = %q, want high (differing from globalDefault empty effort)", got)
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	if !m.modelCatalog.globalDefault.IsZero() {
		t.Fatalf("ctrl+g on untouched starred row overwrote instead of clearing: %+v", m.modelCatalog.globalDefault)
	}

	// Server default row with explicitly staged effort saves effort-only global default and marks ★;
	// pressing ctrl+g again toggles it off.
	m.closeModal()
	mm, cmd = m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	for range 4 {
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab}) // high on Server default
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	wantServerDefaultHigh := client.ModelSelection{ReasoningEffort: "high"}
	if m.modelCatalog.globalDefault != wantServerDefaultHigh {
		t.Fatalf("ctrl+g on Server default with staged high = %+v, want %+v", m.modelCatalog.globalDefault, wantServerDefaultHigh)
	}
	if out := stripANSIstr(m.View().Content); !strings.Contains(out, "★") {
		t.Fatalf("Server default row should display ★ when effort-only global default is set:\n%s", out)
	}
	mm, cmd, _ = m.onOverlayKey(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	m = feedCmd(t, mm.(Model), cmd)
	if !m.modelCatalog.globalDefault.IsZero() {
		t.Fatalf("second ctrl+g on Server default did not toggle global default off: %+v", m.modelCatalog.globalDefault)
	}
}

// TestChooseModelChangeEmptyModelWithoutResetSwitchesEffortOnly proves
// chooseModelChange honors client.ModelChange's documented contract: empty
// ProviderID/ModelID with ResetModel=false keeps the session's model and only
// changes effort (never resetting the model to server default).
func TestChooseModelChangeEmptyModelWithoutResetSwitchesEffortOnly(t *testing.T) {
	store := &fakeStore{}
	initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}
	m := newModelsModel(t, effortSampleModels(), store, effortLevelsCaps(), initial)
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini",
	}
	conv := m.deps.Session.(*fakeConv)

	if _, cmd, handled := m.chooseModelChange(client.ModelChange{}, ""); handled || cmd != nil {
		t.Fatalf("empty ModelChange without ResetModel or effort should be no-op: handled=%v cmd=%v", handled, cmd)
	}

	mm, cmd, handled := m.chooseModelChange(client.ModelChange{ReasoningEffort: new("high")}, "")
	if !handled || cmd == nil {
		t.Fatal("effort-only ModelChange did not dispatch")
	}
	m = feedCmd(t, mm.(Model), cmd)

	wantChange := client.ModelChange{ReasoningEffort: new("high")}
	if len(conv.setModelCalls) != 1 || !reflect.DeepEqual(conv.setModelCalls[0].change, wantChange) {
		t.Fatalf("SetModel calls = %+v, want effort-only %+v", conv.setModelCalls, wantChange)
	}
	if conv.carryoverCalls() != 0 || conv.resetModelCarryover != 0 {
		t.Fatalf("effort-only ModelChange must not fork or reset model: carryover=%d resetModel=%d", conv.carryoverCalls(), conv.resetModelCarryover)
	}
	wantSel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
	if store.saves != 1 || store.lastSel != wantSel || m.createModelSelection != wantSel {
		t.Fatalf("saves=%d saved=%+v create=%+v, want 1 / %+v", store.saves, store.lastSel, m.createModelSelection, wantSel)
	}
}

// TestPickerInitialEffortMatchesPreservedEffortOnOlderServer proves the picker
// preview and model-switch commit agree on older servers without
// session_model_reset when an effective server effort is reported without a
// RequestedReasoningEffort and a stale workspace effort exists locally.
func TestPickerInitialEffortMatchesPreservedEffortOnOlderServer(t *testing.T) {
	caps := modelsCaps() // SessionModelReset == false
	caps.ModelEffortLevels = true
	m := newModelsModel(t, effortSampleModels(), &fakeStore{}, caps, client.ModelSelection{
		ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high",
	})
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "medium", // server-reported effective effort, RequestedReasoningEffort == ""
	}

	gotPreview := m.pickerInitialEffort()
	gotCommit := m.preservedEffortForModelSwitch(m.resolvedSessionModel, false)
	if gotPreview != "" || gotPreview != gotCommit {
		t.Fatalf("older-server preview=%q commit=%q, want both empty so preview never disagrees with commit", gotPreview, gotCommit)
	}
}

// TestModelsSurfaceHitIdentityGuardsRejectDriftedTargets exercises the
// identity, filter, and effort checks in modelsState.HandleMsg directly while
// hitEfforts and hitControls remain populated (without calling clearHits).
func TestModelsSurfaceHitIdentityGuardsRejectDriftedTargets(t *testing.T) {
	m := newModelsModel(t, effortSampleModels(), &fakeStore{}, effortLevelsCaps(), client.ModelSelection{})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyDown}) // GPT-5
	_ = m.View()

	s := modelsSurface(t, m)
	highPillID := modelsEffortPillHit(t, m, "high").id
	useBtnID := modelsMouseControl(t, m, true).id

	// Drift cursor without clearing hits -> effort pill identity check rejects hit.
	s.listControl().SetCursor(2) // now GPT-5 mini
	s.HandleMsg(surfaceHitMsg{ID: highPillID})
	if s.effortPanel().activeTier != effortDefault {
		t.Fatalf("drifted-row effort pill bypassed identity guard: tier=%q", s.effortPanel().activeTier)
	}
	s.HandleMsg(surfaceHitMsg{ID: useBtnID})
	if s.intent != nil {
		t.Fatalf("drifted-row Use button bypassed identity guard: intent=%#v", s.intent)
	}

	// Restore cursor to GPT-5, then drift staged effort without clearing hits -> Use button effort check rejects hit.
	s.listControl().SetCursor(1)
	s.setEffortTier("low")
	s.HandleMsg(surfaceHitMsg{ID: useBtnID})
	if s.intent != nil {
		t.Fatalf("drifted-effort Use button bypassed effort guard: intent=%#v", s.intent)
	}

	// Restore effort, then drift filter without clearing hits -> effort pill filter check rejects hit.
	s.setEffortTier(effortDefault)
	s.filter.SetValue("gpt")
	s.HandleMsg(surfaceHitMsg{ID: highPillID})
	if s.effortPanel().activeTier != effortDefault {
		t.Fatalf("drifted-filter effort pill bypassed filter guard: tier=%q", s.effortPanel().activeTier)
	}
}
