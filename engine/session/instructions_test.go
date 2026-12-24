package session

import "testing"

func TestInstructionSnapshotMetadataBytes(t *testing.T) {
	snapshot := InstructionSnapshot{
		VisitedScopes: map[ExecPath]struct{}{".": {}, "nested": {}},
		Entries: map[InstructionKey]InstructionEntry{
			{SourceID: "source", Directory: ".", Scope: "."}:           {File: "AGENTS.md"},
			{SourceID: "source", Directory: "nested", Scope: "nested"}: {File: "CLAUDE.md"},
		},
	}
	want := (len(".") + 1) + (len("nested") + 1) +
		(len("source") + len(".") + len("AGENTS.md") + 1) +
		(len("source") + len("nested") + len("CLAUDE.md") + 1)
	if got := snapshot.MetadataBytes(); got != want {
		t.Fatalf("MetadataBytes() = %d, want %d", got, want)
	}
}
