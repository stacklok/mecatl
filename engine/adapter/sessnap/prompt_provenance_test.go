package sessnap

import (
	"bytes"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

func TestUserPromptProvenanceRoundTripAndLegacyFailClosed(t *testing.T) {
	s := session.New("provenance", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, session.Limits{}, time.Unix(0, 0))
	if err := s.RecordPrincipalPromptWithParts("trusted", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUserPrompt("legacy unknown", nil); err != nil {
		t.Fatal(err)
	}
	wire, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unmarshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	messages := got.Conversation.Messages
	if messages[0].UserPromptProvenance != session.UserPromptProvenancePrincipal {
		t.Fatalf("principal provenance = %q", messages[0].UserPromptProvenance)
	}
	if messages[1].UserPromptProvenance != session.UserPromptProvenanceUnknown {
		t.Fatalf("legacy provenance = %q, want unknown", messages[1].UserPromptProvenance)
	}
}

func TestInstructionMetaRoundTripsWithoutAliasing(t *testing.T) {
	s := session.New("instruction", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, session.Limits{}, time.Unix(0, 0))
	scope := session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 42, Partial: true, Provenance: "project"}
	notice := session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "big"}, Omitted: true, NoticeKind: session.InstructionNoticeContentBudget, Provenance: "project"}
	if err := s.RecordUserPrompt("no instruction", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordHarnessInstruction("scope", scope); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordHarnessInstruction("notice", notice); err != nil {
		t.Fatal(err)
	}
	wire, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unmarshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	messages := got.Conversation.Messages
	if messages[0].Instruction != nil {
		t.Fatalf("absent instruction decoded as %+v, want nil", messages[0].Instruction)
	}
	for i, want := range []session.InstructionMeta{scope, notice} {
		m := messages[i+1]
		if m.Instruction == nil || *m.Instruction != want || m.UserPromptProvenance != session.UserPromptProvenanceHarness {
			t.Fatalf("message %d = %+v, want harness instruction %+v", i+1, m, want)
		}
		if m.Instruction == s.Conversation.Messages[i+1].Instruction {
			t.Fatalf("message %d instruction aliases the source session", i+1)
		}
	}
}

func TestInstructionMetaAbsentInLegacySnapshotDecodesNil(t *testing.T) {
	s := session.New("legacy", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, session.Limits{}, time.Unix(0, 0))
	if err := s.RecordHarnessPrompt("harness continuation"); err != nil {
		t.Fatal(err)
	}
	wire, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte(`"instruction"`)) {
		t.Fatalf("a message without instruction metadata must omit the key: %s", wire)
	}
	got, err := Unmarshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if m := got.Conversation.Messages[0]; m.Instruction != nil || m.UserPromptProvenance != session.UserPromptProvenanceHarness {
		t.Fatalf("legacy message = %+v, want harness provenance with nil instruction", m)
	}
}
