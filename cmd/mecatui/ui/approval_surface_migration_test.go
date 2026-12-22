package ui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

func TestDebugMCPAskHidesAllowAlways(t *testing.T) {
	m := newTestModelFromDeps(Deps{Theme: debugTheme(), DebugTarget: "target"})
	m.sessionID = "debug"
	m = applyAll(m, client.PermissionAskMsg{AskID: "debug:1:c", Tool: "mcp__github__create_issue", Reason: "debug MCP call requires fresh current operator approval"})
	if approvalSurfaceOf(t, m).ask.offerAlways {
		t.Fatal("mutating debug MCP ask offered Allow Always")
	}
	if got := visibleApprovalVerdicts(approvalSurfaceOf(t, m).ask); len(got) != 2 {
		t.Fatalf("visible verdicts = %v, want allow-once and deny", got)
	}
}

func TestSurfaceApprovalMigration_Scenario1_DynamicSurfaceQueue(t *testing.T) {
	m := newTestModelFromDeps(Deps{Theme: debugTheme()})
	m.sessionID = "session-1"
	m.phase = phaseRunning
	m = applyAll(m,
		client.PermissionAskMsg{AskID: "session-1:1:a", Tool: "Write"},
		client.PermissionAskMsg{AskID: "session-1:1:a", Tool: "Write"},
		client.PermissionAskMsg{AskID: "child-1:1:b", Tool: "Shell"},
	)
	s := approvalSurfaceOf(t, m)
	if s.ask.AskID != "session-1:1:a" || len(s.queue) != 1 || s.queue[0].AskID != "child-1:1:b" {
		t.Fatalf("head/queue = %+v/%+v, want first ask with one FIFO successor", s.ask, s.queue)
	}
	if m.phase != phaseAwaitingApproval {
		t.Fatalf("phase = %v, want phaseAwaitingApproval", m.phase)
	}
}

func TestSurfaceApprovalMigration_Scenario1_QueueDrainRetractAndCloseLifecycle(t *testing.T) {
	m, _ := queuedAskModel(t)
	first := m.modal
	m, cmd := pressKey(m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if m.modal != first || m.phase != phaseAwaitingApproval || approvalSurfaceOf(t, m).ask.AskID != askB {
		t.Fatal("resolving a visible ask with a successor must retain the surface and awaiting phase")
	}
	if containsSpinnerTick(cmd) {
		t.Fatal("successor must not re-arm spinner")
	}
	m = applyAll(m, client.PermissionRetractMsg{AskID: askB})
	if m.modal != nil || m.phase != phaseRunning {
		t.Fatal("retracting final ask must close surface and resume running")
	}
	if len(m.hits.frame) != 0 {
		t.Fatal("closing final ask must clear render-frame hit cache")
	}
}

func TestSurfaceApprovalMigration_Scenario1_RunAndSessionTeardown(t *testing.T) {
	for _, teardown := range []struct {
		name  string
		apply func(Model) Model
	}{
		{"terminal run", func(m Model) Model { return applyAll(m, client.ResultMsg{Stop: "cancelled"}) }},
		{"session reset", func(m Model) Model { return m.resetSession() }},
	} {
		t.Run(teardown.name, func(t *testing.T) {
			m, _ := queuedAskModel(t)
			_ = m.View() // populate a frame cache that teardown must discard
			m = teardown.apply(m)
			if m.modal != nil || len(m.hits.frame) != 0 {
				t.Fatal("teardown retained an approval surface or frame cache")
			}
		})
	}
}

func TestApprovalSurfaceCloseIsNoop(t *testing.T) {
	s := &approvalSurface{
		ask:  pendingAsk{AskID: "ask"},
		hits: map[HitID]client.Verdict{1: client.VerdictAllowOnce},
	}

	s.Close()

	if s.ask.AskID != "ask" || len(s.hits) != 1 {
		t.Fatal("approval surface Close must leave ephemeral state for parent closeModal to discard")
	}
}

func TestCloseModalSynchronizesSurfaceTokensWithoutLifecycleEffects(t *testing.T) {
	m := newTestModelFromDeps(Deps{Theme: debugTheme()})
	m.phase = phaseRunning
	m.statusMsg = "unchanged"
	m.modelCatalogRequestToken = 3
	m.modal = &modelsState{requestToken: 7}
	m.hits.frame = []renderedHitRegion{{}}
	*m.metrics = renderedSurfaceMetrics{outerBounds: cellRect{x1: 1, y1: 1}, contentBounds: cellRect{x1: 1, y1: 1}}

	m.closeModal()

	if m.modal != nil || len(m.hits.frame) != 0 || m.metrics.outerBounds != (cellRect{}) || m.metrics.contentBounds != (cellRect{}) || m.metrics.contentOrigin != (cellPoint{}) {
		t.Fatal("closeModal must release the modal, its current hit frame, and its metrics")
	}
	if m.modelCatalogRequestToken != 7 {
		t.Fatalf("model catalog token = %d, want 7", m.modelCatalogRequestToken)
	}
	if m.phase != phaseRunning || m.statusMsg != "unchanged" {
		t.Fatalf("closeModal changed lifecycle state: phase=%v status=%q", m.phase, m.statusMsg)
	}
}

func TestApprovalSurfaceRoutesKeysBeforePhase(t *testing.T) {
	m := approvalModel(t, pendingAsk{AskID: "ask", Tool: "Shell", offerAlways: true})
	m.phase = phaseRunning // stale chrome must not bypass the open modal.

	m, _ = pressKey(m, tea.KeyPressMsg{Code: 'a', Text: "a"})

	if got := lastNotice(m); got != "permission allowed" {
		t.Fatalf("modal-first key routing notice = %q, want permission allowed", got)
	}
}

func TestEffectiveModelSetterUpdatesApprovalIdentityOnly(t *testing.T) {
	m := planAskModel(t, true)
	s := approvalSurfaceOf(t, m)
	(&m).setResolvedSessionModel(client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ContextWindow: 128000})
	if s.resolvedModel.ModelID != "gpt-5" || s.resolvedModel.ProviderID != "openai" {
		t.Fatalf("approval resolved model = %+v, want openai/gpt-5", s.resolvedModel)
	}
	(&m).setResolvedSessionModel(client.ResolvedModel{ModelID: "gpt-5", ContextWindow: 64000})
	if got := m.resolvedSessionModel.ContextWindow; got != 128000 {
		t.Fatalf("context window = %d, want raise-only 128000", got)
	}
	if s.resolvedModel.ModelID != "gpt-5" {
		t.Fatalf("context-only update changed approval model id to %q", s.resolvedModel.ModelID)
	}
	// Same-model update with concrete ModelID refreshes effort fields (e.g. plan-mode alias switch).
	if !(&m).setResolvedSessionModel(client.ResolvedModel{ModelID: "gpt-5", ReasoningEffort: "xhigh", RequestedReasoningEffort: "xhigh"}) {
		t.Fatal("same-model effort change should report changed=true")
	}
	if m.resolvedSessionModel.ReasoningEffort != "xhigh" || m.resolvedSessionModel.RequestedReasoningEffort != "xhigh" || m.resolvedSessionModel.ContextWindow != 128000 {
		t.Fatalf("after same-model effort update: %+v", m.resolvedSessionModel)
	}
	if s.resolvedModel.ReasoningEffort != "xhigh" || s.resolvedModel.ProviderID != "openai" {
		t.Fatalf("same-model effort change must propagate to open plan review: %+v", s.resolvedModel)
	}
	// Context-window-only partial update (empty ModelID) must preserve existing effort fields.
	if !(&m).setResolvedSessionModel(client.ResolvedModel{ContextWindow: 200000}) {
		t.Fatal("context window raise should report changed=true")
	}
	if m.resolvedSessionModel.ReasoningEffort != "xhigh" || m.resolvedSessionModel.RequestedReasoningEffort != "xhigh" || m.resolvedSessionModel.ContextWindow != 200000 {
		t.Fatalf("partial context-only update clobbered effort: %+v", m.resolvedSessionModel)
	}
	// Same-model switch back to Auto clears effort fields cleanly.
	if !(&m).setResolvedSessionModel(client.ResolvedModel{ModelID: "gpt-5"}) {
		t.Fatal("same-model switch back to auto should report changed=true")
	}
	if m.resolvedSessionModel.ReasoningEffort != "" || m.resolvedSessionModel.RequestedReasoningEffort != "" {
		t.Fatalf("after same-model switch to auto: %+v", m.resolvedSessionModel)
	}
}

// TestEffectiveModelSetterSyncsOverridesOnSameModel proves a same-model update
// replaces the explicit override fields rather than keeping the previous
// session's, whether the incoming session inherits the default or resolves the
// same model ID on another provider.
func TestEffectiveModelSetterSyncsOverridesOnSameModel(t *testing.T) {
	m := planAskModel(t, true)
	(&m).setResolvedSessionModel(client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
	})
	// A server-default session resolving to the same model ID clears the overrides.
	if !(&m).setResolvedSessionModel(client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high", RequestedReasoningEffort: "high"}) {
		t.Fatal("same-model update that clears overrides should report changed=true")
	}
	if got := m.resolvedSessionModel; got.OverrideProviderID != "" || got.OverrideModelID != "" || got.OverrideReasoningEffort != "" {
		t.Fatalf("overrides after a server-default same-model update = (%q,%q,%q), want empty",
			got.OverrideProviderID, got.OverrideModelID, got.OverrideReasoningEffort)
	}
	// The same model ID on another provider replaces the whole identity.
	(&m).setResolvedSessionModel(client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "auto",
	})
	if !(&m).setResolvedSessionModel(client.ResolvedModel{
		ProviderID: "azure", ModelID: "gpt-5", ContextWindow: 1000,
		OverrideProviderID: "azure", OverrideModelID: "gpt-5",
	}) {
		t.Fatal("cross-provider same-model update should report changed=true")
	}
	got := m.resolvedSessionModel
	if got.ProviderID != "azure" || got.OverrideProviderID != "azure" || got.OverrideReasoningEffort != "" || got.ContextWindow != 1000 {
		t.Fatalf("after cross-provider same-model update: %+v, want azure identity with replaced overrides", got)
	}
}

func TestApprovalExpandOpensDetailsWithoutChangingModelExpandState(t *testing.T) {
	m := approvalModel(t, pendingAsk{AskID: "diff", Tool: "Edit", Args: `{"path":"a","old_string":"a","new_string":"b"}`, offerAlways: true})
	m.expandConversation = false

	m, _ = pressKey(m, tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})

	if m.expandConversation {
		t.Fatal("approval details must not change the model's global expand state")
	}
	if !approvalSurfaceOf(t, m).argsViewOpen {
		t.Fatal("ctrl+t must open the bounded approval-details view")
	}
}

func TestApprovalSurfaceStateIsNotModelOwned(t *testing.T) {
	st := reflect.TypeOf(Model{})
	for i := 0; i < st.NumField(); i++ {
		if st.Field(i).Type.Name() == "approvalState" || st.Field(i).Name == "approval" {
			t.Fatalf("Model owns approval state through %q; it must live only in the dynamic surface", st.Field(i).Name)
		}
	}
}

func TestApprovalStateLookupCannotOpenSurface(t *testing.T) {
	m := newTestModelFromDeps(Deps{Theme: debugTheme()})
	if m.modal != nil {
		t.Fatal("a new model must not have an approval surface")
	}
}

func TestSurfaceApprovalMigration_Scenario2_VerdictTransportAndChildPolicy(t *testing.T) {
	m, send := queuedAskModel(t)
	m, cmd := pressKey(m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	runBatchLeaves(cmd)
	if got := resumeApprovalAskIDs(send); len(got) != 1 || got[0] != askA {
		t.Fatalf("sent verdict IDs = %v, want exact visible ask ID %q", got, askA)
	}
	if approvalSurfaceOf(t, m).ask.offerAlways {
		t.Fatal("child ask must withhold Allow Always")
	}

	debug := newTestModelFromDeps(Deps{Theme: debugTheme()})
	debug.sessionID = "debug"
	debug.phase = phaseIdle
	debug = applyAll(debug, client.PermissionAskMsg{AskID: "debug:1:a", Tool: "Shell"})
	debug = applyAll(debug, tea.WindowSizeMsg{Width: 100, Height: 30})
	debug.stream = nil
	debug, cmd = pressKey(debug, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if cmd != nil {
		_ = cmd()
	}
	if got := lastNotice(debug); got != "permission allowed" {
		t.Fatalf("nil-stream verdict notice = %q, want permission allowed", got)
	}
}

func approvalSurfaceOf(t *testing.T, m Model) *approvalSurface {
	t.Helper()
	s, ok := m.modal.(*approvalSurface)
	if !ok || s == nil {
		t.Fatalf("modal = %T, want *approvalSurface", m.modal)
	}
	return s
}

func TestSurfaceApprovalMigration_Scenario2_PlanReviewLayoutAndOffset(t *testing.T) {
	m := planAskModel(t, true)
	setPlanArgs(t, &m, `{"plan":"one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten"}`)
	_ = m.View()
	s := approvalSurfaceOf(t, m)
	if !strings.Contains(stripANSIstr(m.View().Content), "Plan ready for review") {
		t.Fatal("surface plan render must fill the body with the review")
	}
	s.planVP.SetYOffset(2)
	before := s.planVP.YOffset()
	_ = m.View()
	if got := s.planVP.YOffset(); got != before {
		t.Fatalf("same ask/queue/model/geometry must be a no-op: offset %d, want %d", got, before)
	}
	s.queue = append(s.queue, pendingAsk{AskID: "queued", Tool: "Shell"})
	if got := stripANSIstr(m.View().Content); !strings.Contains(got, "Plan ready for review (1 of 2)") {
		t.Fatalf("queue-count change must invalidate plan cache: %q", got)
	}
	(&m).setResolvedSessionModel(client.ResolvedModel{ModelID: "review-model"})
	if got := stripANSIstr(m.View().Content); !strings.Contains(got, "plan model: review-model") {
		t.Fatalf("model change must invalidate plan cache: %q", got)
	}
	m = applyAll(m, tea.WindowSizeMsg{Width: 60, Height: 30})
	_ = m.View()
	if got := approvalSurfaceOf(t, m).planVPWidth; got != 60 {
		t.Fatalf("geometry change must rewrap plan at width 60, got %d", got)
	}
}

func TestSurfaceApprovalMigration_Scenario2_ArgsAndDiffModes(t *testing.T) {
	m := openArgsView(t, shellAskModel(t, longShellArgs))
	if got := stripANSIstr(m.View().Content); !strings.Contains(got, "Ask args: Shell") {
		t.Fatalf("surface args render = %q, want args view", got)
	}
	m, _ = pressKey(m, tea.KeyPressMsg{Code: 'r', Text: "r"})
	if !approvalSurfaceOf(t, m).argsViewRaw {
		t.Fatal("raw key must toggle the surface-owned args mode")
	}
	m, _ = pressKey(m, tea.KeyPressMsg{Code: 'd', Text: "d"})
	if m.phase != phaseRunning || lastNotice(m) != "permission denied" {
		t.Fatalf("args verdict key = phase %v, notice %q", m.phase, lastNotice(m))
	}

	diff := approvalModel(t, pendingAsk{AskID: "diff", Tool: "Edit", Args: `{"path":"a","old_string":"a","new_string":"b"}`, offerAlways: true})
	before := diff.expandConversation
	diff, _ = pressKey(diff, tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	if diff.expandConversation != before || !approvalSurfaceOf(t, diff).argsViewOpen {
		t.Fatal("diff mode must open the bounded details view without changing expand state")
	}
}

func TestSurfaceApprovalMigration_Scenario2_PlanContinuationOrdering(t *testing.T) {
	m, send := queuedAskModel(t)
	m, cmd := pressKey(m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	runBatchLeaves(cmd)
	if got := resumeApprovalAskIDs(send); len(got) != 1 || got[0] != askA {
		t.Fatalf("sent verdict IDs = %v, want first ask %q", got, askA)
	}
	if approvalSurfaceOf(t, m).ask.AskID != askB {
		t.Fatalf("successor = %q, want %q", approvalSurfaceOf(t, m).ask.AskID, askB)
	}
}

func TestSurfaceApprovalMigration_Scenario3_ApprovalMouseParity(t *testing.T) {
	m := driveTo(t, debugTheme())
	m.deps.NoAltScreen = false
	_ = m.View() // allocate the current-frame surface hit IDs
	if len(m.hits.frame) == 0 {
		t.Fatal("approval render must register current-frame button hits")
	}
	hit := m.hits.frame[0]
	x, y := m.metrics.localToGlobal(hit.rect.x0, hit.rect.y0)
	// A verdict from HandleMsg must refresh immediately, just as the legacy
	// Model.resolveAsk mouse path did; it cannot wait for a later stream event.
	m.viewDirty = true
	m = leftClick(t, m, x, y)
	if m.viewDirty {
		t.Fatal("mouse verdict must immediately refresh the viewport")
	}
	if got := stripANSIstr(m.vp.View()); !strings.Contains(got, "permission allowed") {
		t.Fatalf("mouse verdict viewport = %q, want immediate permission notice", got)
	}
	if m.phase != phaseRunning || lastNotice(m) != "permission allowed" {
		t.Fatalf("surface hit verdict = phase %v, notice %q", m.phase, lastNotice(m))
	}
}

func TestSurfaceApprovalMigration_Scenario3_WheelCapture(t *testing.T) {
	m := openArgsView(t, shellAskModel(t, tallShellArgs))
	before := approvalSurfaceOf(t, m).argsVP.YOffset()
	mm, _ := m.onMouseWheel(tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: 1, Y: 1})
	m = mm.(Model)
	if approvalSurfaceOf(t, m).argsVP.YOffset() <= before {
		t.Fatal("args surface must capture wheel and scroll its viewport")
	}
}

func TestApprovalFillViewsCaptureWheelBeforeViewportMaterialization(t *testing.T) {
	tests := []struct {
		name  string
		model func(*testing.T) Model
		ready func(*approvalSurface) bool
	}{
		{
			name: "args",
			model: func(t *testing.T) Model {
				m := shellAskModel(t, tallShellArgs)
				m, _ = pressKey(m, tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
				return m
			},
			ready: func(s *approvalSurface) bool { return s.argsVPReady },
		},
		{
			name:  "plan",
			model: func(t *testing.T) Model { return planAskModel(t, true) },
			ready: func(s *approvalSurface) bool { return s.planVPReady },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.model(t)
			m.conv.appendAssistant(strings.Repeat("scrollable conversation\n", 120))
			m.refreshView()
			m.vp.GotoBottom()
			before := m.vp.YOffset()
			if before == 0 {
				t.Fatal("precondition: conversation viewport must be scrollable")
			}
			if tc.ready(approvalSurfaceOf(t, m)) {
				t.Fatal("precondition: approval viewport must not materialize before View")
			}

			mm, _ := m.onMouseWheel(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
			m = mm.(Model)
			if got := m.vp.YOffset(); got != before {
				t.Fatalf("wheel before viewport materialization reached conversation: %d → %d", before, got)
			}
		})
	}
}
