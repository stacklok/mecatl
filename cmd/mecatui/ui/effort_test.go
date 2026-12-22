package ui

import (
	"context"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

// Tests for the /effort picker: a tiny SELECTING enum overlay that
// FORK-RESUMES the session onto a peer at the chosen reasoning-effort tier
// — enter applies DIRECTLY (no confirm step) and the transcript SURVIVES.
// Renders purely from client state (no proto in ui).

// pressEffortKey routes a key through Model.Update while the picker owns input.
func pressEffortKey(t *testing.T, m Model, msg tea.KeyPressMsg) Model {
	t.Helper()
	if m.modal == nil {
		t.Fatal("effort input requires an open modal")
	}
	mm, _ := m.Update(msg)
	return mm.(Model)
}

// TestF7OpensEffortPicker proves the replacement shortcut reaches the effort
// operation through the normal idle-key reducer.
func TestF7OpensEffortPicker(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyF7})
	m = mm.(Model)
	if m.modal == nil {
		t.Fatalf("f7 left effort view = %v, want an effort modal", m.modal)
	}
}

// TestRunEffortOpensPicker asserts runEffort opens the picker, blurs the input, and
// renders the enum rows (no RPC — the enum is fixed and client-owned).
func TestRunEffortOpensPicker(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, cmd := m.runEffort()
	m = mm.(Model)
	if m.modal == nil {
		t.Fatalf("view = %v, want an effort modal", m.modal)
	}
	if m.prompt.Focused() {
		t.Error("opening the picker should blur the textarea")
	}
	_ = cmd
	out := stripANSIstr(m.View().Content)
	for _, tier := range effortTiers {
		if !strings.Contains(out, tier) {
			t.Errorf("picker missing the %q tier row:\n%s", tier, out)
		}
	}
	if !strings.Contains(out, "Reasoning effort") {
		t.Errorf("picker missing the title:\n%s", out)
	}
}

// TestEffortPickerWarnsOnNoReasoningModel: when the CURRENT effective
// model is KNOWN (in the loaded inventory) to lack reasoning support, the picker shows
// a degrade warning — so a user who restarts for an unattainable tier is acknowledged
// in the UI, not only the server log. A reasoning-capable model shows NO warning, and
// an UNKNOWN model (not in the inventory) is silent (fail-open).
func TestEffortPickerWarnsOnNoReasoningModel(t *testing.T) {
	const warn = "no reasoning support"

	// (1) Known no-reasoning model → warning.
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.modelCatalog.models = []client.ModelInfo{
		{ID: "no-reason", ProviderID: "openai", DisplayName: "No Reason", Reasoning: false},
	}
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "no-reason"}
	mm, _ := m.runEffort()
	m = mm.(Model)
	out := stripANSIstr(m.View().Content)
	if !strings.Contains(out, warn) {
		t.Errorf("a known no-reasoning model must warn in the picker:\n%s", out)
	}

	// (2) Reasoning-capable model → no warning.
	m2 := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m2.modelCatalog.models = []client.ModelInfo{
		{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", Reasoning: true},
	}
	m2.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"}
	mm2, _ := m2.runEffort()
	if got := stripANSIstr(mm2.(Model).View().Content); strings.Contains(got, warn) {
		t.Errorf("a reasoning-capable model must NOT warn:\n%s", got)
	}

	// (3) Unknown model (not in inventory) → silent (fail-open).
	m3 := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m3.modelCatalog.models = nil
	m3.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "mystery"}
	mm3, _ := m3.runEffort()
	if got := stripANSIstr(mm3.(Model).View().Content); strings.Contains(got, warn) {
		t.Errorf("an unknown model must be silent (fail-open):\n%s", got)
	}
}

// TestRunEffortGatedWithoutModelSelection asserts the picker is a no-op when model
// selection is unavailable (the effort only matters with a selectable model).
func TestRunEffortGatedWithoutModelSelection(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, client.Capabilities{ModelSelection: false}, client.ModelSelection{})
	mm, _ := m.runEffort()
	m = mm.(Model)
	if m.modal != nil {
		t.Fatalf("without ModelSelection the picker must stay closed, view = %v", m.modal)
	}
}

// TestEffortCursorStartsOnCurrent asserts the cursor opens on the CURRENT effective
// effort row (so the active tier is pre-selected), not always at the top.
func TestEffortCursorStartsOnCurrent(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel.ReasoningEffort = "high"
	mm, _ := m.runEffort()
	m = mm.(Model)
	// effortTiers = [default auto low medium high xhigh max] → "high" is index 4.
	if m.modal.(*effortState).list.Cursor() != 4 {
		t.Fatalf("cursor = %d, want 4 (the current 'high' row)", m.modal.(*effortState).list.Cursor())
	}
}

// TestEffortNavBounds asserts arrow nav is clamped to [0, len-1].
func TestEffortNavBounds(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, _ := m.runEffort()
	m = mm.(Model)
	// Up at the top stays at 0.
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.modal.(*effortState).list.Cursor() != 0 {
		t.Fatalf("up at top = %d, want 0", m.modal.(*effortState).list.Cursor())
	}
	// Down past the bottom clamps at len-1.
	for i := 0; i < len(effortTiers)+3; i++ {
		m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if m.modal.(*effortState).list.Cursor() != len(effortTiers)-1 {
		t.Fatalf("down past bottom = %d, want %d", m.modal.(*effortState).list.Cursor(), len(effortTiers)-1)
	}
}

// TestEffortEscCloses asserts esc closes the picker.
func TestEffortEscCloses(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, _ := m.runEffort()
	m = mm.(Model)
	mm, _, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEsc})
	if !handled {
		t.Fatal("esc should be handled by the open picker")
	}
	if mm.(Model).modal != nil {
		t.Error("esc should close the picker")
	}
}

// TestEffortPickForksDirectly is the load-bearing behavioural test: it
// opens the picker, moves to a real tier, presses enter ONCE, and asserts the
// switchEffort fork-resume handoff fired DIRECTLY — no confirm step — with the
// selection synchronously applied (model preserved, effort changed, recorded as
// the explicit this-session pick), the overlay dismissed, and the phase driven to
// connecting. The fork carries ONLY the effort delta (the source id + effort); the
// model is preserved on the fork (never sent).
func TestEffortPickForksDirectly(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	// newModelsModel delivered openai/gpt-5 as the effective model — that is what the
	// effort change must PRESERVE.
	conv := m.deps.Session.(*fakeConv)

	mm, _ := m.runEffort()
	m = mm.(Model)
	// Move to "high" (index 4) and press enter — this applies DIRECTLY (no confirm).
	for range 4 {
		m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	if !handled {
		t.Fatal("enter should be handled by the open picker")
	}

	// Effort-only selection keeps ProviderID/ModelID unpinned when the user never
	// picked an explicit model via /models.
	want := client.ModelSelection{ReasoningEffort: "high"}
	if m.createModelSelection != want {
		t.Fatalf("createModelSelection = %+v, want %+v (effort-only, model unpinned)", m.createModelSelection, want)
	}
	if m.pickedThisSession != want {
		t.Fatalf("pickedThisSession = %+v, want %+v", m.pickedThisSession, want)
	}
	// The overlay is dismissed (no confirm step) and the session is mid-switch.
	if m.modal != nil {
		t.Errorf("the switch should dismiss the effort overlay, view = %v", m.modal)
	}
	if m.phase != phaseConnecting {
		t.Errorf("the switch should drive phaseConnecting, got %v", m.phase)
	}
	// Run the fork cmd batch: ForkSession carries the SOURCE id + the effort ONLY.
	m = feedCmd(t, m, cmd)
	if conv.forkedFrom != "sess-test-0001" {
		t.Fatalf("forkedFrom = %q, want the source session sess-test-0001", conv.forkedFrom)
	}
	if conv.forkedEffort != "high" {
		t.Fatalf("forkedEffort = %q, want high", conv.forkedEffort)
	}
	// The source session is closed once (best-effort, after a successful fork).
	if got := conv.closed(); len(got) != 1 || got[0] != "sess-test-0001" {
		t.Fatalf("closed = %v, want [sess-test-0001] (source closed once after the fork)", got)
	}
	// The pick is persisted per-workspace (the effort rides the selection).
	if store.saves < 1 || store.lastSel != want {
		t.Fatalf("store: saves=%d lastSel=%+v, want >=1 / %+v", store.saves, store.lastSel, want)
	}
}

// TestEffortPickPreservesTranscript is the HEADLINE regression guard against
// re-introducing resetSession: a fork-resume must leave m.conv (the
// conversation transcript) UNCHANGED across the switch + the SessionReadyMsg
// rebind — the fork carries the conversation server-side, so the client must NOT
// wipe it. Asserts the transcript, the session-id rebind to the fork id, and the
// effective-model refresh from the refetch.
func TestEffortPickPreservesTranscript(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	// The fork's GetSession refetch echoes the resolved model at the new effort.
	conv.resolvedModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
	// Stage a transcript: a user block + an assistant block (the fork must keep both).
	m.conv.addUser("what is the plan?")
	m.conv.startAssistant()
	m.conv.appendAssistant("the plan is …")
	before := m.conv

	mm, _ := m.runEffort()
	m = mm.(Model)
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // low (index 1)
	mm, cmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	// The transcript is UNTOUCHED by the handoff itself.
	if len(m.conv.testBlocks()) != len(before.testBlocks()) {
		t.Fatalf("transcript blocks = %d after the handoff, want %d (fork must not wipe it)", len(m.conv.testBlocks()), len(before.testBlocks()))
	}
	m = feedCmd(t, m, cmd)
	// After the fork + SessionReadyMsg: the transcript is STILL unchanged …
	if len(m.conv.testBlocks()) != len(before.testBlocks()) {
		t.Fatalf("transcript blocks = %d after the fork, want %d (regression: resetSession re-introduced?)", len(m.conv.testBlocks()), len(before.testBlocks()))
	}
	if !reflect.DeepEqual(m.conv.testBlocks(), before.testBlocks()) {
		t.Errorf("typed scrollback snapshots changed across the fork")
	}
	// … the session id rebinds to the fork id …
	if m.sessionID != "sess-fork-1" {
		t.Errorf("sessionID = %q, want the fork id sess-fork-1", m.sessionID)
	}
	// … the source is closed exactly once …
	if got := conv.closed(); len(got) != 1 || got[0] != "sess-test-0001" {
		t.Errorf("closed = %v, want [sess-test-0001]", got)
	}
	// … and the effective model updates from the refetch (the new effort echo drives
	// the header suffix + the /effort cursor ●).
	if m.resolvedSessionModel.ReasoningEffort != "high" {
		t.Errorf("resolvedSessionModel.ReasoningEffort = %q, want high (from the fork's GetSession refetch)", m.resolvedSessionModel.ReasoningEffort)
	}
	if m.phase != phaseIdle {
		t.Errorf("phase = %v, want phaseIdle (the fork's SessionReadyMsg rebinds idle)", m.phase)
	}
}

// TestEffortPickFailureLeavesSourceOpen asserts the recoverable failure path:
// a failed fork does NOT close the source session — the old session is still
// the user's live one — and the recoverable reducer leaves the app idle with
// enter-to-retry armed.
func TestEffortPickFailureLeavesSourceOpen(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.forkErr = context.DeadlineExceeded

	mm, _ := m.runEffort()
	m = mm.(Model)
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // low
	mm, cmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	m = feedCmd(t, m, cmd)
	// The recoverable reducer fired (NOT the terminal fatal path).
	if m.restartFailed {
		t.Error("restartFailed = true, want false (the source remains bound after a failed fork)")
	}
	if m.phase != phaseIdle {
		t.Errorf("phase = %v, want phaseIdle (recoverable, not fatal)", m.phase)
	}
	// The source session was NOT closed — a failed fork leaves the live session alone.
	if got := conv.closed(); len(got) != 0 {
		t.Errorf("closed = %v, want empty (the source session is NOT closed on a failed fork)", got)
	}
}

func TestEffortPickFailureRetryDoesNotDiscardSource(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.forkErr = context.DeadlineExceeded

	m, cmd := effortHandoffPick(t, m)
	m = feedCmd(t, m, cmd)
	if m.sessionID != "sess-test-0001" || m.phase != phaseIdle || m.restartFailed {
		t.Fatalf("failed effort handoff did not restore source: id=%q phase=%v restartFailed=%v", m.sessionID, m.phase, m.restartFailed)
	}
	if conv.forkCount != 1 || len(conv.closed()) != 0 {
		t.Fatalf("fork failure changed source lifecycle: forks=%d closed=%v", conv.forkCount, conv.closed())
	}

	mm, retryCmd := m.onIdleSubmit()
	m = mm.(Model)
	if retryCmd != nil {
		t.Fatal("idle retry unexpectedly started a fresh restart after effort failure")
	}
	if conv.forkCount != 1 || m.sessionID != "sess-test-0001" {
		t.Fatalf("idle retry changed effort source: forks=%d id=%q", conv.forkCount, m.sessionID)
	}
}

// TestEffortPickRefetchFailureKeepsFork covers the post-fork GetSession-refetch
// failure leg: the fork SUCCEEDS (the peer session exists) but the
// resolved-model refetch fails. The app must DEGRADE gracefully — recoverable
// (restartFailed armed, the fork origin recorded for a re-fork retry), NOT stuck in
// phaseConnecting and NOT fatal — and the source session IS closed (the fork itself
// succeeded). m.resolvedSessionModel may stay stale (the footer heal re-derives it), but
// the fork happened. (The transcript is the fork's guarantee: it rides the
// server-side copy regardless of the refetch.)
func TestEffortPickRefetchFailureKeepsFork(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	conv.getSessionErr = context.DeadlineExceeded // the fork succeeds; the refetch fails

	mm, _ := m.runEffort()
	m = mm.(Model)
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // low
	mm, cmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	m = feedCmd(t, m, cmd)

	// The fork FIRED and succeeded (the peer session was created server-side) …
	if conv.forkCount != 1 || conv.forkedFrom != "sess-test-0001" {
		t.Fatalf("fork: count=%d from=%q, want 1 / sess-test-0001 (the fork succeeded)", conv.forkCount, conv.forkedFrom)
	}
	// … so the source session remains open and only the exact failed target is cleaned up.
	if got := conv.closed(); len(got) != 1 || got[0] != "sess-fork-1" {
		t.Fatalf("closed = %v, want [sess-fork-1] (hydration failure cleans the target only)", got)
	}
	// … and NOTHING was created fresh (the fork path never calls CreateSession).
	if conv.createCount != 0 {
		t.Errorf("createCount = %d, want 0 (the fork path never re-creates)", conv.createCount)
	}
	if m.restartFailed {
		t.Error("restartFailed = true, want false (the source remains usable)")
	}
	if m.sessionID != "sess-test-0001" {
		t.Errorf("sessionID = %q, want source session after hydration failure", m.sessionID)
	}
	if m.phase != phaseIdle {
		t.Errorf("phase = %v, want phaseIdle (recoverable — NOT stuck connecting, NOT fatal)", m.phase)
	}
	if strings.Contains(stripANSIstr(m.statusMsg), "press enter to retry") {
		t.Errorf("statusMsg = %q, must not arm obsolete effort retry", m.statusMsg)
	}
}

// echoedEffort is the effort the server echoes for a session at tier: none ("")
// for auto, the tier itself otherwise.
func echoedEffort(tier string) string {
	if tier == effortAuto {
		return ""
	}
	return tier
}

// TestEffortPickAutoSendsExplicitAuto: picking auto sends the explicit "auto"
// token, so the fork resets to the provider default instead of inheriting the
// source session's level (an empty effort would).
func TestEffortPickAutoSendsExplicitAuto(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel.ReasoningEffort = "high" // start from a non-auto state
	conv := m.deps.Session.(*fakeConv)

	mm, _ := m.runEffort()
	m = mm.(Model)
	// The cursor opens on "high" (index 4); move up to "auto" (index 1).
	for i := 0; i < 3; i++ {
		m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	}
	if m.modal.(*effortState).list.Cursor() != 1 {
		t.Fatalf("cursor = %d, want 1 (auto)", m.modal.(*effortState).list.Cursor())
	}
	mm, cmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter}) // apply directly
	m = mm.(Model)
	want := client.ModelSelection{ReasoningEffort: "auto"}
	if m.createModelSelection != want {
		t.Fatalf("createModelSelection = %+v, want %+v (explicit auto)", m.createModelSelection, want)
	}
	m = feedCmd(t, m, cmd)
	if conv.forkedEffort != "auto" {
		t.Fatalf("auto pick forked effort %q, want the explicit auto token", conv.forkedEffort)
	}
}

// TestEffortLabel locks the label mapping: unset displays as default, explicit
// auto displays as auto, and real tiers are pass-through.
func TestEffortLabel(t *testing.T) {
	for value, want := range map[string]string{"": "default", "auto": "auto", "medium": "medium"} {
		if got := pickerEffortLabel(value); got != want {
			t.Errorf("pickerEffortLabel(%q) = %q, want %q", value, got, want)
		}
	}
}

// TestEffortHeaderSuffix asserts the header effort suffix renders the resolved effort
// and is ABSENT for the unset/auto states.
func TestEffortHeaderSuffix(t *testing.T) {
	if got := effortHeaderSuffix("high"); got != "high" {
		t.Errorf("effortHeaderSuffix(high) = %q, want high", got)
	}
	if got := effortHeaderSuffix(""); got != "" {
		t.Errorf("effortHeaderSuffix(\"\") = %q, want empty", got)
	}
	if got := effortHeaderSuffix("auto"); got != "" {
		t.Errorf("effortHeaderSuffix(auto) = %q, want empty (defensive)", got)
	}
}

// TestEffortPickerGolden locks the populated enum picker: the ● marks the current
// (effective) tier and the cursor highlights a different row, so both affordances
// render together.
func TestEffortPickerGolden(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel.ReasoningEffort = "medium" // the ● row
	mm, _ := m.runEffort()
	m = mm.(Model)
	// Move the cursor OFF the current row so the ● and the highlight are distinct.
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.modal == nil {
		t.Fatalf("view = %v, want an effort modal", m.modal)
	}
	m = goldenStatusFrame(t, m)
	got := stripANSI([]byte(m.View().Content))
	compareGolden(t, "effort_picker.golden", got)
}

// TestEffortPickCurrentTierShortCircuits verifies that pressing enter on the
// already-active effort tier when both stored override and workspace selection
// match short-circuits client-side without forking or calling SetModel, leaving
// the session idle with an "already on" note.
func TestEffortPickCurrentTierShortCircuits(t *testing.T) {
	store := &fakeStore{}
	caps := modelsCaps()
	caps.SessionModelReset = true
	m := newModelsModel(t, sampleModels(), store, caps, client.ModelSelection{})
	m.modelCatalog.persistedWorkspaceSet = true
	conv := m.deps.Session.(*fakeConv)
	// The cursor opens on the CURRENT tier (unset ⇒ "default", index 0) — enter
	// WITHOUT moving re-picks the already-active default and short-circuits.
	mm, _ := m.runEffort()
	m = mm.(Model)
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	if !handled {
		t.Fatal("enter on the current tier should be handled")
	}
	if m.modal != nil {
		t.Errorf("the pick should dismiss the effort overlay, view = %v", m.modal)
	}
	if m.phase != phaseIdle {
		t.Errorf("phase = %v, want phaseIdle (no-op must not enter phaseConnecting)", m.phase)
	}
	if !m.prompt.Focused() {
		t.Error("prompt should regain focus after short-circuiting")
	}
	m = feedCmd(t, m, cmd)
	if conv.forkCount != 0 || conv.forkResetEffortCount != 0 || len(conv.setModelCalls) != 0 {
		t.Fatalf("forkCount=%d forkResetEffortCount=%d setModelCalls=%d, want 0/0/0", conv.forkCount, conv.forkResetEffortCount, len(conv.setModelCalls))
	}
	if store.saves != 0 {
		t.Fatalf("store.saves = %d, want 0 for a pure no-op", store.saves)
	}
	if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on") {
		t.Errorf("status = %q, want an 'already on' note", status)
	}
}

// TestEffortDefaultResetForksWithResetFlag verifies that resetting from an
// explicit effort override back to "default" on a server with SessionModelReset
// (and without in-place SessionModelSwitch) forks with ForkSessionResetEffort.
func TestEffortDefaultResetForksWithResetFlag(t *testing.T) {
	store := &fakeStore{}
	caps := modelsCaps()
	caps.SessionModelReset = true
	m := newModelsModel(t, sampleModels(), store, caps, client.ModelSelection{ReasoningEffort: "high"})
	m.resolvedSessionModel.ReasoningEffort = "high"
	m.resolvedSessionModel.RequestedReasoningEffort = "high"
	m.resolvedSessionModel.OverrideReasoningEffort = "high"
	conv := m.deps.Session.(*fakeConv)

	mm, _ := m.runEffort()
	m = mm.(Model)
	// Cursor starts on "high"; jump to row 0 ("default") and press Enter.
	m.modal.(*effortState).list.SetCursor(0)
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !handled {
		t.Fatal("enter on default tier should be handled")
	}
	m = feedCmd(t, mm.(Model), cmd)
	if conv.forkCount != 1 || conv.forkResetEffortCount != 1 || len(conv.setModelCalls) != 0 {
		t.Fatalf("forkCount=%d forkResetEffortCount=%d setModelCalls=%d, want 1/1/0",
			conv.forkCount, conv.forkResetEffortCount, len(conv.setModelCalls))
	}
}

// TestEffortPickCurrentTierNonAutoForksToo extends the fork-fires-even-on-current-
// tier invariant to a NON-AUTO tier: with the source at ReasoningEffort "high" the
// cursor opens on "high", and enter WITHOUT moving still forks — carrying "high"
// verbatim. A silent no-op would read as a dead key whatever the tier, not just auto.
func TestEffortPickCurrentTierNonAutoForksToo(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	m.resolvedSessionModel.ReasoningEffort = "high" // the CURRENT tier is non-auto
	conv := m.deps.Session.(*fakeConv)

	mm, _ := m.runEffort()
	m = mm.(Model)
	// The cursor opens on the current "high" row (index 4) — enter WITHOUT moving.
	if m.modal.(*effortState).list.Cursor() != 4 {
		t.Fatalf("cursor = %d, want 4 (the current 'high' row)", m.modal.(*effortState).list.Cursor())
	}
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	if !handled {
		t.Fatal("enter on the current non-auto tier should be handled")
	}
	if m.phase != phaseConnecting {
		t.Errorf("phase = %v, want phaseConnecting (the fork fires even on the current tier)", m.phase)
	}
	m = feedCmd(t, m, cmd)
	if conv.forkCount != 1 {
		t.Fatalf("forkCount = %d, want 1 (the fork fires even on the current tier)", conv.forkCount)
	}
	if conv.forkedEffort != "high" {
		t.Errorf("forkedEffort = %q, want high (the current non-auto tier rides the fork)", conv.forkedEffort)
	}
}

// TestEffortPickerSwallowsOtherKeys pins the picker's keyboard ownership: an
// arbitrary rune key while the picker is open is swallowed (handled=true) and
// neither dismisses the overlay nor leaks to the prompt — only enter/esc/arrows
// act.
func TestEffortPickerSwallowsOtherKeys(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, _ := m.runEffort()
	m = mm.(Model)
	// A stray rune key is swallowed; the overlay stays on the panel.
	mm, _, handled := m.onOverlayKey(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if !handled {
		t.Fatal("a stray rune key should be handled (swallowed) by the picker overlay")
	}
	m = mm.(Model)
	if m.modal == nil {
		t.Fatalf("view = %v, want an effort modal (the key must not leak or dismiss)", m.modal)
	}
}

// TestEffortReachesStatusSnapshot asserts the resolved effort is submitted beside
// the effective model when set, and remains absent when unset.
func TestEffortReachesStatusSnapshot(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	if effort := m.statusLineSnapshot().Session.ReasoningEffort; effort != "" {
		t.Fatalf("unset effort in status snapshot = %q, want empty", effort)
	}

	m.resolvedSessionModel.ReasoningEffort = "high"
	if effort := m.statusLineSnapshot().Session.ReasoningEffort; effort != "high" {
		t.Fatalf("status snapshot effort = %q, want high", effort)
	}
}

// TestEffortForkReturnsCapsFromSnapshot asserts that the /effort fork's
// switchEffortCmd populates SessionReadyMsg.Capabilities from the GetSession
// snapshot's Capabilities field rather than leaving it zero (issue #348).
func TestEffortForkReturnsCapsFromSnapshot(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)

	// Simulate a server that returns non-zero caps on GetSession (the fork's
	// refetch after ForkSession succeeds).
	wantCaps := client.Capabilities{MCP: true, Teams: true, Agents: true}
	conv.getSessionCaps = wantCaps

	// Drive the /effort pick: open, pick "high", press enter.
	mm, _ := m.runEffort()
	m = mm.(Model)
	// Move to "high" (index 4).
	for i := 0; i < 4; i++ {
		m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	if !handled {
		t.Fatal("enter should be handled by the open picker")
	}

	// Run the fork cmd batch: it should return a SessionReadyMsg with non-zero caps.
	m = feedCmd(t, m, cmd)
	// The fork succeeded — m.caps should now be the adopted value (applied
	// by applySessionReady when it processes SessionReadyMsg).
	if !reflect.DeepEqual(m.caps, wantCaps) {
		t.Fatalf("after fork: caps = %+v, want %+v (adopted from the GetSession snapshot)", m.caps, wantCaps)
	}
}

// openEffortRows opens the picker for a gpt-5 session over a catalog entry with
// the given levels and returns the offered tiers and the rendered view.
func openEffortRows(t *testing.T, feature bool, levels []string, known bool, requested, applied string, inCatalog bool) ([]string, string) {
	t.Helper()
	caps := modelsCaps()
	caps.ModelEffortLevels = feature
	m := newModelsModel(t, sampleModels(), &fakeStore{}, caps, client.ModelSelection{})
	m.modelCatalog.models = nil
	if inCatalog {
		m.modelCatalog.models = []client.ModelInfo{{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", Reasoning: true, EffortLevels: levels, EffortLevelsKnown: known}}
	}
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: applied, RequestedReasoningEffort: requested}
	mm, _ := m.runEffort()
	m = mm.(Model)
	state, ok := m.modal.(*effortState)
	if !ok {
		t.Fatalf("modal = %T, want the effort picker", m.modal)
	}
	return state.choices.tiers, stripANSIstr(m.View().Content)
}

// TestEffortPickerOffersModelLevels: with per-model levels the picker offers auto
// plus the levels the session's model accepts, and explains when that is fewer.
func TestEffortPickerOffersModelLevels(t *testing.T) {
	for _, tc := range []struct {
		name               string
		feature, known, in bool
		levels             []string
		requested, applied string
		tiers              []string
		note               string
	}{
		{name: "listed levels", feature: true, known: true, in: true, levels: []string{"low", "medium", "high"}, tiers: []string{"default", "auto", "low", "medium", "high"}},
		{name: "no effort levels", feature: true, known: true, in: true, tiers: []string{"default", "auto"}, note: effortNoLevels},
		{name: "unknown levels", feature: true, in: true, tiers: effortTiers, note: effortUnknownLevels},
		{name: "model not in inventory", feature: true, tiers: effortTiers},
		{name: "requested level not accepted", feature: true, known: true, in: true, levels: []string{"low", "high"}, requested: "max", applied: "high", tiers: []string{"default", "auto", "low", "high"}, note: "This model doesn't accept max"},
		{name: "explicit auto requested", feature: true, known: true, in: true, levels: []string{"low"}, requested: "auto", tiers: []string{"default", "auto", "low"}},
		{name: "server without the feature", known: true, in: true, levels: []string{"low"}, tiers: effortTiers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tiers, view := openEffortRows(t, tc.feature, tc.levels, tc.known, tc.requested, tc.applied, tc.in)
			if !reflect.DeepEqual(tiers, tc.tiers) {
				t.Fatalf("tiers = %v, want %v", tiers, tc.tiers)
			}
			for _, note := range []string{effortNoLevels, effortUnknownLevels, "doesn't accept"} {
				want := tc.note != "" && strings.Contains(tc.note, note)
				if got := strings.Contains(view, note); got != want {
					t.Errorf("view mentions %q = %v, want %v:\n%s", note, got, want, view)
				}
			}
		})
	}
}

// TestEffortNoteNamesTheLevelSent: a requested level the model doesn't list is
// named with the level the server echoes in its place, or the provider default
// when the model lists none below it.
func TestEffortNoteNamesTheLevelSent(t *testing.T) {
	caps := modelsCaps()
	caps.ModelEffortLevels = true
	m := newModelsModel(t, sampleModels(), &fakeStore{}, caps, client.ModelSelection{})
	for _, tc := range []struct {
		levels             []string
		requested, applied string
		want               string
	}{
		{[]string{"low", "high"}, "max", "high", "This model doesn't accept max; requests use high"},
		{[]string{"medium", "high"}, "low", "", "This model doesn't accept low; requests use the provider default"},
	} {
		m.modelCatalog.models = []client.ModelInfo{{ID: "gpt-5", ProviderID: "openai", EffortLevels: tc.levels, EffortLevelsKnown: true}}
		m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: tc.applied, RequestedReasoningEffort: tc.requested}
		if got := m.effortChoicesFor().note; got != tc.want {
			t.Errorf("%s on %v: note = %q, want %q", tc.requested, tc.levels, got, tc.want)
		}
	}
}

// TestEffortPickerRelistsUnknownLevels: when the loaded inventory doesn't know the
// model's levels, opening the picker lists models again and the rows follow the
// answer; known levels fire no listing.
func TestEffortPickerRelistsUnknownLevels(t *testing.T) {
	caps := modelsCaps()
	caps.ModelEffortLevels = true
	lister := &fakeModels{models: []client.ModelInfo{{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", Reasoning: true}}}
	m := newModelsModel(t, lister, &fakeStore{}, caps, client.ModelSelection{})
	m.modelCatalog.models = lister.models
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"}
	calls := lister.calls

	mm, cmd := m.runEffort()
	m = mm.(Model)
	if cmd == nil {
		t.Fatal("opening the picker on unknown levels fired no listing")
	}
	lister.models = []client.ModelInfo{{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", Reasoning: true,
		EffortLevels: []string{"low", "high"}, EffortLevelsKnown: true}}
	m = feedCmd(t, m, cmd)
	if lister.calls != calls+1 {
		t.Fatalf("listing calls = %d, want %d", lister.calls, calls+1)
	}
	state, ok := m.modal.(*effortState)
	if !ok {
		t.Fatalf("modal = %T, want the effort picker still open", m.modal)
	}
	if want := []string{"default", "auto", "low", "high"}; !reflect.DeepEqual(state.choices.tiers, want) {
		t.Fatalf("tiers after the listing = %v, want %v", state.choices.tiers, want)
	}
	if view := stripANSIstr(m.View().Content); strings.Contains(view, effortUnknownLevels) {
		t.Errorf("the unknown-levels note survived the listing:\n%s", view)
	}

	mm, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = mm.(Model)
	if _, cmd = m.runEffort(); cmd != nil {
		t.Error("known levels fired another listing")
	}
}

// TestEffortRelistDuringForkCreatesNoSession: a listing the picker started can
// land while the effort fork is connecting. It refreshes the inventory but must
// not create a session: only the startup listing does.
func TestEffortRelistDuringForkCreatesNoSession(t *testing.T) {
	caps := modelsCaps()
	caps.ModelEffortLevels = true
	lister := &fakeModels{models: []client.ModelInfo{{ID: "gpt-5", ProviderID: "openai", DisplayName: "GPT-5", Reasoning: true}}}
	m := newModelsModel(t, lister, &fakeStore{}, caps, client.ModelSelection{})
	m.modelCatalog.models = lister.models
	m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"}
	conv := m.deps.Session.(*fakeConv)
	creates := conv.createCount

	mm, listCmd := m.runEffort()
	m = mm.(Model)
	if listCmd == nil {
		t.Fatal("opening the picker on unknown levels fired no listing")
	}
	listing := runCmd(listCmd)
	m = pressEffortKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	mm, forkCmd, _ := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = mm.(Model)
	if m.phase != phaseConnecting {
		t.Fatalf("phase = %v after picking a level, want connecting", m.phase)
	}
	mm, next := m.Update(listing)
	m = feedCmd(t, mm.(Model), next)
	m = feedCmd(t, m, forkCmd)
	if conv.createCount != creates {
		t.Fatalf("CreateSession calls = %d, want %d: the listing created a session during the fork", conv.createCount, creates)
	}
	if conv.forkCount != 1 || m.sessionID != "sess-fork-1" || m.phase != phaseIdle {
		t.Fatalf("forks = %d, session = %q, phase = %v; want one fork adopted as sess-fork-1 and idle", conv.forkCount, m.sessionID, m.phase)
	}
}
