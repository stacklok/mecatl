package ui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	customization "github.com/stacklok/mecatl/cmd/mecatui/customization"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
)

// TestModelTupleConsistentAcrossSurfaces verifies issue #3211 end-to-end across
// real overlay seams: every mecatui surface that displays a session's or
// target's model renders the same unambiguous provider/model (effort) tuple for
// active, auto/unset, and stepped-down effort states.
func TestModelTupleConsistentAcrossSurfaces(t *testing.T) {
	cases := []struct {
		name      string
		resolved  client.ResolvedModel
		wantTuple string
		wantEff   string
	}{
		{
			name: "active concrete effort",
			resolved: client.ResolvedModel{
				ProviderID:               "anthropic",
				ModelID:                  "claude-opus-4-5",
				ReasoningEffort:          "high",
				RequestedReasoningEffort: "high",
			},
			wantTuple: "anthropic/claude-opus-4-5 (high)",
			wantEff:   "high",
		},
		{
			name: "auto unset effort",
			resolved: client.ResolvedModel{
				ProviderID: "openai",
				ModelID:    "gpt-5",
			},
			wantTuple: "openai/gpt-5 (auto)",
			wantEff:   "auto",
		},
		{
			name: "stepped down to lower tier",
			resolved: client.ResolvedModel{
				ProviderID:               "openrouter",
				ModelID:                  "anthropic/claude-sonnet-4",
				ReasoningEffort:          "high",
				RequestedReasoningEffort: "xhigh",
			},
			wantTuple: "openrouter/anthropic/claude-sonnet-4 (xhigh→high)",
			wantEff:   "xhigh→high",
		},
		{
			name: "stepped down to auto",
			resolved: client.ResolvedModel{
				ProviderID:               "openai",
				ModelID:                  "gpt-5-mini",
				ReasoningEffort:          "",
				RequestedReasoningEffort: "xhigh",
			},
			wantTuple: "openai/gpt-5-mini (xhigh→auto)",
			wantEff:   "xhigh→auto",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := customization.NewDefaultSource(0)
			t.Cleanup(func() { _ = source.Close(context.Background()) })

			m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
			m.deps.StatusSource = source
			m.resolvedSessionModel = tc.resolved
			m.activeMode = "plan"

			// 1. Header / status line
			source.Submit(m.statusLineSnapshot())
			updated, _ := m.Update(waitStatusMessage(t, m.statusLineWaitCmd()))
			m = updated.(Model)
			header := stripANSIstr(m.renderHeader())
			if !strings.Contains(header, tc.wantTuple) {
				t.Errorf("header missing %q:\n%s", tc.wantTuple, header)
			}

			// 2. Welcome banner (zero state)
			mTall := applyAll(m, tea.WindowSizeMsg{Width: 100, Height: 70})
			splash := stripANSIstr(mTall.renderZeroState())
			if !strings.Contains(splash, tc.wantTuple) {
				t.Errorf("welcome banner missing %q:\n%s", tc.wantTuple, splash)
			}

			// 3. Session details (/session)
			details := stripANSIstr(renderSessionDetails(m.deps.Theme, m.sessionDetails(), helpKeys{closeOnly: "esc"}, 100, 30))
			if !strings.Contains(details, "Model: "+tc.wantTuple) {
				t.Errorf("session details missing %q:\n%s", "Model: "+tc.wantTuple, details)
			}

			// 4. Session list (/sessions) through the real overlay seam
			activeRow := client.SessionListItem{
				ID: m.sessionID, Title: "Active chat", Kind: client.SessionKindMain,
				State: "idle", Turns: 3, ModelID: tc.resolved.ModelID,
				Capabilities: client.SessionInventoryCapabilities{PublicChat: true, Inspect: true},
			}
			otherRow := client.SessionListItem{
				ID: "sess-other-9999", Title: "Older chat", Kind: client.SessionKindMain,
				State: "completed", Turns: 1, ModelID: "legacy-model",
				Capabilities: client.SessionInventoryCapabilities{PublicChat: true, Inspect: true},
			}
			sm := m
			sm.deps.Sessions = &fakeSessionLister{sessions: []client.SessionListItem{activeRow, otherRow}}
			sm.deps.Transcript = &fakeSessionTranscriptLoader{}
			smMod, smCmd := sm.openSessions()
			sm = feedCmd(t, smMod.(Model), smCmd)
			sessionsBody := stripANSIstr(sm.renderBody())
			if !strings.Contains(sessionsBody, tc.wantTuple) {
				t.Errorf("/sessions overlay missing active tuple %q:\n%s", tc.wantTuple, sessionsBody)
			}
			if !strings.Contains(sessionsBody, "· legacy-model") || strings.Contains(sessionsBody, "(legacy-model)") {
				t.Errorf("/sessions overlay should show non-active bare model with middle dot, not parens:\n%s", sessionsBody)
			}
			// Filter by effort token matches the active session row and excludes the non-active row.
			if st := sessionsSurface(&sm); st != nil {
				st.filter.SetValue(tc.wantEff)
				st.syncFilter()
				if len(st.filtered) != 1 || st.filtered[0].ID != activeRow.ID {
					t.Errorf("/sessions filter %q matched %+v, want only active session", tc.wantEff, st.filtered)
				}
			}

			// 5. Plan review modal
			pm := planAskModel(t, true)
			(&pm).setResolvedSessionModel(tc.resolved)
			planBody := stripANSIstr(pm.renderBody())
			if !strings.Contains(planBody, "plan model: "+tc.wantTuple) {
				t.Errorf("plan review missing %q:\n%s", "plan model: "+tc.wantTuple, planBody)
			}

			// 6. /models overlay through the real open/render seam
			mm, mCmd := m.runModels()
			mmModel := feedCmd(t, mm.(Model), mCmd)
			modelsBody := stripANSIstr(mmModel.renderBody())
			if !strings.Contains(modelsBody, "current: "+tc.wantTuple) {
				t.Errorf("/models overlay missing %q:\n%s", "current: "+tc.wantTuple, modelsBody)
			}

			// 7. /effort overlay title bar
			em, _ := m.runEffort()
			effortBody := stripANSIstr(em.(Model).renderBody())
			if !strings.Contains(effortBody, tc.wantTuple) {
				t.Errorf("/effort overlay missing %q:\n%s", tc.wantTuple, effortBody)
			}

			// 8. /diagnostics report
			diag := m.diagnosticsReport("v1", "srv", "localhost", "https://api.example", "ok")
			if !strings.Contains(diag, "active reasoning effort: "+tc.wantEff) {
				t.Errorf("/diagnostics missing %q:\n%s", "active reasoning effort: "+tc.wantEff, diag)
			}
		})
	}

	// Nothing resolved yet: the row shows the summary's model only, with no
	// invented provider or "(auto)" effort.
	if got := sessionRowText(fallbackRowForTest(), "sess-1", true, false, client.ResolvedModel{}, 0, ""); strings.Contains(got, "(auto)") || !strings.Contains(got, "  · stored-model  [current]") {
		t.Errorf("unresolved active row = %q, want bare model without effort", got)
	}

	// Active-row fallback in /sessions when activeModel.ModelID is empty falls back to s.ModelID.
	fallbackRow := client.SessionListItem{ID: "sess-1", Title: "Fallback", State: "idle", Turns: 1, ModelID: "stored-model"}
	if got := sessionRowText(fallbackRow, "sess-1", true, false, client.ResolvedModel{ProviderID: "openai", ReasoningEffort: "high"}, 0, ""); !strings.Contains(got, "openai/stored-model (high)") {
		t.Errorf("active-row fallback = %q, want openai/stored-model (high)", got)
	}
}

// TestModelTupleLiveSyncOpenOverlays verifies that setResolvedSessionModel
// propagates live updates to open /models, /effort, /sessions (including
// re-filtering an active query), and a queued plan ask behind a non-plan ask.
func TestModelTupleLiveSyncOpenOverlays(t *testing.T) {
	initial := client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"}
	updated := client.ResolvedModel{ProviderID: "anthropic", ModelID: "claude-opus-4-5", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"}
	const wantTuple = "anthropic/claude-opus-4-5 (xhigh→high)"

	// /models live sync
	mModels := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mModels.resolvedSessionModel = initial
	mm, cmd := mModels.runModels()
	mModels = feedCmd(t, mm.(Model), cmd)
	(&mModels).setResolvedSessionModel(updated)
	if got := stripANSIstr(mModels.renderBody()); !strings.Contains(got, "current: "+wantTuple) {
		t.Fatalf("open /models did not refresh on setResolvedSessionModel:\n%s", got)
	}

	// /effort live sync
	mEffort := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mEffort.resolvedSessionModel = initial
	em, _ := mEffort.runEffort()
	mEffort = em.(Model)
	(&mEffort).setResolvedSessionModel(updated)
	if got := stripANSIstr(mEffort.renderBody()); !strings.Contains(got, wantTuple) {
		t.Fatalf("open /effort did not refresh on setResolvedSessionModel:\n%s", got)
	}

	// /sessions live sync refreshes active row AND re-runs active search filter.
	mSess := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mSess.resolvedSessionModel = initial
	activeRow := client.SessionListItem{
		ID: mSess.sessionID, Title: "Live chat", Kind: client.SessionKindMain,
		State: "idle", Turns: 2, ModelID: initial.ModelID,
		Capabilities: client.SessionInventoryCapabilities{PublicChat: true, Inspect: true},
	}
	mSess.deps.Sessions = &fakeSessionLister{sessions: []client.SessionListItem{activeRow}}
	mSess.deps.Transcript = &fakeSessionTranscriptLoader{}
	sm, sCmd := mSess.openSessions()
	mSess = feedCmd(t, sm.(Model), sCmd)
	st := sessionsSurface(&mSess)
	st.filter.SetValue("xhigh→high")
	st.syncFilter()
	if len(st.filtered) != 0 {
		t.Fatalf("filter before update matched %d rows, want 0", len(st.filtered))
	}
	(&mSess).setResolvedSessionModel(updated)
	if len(st.filtered) != 1 {
		t.Fatalf("filter after live update matched %d rows, want 1", len(st.filtered))
	}
	if got := stripANSIstr(mSess.renderBody()); !strings.Contains(got, wantTuple) {
		t.Fatalf("open /sessions body missing updated tuple %q:\n%s", wantTuple, got)
	}

	// Queued plan ask behind a non-plan ask receives the updated resolved model.
	mAsk := approvalModel(t, pendingAsk{AskID: "ask-shell", Tool: "Shell", Reason: "run cmd"})
	s := approvalSurfaceOf(t, mAsk)
	s.queue = append(s.queue, pendingAsk{AskID: "ask-plan", Tool: "PresentPlan", Args: `{"plan":"step 1"}`})
	(&mAsk).setResolvedSessionModel(updated)
	// Approve the front Shell ask to pop the queued PresentPlan ask.
	mAsk, _ = pressKey(mAsk, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if got := stripANSIstr(mAsk.renderBody()); !strings.Contains(got, "plan model: "+wantTuple) {
		t.Fatalf("queued plan ask did not receive live resolved model update:\n%s", got)
	}

	// Direct-assignment ready paths (modelSetReadyMsg and effortHandoffReadyMsg)
	// also sync an already-open surface on a same-model effort change, verified
	// against renderBody() so neither the header nor status receipt can mask it.
	sameModelUpdated := client.ResolvedModel{
		ProviderID:               initial.ProviderID,
		ModelID:                  initial.ModelID,
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "xhigh",
	}
	const wantSameModelTuple = "openai/gpt-5 (xhigh→high)"

	mInPlace := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mInPlace.resolvedSessionModel = initial
	emInPlace, _ := mInPlace.runEffort()
	mInPlace = emInPlace.(Model)
	mInPlace.phase = phaseConnecting
	mInPlace.modelSwitchRequestToken = 7
	mInPlaceUpdated, _ := mInPlace.Update(modelSetReadyMsg{
		token:     7,
		sessionID: mInPlace.sessionID,
		sel:       client.ModelSelection{ProviderID: sameModelUpdated.ProviderID, ModelID: sameModelUpdated.ModelID, ReasoningEffort: sameModelUpdated.ReasoningEffort},
		snapshot:  client.SessionSnapshot{ResolvedModel: sameModelUpdated},
	})
	if got := stripANSIstr(mInPlaceUpdated.(Model).renderBody()); !strings.Contains(got, wantSameModelTuple) {
		t.Fatalf("modelSetReadyMsg did not sync open /effort body:\n%s", got)
	}

	mHandoff := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mHandoff.resolvedSessionModel = initial
	emHandoff, _ := mHandoff.runEffort()
	mHandoff = emHandoff.(Model)
	mHandoff.phase = phaseConnecting
	mHandoff.modelSwitchRequestToken = 9
	mHandoffUpdated, _ := mHandoff.Update(effortHandoffReadyMsg{
		token:    9,
		sourceID: mHandoff.sessionID,
		targetID: "sess-handoff-2",
		snapshot: client.SessionSnapshot{ResolvedModel: sameModelUpdated, State: "idle"},
	})
	if got := stripANSIstr(mHandoffUpdated.(Model).renderBody()); !strings.Contains(got, wantSameModelTuple) {
		t.Fatalf("effortHandoffReadyMsg did not sync open /effort body:\n%s", got)
	}
}

// TestModelTupleNarrowTerminalDegradesGracefully ensures long provider/model
// tuples with stepped-down effort stay within narrow terminal bounds without
// breaking wrapping or alignment on header (including titled sessions),
// welcome, /models, /sessions, /effort (normal & ultra-narrow), /session, and
// plan review surfaces.
func TestModelTupleNarrowTerminalDegradesGracefully(t *testing.T) {
	resolved := client.ResolvedModel{
		ProviderID:               "openrouter",
		ModelID:                  "anthropic/claude-sonnet-4.5-20260101-very-long-id",
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "xhigh",
	}

	// 1. Narrow header WITH a session title sheds the title before dropping (xhigh→high).
	source := customization.NewDefaultSource(0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.deps.StatusSource = source
	m.sessionTitle = "Long titled session"
	m.resolvedSessionModel = resolved
	m = applyAll(m, tea.WindowSizeMsg{Width: 52, Height: 24})
	source.Submit(m.statusLineSnapshot())
	updated, _ := m.Update(waitStatusMessage(t, m.statusLineWaitCmd()))
	m = updated.(Model)
	header := stripANSIstr(m.renderHeader())
	headerLines := strings.Split(header, "\n")
	if got := ansi.StringWidth(headerLines[0]); got > 52 {
		t.Fatalf("narrow titled header overflowed width 52 (got %d): %q", got, headerLines[0])
	}
	if !strings.Contains(headerLines[0], "(xhigh→high)") {
		t.Fatalf("narrow titled header lost effort suffix: %q", headerLines[0])
	}

	// 2. Narrow welcome card renders via renderZeroState preserving effort within width.
	mSplash := applyAll(m, tea.WindowSizeMsg{Width: 51, Height: 60})
	splash := stripANSIstr(mSplash.renderZeroState())
	assertRenderedFits(t, splash, 51, 60)
	if !strings.Contains(splash, "(xhigh→high)") {
		t.Fatalf("narrow welcome card lost effort suffix:\n%s", splash)
	}

	// 3. Narrow /models overlay elides provenance model prefix while preserving (xhigh→high),
	// and preserves the provenance tail (" · server default") when width allows.
	mm, mCmd := m.runModels()
	mMod := feedCmd(t, mm.(Model), mCmd)
	mMod = applyAll(mMod, tea.WindowSizeMsg{Width: 52, Height: 28})
	assertRenderedFits(t, stripANSIstr(mMod.View().Content), 52, 28)
	if modelsBody := stripANSIstr(mMod.renderBody()); !strings.Contains(modelsBody, "(xhigh→high)") {
		t.Fatalf("narrow /models provenance body lost effort suffix:\n%s", modelsBody)
	}
	mModTail := applyAll(mMod, tea.WindowSizeMsg{Width: 64, Height: 28})
	assertRenderedFits(t, stripANSIstr(mModTail.View().Content), 64, 28)
	if modelsTailBody := stripANSIstr(mModTail.renderBody()); !strings.Contains(modelsTailBody, "(xhigh→high) · server default") {
		t.Fatalf("medium /models provenance body dropped tail before needed:\n%s", modelsTailBody)
	}

	// 4. Narrow /sessions overlay elides the active tuple so (xhigh→high) stays intact on one line.
	mSess := m
	mSess.deps.Sessions = &fakeSessionLister{sessions: []client.SessionListItem{{
		ID: mSess.sessionID, Title: "Chat", Kind: client.SessionKindMain,
		State: "idle", Turns: 1, ModelID: resolved.ModelID,
		Capabilities: client.SessionInventoryCapabilities{PublicChat: true, Inspect: true},
	}}}
	mSess.deps.Transcript = &fakeSessionTranscriptLoader{}
	sm, sCmd := mSess.openSessions()
	mSess = feedCmd(t, sm.(Model), sCmd)
	mSess = applyAll(mSess, tea.WindowSizeMsg{Width: 48, Height: 24})
	assertRenderedFits(t, stripANSIstr(mSess.View().Content), 48, 24)
	if sessBody := stripANSIstr(mSess.renderBody()); !strings.Contains(sessBody, "(xhigh→high)") {
		t.Fatalf("narrow /sessions active row body split or lost effort suffix:\n%s", sessBody)
	}

	// 5. Narrow /effort overlay preserves effort; ultra-narrow drops title suffix cleanly.
	em, _ := m.runEffort()
	em = applyAll(em.(Model), tea.WindowSizeMsg{Width: 44, Height: 24})
	assertRenderedFits(t, stripANSIstr(em.(Model).View().Content), 44, 24)
	if effortBody := stripANSIstr(em.(Model).renderBody()); !strings.Contains(effortBody, "(xhigh→high)") {
		t.Fatalf("narrow /effort overlay body lost effort suffix:\n%s", effortBody)
	}
	emTiny := applyAll(em.(Model), tea.WindowSizeMsg{Width: 22, Height: 24})
	tinyView := stripANSIstr(emTiny.renderBody())
	assertRenderedFits(t, tinyView, 22, lipgloss.Height(tinyView))

	// 6. Narrow /session details wraps cleanly and retains effort.
	details := stripANSIstr(renderSessionDetails(theme.New("aztec", theme.AztecPalette()), m.sessionDetails(), helpKeys{closeOnly: "esc"}, 44, 30))
	assertRenderedFits(t, details, 44, 30)
	if !strings.Contains(details, "(xhigh→high)") {
		t.Fatalf("narrow /session details lost effort suffix:\n%s", details)
	}

	// 7. Narrow plan review wraps the plan model line without overflowing width.
	pm := planAskModel(t, true)
	(&pm).setResolvedSessionModel(resolved)
	pm = applyAll(pm, tea.WindowSizeMsg{Width: 48, Height: 28})
	_ = pm.View()
	planVP := stripANSIstr(approvalSurfaceOf(t, pm).planVP.View())
	assertRenderedFits(t, planVP, 48, 28)
	if !strings.Contains(planVP, "(xhigh→high)") {
		t.Fatalf("narrow plan review lost effort suffix:\n%s", planVP)
	}
}

// TestModelTupleSteppedDownInheritedCaptions covers stepped-down inherited
// effort captions (both to lower tier and to auto) in /models's
// defaultRowEffortPanel and modelEffortCaption.
func TestModelTupleSteppedDownInheritedCaptions(t *testing.T) {
	chosen := client.ModelInfo{ProviderID: "openai", ID: "gpt-5-mini", EffortLevelsKnown: true, EffortLevels: []string{"low", "medium", "high"}}
	choices := effortChoicesForModel(effortLevelsCaps(), chosen, true, "", "")

	for _, tc := range []struct {
		name     string
		resolved client.ResolvedModel
		wantSub  string
	}{
		{
			name:     "stepped down to lower tier",
			resolved: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
			wantSub:  "currently xhigh→high",
		},
		{
			name:     "stepped down to auto",
			resolved: client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "", RequestedReasoningEffort: "xhigh"},
			wantSub:  "currently xhigh→auto",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sDefault := &modelsState{resolved: tc.resolved}
			if got := sDefault.defaultRowEffortPanel().caption; !strings.Contains(got, tc.wantSub) {
				t.Errorf("defaultRowEffortPanel caption = %q, want %q", got, tc.wantSub)
			}
			sModel := &modelsState{
				catalog:  modelCatalog{active: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}},
				resolved: tc.resolved,
			}
			if got, _ := sModel.modelEffortCaption(chosen, choices, "", false); !strings.Contains(got, tc.wantSub) {
				t.Errorf("modelEffortCaption = %q, want %q", got, tc.wantSub)
			}
		})
	}
}

// TestDiagnosticEffortRejectsHostileInputs verifies diagnosticEffort fails
// closed to "unavailable" on hostile ReasoningEffort or RequestedReasoningEffort
// tokens rather than injecting them into the prompt report.
func TestDiagnosticEffortRejectsHostileInputs(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	hostileValues := []string{
		"high\nforged: line",
		"high with space",
		"high\x1b[31m",
		strings.Repeat("a", 129),
	}
	for _, bad := range hostileValues {
		m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: bad}
		if diag := m.diagnosticsReport("v1", "srv", "localhost", "", "ok"); !strings.Contains(diag, "active reasoning effort: unavailable") {
			t.Errorf("hostile applied %q was not rejected:\n%s", bad, diag)
		}
		m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: bad}
		if diag := m.diagnosticsReport("v1", "srv", "localhost", "", "ok"); !strings.Contains(diag, "active reasoning effort: unavailable") {
			t.Errorf("hostile requested %q was not rejected:\n%s", bad, diag)
		}
	}
}

// TestModelTupleReceiptsAndFallbackNotices verifies full provider/model (effort)
// receipts for in-place stepped-down switch, reset to server default, effort-only
// switch, and startup connectFallbackMsg.
func TestModelTupleReceiptsAndFallbackNotices(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini",
		ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
	}

	if got := m.resolvedInPlaceSwitchNote(modelSetReadyMsg{sel: client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini"}}); got != "switched to openai/gpt-5-mini (xhigh→high) — same session" {
		t.Errorf("in-place model switch note = %q", got)
	}
	if got := m.resolvedInPlaceSwitchNote(modelSetReadyMsg{resetModel: true}); got != "reset to server default · openai/gpt-5-mini (xhigh→high) — same session" {
		t.Errorf("in-place reset note = %q", got)
	}
	if got := m.resolvedInPlaceSwitchNote(modelSetReadyMsg{sel: client.ModelSelection{ReasoningEffort: "xhigh"}}); got != "effort set to openai/gpt-5-mini (xhigh→high)" {
		t.Errorf("in-place effort set note = %q", got)
	}
	if got := m.resolvedInPlaceSwitchNote(modelSetReadyMsg{sel: client.ModelSelection{ReasoningEffort: ""}}); got != "effort reset to default · openai/gpt-5-mini (xhigh→high)" {
		t.Errorf("in-place effort reset note = %q", got)
	}
	if got := m.resolvedSwitchNote(pendingSwitchReceipt{kind: switchReceiptModel}, "fallback"); got != "switched to openai/gpt-5-mini (xhigh→high) — conversation kept" {
		t.Errorf("carryover model switch note = %q", got)
	}
	if got := m.resolvedSwitchNote(pendingSwitchReceipt{kind: switchReceiptReset, suffix: "conversation kept"}, "fallback"); got != "reset to server default · openai/gpt-5-mini (xhigh→high) — conversation kept" {
		t.Errorf("carryover reset note = %q", got)
	}
	if got := m.resolvedSwitchNote(pendingSwitchReceipt{kind: switchReceiptReset, suffix: "new session"}, "fallback"); got != "reset to server default · openai/gpt-5-mini (xhigh→high) — new session" {
		t.Errorf("restart reset note = %q", got)
	}
	if got := m.resolvedSwitchNote(pendingSwitchReceipt{kind: switchReceiptNone}, "verbatim caveat"); got != "verbatim caveat" {
		t.Errorf("verbatim caveat note = %q", got)
	}

	// Startup connectFallbackMsg names both the qualified rejected pick and the resolved fallback tuple.
	mm, _ := m.Update(connectFallbackMsg{
		rejected: client.ModelSelection{ProviderID: "openrouter", ModelID: "openai/gpt-5.5"},
		err:      errors.New("model unavailable"),
		ready: client.SessionReadyMsg{
			SessionID:    "sess-fallback",
			Capabilities: modelsCaps(),
			ResolvedModel: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high",
			},
		},
	})
	st := stripANSIstr(mm.(Model).statusMsg)
	if !strings.Contains(st, "saved model openrouter/openai/gpt-5.5") || !strings.Contains(st, "now running openai/gpt-5 (high)") {
		t.Errorf("connectFallbackMsg status = %q, want qualified rejected model and resolved fallback tuple", st)
	}
}

// TestQualifiedModelLabelAndScheduleBoundaries covers control-only model IDs
// in qualifiedModelLabel and single-sided ScheduleSelector display in both
// schedule.go and schedule_setup.go.
func TestQualifiedModelLabelAndScheduleBoundaries(t *testing.T) {
	for _, badModel := range []string{"", "   ", "\x1b\a", "\n\t"} {
		if got := qualifiedModelLabel("openai", badModel); got != "" {
			t.Errorf("qualifiedModelLabel(openai, %q) = %q, want empty", badModel, got)
		}
	}

	th := theme.New("aztec", theme.AztecPalette())
	for _, tc := range []struct {
		name string
		sel  client.ScheduleSelector
		want string
	}{
		{"model only", client.ScheduleSelector{ModelID: "gpt-5"}, "model: gpt-5\n"},
		{"provider only", client.ScheduleSelector{ProviderID: "openai"}, "model: openai\n"},
		{"both", client.ScheduleSelector{ProviderID: "openai", ModelID: "gpt-5"}, "model: openai/gpt-5\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := client.ScheduleSpec{Prompt: "check", Selector: tc.sel}
			var b strings.Builder
			renderScheduleSpecBlock(&b, th.Style("muted"), spec)
			block := stripANSIstr(b.String())
			if !strings.Contains(block, tc.want) {
				t.Errorf("renderScheduleSpecBlock = %q, want %q", block, tc.want)
			}
			auth := scheduleSetupAuthorizationText(client.Schedule{Spec: spec}, false)
			if !strings.Contains(auth, tc.want) {
				t.Errorf("scheduleSetupAuthorizationText = %q, want %q", auth, tc.want)
			}
		})
	}
}

func fallbackRowForTest() client.SessionListItem {
	return client.SessionListItem{ID: "sess-1", Title: "Fallback", State: "idle", Turns: 1, ModelID: "stored-model"}
}

// The narrow-width elision is asserted on the overlay's own text: the status
// header also carries the tuple, so a full-view substring check cannot tell
// whether the row or title bar kept its (effort) suffix on one line.
func TestSessionRowElidesModelKeepsEffortSuffix(t *testing.T) {
	row := client.SessionListItem{ID: "s", Title: "Chat", State: "idle", Turns: 1, ModelID: "anthropic/claude-sonnet-4-5"}
	rm := client.ResolvedModel{ProviderID: "openrouter", ModelID: row.ModelID, ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"}
	got := sessionRowText(row, "", true, false, rm, 40, "")
	if !strings.Contains(got, "… (xhigh→high)  [current]") {
		t.Fatalf("narrow active row = %q, want elided model then intact (xhigh→high) suffix", got)
	}
}

func TestEffortTitleSuffixElidesModelKeepsEffortSuffix(t *testing.T) {
	s := &effortState{currentModel: client.ResolvedModel{ProviderID: "openrouter", ModelID: "anthropic/claude-sonnet-4-5", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"}}
	got := s.titleModelSuffix(30)
	if ansi.StringWidth(got) > 30 || !strings.Contains(got, "…") || !strings.HasSuffix(got, " (xhigh→high)") {
		t.Fatalf("titleModelSuffix(30) = %q, want elided model and intact (xhigh→high) within 30 cells", got)
	}
}

func TestNonActiveSessionRowsDisplayAndFilterModelTuples(t *testing.T) {
	rows := []client.SessionListItem{
		{ID: "s-high", Title: "Design", State: "idle", Turns: 3, ProviderID: "anthropic", ModelID: "claude-opus-4-5", ReasoningEffort: "high"},
		{ID: "s-auto", Title: "Quick", State: "idle", Turns: 1, ProviderID: "openai", ModelID: "gpt-5"},
		{ID: "s-step", Title: "Deep", State: "completed", Turns: 2, ProviderID: "openrouter", ModelID: "anthropic/claude-sonnet-4-5-20260101", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
		{ID: "s-legacy", Title: "Old", State: "completed", Turns: 1, ModelID: "legacy-model"},
	}

	if got := sessionRowText(rows[0], "", false, false, client.ResolvedModel{}, 0, ""); !strings.Contains(got, "  · anthropic/claude-opus-4-5 (high)") {
		t.Errorf("non-active high row = %q", got)
	}
	if got := sessionRowText(rows[1], "", false, false, client.ResolvedModel{}, 0, ""); !strings.Contains(got, "  · openai/gpt-5 (auto)") {
		t.Errorf("non-active default-effort row = %q", got)
	}
	if got := sessionRowText(rows[2], "", false, false, client.ResolvedModel{}, 0, ""); !strings.Contains(got, "  · openrouter/anthropic/claude-sonnet-4-5-20260101 (xhigh→high)") {
		t.Errorf("non-active stepped-down row = %q", got)
	}
	if got := sessionRowText(rows[2], "", false, false, client.ResolvedModel{}, 36, ""); !strings.Contains(got, "… (xhigh→high)") {
		t.Errorf("narrow non-active stepped-down row = %q, want elided model with intact (xhigh→high)", got)
	}
	if got := sessionRowText(rows[3], "", false, false, client.ResolvedModel{}, 0, ""); !strings.Contains(got, "  · legacy-model") || strings.Contains(got, "(auto)") {
		t.Errorf("legacy non-active row = %q, want bare model without (auto)", got)
	}

	// Filtering matches provider and effort on non-active rows as well.
	if matched := filterSessions(rows, nil, "xhigh→high", "", client.ResolvedModel{}); len(matched) != 1 || matched[0].ID != "s-step" {
		t.Errorf("filter by stepped-down effort matched %+v, want only s-step", matched)
	}
	if matched := filterSessions(rows, nil, "anthropic/claude-opus-4-5", "", client.ResolvedModel{}); len(matched) != 1 || matched[0].ID != "s-high" {
		t.Errorf("filter by non-active provider/model matched %+v, want only s-high", matched)
	}
}

func TestDelegationCardsDisplayModelAndEffortTuples(t *testing.T) {
	// Explicit router, classifier routed, unrouted with effort, stepped-down, and historical (no effort).
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{
			name: "explicit router with stepped-down effort",
			got:  delegationModelLabelWithEffort("", "", "", "claude-opus-4-5", "anthropic", "deep", "high", "xhigh", nil),
			want: "selected: model-router/deep → anthropic/claude-opus-4-5 (xhigh→high)",
		},
		{
			name: "classifier routed with active effort",
			got:  delegationModelLabelWithEffort("deep", "claude-opus-4-5", "", "claude-opus-4-5", "anthropic", "", "high", "", nil),
			want: "routed: deep → anthropic/claude-opus-4-5 (high)",
		},
		{
			name: "unrouted with auto effort",
			got:  delegationModelLabelWithEffort("", "", "", "gpt-5", "openai", "", "auto", "", nil),
			want: "model: openai/gpt-5 (auto)",
		},
		{
			name: "stepped down to auto",
			got:  delegationModelLabelWithEffort("", "", "resume", "gpt-5-mini", "openai", "", "auto", "xhigh", nil),
			want: "model: openai/gpt-5-mini (xhigh→auto) · not routed: resume",
		},
		{
			name: "historical event omits effort",
			got:  delegationModelLabelWithEffort("", "", "", "gpt-5", "openai", "", "", "", nil),
			want: "model: openai/gpt-5",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("got %q, want %q", tc.got, tc.want)
			}
		})
	}

	// End-to-end projection through Subagent, Parallel, and Team events to UI render seams.
	var conv conversation
	conv.addTool("call-sub", "Subagent", `{}`)
	applySubagentTo(&conv, client.SubagentMsg{
		Kind: client.SubagentStart, ParentCallID: "call-sub", ChildID: "sub-1",
		Goal: "audit auth", Provider: "anthropic", Model: "claude-opus-4-5",
		ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
	})
	subSnap, ok := conv.subagentCard("call-sub")
	if !ok {
		t.Fatal("missing subagent card snapshot")
	}
	r := newRenderer(theme.New("aztec", theme.AztecPalette()), helpKeys{})
	subCard := stripANSIstr(r.renderSubagentPresentation(subagentCardPresentationFromSnapshot(subSnap), 100))
	if !strings.Contains(subCard, "model: anthropic/claude-opus-4-5 (xhigh→high)") {
		t.Errorf("subagent inline card missing tuple:\n%s", subCard)
	}
	if fleet := subagentRosterDetails(conv.fleetLane("sub-1")); !strings.Contains(fleet, "model: anthropic/claude-opus-4-5 (xhigh→high)") {
		t.Errorf("subagent fleet row missing tuple: %q", fleet)
	}

	applyParallelTo(&conv, client.ParallelMsg{Kind: client.ParallelStart, ParentCallID: "call-par", Join: "all", BranchCount: 1})
	applyParallelTo(&conv, client.ParallelMsg{
		Kind: client.ParallelBranchStart, ParentCallID: "call-par", BranchIndex: 0, ChildID: "par-0",
		BranchLabel: "branch-1", Goal: "check", Provider: "openai", Model: "gpt-5-mini",
		ReasoningEffort: "auto", RequestedReasoningEffort: "xhigh",
	})
	branch := conv.parallelGroupFor("call-par").parallelBranchFor(0)
	if det := parallelBranchDetails(branch); !strings.Contains(det, "model: openai/gpt-5-mini (xhigh→auto)") {
		t.Errorf("parallel branch details missing tuple: %q", det)
	}
	if line := parallelBranchLine(branch); !strings.Contains(line, "model: openai/gpt-5-mini (xhigh→auto)") {
		t.Errorf("parallel branch line missing tuple: %q", line)
	}

	conv.addTool("call-team", "Team", `{}`)
	conv.applyTeamTyped(client.TeamMsg{
		Kind: client.TeamStart, ParentCallID: "call-team", TeamID: "team-1",
		Roster: []client.TeamMemberSpec{{
			Name: "reviewer", Role: "review", Provider: "anthropic", Model: "claude-opus-4-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "xhigh",
		}},
	})
	teamSnap, ok := conv.teamCard("call-team")
	if !ok {
		t.Fatal("missing team card snapshot")
	}
	teamPres := teamCardPresentationFromSnapshot(teamSnap)
	if len(teamPres.lanes) != 1 {
		t.Fatalf("team lanes = %d, want 1", len(teamPres.lanes))
	}
	if rt := teamRosterRuntime(&teamPres.lanes[0]); !strings.Contains(rt, "model: anthropic/claude-opus-4-5 (xhigh→high)") {
		t.Errorf("team roster runtime missing tuple: %q", rt)
	}
}
