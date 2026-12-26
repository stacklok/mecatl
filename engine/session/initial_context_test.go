package session

import (
	"errors"
	"maps"
	"testing"
	"time"
)

func newInitialContextSession(t *testing.T) *Session {
	t.Helper()
	return New("ic", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
}

func rootFragment(source, text string) InitialContextFragment {
	return InitialContextFragment{
		Text:        text,
		Provenance:  InstructionProvenanceProject,
		TrustTier:   InstructionTrustTierProject,
		HasGuidance: true,
		Meta:        InstructionMeta{InstructionKey: InstructionKey{SourceID: source, Directory: ".", Scope: "."}, Provenance: InstructionProvenanceProject},
	}
}

func userFragment(text string) InitialContextFragment {
	return InitialContextFragment{Text: text, Provenance: InstructionProvenanceSoul, TrustTier: InstructionTrustTierUser, HasGuidance: true}
}

// reasoningHistory returns a fresh history whose messages all carry provider
// replay state.
func reasoningHistory() []Message {
	call := NewToolCall("c1", "Read", nil)
	call.ItemID = "fc_1"
	first := NewAssistantMessage("a", "blob-1", []ToolCall{call})
	first.ReasoningItemID = "rs_1"
	first.ProviderPhase = "commentary"
	second := NewAssistantMessage("b", "blob-2", nil)
	second.ReasoningItemID = "rs_2"
	second.ProviderPhase = "final_answer"
	return []Message{first, NewToolMessage(ToolResult{CallID: "c1", Content: "ok"}), second}
}

func assertReasoning(t *testing.T, msgs []Message, wantCleared func(i int) bool) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != RoleAssistant {
			continue
		}
		cleared := m.Reasoning == "" && m.ReasoningItemID == ""
		if cleared != wantCleared(i) {
			t.Fatalf("message %d reasoning cleared=%v, want %v: %+v", i, cleared, wantCleared(i), m)
		}
		if m.ProviderPhase == "" {
			t.Fatalf("message %d lost ProviderPhase: %+v", i, m)
		}
		for _, c := range m.ToolCalls {
			if c.ItemID == "" {
				t.Fatalf("message %d lost ToolCall.ItemID: %+v", i, m)
			}
		}
	}
}

func TestInitialContextValueMethods(t *testing.T) {
	ic := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root"), userFragment("soul")}, Frozen: true}
	msgs := ic.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Messages = %+v", msgs)
	}
	for i, want := range []string{"root", "soul"} {
		// Turn-0 messages are bare user messages: no provenance or Instruction
		// metadata, matching the request-manifest byte projection.
		if m := msgs[i]; m.Role != RoleUser || m.Text != want || m.Instruction != nil || m.UserPromptProvenance != "" {
			t.Fatalf("Messages[%d] = %+v", i, m)
		}
	}
	if (InitialContext{}).Messages() != nil {
		t.Fatal("empty Messages must be nil")
	}

	clone := ic.Clone()
	clone.Fragments[0].Text = "changed"
	if ic.Fragments[0].Text != "root" {
		t.Fatal("Clone aliases fragments")
	}
	if (InitialContext{}).Clone().Fragments != nil {
		t.Fatal("Clone of nil fragments must stay nil")
	}

	same := ic.Clone()
	same.Frozen, same.ProjectAdmitted = false, true
	same.Fragments[0].HasGuidance = false
	same.Fragments[0].Meta.Bytes = 99
	if !ic.EqualContent(same) {
		t.Fatal("EqualContent must ignore Frozen, ProjectAdmitted, HasGuidance, and Meta")
	}
	for name, mutate := range map[string]func(*InitialContext){
		"text":       func(c *InitialContext) { c.Fragments[1].Text = "x" },
		"provenance": func(c *InitialContext) { c.Fragments[1].Provenance = InstructionProvenanceMemory },
		"trust tier": func(c *InitialContext) { c.Fragments[1].TrustTier = InstructionTrustTierProject },
		"count":      func(c *InitialContext) { c.Fragments = c.Fragments[:1] },
	} {
		other := ic.Clone()
		mutate(&other)
		if ic.EqualContent(other) {
			t.Fatalf("EqualContent ignored a %s change", name)
		}
	}
}

func TestNormalizeInstructionVocabulary(t *testing.T) {
	for _, p := range []string{"", "project", "soul", "memory", "rules", "user_model", "custom", "unknown", "user", "explicit", "driver"} {
		if got := NormalizeInstructionProvenance(p); got != p {
			t.Fatalf("NormalizeInstructionProvenance(%q) = %q, want preserved", p, got)
		}
	}
	if got := NormalizeInstructionProvenance("principal"); got != InstructionProvenanceUnknown {
		t.Fatalf("unrecognized provenance = %q, want unknown", got)
	}
	for in, want := range map[InstructionTrustTier]InstructionTrustTier{
		"": "", "user": "user", "project": "project", "operator": "", "Project": "",
	} {
		if got := NormalizeInstructionTrustTier(in); got != want {
			t.Fatalf("NormalizeInstructionTrustTier(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionInitialContextIsDetached(t *testing.T) {
	s := newInitialContextSession(t)
	ic := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Frozen: true}
	s.RestoreInitialContext(ic)
	ic.Fragments[0].Text = "caller mutation"
	got := s.InitialContext()
	if got.Fragments[0].Text != "root" {
		t.Fatal("RestoreInitialContext aliases the caller")
	}
	got.Fragments[0].Text = "reader mutation"
	if s.InitialContext().Fragments[0].Text != "root" {
		t.Fatal("InitialContext aliases the aggregate")
	}
}

func TestReplaceInitialContextStateGuards(t *testing.T) {
	ic := InitialContext{Fragments: []InitialContextFragment{userFragment("x")}, Frozen: true}
	for _, state := range []State{StateIdle, StateRunning, StateAwaiting} {
		s := newInitialContextSession(t)
		s.State = state
		if err := s.ReplaceInitialContext(ic); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if !s.InitialContext().EqualContent(ic) || !s.InitialContext().Frozen {
			t.Fatalf("%s: not installed", state)
		}
	}
	for _, state := range []State{StateAuthorizing, StateCompleted, StateFailed, StateCancelled} {
		s := newInitialContextSession(t)
		s.State = state
		if err := s.ReplaceInitialContext(ic); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("%s: err = %v, want ErrIllegalTransition", state, err)
		}
		if len(s.InitialContext().Fragments) != 0 {
			t.Fatalf("%s: rejected replace mutated state", state)
		}
	}
	s := newInitialContextSession(t)
	s.pendingWorkspaceEnrollment = &PendingWorkspaceEnrollment{ID: "e"}
	if err := s.ReplaceInitialContext(ic); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("pending enrollment: err = %v", err)
	}
}

func TestReplaceInitialContextClearsReasoningOnlyOnContentChange(t *testing.T) {
	base := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Frozen: true}

	t.Run("equal content keeps reasoning", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(base)
		s.Conversation.Messages = reasoningHistory()
		refrozen := base.Clone()
		refrozen.Fragments[0].Meta.Bytes = 4
		if err := s.ReplaceInitialContext(refrozen); err != nil {
			t.Fatal(err)
		}
		assertReasoning(t, s.Conversation.Messages, func(int) bool { return false })
	})

	t.Run("changed content clears reasoning from index 0 without mutating callers", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(base)
		history := reasoningHistory()
		s.Conversation.Messages = history
		changed := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "edited")}, Frozen: true}
		if err := s.ReplaceInitialContext(changed); err != nil {
			t.Fatal(err)
		}
		assertReasoning(t, s.Conversation.Messages, func(int) bool { return true })
		assertReasoning(t, history, func(int) bool { return false })
		changed.Fragments[0].Text = "caller mutation"
		if s.InitialContext().Fragments[0].Text != "edited" {
			t.Fatal("ReplaceInitialContext aliases the caller")
		}
	})

	t.Run("empty conversation has nothing to clear", func(t *testing.T) {
		s := newInitialContextSession(t)
		if err := s.ReplaceInitialContext(base); err != nil || s.Conversation.Messages != nil {
			t.Fatalf("err=%v messages=%+v", err, s.Conversation.Messages)
		}
	})
}

func TestInvalidateInitialContext(t *testing.T) {
	nestedKey := InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}
	seed := func(t *testing.T, state State) *Session {
		t.Helper()
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true, Frozen: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries: map[InstructionKey]InstructionEntry{
				{SourceID: "ws", Directory: ".", Scope: "."}:  {File: "AGENTS.md", Bytes: 4, Examined: true},
				{SourceID: "ws", Directory: "..", Scope: "."}: {Examined: true},
				nestedKey: {File: "engine/AGENTS.md", Bytes: 6, Examined: true},
			},
			DiscoveryExhausted: true,
			ReplaceWinner:      "ws",
		})
		s.State = state
		return s
	}
	for _, state := range []State{StateIdle, StateCompleted, StateFailed, StateCancelled} {
		s := seed(t, state)
		if err := s.InvalidateInitialContext(); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		ic := s.InitialContext()
		if ic.Frozen || !ic.ProjectAdmitted || len(ic.Fragments) != 1 || ic.Fragments[0].Text != "root" {
			t.Fatalf("%s: InitialContext = %+v, want unfrozen with fragments retained", state, ic)
		}
		snap := s.InstructionSnapshot()
		if len(snap.Entries) != 1 || snap.ReplaceWinner != "ws" || !snap.DiscoveryExhausted || len(snap.VisitedScopes) != 2 {
			t.Fatalf("%s: snapshot = %+v, want root entries dropped and the rest preserved", state, snap)
		}
		if _, ok := snap.Entries[nestedKey]; !ok {
			t.Fatalf("%s: nested entry lost", state)
		}
		if state == StateIdle {
			// The retained fragments let the next run's replace keep reasoning
			// when the reassembled content is unchanged.
			s.Conversation.Messages = reasoningHistory()
			if err := s.ReplaceInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Frozen: true}); err != nil {
				t.Fatal(err)
			}
			assertReasoning(t, s.Conversation.Messages, func(int) bool { return false })
		}
	}
	for _, state := range []State{StateRunning, StateAwaiting, StateAuthorizing} {
		s := seed(t, state)
		if err := s.InvalidateInitialContext(); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("%s: err = %v, want ErrIllegalTransition", state, err)
		}
		if !s.InitialContext().Frozen || len(s.InstructionSnapshot().Entries) != 3 {
			t.Fatalf("%s: rejected invalidate mutated state", state)
		}
	}
	s := seed(t, StateIdle)
	s.pendingWorkspaceEnrollment = &PendingWorkspaceEnrollment{ID: "e"}
	if err := s.InvalidateInitialContext(); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("pending enrollment: err = %v", err)
	}
}

func keepAllNested(string) bool { return true }

func keepAllInitial(InitialContextFragment) bool { return true }

func TestRevokeProjectInstructionsDetectsNonMessageChanges(t *testing.T) {
	rootKey := InstructionKey{SourceID: "gone", Directory: ".", Scope: "."}
	rejectGone := func(f InitialContextFragment) bool { return f.Meta.SourceID != "gone" }

	t.Run("only initial context", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root"), userFragment("soul")}, Frozen: true})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, rejectGone)
		if !changed || !initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		ic := s.InitialContext()
		if len(ic.Fragments) != 1 || ic.Fragments[0].Text != "soul" || !ic.Frozen {
			t.Fatalf("InitialContext = %+v", ic)
		}
	})

	t.Run("only root entry", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries:       map[InstructionKey]InstructionEntry{rootKey: {Bytes: 3, Examined: true}},
		})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, rejectGone)
		if !changed || initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		snap := s.InstructionSnapshot()
		if len(snap.Entries) != 0 || len(snap.VisitedScopes) != 2 {
			t.Fatalf("snapshot = %+v, want root entry dropped and VisitedScopes untouched", snap)
		}
	})

	t.Run("only nested entry resets visited scopes", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries:       map[InstructionKey]InstructionEntry{{SourceID: "gone", Directory: "engine", Scope: "engine"}: {Examined: true}},
		})
		changed, initialChanged, err := s.RevokeProjectInstructions(func(id string) bool { return id != "gone" }, keepAllInitial)
		if !changed || initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		snap := s.InstructionSnapshot()
		if len(snap.Entries) != 0 || !maps.Equal(snap.VisitedScopes, map[ExecPath]struct{}{".": {}}) {
			t.Fatalf("snapshot = %+v", snap)
		}
	})

	t.Run("only replace winner", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.ReplaceInstructionSnapshot(InstructionSnapshot{ReplaceWinner: "gone"})
		var seen InitialContextFragment
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, func(f InitialContextFragment) bool {
			seen = f
			return rejectGone(f)
		})
		if !changed || initialChanged || err != nil || s.InstructionSnapshot().ReplaceWinner != "" {
			t.Fatalf("changed=%v initialChanged=%v err=%v winner=%q", changed, initialChanged, err, s.InstructionSnapshot().ReplaceWinner)
		}
		if seen.Provenance != InstructionProvenanceProject || seen.TrustTier != InstructionTrustTierProject || seen.Meta.Scope != "." || seen.Meta.SourceID != "gone" {
			t.Fatalf("winner probe = %+v, want a project-tier root fragment", seen)
		}
	})

	t.Run("nothing to drop is a no-op even when terminal", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Frozen: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			Entries:       map[InstructionKey]InstructionEntry{{SourceID: "ws", Directory: ".", Scope: "."}: {Examined: true}},
			ReplaceWinner: "ws",
		})
		s.State = StateCompleted
		if changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, keepAllInitial); changed || initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
	})

	t.Run("initial change rejected when terminal", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root")}, Frozen: true})
		s.State = StateFailed
		if changed, _, err := s.RevokeProjectInstructions(keepAllNested, rejectGone); changed || !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if len(s.InitialContext().Fragments) != 1 {
			t.Fatal("rejected revoke mutated InitialContext")
		}
	})

	t.Run("nil keepInitial drops every fragment and root entry", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{userFragment("soul")}, Frozen: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			Entries:       map[InstructionKey]InstructionEntry{{SourceID: "ws", Directory: ".", Scope: "."}: {Examined: true}},
			ReplaceWinner: "ws",
		})
		if changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, nil); !changed || !initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		snap := s.InstructionSnapshot()
		if len(s.InitialContext().Fragments) != 0 || len(snap.Entries) != 0 || snap.ReplaceWinner != "" {
			t.Fatalf("ic=%+v snap=%+v", s.InitialContext(), snap)
		}
	})
}

func TestRevokeProjectInstructionsReasoningBoundary(t *testing.T) {
	nested := InstructionMeta{InstructionKey: InstructionKey{SourceID: "gone", Directory: "engine", Scope: "engine"}, Provenance: InstructionProvenanceProject}
	history := func(t *testing.T) []Message {
		t.Helper()
		msgs := reasoningHistory()
		instruction := Message{Role: RoleUser, Text: "nested", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: nested.Clone()}
		// The nested delivery sits between the first and second assistant turn.
		return []Message{msgs[0], msgs[1], instruction, msgs[2]}
	}

	t.Run("nested drop clears from the first dropped message", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.Conversation.Messages = history(t)
		changed, initialChanged, err := s.RevokeProjectInstructions(func(id string) bool { return id != "gone" }, keepAllInitial)
		if !changed || initialChanged || err != nil || len(s.Conversation.Messages) != 3 {
			t.Fatalf("changed=%v initialChanged=%v err=%v msgs=%d", changed, initialChanged, err, len(s.Conversation.Messages))
		}
		assertReasoning(t, s.Conversation.Messages, func(i int) bool { return i >= 2 })
	})

	t.Run("initial change clears from index 0", func(t *testing.T) {
		s := newInitialContextSession(t)
		original := history(t)
		s.Conversation.Messages = original
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root")}, Frozen: true})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllNested, func(f InitialContextFragment) bool { return f.Meta.SourceID != "gone" })
		if !changed || !initialChanged || err != nil || len(s.Conversation.Messages) != 4 {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		assertReasoning(t, s.Conversation.Messages, func(int) bool { return true })
		assertReasoning(t, original, func(int) bool { return false })
	})

	t.Run("no-FS child keeps starting guidance and strips nested", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.Conversation.Messages = history(t)
		rootKey := InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true, Frozen: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries: map[InstructionKey]InstructionEntry{
				rootKey: {Bytes: 4, Examined: true},
				{SourceID: "ws", Directory: "engine", Scope: "engine"}: {Bytes: 6, Examined: true},
			},
			ReplaceWinner: "ws",
		})
		changed, initialChanged, err := s.RevokeProjectInstructions(nil, keepAllInitial)
		if !changed || initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		snap := s.InstructionSnapshot()
		if _, ok := snap.Entries[rootKey]; !ok || len(snap.Entries) != 1 || snap.ReplaceWinner != "ws" ||
			!maps.Equal(snap.VisitedScopes, map[ExecPath]struct{}{".": {}}) || len(s.InitialContext().Fragments) != 1 {
			t.Fatalf("snapshot = %+v ic = %+v", snap, s.InitialContext())
		}
		assertReasoning(t, s.Conversation.Messages, func(i int) bool { return i >= 2 })
	})
}

func TestRehomeClearsInstructionStateOnEnvironmentChange(t *testing.T) {
	seed := func(t *testing.T) *Session {
		t.Helper()
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Frozen: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{ReplaceWinner: "ws", DiscoveryExhausted: true})
		return s
	}
	s := seed(t)
	if err := s.Rehome(s.EnvironmentRef); err != nil {
		t.Fatal(err)
	}
	if !s.InitialContext().Frozen || s.InstructionSnapshot().ReplaceWinner != "ws" {
		t.Fatal("rehome to the same ref must keep instruction state")
	}
	s = seed(t)
	if err := s.Rehome(EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v2"}); err != nil {
		t.Fatal(err)
	}
	if ic := s.InitialContext(); ic.Frozen || len(ic.Fragments) != 0 {
		t.Fatalf("InitialContext = %+v, want cleared", ic)
	}
	if snap := s.InstructionSnapshot(); snap.ReplaceWinner != "" || snap.DiscoveryExhausted {
		t.Fatalf("snapshot = %+v, want cleared", snap)
	}
}
