package ui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

func TestModelsPickAlreadyActiveShortCircuits(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps client.Capabilities
	}{
		{name: "current server with reset", caps: resetCaps()},
		{name: "in-place server without reset", caps: inPlaceCaps()},
		{name: "older server without in-place", caps: modelsCaps()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
			m := newModelsModel(t, sampleModels(), store, tc.caps, initial)
			m.resolvedSessionModel.ReasoningEffort = "high"
			m.resolvedSessionModel.RequestedReasoningEffort = "high"
			m.conv.addUser("kept message")
			m.queued = []string{"queued follow-up"}
			conv := m.deps.Session.(*fakeConv)

			// Re-pick the exact same model (untouched effort) -> short-circuits RPC, still persists workspace choice.
			mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
			m = feedCmd(t, mm.(Model), cmd)
			if !handled {
				t.Fatal("chooseModelChange should handle no-op pick")
			}
			if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
				t.Fatalf("state = phase:%v session:%q, want phaseIdle / sess-test-0001", m.phase, m.sessionID)
			}
			if len(conv.setModelCalls) != 0 {
				t.Fatalf("SetModel calls = %+v, want none", conv.setModelCalls)
			}
			assertNoSessionCreated(t, conv, 0)
			if store.saves != 1 || store.lastSel != initial {
				t.Fatalf("store saves=%d lastSel=%+v, want 1 / %+v", store.saves, store.lastSel, initial)
			}
			if len(m.queued) != 1 || m.queued[0] != "queued follow-up" {
				t.Fatalf("queued = %v, want preserved", m.queued)
			}
			status := stripANSIstr(m.statusMsg)
			if !strings.Contains(status, "already on openai/gpt-5 (high)") {
				t.Fatalf("status = %q, want 'already on openai/gpt-5 (high)'", status)
			}
			if strings.Contains(status, "switched to") {
				t.Fatalf("status = %q, must not show 'switched to' receipt", status)
			}

			// Re-pick with explicit same effort ("high") -> also short-circuits RPC and persists workspace choice.
			mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: new("high")}, "GPT-5")
			m = feedCmd(t, mm.(Model), cmd)
			if m.phase != phaseIdle || len(conv.setModelCalls) != 0 || store.saves != 2 || store.lastSel != initial {
				t.Fatalf("explicit same effort did not short-circuit: phase=%v setModels=%d saves=%d lastSel=%+v",
					m.phase, len(conv.setModelCalls), store.saves, store.lastSel)
			}
		})
	}
}

func TestModelsPinningInheritedDefaultIsNotNoOp(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)
	// Session inherits server default openai/gpt-5 (OverrideProviderID/OverrideModelID are "").
	conv.setModelResolved = client.ResolvedModel{
		ProviderID:         "openai",
		ModelID:            "gpt-5",
		OverrideProviderID: "openai",
		OverrideModelID:    "gpt-5",
	}

	// First explicit pick of openai/gpt-5 pins it on the server and saves to models.yaml.
	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 {
		t.Fatalf("SetModel calls = %d, want 1 when pinning inherited server default", len(conv.setModelCalls))
	}
	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
	if store.saves != 1 || store.lastSel != want {
		t.Fatalf("store saves=%d lastSel=%+v, want 1 / %+v", store.saves, store.lastSel, want)
	}

	// Second pick of openai/gpt-5 now matches stored override -> skips RPC, still persists workspace choice.
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
	m = feedCmd(t, mm.(Model), cmd)
	if m.phase != phaseIdle || len(conv.setModelCalls) != 1 || store.saves != 2 || store.lastSel != want {
		t.Fatalf("second pick did not short-circuit: phase=%v setModels=%d saves=%d lastSel=%+v",
			m.phase, len(conv.setModelCalls), store.saves, store.lastSel)
	}
	if !strings.Contains(stripANSIstr(m.statusMsg), "already on openai/gpt-5") {
		t.Fatalf("status = %q, want 'already on openai/gpt-5'", stripANSIstr(m.statusMsg))
	}
}

func TestModelsServerDefaultNoOpShortCircuitsOnCurrentServer(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	conv := m.deps.Session.(*fakeConv)

	// Workspace is not yet pinned to server default: no RPC, persists workspace pin once.
	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel calls = %+v, want 0 when session already runs server default", conv.setModelCalls)
	}
	assertNoSessionCreated(t, conv, 0)
	if store.saves != 1 || !store.lastSel.IsZero() {
		t.Fatalf("store saves=%d lastSel=%+v, want 1 zero save to pin workspace", store.saves, store.lastSel)
	}
	if !m.modelCatalog.workspaceDefaultSet || !m.modelCatalog.workspaceDefault.IsZero() {
		t.Fatalf("workspaceDefaultSet=%v workspaceDefault=%+v, want pinned zero", m.modelCatalog.workspaceDefaultSet, m.modelCatalog.workspaceDefault)
	}

	// Second Server default pick skips RPC and still persists workspace pin.
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
	m = feedCmd(t, mm.(Model), cmd)
	if m.phase != phaseIdle || len(conv.setModelCalls) != 0 || store.saves != 2 || !store.lastSel.IsZero() {
		t.Fatalf("second reset did not short-circuit: phase=%v setModels=%d saves=%d lastSel=%+v",
			m.phase, len(conv.setModelCalls), store.saves, store.lastSel)
	}
	if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on server default") {
		t.Fatalf("status = %q, want 'already on server default'", status)
	}
}

func TestEffortPickAlreadyActiveShortCircuits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		caps     client.Capabilities
		effort   string
		resolved client.ResolvedModel
	}{
		{
			name:   "concrete tier on current server",
			caps:   resetCaps(),
			effort: "high",
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "high", RequestedReasoningEffort: "high",
				OverrideReasoningEffort: "high",
			},
		},
		{
			name:   "stepped-down concrete tier on current server",
			caps:   resetCaps(),
			effort: "high",
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "medium", RequestedReasoningEffort: "high",
				OverrideReasoningEffort: "high",
			},
		},
		{
			name:   "explicit auto on current server",
			caps:   resetCaps(),
			effort: effortAuto,
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				OverrideReasoningEffort: effortAuto,
			},
		},
		{
			name:   "concrete tier on older server without SetModel",
			caps:   modelsCaps(),
			effort: "high",
			resolved: client.ResolvedModel{
				ProviderID: "openai", ModelID: "gpt-5",
				ReasoningEffort: "high", RequestedReasoningEffort: "high",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			initial := client.ModelSelection{ReasoningEffort: tc.effort}
			m := newModelsModel(t, sampleModels(), store, tc.caps, initial)
			m.resolvedSessionModel = tc.resolved
			conv := m.deps.Session.(*fakeConv)

			mm, cmd, handled := m.switchEffort(m.effortSelection(tc.effort))
			m = feedCmd(t, mm.(Model), cmd)
			if !handled || m.phase != phaseIdle || !m.prompt.Focused() {
				t.Fatalf("handled=%v phase=%v focused=%v, want true/idle/true", handled, m.phase, m.prompt.Focused())
			}
			if len(conv.setModelCalls) != 0 {
				t.Fatalf("SetModel calls = %+v, want none", conv.setModelCalls)
			}
			assertNoSessionCreated(t, conv, 0)
			if store.saves != 1 || store.lastSel != initial {
				t.Fatalf("store saves=%d lastSel=%+v, want 1 / %+v", store.saves, store.lastSel, initial)
			}
			if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on") {
				t.Fatalf("status = %q, want 'already on'", status)
			}
		})
	}
}

func TestEffortPinningInheritedAliasTierIsNotNoOp(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	// Inherited "high" from server/alias (OverrideReasoningEffort == "").
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:               "openai",
		ModelID:                  "gpt-5",
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "high",
		OverrideReasoningEffort:  "",
	}
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID:               "openai",
		ModelID:                  "gpt-5",
		ReasoningEffort:          "high",
		RequestedReasoningEffort: "high",
		OverrideReasoningEffort:  "high",
	}

	mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 {
		t.Fatalf("SetModel calls = %d, want 1 when pinning inherited alias effort", len(conv.setModelCalls))
	}
	if store.saves != 1 || store.lastSel.ReasoningEffort != "high" {
		t.Fatalf("store saves=%d lastSel=%+v, want 1 / effort=high", store.saves, store.lastSel)
	}

	// Re-picking "high" once explicitly pinned short-circuits RPC cleanly and persists workspace choice.
	mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 2 || m.phase != phaseIdle {
		t.Fatalf("re-pick after pin did not short-circuit: setModels=%d saves=%d phase=%v",
			len(conv.setModelCalls), store.saves, m.phase)
	}
}

func TestAdoptedSessionMatchingOverrideSavesWorkspaceWithoutRPC(t *testing.T) {
	store := &fakeStore{}
	workspacePick := client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), workspacePick)
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID:              "openai",
		ModelID:                 "gpt-5-mini",
		ReasoningEffort:         "high",
		OverrideProviderID:      "openai",
		OverrideModelID:         "gpt-5-mini",
		OverrideReasoningEffort: "high",
	}
	conv := m.deps.Session.(*fakeConv)

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel calls = %+v, want 0 when resumed session override already matches", conv.setModelCalls)
	}
	assertNoSessionCreated(t, conv, 0)
	want := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}
	if store.saves != 1 || store.lastSel != want || m.createModelSelection != want || m.sessionSelectionAdopted {
		t.Fatalf("saves=%d lastSel=%+v create=%+v adopted=%v, want 1/%+v/%+v/false",
			store.saves, store.lastSel, m.createModelSelection, m.sessionSelectionAdopted, want, want)
	}
}

func TestAgentBoundNoOpRefusalDoesNotFork(t *testing.T) {
	t.Run("models", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		// Session runs openai/gpt-5 with empty Override* (indistinguishable from inherited default up front).
		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 1 {
			t.Fatalf("SetModel calls = %d, want 1 probe before learning session is agent-bound", len(conv.setModelCalls))
		}
		assertNoSessionCreated(t, conv, 0)
		if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
			t.Fatalf("state = phase:%v session:%q, want idle / sess-test-0001", m.phase, m.sessionID)
		}
		if !strings.Contains(stripANSIstr(m.statusMsg), "already on openai/gpt-5") {
			t.Fatalf("status = %q, want 'already on openai/gpt-5'", stripANSIstr(m.statusMsg))
		}
	})

	t.Run("effort", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		m.resolvedSessionModel.ReasoningEffort = "high"
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 1 {
			t.Fatalf("SetModel calls = %d, want 1", len(conv.setModelCalls))
		}
		assertNoSessionCreated(t, conv, 0)
		if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
			t.Fatalf("state = phase:%v session:%q, want idle / sess-test-0001", m.phase, m.sessionID)
		}
		if !strings.Contains(stripANSIstr(m.statusMsg), "already on openai/gpt-5 (high)") {
			t.Fatalf("status = %q, want 'already on openai/gpt-5 (high)'", stripANSIstr(m.statusMsg))
		}
	})
}

func TestResumedSessionEffortSwitchThenNoOpShortCircuits(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{ProviderID: "anthropic", ModelID: "claude-sonnet", ReasoningEffort: "low"})
	m.sessionSelectionAdopted = true
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "low", RequestedReasoningEffort: "low",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "low",
	}
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "high", RequestedReasoningEffort: "high",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
	}

	// First switch changes effort on the resumed session.
	mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 1 {
		t.Fatalf("after first switch: setModel=%d saves=%d, want 1/1", len(conv.setModelCalls), store.saves)
	}

	// Repeating the same effort pick now skips the RPC and persists workspace choice.
	mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 2 {
		t.Fatalf("after repeated pick: setModel=%d saves=%d, want 1/2", len(conv.setModelCalls), store.saves)
	}
	if m.phase != phaseIdle || !strings.Contains(stripANSIstr(m.statusMsg), "already on openai/gpt-5 (high)") {
		t.Fatalf("state = phase:%v status:%q, want idle / already on openai/gpt-5 (high)", m.phase, stripANSIstr(m.statusMsg))
	}
}

func TestAgentBoundRefusalDoesNotDiscardEffortResetOrSteppedDownChange(t *testing.T) {
	t.Run("same model with explicit default effort reset does not short-circuit", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		m.caps = resetCaps()
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.createModelSelection = initial
		m.modelCatalog.active = initial
		// Agent-bound session: Override* fields are empty even though workspace has effort "high".
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
		}
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "source"`)
		conv.caps = resetCaps()

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: new("")}, "GPT-5")
		m = mm.(Model)
		batch := runCmd(cmd).(tea.BatchMsg)
		mm, fallbackCmd := m.Update(runCmd(batch[0]))
		m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

		if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 1 {
			t.Fatalf("setModelCalls=%d carryoverCalls=%d, want 1/1 (explicit &\"\" reset must not be discarded)",
				len(conv.setModelCalls), conv.carryoverCalls())
		}
		if store.lastSel.ReasoningEffort != "" || m.createModelSelection.ReasoningEffort != "" {
			t.Fatalf("saved=%+v create=%+v, want cleared effort", store.lastSel, m.createModelSelection)
		}
	})

	t.Run("stepped-down effort max->high does not short-circuit on agent-bound refusal", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "max",
		}
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 1 || conv.forkCount != 1 {
			t.Fatalf("setModelCalls=%d forkCount=%d, want 1/1 (changing requested max to high must not short-circuit)",
				len(conv.setModelCalls), conv.forkCount)
		}
	})
}

func TestOlderServerSavedOnlyClearAndFailedForkDoNotFakeNoOp(t *testing.T) {
	t.Run("repeated effort default on older server keeps honest warning", func(t *testing.T) {
		store := &fakeStore{}
		m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{ReasoningEffort: "high"})
		m.resolvedSessionModel.ReasoningEffort = "high"
		m.resolvedSessionModel.RequestedReasoningEffort = "high"

		mm, cmd, _ := m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if !strings.Contains(stripANSIstr(m.statusMsg), "saved effort override cleared") {
			t.Fatalf("first clear status = %q, want saved-only clear warning", stripANSIstr(m.statusMsg))
		}

		// Second pick must NOT falsely claim "already on default effort" because the server kept high.
		mm, cmd, _ = m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		status := stripANSIstr(m.statusMsg)
		if strings.Contains(status, "already on") {
			t.Fatalf("second clear falsely claimed %q while server kept active effort", status)
		}
		if !strings.Contains(status, "saved effort override cleared") {
			t.Fatalf("second clear status = %q, want honest saved-only warning", status)
		}
	})

	t.Run("failed effort fork on older server does not suppress retry", func(t *testing.T) {
		store := &fakeStore{}
		m := newModelsModel(t, sampleModels(), store, modelsCaps(), client.ModelSelection{ReasoningEffort: "low"})
		m.resolvedSessionModel.ReasoningEffort = "low"
		conv := m.deps.Session.(*fakeConv)
		conv.forkErr = errors.New("boom")

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)
		if conv.forkCount != 1 {
			t.Fatalf("first forkCount = %d, want 1", conv.forkCount)
		}

		// Retry with the same "high" tier must attempt the fork again rather than short-circuiting.
		conv.forkErr = nil
		mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)
		if conv.forkCount != 2 {
			t.Fatalf("retry forkCount = %d, want 2 after failed effort handoff", conv.forkCount)
		}
	})

	t.Run("clearSavedEffort carryover on older in-place server does not suppress SetModel clear", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		caps := inPlaceCaps() // SessionModelSwitch=true, SessionModelReset=false
		m.caps = caps
		conv.caps = caps
		m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.modelCatalog.active = m.createModelSelection

		// Cross-provider carryover with explicit &"" clears saved effort while server keeps active effort.
		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("")}, "Claude")
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)
		if !m.liveSessionKeepsClearedEffort {
			t.Fatal("expected liveSessionKeepsClearedEffort=true after clearSavedEffort carryover")
		}

		// Subsequent /effort default must still call SetModel rather than falsely short-circuiting.
		mm, cmd, _ = m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 1 {
			t.Fatalf("setModelCalls = %d, want 1 (must not suppress valid SetModel clear)", len(conv.setModelCalls))
		}
	})
	t.Run("saved-only clear survives untouched cross-provider carryover on older server", func(t *testing.T) {
		store := &fakeStore{}
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.deps.SelectionStore = store
		caps := modelsCaps() // SessionModelSwitch=false, SessionModelReset=false
		m.caps = caps
		conv.caps = caps
		m.createModelSelection = client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m.modelCatalog.active = m.createModelSelection
		m.resolvedSessionModel = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		// Older server does not echo RequestedReasoningEffort on the forked target.
		conv.resolvedModel = client.ResolvedModel{ProviderID: "openrouter", ModelID: "anthropic/claude"}

		// First: saved-only effort clear sets liveSessionKeepsClearedEffort.
		mm, cmd, _ := m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if !m.liveSessionKeepsClearedEffort {
			t.Fatal("expected liveSessionKeepsClearedEffort=true after saved-only clear")
		}

		// Second: cross-provider carryover with untouched effort keeps the live effort server-side.
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)
		if !m.liveSessionKeepsClearedEffort {
			t.Fatal("expected liveSessionKeepsClearedEffort=true after untouched older-server carryover")
		}

		// Third: /effort default must still warn honestly instead of claiming "already on default effort".
		mm, cmd, _ = m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		status := stripANSIstr(m.statusMsg)
		if strings.Contains(status, "already on") {
			t.Fatalf("status = %q, must not claim already on default effort", status)
		}
		if !strings.Contains(status, "saved effort override cleared") {
			t.Fatalf("status = %q, want saved-only clear warning", status)
		}
	})
}

func TestResumedAgentBoundClearAndResetNeverShortCircuit(t *testing.T) {
	t.Run("resumed agent-bound session /effort default probes and forks with reset", func(t *testing.T) {
		store := &fakeStore{}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
		m.sessionSelectionAdopted = true
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		mm, cmd, _ := m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 1 || conv.forkResetEffortCount != 1 {
			t.Fatalf("setModelCalls=%d forkResetEffortCount=%d, want 1/1", len(conv.setModelCalls), conv.forkResetEffortCount)
		}
	})

	t.Run("resumed agent-bound session Server default probes and carryover-forks", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			resolved client.ResolvedModel
		}{
			{
				name: "with agent effort high",
				resolved: client.ResolvedModel{
					ProviderID: "openai", ModelID: "gpt-5",
					ReasoningEffort: "high", RequestedReasoningEffort: "high",
				},
			},
			{
				name: "with empty agent effort",
				resolved: client.ResolvedModel{
					ProviderID: "openai", ModelID: "gpt-5",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
				m, conv := newModelSwitchHandoff(t, loader)
				loader.conv = conv
				m.caps = resetCaps()
				conv.caps = resetCaps()
				m.sessionSelectionAdopted = true
				m.resolvedSessionModel = tc.resolved
				conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "source"`)

				mm, cmd, _ := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
				m = mm.(Model)
				batch := runCmd(cmd).(tea.BatchMsg)
				mm, fallbackCmd := m.Update(runCmd(batch[0]))
				m = feedModelSwitchBusiness(t, mm.(Model), fallbackCmd)

				if len(conv.setModelCalls) != 1 || conv.carryoverCalls() != 1 || conv.resetModelCarryover != 1 {
					t.Fatalf("setModelCalls=%d carryovers=%d resetCarryover=%d, want 1/1/1",
						len(conv.setModelCalls), conv.carryoverCalls(), conv.resetModelCarryover)
				}
			})
		}
	})

	t.Run("re-pick same model on agent-bound session remembers refusal and still forks on /effort default", func(t *testing.T) {
		store := &fakeStore{}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
		m.sessionSelectionAdopted = true
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)
		conv.setModelErr = grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "sess-test-0001"`)

		// 1. Re-pick same model (untouched effort): probes SetModel once, learns agent-bound, short-circuits without fork.
		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 1 || conv.forkCount != 0 || m.phase != phaseIdle {
			t.Fatalf("after first re-pick: setModel=%d forks=%d phase=%v, want 1/0/idle", len(conv.setModelCalls), conv.forkCount, m.phase)
		}

		// 2. Re-pick same model again: remembers agent-bound and avoids repeat SetModel probe.
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 1 || conv.forkCount != 0 || m.phase != phaseIdle {
			t.Fatalf("after second re-pick: setModel=%d forks=%d phase=%v, want 1/0/idle", len(conv.setModelCalls), conv.forkCount, m.phase)
		}

		// 3. Now run /effort default: must fork with effort reset instead of falsely saying "already on default effort".
		mm, cmd, _ = m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if conv.forkResetEffortCount != 1 {
			t.Fatalf("forkResetEffortCount = %d, want 1 after /effort default on agent-bound session", conv.forkResetEffortCount)
		}
		if len(conv.setModelCalls) != 1 {
			t.Fatalf("setModelCalls = %d, want 1 (should skip doomed repeat probe on known agent-bound session)", len(conv.setModelCalls))
		}
	})
}

func TestNoOpPickAlwaysPersistsWorkspaceSelection(t *testing.T) {
	t.Run("repeated no-op picks keep saving so concurrent TUIs stay in sync", func(t *testing.T) {
		store := &fakeStore{}
		sel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), sel)
		m.resolvedSessionModel.ReasoningEffort = "high"
		m.resolvedSessionModel.RequestedReasoningEffort = "high"
		conv := m.deps.Session.(*fakeConv)

		// First no-op pick saves sel with zero RPCs.
		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 0 || store.saves != 1 || store.lastSel != sel {
			t.Fatalf("first pick: setModels=%d saves=%d lastSel=%+v, want 0/1/%+v", len(conv.setModelCalls), store.saves, store.lastSel, sel)
		}

		// Simulate another TUI overwriting models.yaml with a different model, then re-pick in this TUI.
		store.lastSel = client.ModelSelection{ProviderID: "openrouter", ModelID: "anthropic/claude"}
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 0 || store.saves != 2 || store.lastSel != sel {
			t.Fatalf("second pick: setModels=%d saves=%d lastSel=%+v, want 0/2/%+v", len(conv.setModelCalls), store.saves, store.lastSel, sel)
		}
	})

	t.Run("failed save allows retry on next no-op pick without RPC", func(t *testing.T) {
		store := &fakeStore{err: errors.New("disk full")}
		sel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), sel)
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if store.saves != 1 || !strings.Contains(stripANSIstr(m.statusMsg), "could not persist") {
			t.Fatalf("after failed save: saves=%d status=%q, want 1 / could not persist", store.saves, stripANSIstr(m.statusMsg))
		}

		// Clear error and pick again: retries save without RPC.
		store.err = nil
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 0 || store.saves != 2 || store.lastSel != sel {
			t.Fatalf("after retry: setModels=%d saves=%d lastSel=%+v, want 0/2/%+v",
				len(conv.setModelCalls), store.saves, store.lastSel, sel)
		}
	})
}

func TestReconcileThenExplicitInPlaceSwitchRestoresNoOpShortcut(t *testing.T) {
	store := &fakeStore{}
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"})
	m.liveSessionKeepsClearedPick = true // simulates prior catalog reconcile
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5-mini",
		OverrideProviderID: "openai", OverrideModelID: "gpt-5-mini",
	}

	// Explicit in-place switch succeeds and clears liveSessionKeepsClearedPick.
	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || m.liveSessionKeepsClearedPick {
		t.Fatalf("after switch: setModels=%d keepsCleared=%v, want 1/false", len(conv.setModelCalls), m.liveSessionKeepsClearedPick)
	}

	// Picking the same model again now short-circuits the RPC cleanly.
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 2 || m.phase != phaseIdle {
		t.Fatalf("repeat pick after reconcile+switch: setModels=%d saves=%d phase=%v, want 1/2/idle",
			len(conv.setModelCalls), store.saves, m.phase)
	}
}
