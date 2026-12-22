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
			m.modelCatalog.persistedWorkspace = initial
			m.modelCatalog.persistedWorkspaceSet = true
			m.resolvedSessionModel.ReasoningEffort = "high"
			m.resolvedSessionModel.RequestedReasoningEffort = "high"
			m.conv.addUser("kept message")
			m.queued = []string{"queued follow-up"}
			conv := m.deps.Session.(*fakeConv)

			// Re-pick the exact same model (untouched effort) -> pure no-op.
			mm, cmd, handled := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
			m = mm.(Model)
			if !handled {
				t.Fatal("chooseModelChange should handle no-op pick")
			}
			if cmd != nil {
				t.Fatalf("pure no-op should return nil cmd, got non-nil")
			}
			if m.phase != phaseIdle || m.sessionID != "sess-test-0001" {
				t.Fatalf("state = phase:%v session:%q, want phaseIdle / sess-test-0001", m.phase, m.sessionID)
			}
			if len(conv.setModelCalls) != 0 {
				t.Fatalf("SetModel calls = %+v, want none", conv.setModelCalls)
			}
			assertNoSessionCreated(t, conv, 0)
			if store.saves != 0 {
				t.Fatalf("store.saves = %d, want 0", store.saves)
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

			// Re-pick with explicit same effort ("high") -> also pure no-op.
			mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: new("high")}, "GPT-5")
			m = mm.(Model)
			if cmd != nil || m.phase != phaseIdle || len(conv.setModelCalls) != 0 || store.saves != 0 {
				t.Fatalf("explicit same effort did not short-circuit: cmd=%v phase=%v setModels=%d saves=%d",
					cmd != nil, m.phase, len(conv.setModelCalls), store.saves)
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

	// Second pick of openai/gpt-5 now matches both stored override and workspace -> pure no-op.
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
	m = mm.(Model)
	if cmd != nil || m.phase != phaseIdle || len(conv.setModelCalls) != 1 || store.saves != 1 {
		t.Fatalf("second pick did not short-circuit: cmd=%v phase=%v setModels=%d saves=%d",
			cmd != nil, m.phase, len(conv.setModelCalls), store.saves)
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

	// Second Server default pick is now a pure no-op (zero RPCs and zero saves).
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
	m = mm.(Model)
	if cmd != nil || m.phase != phaseIdle || len(conv.setModelCalls) != 0 || store.saves != 1 {
		t.Fatalf("second reset did not pure-short-circuit: cmd=%v phase=%v setModels=%d saves=%d",
			cmd != nil, m.phase, len(conv.setModelCalls), store.saves)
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
			m.modelCatalog.persistedWorkspace = initial
			m.modelCatalog.persistedWorkspaceSet = true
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
			if store.saves != 0 {
				t.Fatalf("store.saves = %d, want 0", store.saves)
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

	// Re-picking "high" once explicitly pinned short-circuits cleanly.
	mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 1 || m.phase != phaseIdle {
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

	// Repeating the same effort pick is now a pure client-side no-op.
	mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
	m = feedCmd(t, mm.(Model), cmd)
	if len(conv.setModelCalls) != 1 || store.saves != 1 {
		t.Fatalf("after repeated pick: setModel=%d saves=%d, want 1/1", len(conv.setModelCalls), store.saves)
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
		m.modelCatalog.persistedWorkspace = initial
		m.modelCatalog.persistedWorkspaceSet = true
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
}

func TestWorkspaceMatchingGlobalDefaultAdoptedAndFailedSaveRetry(t *testing.T) {
	t.Run("workspace inheriting global default still persists workspace entry without RPC", func(t *testing.T) {
		store := &fakeStore{}
		global := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), global)
		m.modelCatalog.globalDefault = global
		// Workspace has NO entry of its own yet (persistedWorkspaceSet == false).
		m.resolvedSessionModel.ReasoningEffort = "high"
		m.resolvedSessionModel.RequestedReasoningEffort = "high"
		conv := m.deps.Session.(*fakeConv)

		// First explicit pick skips RPC but writes the workspace entry so future global-default changes won't override it.
		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 0 || store.saves != 1 || store.lastSel != global {
			t.Fatalf("first pick: setModels=%d saves=%d lastSel=%+v, want 0/1/%+v", len(conv.setModelCalls), store.saves, store.lastSel, global)
		}

		// Second pick after confirmed save is now a pure no-op (0 RPCs, 0 saves).
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = mm.(Model)
		if cmd != nil || store.saves != 1 || len(conv.setModelCalls) != 0 {
			t.Fatalf("second pick: cmd=%v saves=%d setModels=%d, want nil/1/0", cmd != nil, store.saves, len(conv.setModelCalls))
		}
	})

	t.Run("adopted session matching persisted workspace skips both RPC and write", func(t *testing.T) {
		store := &fakeStore{}
		ws := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), ws)
		m.modelCatalog.persistedWorkspace = ws
		m.modelCatalog.persistedWorkspaceSet = true
		m.sessionSelectionAdopted = true
		m.resolvedSessionModel = client.ResolvedModel{
			ProviderID: "openai", ModelID: "gpt-5",
			ReasoningEffort: "high", RequestedReasoningEffort: "high",
			OverrideProviderID: "openai", OverrideModelID: "gpt-5", OverrideReasoningEffort: "high",
		}
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = mm.(Model)
		if cmd != nil || store.saves != 0 || len(conv.setModelCalls) != 0 || m.sessionSelectionAdopted {
			t.Fatalf("adopted matching pick: cmd=%v saves=%d setModels=%d adopted=%v, want nil/0/0/false",
				cmd != nil, store.saves, len(conv.setModelCalls), m.sessionSelectionAdopted)
		}
	})

	t.Run("failed save allows retry on next no-op pick without RPC", func(t *testing.T) {
		store := &fakeStore{err: errors.New("disk full")}
		sel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), sel)
		conv := m.deps.Session.(*fakeConv)

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if store.saves != 1 || m.modelCatalog.persistedWorkspaceSet {
			t.Fatalf("after failed save: saves=%d persistedSet=%v, want 1/false", store.saves, m.modelCatalog.persistedWorkspaceSet)
		}

		// Clear error and pick again: retries save without RPC, then marks persisted.
		store.err = nil
		mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5"}, "GPT-5")
		m = feedCmd(t, mm.(Model), cmd)
		if len(conv.setModelCalls) != 0 || store.saves != 2 || !m.modelCatalog.persistedWorkspaceSet {
			t.Fatalf("after retry: setModels=%d saves=%d persistedSet=%v, want 0/2/true",
				len(conv.setModelCalls), store.saves, m.modelCatalog.persistedWorkspaceSet)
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

	// Picking the same model again now short-circuits cleanly.
	mm, cmd, _ = m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = mm.(Model)
	if cmd != nil || len(conv.setModelCalls) != 1 || store.saves != 1 {
		t.Fatalf("repeat pick after reconcile+switch: cmd=%v setModels=%d saves=%d, want nil/1/1",
			cmd != nil, len(conv.setModelCalls), store.saves)
	}
}
