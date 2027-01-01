package ui

import (
	"errors"
	"testing"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

var errBoom = errors.New("boom")

// These tests pin the client-side state flags that gate the no-op shortcuts:
// agentBoundSessionID follows a fork or switch successor and is dropped when a
// different session binds, and liveSessionKeepsClearedEffort is cleared at every
// point the client re-learns the live session's effort and set when an effort
// handoff fails.

func TestAgentBoundSessionIDFollowsSuccessorAndResetsOnRebind(t *testing.T) {
	t.Run("effort fork carries agent-bound to the successor", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{ReasoningEffort: "low"})
		m.resolvedSessionModel.ReasoningEffort = "low"
		m.agentBoundSessionID = m.sessionID
		oldID := m.sessionID

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)
		if m.sessionID == oldID {
			t.Fatalf("session = %q, want a fork successor", m.sessionID)
		}
		if !m.isKnownAgentBound() {
			t.Fatalf("agentBoundSessionID = %q, want the successor %q", m.agentBoundSessionID, m.sessionID)
		}
	})

	t.Run("model carryover switch carries agent-bound to the successor", func(t *testing.T) {
		loader := &handoffTranscriptLoader{}
		m, c := newModelSwitchHandoff(t, loader)
		loader.conv = c
		loader.transcript = client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}
		m.agentBoundSessionID = m.sessionID

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)
		if m.sessionID == "source" {
			t.Fatalf("session = %q, want the switch successor", m.sessionID)
		}
		if !m.isKnownAgentBound() {
			t.Fatalf("agentBoundSessionID = %q, want the successor %q", m.agentBoundSessionID, m.sessionID)
		}
	})

	t.Run("binding a different session drops the flag", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
		m.agentBoundSessionID = m.sessionID
		m = m.bindSessionID("another-session")
		if m.agentBoundSessionID != "" {
			t.Fatalf("agentBoundSessionID = %q, want cleared after binding another session", m.agentBoundSessionID)
		}
	})
}

func TestLiveSessionKeepsClearedEffortLifecycle(t *testing.T) {
	t.Run("adopting a transcript clears it", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		m.liveSessionKeepsClearedEffort = true
		mm, _, _ := m.adoptAuthoritativeTranscript(client.SessionListItem{ID: "resumed"}, conversation{}, client.SessionSnapshot{Capabilities: resetCaps()})
		if mm.(Model).liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort still set after adopting another session's transcript")
		}
	})

	t.Run("execution picker create clears it", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		m.liveSessionKeepsClearedEffort = true
		m.executionPicker = executionPickerState{open: true, creating: true, token: 7}
		mm, _ := m.Update(executionCreatedMsg{
			token: 7, oldID: m.sessionID,
			ready: client.SessionReadyMsg{SessionID: "exec-session", Capabilities: resetCaps()},
		})
		if mm.(Model).liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort still set after the execution picker created a session")
		}
	})

	t.Run("connect fallback clears it", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, resetCaps(), client.ModelSelection{})
		m.liveSessionKeepsClearedEffort = true
		mm, _ := m.Update(connectFallbackMsg{
			ready:    client.SessionReadyMsg{SessionID: "fallback", Capabilities: resetCaps()},
			rejected: client.ModelSelection{ProviderID: "gone", ModelID: "model"},
			err:      errBoom,
		})
		if mm.(Model).liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort still set after the connect fallback bound a new session")
		}
	})

	t.Run("fresh-session restart clears it", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
		m.sessionID = "" // no live session to carry over: the pick restarts from scratch
		m.liveSessionKeepsClearedEffort = true

		mm, _, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude"}, "Claude")
		got := mm.(Model)
		if got.phase != phaseConnecting {
			t.Fatalf("phase = %v, want a restart onto a fresh session", got.phase)
		}
		if got.liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort still set after restarting onto a fresh session")
		}
	})

	t.Run("in-place model switch clears it", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
		c := m.deps.Session.(*fakeConv)
		c.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini"}
		m.liveSessionKeepsClearedEffort = true

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
		m = feedCmd(t, mm.(Model), cmd)
		if len(c.setModelCalls) != 1 {
			t.Fatalf("SetModel calls = %d, want 1 in-place switch", len(c.setModelCalls))
		}
		if m.liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort still set after an in-place model switch")
		}
	})

	t.Run("failed effort handoff sets it so a retry forks again", func(t *testing.T) {
		// The session's resolved effort is already "high" through inheritance while
		// the stored override is "low". A failed fork to "high" leaves the client's
		// selection at "high"; without the flag the retry would look like a no-op.
		m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{ReasoningEffort: "low"})
		m.resolvedSessionModel.ReasoningEffort = "high"
		m.resolvedSessionModel.RequestedReasoningEffort = "high"
		c := m.deps.Session.(*fakeConv)
		c.forkErr = errBoom

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)
		if c.forkCount != 1 {
			t.Fatalf("first forkCount = %d, want 1", c.forkCount)
		}
		if !m.liveSessionKeepsClearedEffort {
			t.Fatal("liveSessionKeepsClearedEffort not set after the effort handoff failed")
		}
		c.forkErr = nil
		mm, cmd, _ = m.switchEffort(m.effortSelection("high"))
		m = feedCmd(t, mm.(Model), cmd)
		if c.forkCount != 2 {
			t.Fatalf("retry forkCount = %d, want 2", c.forkCount)
		}
	})
}
