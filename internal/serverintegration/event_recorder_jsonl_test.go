package serverintegration

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/eventsource"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
	"github.com/stacklok/mecatl/serverkit/server/servertest"
)

// The test of the same name in serverkit/server pins the recorder's chunk bound
// (maxCoalescedTextBytes, 1 MiB) over an in-memory log; this one runs the same
// text through a real JSONL log and checks that it round-trips exactly.
const recorderTextBytes = 1 << 20

func TestRunEventRecorderOversizedEscapedUTF8RoundTripsThroughJSONL(t *testing.T) {
	log, err := jsonlstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	llm := mockllm.New()
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine:      agent.NewEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog(), Model: "test-model"}),
		Store:       memstore.New(),
		EventLog:    log,
		Diagnostics: port.NopDiagnostics{},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := server.NewRunEventRecorder(context.Background(), svc, "s1")
	unit := "\x00\n\t\"\\雪"
	want := strings.Repeat(unit, recorderTextBytes/len(unit)+100_000)

	// Deliberately split inside neither the logical text nor its UTF-8 runes; the
	// recorder itself must choose bounded, rune-safe record boundaries.
	for offset := 0; offset < len(want); {
		n := min(8191, len(want)-offset)
		for n > 0 && offset+n < len(want) && !utf8.RuneStart(want[offset+n]) {
			n--
		}
		recorder.Observe(session.Event{Type: session.EvMessageDelta, Turn: 0, Text: want[offset : offset+n]})
		offset += n
	}
	recorder.Observe(session.Event{Type: session.EvResult, Turn: 0, Result: &session.ResultPayload{Stop: session.StopEndTurn, Text: want}})
	recorder.Close()

	var chunks []string
	for ev, readErr := range log.Read(context.Background(), "s1") {
		if readErr != nil {
			t.Fatalf("EventLog.Read: %v", readErr)
		}
		if ev.Type == session.EvMessageDelta {
			if !utf8.ValidString(ev.Text) {
				t.Fatalf("invalid chunk: bytes=%d utf8=%v", len(ev.Text), utf8.ValidString(ev.Text))
			}
			chunks = append(chunks, ev.Text)
		}
	}
	if got := strings.Join(chunks, ""); got != want {
		t.Fatalf("coalesced text bytes = %d, want exact %d-byte text", len(got), len(want))
	}

	folded, err := eventsource.Fold(eventsource.SessionMeta{
		ID: "s1", Mode: session.ModeDefault, EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: ".", Revision: "in-tree-v1"}, CreatedAt: time.Unix(1, 0),
	}, log.Read(context.Background(), "s1"))
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	if len(folded.Conversation.Messages) != 1 || folded.Conversation.Messages[0].Text != want {
		gotBytes := 0
		if len(folded.Conversation.Messages) > 0 {
			gotBytes = len(folded.Conversation.Messages[0].Text)
		}
		t.Fatalf("folded conversation has %d messages / %d text bytes, want one exact %d-byte message",
			len(folded.Conversation.Messages), gotBytes, len(want))
	}
}
