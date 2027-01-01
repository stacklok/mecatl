package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

// inheritedEffortModel builds a TUI-created (non-adopted) session whose server
// or alias default resolves an effort tier while every Override* field is empty.
func inheritedEffortModel(t *testing.T, store SelectionStore) Model {
	t.Helper()
	m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
	m.resolvedSessionModel = client.ResolvedModel{
		ProviderID: "openai", ModelID: "gpt-5",
		ReasoningEffort: "medium", RequestedReasoningEffort: "medium",
	}
	return m
}

func TestInheritedEffortDefaultNoOpsOnTUICreatedSession(t *testing.T) {
	t.Run("effort default", func(t *testing.T) {
		store := &fakeStore{}
		m := inheritedEffortModel(t, store)
		c := m.deps.Session.(*fakeConv)

		mm, cmd, handled := m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if !handled || m.phase != phaseIdle {
			t.Fatalf("handled=%v phase=%v, want true/idle", handled, m.phase)
		}
		if len(c.setModelCalls) != 0 || c.forkCount != 0 {
			t.Fatalf("setModel=%d fork=%d, want no RPC for a re-pick of the inherited default", len(c.setModelCalls), c.forkCount)
		}
		if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on") || strings.Contains(status, "reset to") {
			t.Fatalf("status = %q, want an 'already on' note", status)
		}
		if store.saves != 1 || !store.lastSel.IsZero() {
			t.Fatalf("store saves=%d lastSel=%+v, want one zero save", store.saves, store.lastSel)
		}
	})

	t.Run("server default", func(t *testing.T) {
		store := &fakeStore{}
		m := inheritedEffortModel(t, store)
		c := m.deps.Session.(*fakeConv)

		mm, cmd, handled := m.chooseModelChange(client.ModelChange{ResetModel: true, ReasoningEffort: new("")}, serverDefaultLabel)
		m = feedCmd(t, mm.(Model), cmd)
		if !handled || m.phase != phaseIdle {
			t.Fatalf("handled=%v phase=%v, want true/idle", handled, m.phase)
		}
		if len(c.setModelCalls) != 0 || c.forkCount != 0 {
			t.Fatalf("setModel=%d fork=%d, want no RPC for Server default on an inherited-default session", len(c.setModelCalls), c.forkCount)
		}
		if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on server default") {
			t.Fatalf("status = %q, want 'already on server default'", status)
		}
	})

	// Control: an adopted session cannot tell an inherited default from an
	// agent-bound one, so the same pick still reaches the server.
	t.Run("adopted session still probes", func(t *testing.T) {
		m := inheritedEffortModel(t, &fakeStore{})
		m.sessionSelectionAdopted = true
		c := m.deps.Session.(*fakeConv)

		mm, cmd, _ := m.switchEffort(m.effortSelection(""))
		m = feedCmd(t, mm.(Model), cmd)
		if len(c.setModelCalls) != 1 {
			t.Fatalf("SetModel calls = %d, want 1 probe on an adopted session", len(c.setModelCalls))
		}
	})
}

func TestModelsPickerEnterOnActiveRowShortCircuits(t *testing.T) {
	t.Run("model re-pick", func(t *testing.T) {
		store := &fakeStore{}
		initial := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), initial)
		c := m.deps.Session.(*fakeConv)
		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd)
		m = pressModelsKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // past Server default onto openai/gpt-5

		mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)
		if !handled || m.phase != phaseIdle || m.modal != nil {
			t.Fatalf("handled=%v phase=%v modal=%T, want true/idle/closed", handled, m.phase, m.modal)
		}
		if len(c.setModelCalls) != 0 || c.carryoverCalls() != 0 || c.forkCount != 0 {
			t.Fatalf("setModel=%d carryover=%d fork=%d, want no RPC", len(c.setModelCalls), c.carryoverCalls(), c.forkCount)
		}
		if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on openai/gpt-5") {
			t.Fatalf("status = %q, want 'already on openai/gpt-5'", status)
		}
		if store.saves != 1 || store.lastSel != initial {
			t.Fatalf("store saves=%d lastSel=%+v, want 1 / %+v", store.saves, store.lastSel, initial)
		}
	})

	t.Run("server default", func(t *testing.T) {
		store := &fakeStore{}
		m := newModelsModel(t, sampleModels(), store, resetCaps(), client.ModelSelection{})
		c := m.deps.Session.(*fakeConv)
		mm, cmd := m.runModels()
		m = feedCmd(t, mm.(Model), cmd) // cursor starts on the Server default row

		mm, cmd, handled := m.onOverlayKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = feedCmd(t, mm.(Model), cmd)
		if !handled || m.phase != phaseIdle || m.modal != nil {
			t.Fatalf("handled=%v phase=%v modal=%T, want true/idle/closed", handled, m.phase, m.modal)
		}
		if len(c.setModelCalls) != 0 || c.carryoverCalls() != 0 || c.forkCount != 0 {
			t.Fatalf("setModel=%d carryover=%d fork=%d, want no RPC", len(c.setModelCalls), c.carryoverCalls(), c.forkCount)
		}
		if status := stripANSIstr(m.statusMsg); !strings.Contains(status, "already on server default") {
			t.Fatalf("status = %q, want 'already on server default'", status)
		}
	})
}
