package session

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

func newInitialContextSession(t *testing.T) *Session {
	t.Helper()
	return New("ic", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
}

func rootFragment(source, text string) InitialContextFragment {
	return InitialContextFragment{
		Text: text,
		Meta: InstructionMeta{InstructionKey: InstructionKey{SourceID: source, Directory: ".", Scope: "."}, Provenance: InstructionProvenanceProject, TrustTier: InstructionTrustTierProject},
	}
}

func userFragment(text string) InitialContextFragment {
	return InitialContextFragment{Text: text, Meta: InstructionMeta{Provenance: InstructionProvenanceSoul, TrustTier: InstructionTrustTierUser}}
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
	ic := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root"), userFragment("soul")}, Assembled: true}
	msgs := ic.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Messages = %+v", msgs)
	}
	for i, want := range []string{"root", "soul"} {
		m := msgs[i]
		if m.Role != RoleUser || m.Text != want || m.UserPromptProvenance != UserPromptProvenanceHarness {
			t.Fatalf("Messages[%d] = %+v", i, m)
		}
		if m.Instruction == nil || *m.Instruction != ic.Fragments[i].Meta {
			t.Fatalf("Messages[%d].Instruction = %+v, want %+v", i, m.Instruction, ic.Fragments[i].Meta)
		}
		m.Instruction.File = "mutated"
		if ic.Fragments[i].Meta.File == "mutated" {
			t.Fatalf("Messages[%d].Instruction aliases fragment Meta", i)
		}
		if IsGenuineUserPrompt(m) {
			t.Fatalf("Messages[%d] classified as a genuine user prompt", i)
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
	same.Assembled, same.ProjectAdmitted, same.ReloadPending = false, true, true
	same.Fragments[0].Meta.Bytes = 99
	same.Fragments[0].Meta.SourceID = "other"
	if !ic.EqualContent(same) {
		t.Fatal("EqualContent must ignore Assembled, ProjectAdmitted, ReloadPending, and Meta other than Provenance")
	}
	if !rootFragment("ws", "root").HasGuidance() {
		t.Fatal("content fragment must report HasGuidance")
	}
	for name, frag := range map[string]InitialContextFragment{
		"empty":   {Meta: InstructionMeta{Provenance: InstructionProvenanceProject}},
		"omitted": {Text: `<project-instructions scope="." omitted="true"></project-instructions>`, Meta: InstructionMeta{Omitted: true, Provenance: InstructionProvenanceProject}},
		"notice":  {Text: "notice", Meta: InstructionMeta{NoticeKind: InstructionNoticeContentBudget, Provenance: InstructionProvenanceProject}},
	} {
		if frag.HasGuidance() {
			t.Fatalf("%s fragment reported HasGuidance=true", name)
		}
	}
	for name, mutate := range map[string]func(*InitialContext){
		"text":       func(c *InitialContext) { c.Fragments[1].Text = "x" },
		"provenance": func(c *InitialContext) { c.Fragments[1].Meta.Provenance = InstructionProvenanceMemory },
		"trust tier": func(c *InitialContext) { c.Fragments[1].Meta.TrustTier = InstructionTrustTierProject },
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
	for _, p := range []string{"", "project", "soul", "memory", "rules", "user_model", "custom", "unknown"} {
		if got := NormalizeInstructionProvenance(p); got != p {
			t.Fatalf("NormalizeInstructionProvenance(%q) = %q, want preserved", p, got)
		}
	}
	for _, p := range []string{"principal", "user", "explicit", "driver", "Project"} {
		if got := NormalizeInstructionProvenance(p); got != InstructionProvenanceUnknown {
			t.Fatalf("NormalizeInstructionProvenance(%q) = %q, want unknown", p, got)
		}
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
	ic := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Assembled: true}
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
	s.RestoreInitialContext(InitialContext{ReloadPending: true})
	if s.InitialContext().ReloadPending {
		t.Fatal("RestoreInitialContext kept ReloadPending on unassembled context")
	}
	if err := s.ReplaceInitialContext(InitialContext{ReloadPending: true}); err != nil {
		t.Fatal(err)
	}
	if s.InitialContext().ReloadPending {
		t.Fatal("ReplaceInitialContext kept ReloadPending on unassembled context")
	}
}

func TestReplaceInitialContextStateGuards(t *testing.T) {
	ic := InitialContext{Fragments: []InitialContextFragment{userFragment("x")}, Assembled: true}
	for _, state := range []State{StateIdle, StateRunning, StateAwaiting} {
		s := newInitialContextSession(t)
		s.State = state
		if err := s.ReplaceInitialContext(ic); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if !s.InitialContext().EqualContent(ic) || !s.InitialContext().Assembled {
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
	base := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Assembled: true}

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
		changed := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "edited")}, Assembled: true}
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

	assistant := func(n int, tools bool) Message {
		var calls []ToolCall
		if tools {
			call := NewToolCall(ToolCallID(fmt.Sprintf("c%d", n)), "Read", nil)
			call.ItemID = fmt.Sprintf("fc_%d", n)
			calls = []ToolCall{call}
		}
		m := NewAssistantMessage("", fmt.Sprintf("blob-%d", n), calls)
		m.ReasoningItemID, m.ProviderPhase = fmt.Sprintf("rs_%d", n), "commentary"
		return m
	}
	tool := func(n int) Message {
		return NewToolMessage(ToolResult{CallID: ToolCallID(fmt.Sprintf("c%d", n)), Content: "ok"})
	}
	nested := Message{Role: RoleUser, Text: "nested", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: &InstructionMeta{Provenance: InstructionProvenanceProject}}
	for _, tc := range []struct {
		name         string
		state        State
		retryPending bool
		history      []Message
		// preserved lists the indexes whose reasoning must survive.
		preserved []int
	}{
		{"awaiting trailing open tool loop keeps its reasoning",
			StateAwaiting, false, []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true), tool(2)}, []int{3}},
		{"running open tool loop with nested instruction keeps every step",
			StateRunning, false, []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true), tool(2), nested, assistant(3, true), tool(3)}, []int{3, 6}},
		{"awaiting tool loop parked before its result keeps its reasoning",
			StateAwaiting, false, []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true)}, []int{3}},
		{"failed-step retry open tool loop keeps its reasoning",
			StateIdle, true, []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true), tool(2)}, []int{3}},
		{"idle session clears trailing tool loop reasoning",
			StateIdle, false, []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true), tool(2)}, nil},
		{"awaiting completed tool turn clears all",
			StateAwaiting, false, []Message{NewUserMessage("u1"), assistant(1, true), tool(1), assistant(2, false)}, nil},
		{"running completed tool turn then new prompt clears all",
			StateRunning, false, []Message{NewUserMessage("u1"), assistant(1, true), tool(1), assistant(2, false), NewUserMessage("u2")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newInitialContextSession(t)
			s.RestoreInitialContext(base)
			s.State = tc.state
			s.retryPending = tc.retryPending
			s.Conversation.Messages = tc.history
			changed := InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "edited")}, Assembled: true}
			if err := s.ReplaceInitialContext(changed); err != nil {
				t.Fatal(err)
			}
			assertReasoning(t, s.Conversation.Messages, func(i int) bool { return !slices.Contains(tc.preserved, i) })
			assertReasoning(t, tc.history, func(int) bool { return false })
		})
	}

	t.Run("revoke in awaiting keeps open tool loop reasoning and idle clears all", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			state     State
			preserved []int
		}{
			{"awaiting", StateAwaiting, []int{3}},
			{"idle", StateIdle, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newInitialContextSession(t)
				s.RestoreInitialContext(base)
				s.State = tc.state
				s.Conversation.Messages = []Message{NewUserMessage("u1"), assistant(1, false), NewUserMessage("u2"), assistant(2, true)}
				changed, initialChanged, err := s.RevokeProjectInstructions(nil, nil, func(InstructionMeta) bool { return false })
				if err != nil || !changed || !initialChanged {
					t.Fatalf("RevokeProjectInstructions = (%v, %v, %v), want (true, true, nil)", changed, initialChanged, err)
				}
				assertReasoning(t, s.Conversation.Messages, func(i int) bool { return !slices.Contains(tc.preserved, i) })
			})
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
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true, Assembled: true})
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
	rootKey := InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}
	for _, state := range []State{StateIdle, StateCompleted, StateFailed, StateCancelled} {
		s := seed(t, state)
		s.RestoreInitialContext(InitialContext{
			Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true, Assembled: true, ReloadPending: true,
		})
		if err := s.InvalidateInitialContext(); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		ic := s.InitialContext()
		if ic.Assembled || ic.ReloadPending || !ic.ProjectAdmitted || len(ic.Fragments) != 1 || ic.Fragments[0].Text != "root" {
			t.Fatalf("%s: InitialContext = %+v, want unassembled without ReloadPending and fragments retained", state, ic)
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
			if err := s.ReplaceInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Assembled: true}); err != nil {
				t.Fatal(err)
			}
			assertReasoning(t, s.Conversation.Messages, func(int) bool { return false })
		}
	}
	t.Run("running sets ReloadPending and keeps assembled prefix and root entries", func(t *testing.T) {
		s := seed(t, StateRunning)
		if err := s.InvalidateInitialContext(); err != nil {
			t.Fatalf("running: %v", err)
		}
		ic := s.InitialContext()
		if !ic.Assembled || !ic.ReloadPending || !ic.ProjectAdmitted || len(ic.Fragments) != 1 || ic.Fragments[0].Text != "root" {
			t.Fatalf("running: InitialContext = %+v, want assembled with ReloadPending and fragments retained", ic)
		}
		snap := s.InstructionSnapshot()
		if len(snap.Entries) != 3 || snap.ReplaceWinner != "ws" || !snap.DiscoveryExhausted || len(snap.VisitedScopes) != 2 {
			t.Fatalf("running: snapshot = %+v, want root and nested entries preserved", snap)
		}
		if _, ok := snap.Entries[rootKey]; !ok {
			t.Fatal("running: root entry dropped mid-run")
		}
		if _, ok := snap.Entries[nestedKey]; !ok {
			t.Fatal("running: nested entry lost")
		}
	})
	t.Run("running with unassembled context leaves ReloadPending false", func(t *testing.T) {
		s := seed(t, StateRunning)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true})
		if err := s.InvalidateInitialContext(); err != nil {
			t.Fatalf("running unassembled: %v", err)
		}
		ic := s.InitialContext()
		if ic.Assembled || ic.ReloadPending || len(ic.Fragments) != 1 {
			t.Fatalf("running unassembled: InitialContext = %+v", ic)
		}
	})
	for _, state := range []State{StateAwaiting, StateAuthorizing} {
		s := seed(t, state)
		if err := s.InvalidateInitialContext(); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("%s: err = %v, want ErrIllegalTransition", state, err)
		}
		if !s.InitialContext().Assembled || len(s.InstructionSnapshot().Entries) != 3 {
			t.Fatalf("%s: rejected invalidate mutated state", state)
		}
	}
	s := seed(t, StateIdle)
	s.pendingWorkspaceEnrollment = &PendingWorkspaceEnrollment{ID: "e"}
	if err := s.InvalidateInitialContext(); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("pending enrollment: err = %v", err)
	}
}

func keepAllSources(string) bool { return true }

func keepAllInitial(InstructionMeta) bool { return true }

func TestRevokeProjectInstructionsDetectsNonMessageChanges(t *testing.T) {
	rootKey := InstructionKey{SourceID: "gone", Directory: ".", Scope: "."}
	rejectGone := func(m InstructionMeta) bool { return m.SourceID != "gone" }
	rejectGoneSource := func(id string) bool { return id != "gone" }

	t.Run("only initial context", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root"), userFragment("soul")}, Assembled: true})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, keepAllSources, rejectGone)
		if !changed || !initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		ic := s.InitialContext()
		if len(ic.Fragments) != 1 || ic.Fragments[0].Text != "soul" || !ic.Assembled {
			t.Fatalf("InitialContext = %+v", ic)
		}
	})

	t.Run("only root entry", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries:       map[InstructionKey]InstructionEntry{rootKey: {Bytes: 3, Examined: true}},
		})
		changed, initialChanged, err := s.RevokeProjectInstructions(rejectGoneSource, keepAllSources, keepAllInitial)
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
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, rejectGoneSource, keepAllInitial)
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
		changed, initialChanged, err := s.RevokeProjectInstructions(rejectGoneSource, keepAllSources, keepAllInitial)
		if !changed || initialChanged || err != nil || s.InstructionSnapshot().ReplaceWinner != "" {
			t.Fatalf("changed=%v initialChanged=%v err=%v winner=%q", changed, initialChanged, err, s.InstructionSnapshot().ReplaceWinner)
		}
	})

	t.Run("non-project replace winner kept by keepInitialSource survives dropped project fragments", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root"), userFragment("soul")}, Assembled: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{ReplaceWinner: "custom-src"})
		dropProject := func(m InstructionMeta) bool { return m.Provenance != InstructionProvenanceProject }
		changed, initialChanged, err := s.RevokeProjectInstructions(func(id string) bool { return id == "custom-src" }, keepAllSources, dropProject)
		if !changed || !initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
		if w := s.InstructionSnapshot().ReplaceWinner; w != "custom-src" {
			t.Fatalf("ReplaceWinner = %q, want custom-src kept", w)
		}
		if ic := s.InitialContext(); len(ic.Fragments) != 1 || ic.Fragments[0].Text != "soul" {
			t.Fatalf("InitialContext = %+v, want only the soul fragment", ic)
		}
	})

	t.Run("empty session is a no-op without consulting predicates", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.State = StateCompleted
		called := false
		probe := func(string) bool { called = true; return false }
		changed, initialChanged, err := s.RevokeProjectInstructions(probe, probe, func(InstructionMeta) bool { called = true; return false })
		if changed || initialChanged || err != nil || called {
			t.Fatalf("changed=%v initialChanged=%v err=%v called=%v", changed, initialChanged, err, called)
		}
	})

	t.Run("nothing to drop is a no-op even when terminal", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Assembled: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			Entries:       map[InstructionKey]InstructionEntry{{SourceID: "ws", Directory: ".", Scope: "."}: {Examined: true}},
			ReplaceWinner: "ws",
		})
		s.State = StateCompleted
		if changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, keepAllSources, keepAllInitial); changed || initialChanged || err != nil {
			t.Fatalf("changed=%v initialChanged=%v err=%v", changed, initialChanged, err)
		}
	})

	t.Run("initial change rejected when terminal", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root")}, Assembled: true})
		s.State = StateFailed
		if changed, _, err := s.RevokeProjectInstructions(keepAllSources, keepAllSources, rejectGone); changed || !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if len(s.InitialContext().Fragments) != 1 {
			t.Fatal("rejected revoke mutated InitialContext")
		}
	})

	t.Run("nil keepRoot and keepInitial drop every fragment, root entry, and winner", func(t *testing.T) {
		s := newInitialContextSession(t)
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{userFragment("soul")}, Assembled: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			Entries:       map[InstructionKey]InstructionEntry{{SourceID: "ws", Directory: ".", Scope: "."}: {Examined: true}},
			ReplaceWinner: "ws",
		})
		if changed, initialChanged, err := s.RevokeProjectInstructions(nil, keepAllSources, nil); !changed || !initialChanged || err != nil {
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
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, func(id string) bool { return id != "gone" }, keepAllInitial)
		if !changed || initialChanged || err != nil || len(s.Conversation.Messages) != 3 {
			t.Fatalf("changed=%v initialChanged=%v err=%v msgs=%d", changed, initialChanged, err, len(s.Conversation.Messages))
		}
		assertReasoning(t, s.Conversation.Messages, func(i int) bool { return i >= 2 })
	})

	t.Run("initial change clears from index 0", func(t *testing.T) {
		s := newInitialContextSession(t)
		original := history(t)
		s.Conversation.Messages = original
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("gone", "root")}, Assembled: true})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, keepAllSources, func(m InstructionMeta) bool { return m.SourceID != "gone" })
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
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, ProjectAdmitted: true, Assembled: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{
			VisitedScopes: map[ExecPath]struct{}{".": {}, "engine": {}},
			Entries: map[InstructionKey]InstructionEntry{
				rootKey: {Bytes: 4, Examined: true},
				{SourceID: "ws", Directory: "engine", Scope: "engine"}: {Bytes: 6, Examined: true},
			},
			ReplaceWinner: "ws",
		})
		changed, initialChanged, err := s.RevokeProjectInstructions(keepAllSources, nil, keepAllInitial)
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
		s.RestoreInitialContext(InitialContext{Fragments: []InitialContextFragment{rootFragment("ws", "root")}, Assembled: true})
		s.ReplaceInstructionSnapshot(InstructionSnapshot{ReplaceWinner: "ws", DiscoveryExhausted: true})
		return s
	}
	s := seed(t)
	if err := s.Rehome(s.EnvironmentRef); err != nil {
		t.Fatal(err)
	}
	if !s.InitialContext().Assembled || s.InstructionSnapshot().ReplaceWinner != "ws" {
		t.Fatal("rehome to the same ref must keep instruction state")
	}
	s = seed(t)
	if err := s.Rehome(EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v2"}); err != nil {
		t.Fatal(err)
	}
	if ic := s.InitialContext(); ic.Assembled || len(ic.Fragments) != 0 {
		t.Fatalf("InitialContext = %+v, want cleared", ic)
	}
	if snap := s.InstructionSnapshot(); snap.ReplaceWinner != "" || snap.DiscoveryExhausted {
		t.Fatalf("snapshot = %+v, want cleared", snap)
	}
}

func TestIsHarnessInstruction(t *testing.T) {
	meta := &InstructionMeta{
		InstructionKey: InstructionKey{SourceID: "ws", Directory: ".", Scope: "."},
		Provenance:     InstructionProvenanceProject,
		TrustTier:      InstructionTrustTierProject,
	}
	notice := &InstructionMeta{NoticeKind: InstructionNoticeMetadataBudget}
	turn0 := InitialContext{Fragments: []InitialContextFragment{userFragment("<soul>hi</soul>")}}.Messages()[0]

	cases := []struct {
		name string
		msg  Message
		want bool
	}{
		{name: "turn0 fragment", msg: turn0, want: true},
		{name: "nested delivery", msg: Message{Role: RoleUser, Text: "x", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: meta}, want: true},
		{name: "harness notice", msg: Message{Role: RoleUser, Text: "x", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: notice}, want: true},
		{name: "harness without instruction", msg: Message{Role: RoleUser, Text: "x", UserPromptProvenance: UserPromptProvenanceHarness}, want: false},
		{name: "principal with instruction", msg: Message{Role: RoleUser, Text: "x", UserPromptProvenance: UserPromptProvenancePrincipal, Instruction: meta}, want: false},
		{name: "unknown with instruction", msg: Message{Role: RoleUser, Text: "x", UserPromptProvenance: UserPromptProvenanceUnknown, Instruction: meta}, want: false},
		{name: "assistant with instruction", msg: Message{Role: RoleAssistant, Text: "x", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: meta}, want: false},
		{name: "system with instruction", msg: Message{Role: RoleSystem, Text: "x", UserPromptProvenance: UserPromptProvenanceHarness, Instruction: meta}, want: false},
		{name: "plain user", msg: NewUserMessage("hello"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsHarnessInstruction(tc.msg); got != tc.want {
				t.Fatalf("IsHarnessInstruction(%+v) = %v, want %v", tc.msg, got, tc.want)
			}
		})
	}
}
