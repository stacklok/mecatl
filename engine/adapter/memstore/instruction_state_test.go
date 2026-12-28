package memstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
)

func withInstructionState(s *session.Session, text string) *session.Session {
	s.RestoreInitialContext(session.InitialContext{
		Fragments: []session.InitialContextFragment{{Text: text, TrustTier: session.InstructionTrustTierProject, Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceProject}}},
		Assembled: true,
	})
	s.ReplaceInstructionSnapshot(session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{"engine": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			{SourceID: "ws", Directory: "engine", Scope: "engine"}: {File: "engine/AGENTS.md", Bytes: 3, Examined: true},
		},
		ReplaceWinner: "ws",
	})
	return s
}

func TestInstructionStateRoundTripsWithoutAliasing(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	s := withInstructionState(sessionWithTranscript(t, "instr", 1, "x"), "root")
	if err := st.Save(ctx, s); err != nil {
		t.Fatal(err)
	}
	// Mutating the saved session and a loaded copy must not reach the store.
	withInstructionState(s, "mutated")
	s.ReplaceInstructionSnapshot(session.InstructionSnapshot{})
	first, err := st.Load(ctx, "instr")
	if err != nil {
		t.Fatal(err)
	}
	ic := first.InitialContext()
	ic.Fragments[0].Text = "reader mutation"
	first.RestoreInitialContext(ic)
	first.ReplaceInstructionSnapshot(session.InstructionSnapshot{})

	got, err := st.Load(ctx, "instr")
	if err != nil {
		t.Fatal(err)
	}
	if ic := got.InitialContext(); !ic.Assembled || len(ic.Fragments) != 1 || ic.Fragments[0].Text != "root" {
		t.Fatalf("InitialContext = %+v", ic)
	}
	snap := got.InstructionSnapshot()
	if snap.ReplaceWinner != "ws" || len(snap.Entries) != 1 || len(snap.VisitedScopes) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestEstimatedBytesCountsInstructionState(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.Save(ctx, sessionWithTranscript(t, "estimate", 1, "x")); err != nil {
		t.Fatal(err)
	}
	bare := onlyEstimatedBytes(t, st)
	text := strings.Repeat("g", 4096)
	if err := st.Save(ctx, withInstructionState(sessionWithTranscript(t, "estimate", 1, "x"), text)); err != nil {
		t.Fatal(err)
	}
	if got := onlyEstimatedBytes(t, st); got < bare+int64(len(text)) {
		t.Fatalf("estimate with instruction state = %d, want at least %d", got, bare+int64(len(text)))
	}
}
