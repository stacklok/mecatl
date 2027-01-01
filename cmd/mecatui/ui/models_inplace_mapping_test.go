package ui

import (
	"testing"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

// TestEffortDefaultTierSendsEmptyEffortPointer proves that picking the default
// tier in /effort sends a pointer to "" to SetModel, which is how the server is
// told to clear the effort; an absent effort would keep the old one.
func TestEffortDefaultTierSendsEmptyEffortPointer(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{ReasoningEffort: "high"})
	m.resolvedSessionModel.ReasoningEffort = "high"
	conv := m.deps.Session.(*fakeConv)
	conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"}

	mm, cmd, handled := m.switchEffort(m.effortSelection(""))
	if !handled {
		t.Fatal("switchEffort did not handle the pick")
	}
	_ = feedCmd(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 1 {
		t.Fatalf("SetModel calls = %+v, want exactly one", conv.setModelCalls)
	}
	change := conv.setModelCalls[0].change
	if change.ReasoningEffort == nil || *change.ReasoningEffort != "" || change.ProviderID != "" || change.ModelID != "" {
		t.Fatalf("change = %+v, want only a non-nil pointer to an empty effort", change)
	}
	assertNoSessionCreated(t, conv, 0)
}

// TestModelsPickOmitsEmptyEffortAndKeepsNamedOne proves /models sends the effort
// only when the pick names one: an empty effort is left out (so the session's
// own effort stays), a named one rides along.
func TestModelsPickOmitsEmptyEffortAndKeepsNamedOne(t *testing.T) {
	for name, tc := range map[string]struct {
		change client.ModelChange
		want   string // "" means the effort must be nil
	}{
		"empty effort is omitted": {change: client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}},
		"named effort is sent":    {change: client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: new("high")}, want: "high"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
			conv := m.deps.Session.(*fakeConv)
			conv.setModelResolved = client.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5-mini"}

			mm, cmd, _ := m.chooseModelChange(tc.change, "GPT-5 mini")
			_ = feedCmd(t, mm.(Model), cmd)

			if len(conv.setModelCalls) != 1 {
				t.Fatalf("SetModel calls = %+v, want exactly one", conv.setModelCalls)
			}
			got := conv.setModelCalls[0].change.ReasoningEffort
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("effort = %q, want it omitted (nil)", *got)
			case tc.want != "" && (got == nil || *got != tc.want):
				t.Fatalf("effort = %v, want a pointer to %q", got, tc.want)
			}
		})
	}
}

// TestInPlaceSwitchForksWhenSessionProviderIsUnknown proves the TUI falls back
// to the fork when the bound session's provider is not yet known: SetModel is
// never called, because the server could not tell which provider the pick
// belongs to.
func TestInPlaceSwitchForksWhenSessionProviderIsUnknown(t *testing.T) {
	t.Run("model pick", func(t *testing.T) {
		loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
		m, conv := newModelSwitchHandoff(t, loader)
		loader.conv = conv
		m.caps = inPlaceCaps()
		m.resolvedSessionModel.ProviderID = ""

		mm, cmd, _ := m.chooseModelChange(client.ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, "GPT-5 mini")
		m = feedModelSwitchBusiness(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 0 {
			t.Fatalf("SetModel called for a session of unknown provider: %+v", conv.setModelCalls)
		}
		if m.sessionID != "sess-test-0002" || conv.carryoverCount != 1 {
			t.Fatalf("session = %q carryovers = %d, want the forked sess-test-0002 after one carryover", m.sessionID, conv.carryoverCount)
		}
	})

	t.Run("effort pick", func(t *testing.T) {
		m := newModelsModel(t, sampleModels(), &fakeStore{}, inPlaceCaps(), client.ModelSelection{})
		conv := m.deps.Session.(*fakeConv)
		m.resolvedSessionModel.ProviderID = ""

		mm, cmd, _ := m.switchEffort(m.effortSelection("high"))
		_ = feedCmd(t, mm.(Model), cmd)

		if len(conv.setModelCalls) != 0 {
			t.Fatalf("SetModel called for a session of unknown provider: %+v", conv.setModelCalls)
		}
		if conv.forkCount != 1 || conv.forkedEffort != "high" {
			t.Fatalf("fork = count %d effort %q, want one fork at high", conv.forkCount, conv.forkedEffort)
		}
	})
}

// TestModelPickWithoutProviderForksInsteadOfSwitchingInPlace proves a pick that
// names a model but no provider keeps the fork, which resolves the provider
// server-side: SetModel would have to guess which provider the model is on.
func TestModelPickWithoutProviderForksInsteadOfSwitchingInPlace(t *testing.T) {
	loader := &handoffTranscriptLoader{transcript: client.SessionTranscript{SessionID: "sess-test-0002", Complete: true}}
	m, conv := newModelSwitchHandoff(t, loader)
	loader.conv = conv
	m.caps = inPlaceCaps()

	mm, cmd, _ := m.chooseModelChange(client.ModelChange{ModelID: "gpt-5-mini"}, "GPT-5 mini")
	m = feedModelSwitchBusiness(t, mm.(Model), cmd)

	if len(conv.setModelCalls) != 0 {
		t.Fatalf("SetModel called for a pick with no provider: %+v", conv.setModelCalls)
	}
	if m.sessionID != "sess-test-0002" || conv.carryoverCount != 1 {
		t.Fatalf("session = %q carryovers = %d, want the forked sess-test-0002 after one carryover", m.sessionID, conv.carryoverCount)
	}
}
