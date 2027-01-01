package session

import (
	"maps"
	"testing"
	"time"
)

func harnessInstruction(text string, meta InstructionMeta) Message {
	m := NewUserMessage(text)
	m.UserPromptProvenance = UserPromptProvenanceHarness
	m.Instruction = &meta
	return m
}

func TestRecordHarnessInstructionRecordsDetachedMetadata(t *testing.T) {
	s := New("instr", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
	meta := InstructionMeta{InstructionKey: InstructionKey{SourceID: "ws", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 7}
	if err := s.RecordHarnessInstruction("<project-instructions …>", meta); err != nil {
		t.Fatal(err)
	}
	meta.File = "mutated"
	got := s.Conversation.Messages[0]
	if got.Role != RoleUser || got.UserPromptProvenance != UserPromptProvenanceHarness || got.Text != "<project-instructions …>" {
		t.Fatalf("recorded message = %+v", got)
	}
	if got.Instruction == nil || got.Instruction.File != "engine/AGENTS.md" {
		t.Fatalf("instruction = %+v, want caller-detached metadata", got.Instruction)
	}

	if err := s.Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordHarnessInstruction("late", meta); err == nil {
		t.Fatal("RecordHarnessInstruction from a terminal state must fail like RecordUserPrompt")
	}
}

func TestCloneAndStripProviderStateDeepCopyInstruction(t *testing.T) {
	orig := []Message{harnessInstruction("x", InstructionMeta{File: "a/AGENTS.md"})}
	for name, out := range map[string][]Message{"CloneMessages": CloneMessages(orig), "StripProviderState": StripProviderState(orig)} {
		if out[0].Instruction == orig[0].Instruction {
			t.Fatalf("%s aliases Instruction", name)
		}
		if *out[0].Instruction != *orig[0].Instruction {
			t.Fatalf("%s instruction = %+v, want %+v", name, out[0].Instruction, orig[0].Instruction)
		}
	}
}

func TestStripProjectInstructions(t *testing.T) {
	callBefore := NewToolCall("c-before", "Read", nil)
	callBefore.ItemID = "fc_before"
	assistantBefore := NewAssistantMessage("ok-before", "blob-before", []ToolCall{callBefore})
	assistantBefore.ReasoningItemID = "rs_before"
	assistantBefore.ProviderPhase = "commentary"

	callAfter := NewToolCall("c-after", "Read", nil)
	callAfter.ItemID = "fc_after"
	assistantAfter := NewAssistantMessage("ok-after", "blob-after", []ToolCall{callAfter})
	assistantAfter.ReasoningItemID = "rs_after"
	assistantAfter.ProviderPhase = "final_answer"

	principal := NewUserMessageWithParts(`<project-instructions path="x">principal text</project-instructions>`, []Content{{Kind: MediaImage, MIMEType: "image/png"}})
	principal.UserPromptProvenance = UserPromptProvenancePrincipal
	keepMe := harnessInstruction("keep", InstructionMeta{InstructionKey: InstructionKey{SourceID: "ws"}, File: "keep/AGENTS.md"})
	dropMe := harnessInstruction("drop", InstructionMeta{InstructionKey: InstructionKey{SourceID: "old"}, File: "drop/AGENTS.md"})
	unknownWithMeta := NewUserMessage("unknown")
	unknownWithMeta.Instruction = &InstructionMeta{InstructionKey: InstructionKey{SourceID: "old"}}
	msgs := []Message{principal, keepMe, assistantBefore, dropMe, assistantAfter, unknownWithMeta}
	before := CloneMessages(msgs)
	keepWS := func(sourceID string) bool { return sourceID == "ws" }

	t.Run("nothing dropped returns input untouched", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs[:3], func(string) bool { return true })
		if dropped || &out[0] != &msgs[0] || out[2].Reasoning != "blob-before" {
			t.Fatalf("dropped=%v out=%+v, want the input slice unchanged", dropped, out)
		}
	})
	t.Run("drop rejected instruction strips suffix reasoning only", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs, keepWS)
		if !dropped || len(out) != 5 {
			t.Fatalf("dropped=%v len=%d, want 5 messages", dropped, len(out))
		}
		wantText := []string{principal.Text, "keep", "ok-before", "ok-after", "unknown"}
		for i, want := range wantText {
			if out[i].Text != want {
				t.Fatalf("out[%d].Text = %q, want %q", i, out[i].Text, want)
			}
		}
		// Before firstDrop: reasoning, item ID, phase, and tool-call ItemID
		// all stay intact.
		if out[2].Reasoning != "blob-before" || out[2].ReasoningItemID != "rs_before" ||
			out[2].ProviderPhase != "commentary" || out[2].ToolCalls[0].ItemID != "fc_before" {
			t.Fatalf("pre-drop message altered: %+v", out[2])
		}
		// At/after firstDrop: Reasoning and ReasoningItemID cleared;
		// ProviderPhase and ToolCall.ItemID preserved.
		if out[3].Reasoning != "" || out[3].ReasoningItemID != "" ||
			out[3].ProviderPhase != "final_answer" || out[3].ToolCalls[0].ItemID != "fc_after" {
			t.Fatalf("post-drop message state wrong: %+v", out[3])
		}
		// Deep-copy invariants: no aliasing of Instruction, ToolCalls, or
		// Parts.
		if out[1].Instruction == msgs[1].Instruction {
			t.Fatal("kept instruction aliases the input")
		}
		if &out[2].ToolCalls[0] == &msgs[2].ToolCalls[0] || &out[3].ToolCalls[0] == &msgs[4].ToolCalls[0] {
			t.Fatal("output ToolCalls aliases the input")
		}
		if &out[0].Parts[0] == &msgs[0].Parts[0] {
			t.Fatal("output Parts aliases the input")
		}
	})
	t.Run("nil keep drops every harness instruction", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs, nil)
		if !dropped || len(out) != 4 {
			t.Fatalf("dropped=%v len=%d, want principal, two assistants, unknown", dropped, len(out))
		}
		// firstDrop is index 1 (keepMe), so both assistants sit at/after
		// firstDrop.
		for _, idx := range []int{1, 2} {
			if out[idx].Reasoning != "" || out[idx].ReasoningItemID != "" {
				t.Fatalf("out[%d] reasoning survived drop: %+v", idx, out[idx])
			}
			if out[idx].ProviderPhase == "" || out[idx].ToolCalls[0].ItemID == "" {
				t.Fatalf("out[%d] phase or tool-call ItemID stripped: %+v", idx, out[idx])
			}
		}
	})
	t.Run("empty SourceID fails closed on non-notice and memoizes per source", func(t *testing.T) {
		emptyNonNotice := harnessInstruction("empty-non-notice", InstructionMeta{File: "a/AGENTS.md"})
		globalNotice := harnessInstruction("global-notice", InstructionMeta{NoticeKind: InstructionNoticeMetadataBudget})
		ws1 := harnessInstruction("ws1", InstructionMeta{InstructionKey: InstructionKey{SourceID: "ws", Directory: "a", Scope: "a"}})
		ws2 := harnessInstruction("ws2", InstructionMeta{InstructionKey: InstructionKey{SourceID: "ws", Directory: "b", Scope: "b"}})
		calls := map[string]int{}
		out, dropped := StripProjectInstructions([]Message{emptyNonNotice, globalNotice, ws1, ws2}, func(sourceID string) bool {
			calls[sourceID]++
			// Flip on a second call if memoization were broken.
			return calls[sourceID] == 1
		})
		if !dropped || len(out) != 3 || out[0].Text != "global-notice" || out[1].Text != "ws1" || out[2].Text != "ws2" {
			t.Fatalf("dropped=%v out=%+v, want global-notice, ws1, ws2", dropped, out)
		}
		if calls["ws"] != 1 || calls[""] != 1 {
			t.Fatalf("keepSource calls = %v, want once per unique sourceID", calls)
		}
		// A nil keepSource drops global notices as well.
		nilOut, nilDropped := StripProjectInstructions([]Message{globalNotice}, nil)
		if !nilDropped || len(nilOut) != 0 {
			t.Fatalf("nil keepSource kept global notice: dropped=%v out=%+v", nilDropped, nilOut)
		}
	})
	for i := range msgs {
		if msgs[i].Text != before[i].Text || msgs[i].Reasoning != before[i].Reasoning ||
			msgs[i].ReasoningItemID != before[i].ReasoningItemID || msgs[i].ProviderPhase != before[i].ProviderPhase {
			t.Fatalf("input message %d mutated: %+v", i, msgs[i])
		}
	}
}

func TestRevokeProjectInstructionsKeepsParkedCallAndRejectsTerminal(t *testing.T) {
	s := New("revoke", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
	if err := s.RecordHarnessInstruction("gone", InstructionMeta{InstructionKey: InstructionKey{SourceID: "old", Directory: "x", Scope: "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	call := NewToolCall("c1", "Write", nil)
	call.ItemID = "fc_1"
	assistant := NewAssistantMessage("", "thinking", []ToolCall{call})
	assistant.ReasoningItemID = "rs_1"
	assistant.ProviderPhase = "commentary"
	if err := s.RecordAssistant(assistant); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseForApproval(PendingAsk{AskID: "ask"}); err != nil {
		t.Fatal(err)
	}
	if changed, _, err := s.RevokeProjectInstructions(nil, func(string) bool { return true }, nil); changed || err != nil {
		t.Fatalf("kept everything: changed=%v err=%v", changed, err)
	}
	changed, _, err := s.RevokeProjectInstructions(nil, nil, nil)
	if !changed || err != nil || len(s.Conversation.Messages) != 1 || s.State != StateAwaiting {
		t.Fatalf("awaiting revoke: changed=%v err=%v state=%q msgs=%+v", changed, err, s.State, s.Conversation.Messages)
	}
	if m := s.Conversation.Messages[0]; m.Reasoning != "" || m.ReasoningItemID != "" ||
		m.ProviderPhase != "commentary" || len(m.ToolCalls) != 1 ||
		m.ToolCalls[0].ID != call.ID || m.ToolCalls[0].ItemID != "fc_1" {
		t.Fatalf("parked call altered or reasoning state wrong: %+v", m)
	}
	done := New("done", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
	if err := done.RecordHarnessInstruction("gone", InstructionMeta{InstructionKey: InstructionKey{SourceID: "old"}}); err != nil {
		t.Fatal(err)
	}
	done.State = StateCompleted
	if changed, _, err := done.RevokeProjectInstructions(nil, nil, nil); changed || err == nil || len(done.Conversation.Messages) != 1 {
		t.Fatalf("terminal revoke: changed=%v err=%v", changed, err)
	}
}

func TestRevokeProjectInstructionsResetsSnapshotVisitedScopesAndPrunesEntries(t *testing.T) {
	notice := InstructionMeta{InstructionKey: InstructionKey{SourceID: "old"}, NoticeKind: InstructionNoticeContentBudget}
	scope := InstructionMeta{InstructionKey: InstructionKey{SourceID: "old", Directory: "a/b/c", Scope: "a/b/c"}}
	for _, tc := range []struct {
		name string
		meta InstructionMeta
		dirs map[ExecPath]struct{}
		want map[ExecPath]struct{}
	}{
		{"root kept with nested", scope, map[ExecPath]struct{}{".": {}, "a/b/c": {}}, map[ExecPath]struct{}{".": {}}},
		{"nested only cleared", scope, map[ExecPath]struct{}{"a/b/c": {}}, nil},
		{"notice-only drop keeps root", notice, map[ExecPath]struct{}{".": {}, "a/b/c": {}}, map[ExecPath]struct{}{".": {}}},
		{"notice-only drop clears nested only", notice, map[ExecPath]struct{}{"a/b/c": {}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New("revoke-dirs", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
			if err := s.RecordHarnessInstruction("gone", tc.meta); err != nil {
				t.Fatal(err)
			}
			s.instructionSnapshot.VisitedScopes = maps.Clone(tc.dirs)
			if changed, _, err := s.RevokeProjectInstructions(nil, nil, nil); !changed || err != nil {
				t.Fatalf("changed=%v err=%v, want a drop", changed, err)
			}
			if got := s.instructionSnapshot.VisitedScopes; !maps.Equal(got, tc.want) || (tc.want == nil) != (got == nil) {
				t.Fatalf("VisitedScopes = %#v, want %#v", got, tc.want)
			}
		})
	}

	t.Run("prunes all entries for revoked source and memoizes across history and snapshot", func(t *testing.T) {
		s := New("revoke-entries", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
		if err := s.RecordHarnessInstruction("keep-msg", InstructionMeta{InstructionKey: InstructionKey{SourceID: "keep", Directory: "a", Scope: "a"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordHarnessInstruction("old-unavail", InstructionMeta{InstructionKey: InstructionKey{SourceID: "old", Directory: "bad", Scope: "bad"}, NoticeKind: InstructionNoticeUnavailable}); err != nil {
			t.Fatal(err)
		}
		keepKey := InstructionKey{SourceID: "keep", Directory: "a", Scope: "a"}
		s.instructionSnapshot.Entries = map[InstructionKey]InstructionEntry{
			keepKey: {File: "a/AGENTS.md", Bytes: 4, Examined: true},
			{SourceID: "old", Directory: "bad", Scope: "bad"}:   {Unavailable: true, Examined: true},
			{SourceID: "old", Directory: "empty", Scope: "e"}:   {Examined: true},
			{SourceID: "only-snap", Directory: ".", Scope: "."}: {Bytes: 5, Examined: true},
		}
		calls, rootCalls := map[string]int{}, map[string]int{}
		changed, _, err := s.RevokeProjectInstructions(func(sourceID string) bool {
			rootCalls[sourceID]++
			return false
		}, func(sourceID string) bool {
			calls[sourceID]++
			return sourceID == "keep"
		}, nil)
		if !changed || err != nil {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if len(s.instructionSnapshot.Entries) != 1 {
			t.Fatalf("Entries = %+v, want only kept source", s.instructionSnapshot.Entries)
		}
		if _, ok := s.instructionSnapshot.Entries[keepKey]; !ok {
			t.Fatalf("kept entry missing: %+v", s.instructionSnapshot.Entries)
		}
		if calls["keep"] != 1 || calls["old"] != 1 || calls["only-snap"] != 0 || rootCalls["only-snap"] != 1 || len(rootCalls) != 1 {
			t.Fatalf("keepNested calls = %v, keepRoot calls = %v, want once per unique sourceID by scope", calls, rootCalls)
		}
	})
}

func TestInstructionEntryContentBytes(t *testing.T) {
	if got := (InstructionEntry{Bytes: -3}).ContentBytes(); got != 0 {
		t.Fatalf("ContentBytes = %d, want negative clamped to 0", got)
	}
	if got := (InstructionEntry{Bytes: 9}).ContentBytes(); got != 9 {
		t.Fatalf("ContentBytes = %d, want recorded Bytes 9", got)
	}
}
