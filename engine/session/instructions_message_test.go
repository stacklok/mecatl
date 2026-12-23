package session

import (
	"slices"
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
	meta := InstructionMeta{SourceID: "ws", Scope: "engine", File: "engine/AGENTS.md", Bytes: 7}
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
	assistant := NewAssistantMessage("ok", "blob", nil)
	assistant.ProviderPhase = "final_answer"
	principal := NewUserMessage(`<project-instructions path="x">principal text</project-instructions>`)
	principal.UserPromptProvenance = UserPromptProvenancePrincipal
	keepMe := harnessInstruction("keep", InstructionMeta{SourceID: "ws", File: "keep/AGENTS.md"})
	dropMe := harnessInstruction("drop", InstructionMeta{SourceID: "old", File: "drop/AGENTS.md"})
	unknownWithMeta := NewUserMessage("unknown")
	unknownWithMeta.Instruction = &InstructionMeta{SourceID: "old"}
	msgs := []Message{principal, keepMe, assistant, dropMe, unknownWithMeta}
	before := CloneMessages(msgs)
	keepWS := func(m InstructionMeta) bool { return m.SourceID == "ws" }

	t.Run("nothing dropped returns input untouched", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs[:3], func(InstructionMeta) bool { return true })
		if dropped || &out[0] != &msgs[0] || out[2].Reasoning != "blob" {
			t.Fatalf("dropped=%v out=%+v, want the input slice unchanged", dropped, out)
		}
	})
	t.Run("drop rejected instruction and strip provider state", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs, keepWS)
		if !dropped || len(out) != 4 {
			t.Fatalf("dropped=%v len=%d, want 4 messages", dropped, len(out))
		}
		wantText := []string{principal.Text, "keep", "ok", "unknown"}
		for i, want := range wantText {
			if out[i].Text != want {
				t.Fatalf("out[%d].Text = %q, want %q", i, out[i].Text, want)
			}
		}
		if out[2].Reasoning != "" || out[2].ProviderPhase != "" {
			t.Fatalf("provider state survived a drop: %+v", out[2])
		}
		if out[1].Instruction == msgs[1].Instruction {
			t.Fatal("kept instruction aliases the input")
		}
	})
	t.Run("nil keep drops every harness instruction", func(t *testing.T) {
		out, dropped := StripProjectInstructions(msgs, nil)
		if !dropped || len(out) != 3 {
			t.Fatalf("dropped=%v len=%d, want principal, assistant, unknown", dropped, len(out))
		}
	})
	for i := range msgs {
		if msgs[i].Text != before[i].Text || msgs[i].Reasoning != before[i].Reasoning || msgs[i].ProviderPhase != before[i].ProviderPhase {
			t.Fatalf("input message %d mutated: %+v", i, msgs[i])
		}
	}
}

func TestRevokeProjectInstructionsKeepsParkedCallAndRejectsTerminal(t *testing.T) {
	s := New("revoke", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
	if err := s.RecordHarnessInstruction("gone", InstructionMeta{SourceID: "old", Directory: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	call := NewToolCall("c1", "Write", nil)
	if err := s.RecordAssistant(NewAssistantMessage("", "thinking", []ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseForApproval(PendingAsk{AskID: "ask"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.RevokeProjectInstructions(func(InstructionMeta) bool { return true }); changed || err != nil {
		t.Fatalf("kept everything: changed=%v err=%v", changed, err)
	}
	changed, err := s.RevokeProjectInstructions(nil)
	if !changed || err != nil || len(s.Conversation.Messages) != 1 || s.State != StateAwaiting {
		t.Fatalf("awaiting revoke: changed=%v err=%v state=%q msgs=%+v", changed, err, s.State, s.Conversation.Messages)
	}
	if m := s.Conversation.Messages[0]; m.Reasoning != "" || len(m.ToolCalls) != 1 || m.ToolCalls[0].ID != call.ID {
		t.Fatalf("parked call altered or provider state kept: %+v", m)
	}
	done := New("done", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
	if err := done.RecordHarnessInstruction("gone", InstructionMeta{SourceID: "old"}); err != nil {
		t.Fatal(err)
	}
	done.State = StateCompleted
	if changed, err := done.RevokeProjectInstructions(nil); changed || err == nil || len(done.Conversation.Messages) != 1 {
		t.Fatalf("terminal revoke: changed=%v err=%v", changed, err)
	}
}

func TestRevokeProjectInstructionsResetsSnapshotDirectories(t *testing.T) {
	notice := InstructionMeta{SourceID: "old", NoticeKind: InstructionNoticeContentBudget}
	scope := InstructionMeta{SourceID: "old", Directory: "a/b/c"}
	for _, tc := range []struct {
		name string
		meta InstructionMeta
		dirs []string
		want []string
	}{
		{"root kept with nested", scope, []string{".", "a/b/c"}, []string{"."}},
		{"nested only cleared", scope, []string{"a/b/c"}, nil},
		{"notice-only drop keeps root", notice, []string{".", "a/b/c"}, []string{"."}},
		{"notice-only drop clears nested only", notice, []string{"a/b/c"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New("revoke-dirs", ModeDefault, EnvironmentRef{Kind: EnvKindLocal, ID: "/ws", Revision: "v1"}, Limits{}, time.Unix(0, 0))
			if err := s.RecordHarnessInstruction("gone", tc.meta); err != nil {
				t.Fatal(err)
			}
			s.instructionSnapshot.Directories = slices.Clone(tc.dirs)
			if changed, err := s.RevokeProjectInstructions(nil); !changed || err != nil {
				t.Fatalf("changed=%v err=%v, want a drop", changed, err)
			}
			if got := s.instructionSnapshot.Directories; !slices.Equal(got, tc.want) || (tc.want == nil) != (got == nil) {
				t.Fatalf("Directories = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestInstructionScopeContentBytes(t *testing.T) {
	if got := (InstructionScope{Text: "abcd", Bytes: 2}).ContentBytes(); got != 4 {
		t.Fatalf("ContentBytes = %d, want text length 4", got)
	}
	if got := (InstructionScope{Bytes: 9}).ContentBytes(); got != 9 {
		t.Fatalf("ContentBytes = %d, want recorded Bytes 9", got)
	}
}
