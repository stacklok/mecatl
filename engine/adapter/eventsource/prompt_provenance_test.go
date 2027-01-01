package eventsource

import (
	"iter"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

func TestFoldUserPromptProvenanceIsExplicitAndLegacyFailClosed(t *testing.T) {
	events := []session.Event{
		{Type: session.EvUserPrompt, UserPrompt: &session.UserPromptPayload{Text: "principal", Provenance: session.UserPromptProvenancePrincipal}},
		{Type: session.EvUserPrompt, UserPrompt: &session.UserPromptPayload{Text: "legacy unknown"}},
		{Type: session.EvUserPrompt, UserPrompt: &session.UserPromptPayload{Text: "harness", Synthetic: true}},
		{Type: session.EvResult, Result: &session.ResultPayload{Stop: session.StopEndTurn}},
	}
	seq := func(yield func(session.Event, error) bool) {
		for _, event := range events {
			if !yield(event, nil) {
				return
			}
		}
	}
	folded, err := Fold(SessionMeta{ID: "provenance", Mode: session.ModeDefault, EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, CreatedAt: time.Unix(0, 0)}, iter.Seq2[session.Event, error](seq))
	if err != nil {
		t.Fatal(err)
	}
	messages := folded.Conversation.Messages
	want := []session.UserPromptProvenance{session.UserPromptProvenancePrincipal, session.UserPromptProvenanceUnknown, session.UserPromptProvenanceHarness}
	if len(messages) != len(want) {
		t.Fatalf("messages = %d, want %d", len(messages), len(want))
	}
	for i := range want {
		if messages[i].UserPromptProvenance != want[i] {
			t.Fatalf("message %d provenance = %q, want %q", i, messages[i].UserPromptProvenance, want[i])
		}
	}
}

func TestFoldUserPromptInstructionIsCarriedAndNotAliased(t *testing.T) {
	meta := &session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
		File:           "engine/AGENTS.md",
		Bytes:          12,
		Provenance:     "project",
		NoticeKind:     session.InstructionNoticeOther,
	}
	events := []session.Event{
		{Type: session.EvUserPrompt, UserPrompt: &session.UserPromptPayload{Text: "go", Provenance: session.UserPromptProvenancePrincipal}},
		{Type: session.EvUserPrompt, UserPrompt: &session.UserPromptPayload{Text: "<project-instructions path=\"engine/AGENTS.md\">x</project-instructions>", Provenance: session.UserPromptProvenanceHarness, Instruction: meta}},
		{Type: session.EvResult, Result: &session.ResultPayload{Stop: session.StopEndTurn}},
	}
	seq := func(yield func(session.Event, error) bool) {
		for _, event := range events {
			if !yield(event, nil) {
				return
			}
		}
	}
	folded, err := Fold(SessionMeta{ID: "instruction", Mode: session.ModeDefault, EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, CreatedAt: time.Unix(0, 0)}, iter.Seq2[session.Event, error](seq))
	if err != nil {
		t.Fatal(err)
	}
	messages := folded.Conversation.Messages
	if len(messages) != 2 || messages[0].Instruction != nil {
		t.Fatalf("messages = %+v, want principal prompt without instruction metadata first", messages)
	}
	got := messages[1].Instruction
	if got == nil || *got != *meta {
		t.Fatalf("instruction = %+v, want %+v", got, meta)
	}
	if got == meta {
		t.Fatal("folded instruction aliases the event payload")
	}
	if folded.Title != "go" {
		t.Fatalf("title = %q, want the principal prompt, not the instruction message", folded.Title)
	}
}
