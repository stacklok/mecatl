package prompt_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
)

func TestAgentsHierarchyFallbackCompatibility(t *testing.T) {
	ws := memfs.NewWorkspace("/source")
	for name, text := range map[string]string{"AGENTS.md": "root-only=keep; mode=old", "website/AGENTS.md": "  ", "website/CLAUDE.md": "website-only=keep; mode=middle", "website/sub/AGENTS.md": "mode=new"} {
		if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	a := prompt.RootAssembler{Source: ws, SourceID: "binding@revision", ExecPrefix: "website"}
	state := &session.InstructionSnapshot{}
	messages, err := assembleAndDiscover(t.Context(), a, []session.ExecPath{".", "sub"}, state, 65536)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 3 {
		t.Fatalf("messages=%v", messages)
	}
	for i, want := range []string{"root-only=keep; mode=old", "website-only=keep; mode=middle", "mode=new"} {
		if !strings.Contains(messages[i].Text, want) || messages[i].Meta.SourceID != "binding@revision" || !messages[i].HasGuidance() {
			t.Fatalf("row %d: %+v", i, messages[i])
		}
	}
	rows := []session.InstructionMeta{messages[0].Meta, messages[1].Meta, messages[2].Meta}
	if rows[0].Directory != "." || rows[0].Scope != "." || rows[0].File != "" || rows[1].Directory != "website" || rows[1].Scope != "." || rows[1].File != "CLAUDE.md" ||
		rows[2].Directory != "website/sub" || rows[2].Scope != "sub" || rows[2].File != "sub/AGENTS.md" {
		t.Fatalf("ancestor-to-nearest conflict order and provenance: %+v", rows)
	}
	fault := &faultingHierarchyWorkspace{Workspace: ws}
	_, err = assembleAndDiscover(t.Context(), prompt.RootAssembler{Source: fault, SourceID: "fault", ExecPrefix: "."}, []session.ExecPath{"nested"}, &session.InstructionSnapshot{}, 65536)
	if !errors.Is(err, context.DeadlineExceeded) || fault.readClaude {
		t.Fatalf("fault=%v fallback=%v", err, fault.readClaude)
	}
	// Missing AGENTS at the starting folder uses CLAUDE, while an examined fault
	// remains cached even if the backend changes later in the session.
	missing := memfs.NewWorkspace("/missing")
	if err := missing.Write(t.Context(), "CLAUDE.md", []byte("root fallback")); err != nil {
		t.Fatal(err)
	}
	msgs, err := prompt.AssembleInitial(t.Context(), prompt.RootAssembler{Source: missing, SourceID: "missing@1", ExecPrefix: "."}, &session.InstructionSnapshot{}, 65536)
	if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Text, "root fallback") || msgs[0].Meta.File != "CLAUDE.md" {
		t.Fatalf("missing AGENTS fallback: msgs=%v err=%v", msgs, err)
	}
	cached := &session.InstructionSnapshot{}
	faultSource := prompt.RootAssembler{Source: fault, SourceID: "fault@1", ExecPrefix: "."}
	delivered, err := assembleAndDiscover(t.Context(), faultSource, []session.ExecPath{"nested"}, cached, 65536)
	nestedKey := session.InstructionKey{SourceID: "fault@1", Directory: "nested", Scope: "nested"}
	if !errors.Is(err, context.DeadlineExceeded) || len(cached.Entries) != 2 || !cached.Entries[nestedKey].Unavailable {
		t.Fatalf("unavailable scope not recorded: %+v err=%v", cached, err)
	}
	// The unavailable notice is delivered once, with the error, as persisted
	// metadata.
	if len(delivered) != 2 || !delivered[0].HasGuidance() || delivered[1].HasGuidance() || delivered[1].Text != "Project instructions: selected guidance unavailable; ordinary tools remain available." ||
		!delivered[1].Meta.IsNotice() || delivered[1].Meta.Scope != "nested" || delivered[1].Message().UserPromptProvenance != session.UserPromptProvenanceHarness {
		t.Fatalf("unavailable notice: messages=%+v", delivered)
	}
	fault.readClaude = false
	retained, err := assembleAndDiscover(t.Context(), faultSource, []session.ExecPath{"nested"}, cached, 65536)
	if err != nil || fault.readClaude || len(cached.Entries) != 2 || len(retained) != 1 || !retained[0].HasGuidance() {
		t.Fatalf("examined fault reread, fell back, or was redelivered: %+v messages=%v err=%v", cached, retained, err)
	}
}

type cancelAfterMissingWorkspace struct {
	*memfs.Workspace
	cancel context.CancelFunc
	reads  int
}

func (w *cancelAfterMissingWorkspace) Read(_ context.Context, _ string) ([]byte, error) {
	w.reads++
	w.cancel()
	return nil, fs.ErrNotExist
}

func TestAgentsHierarchyDiscoveryCosts(t *testing.T) {
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelSource := &cancelAfterMissingWorkspace{Workspace: memfs.NewWorkspace("/cancel"), cancel: cancel}
	_, cancelErr := prompt.AssembleInitial(cancelCtx, prompt.RootAssembler{Source: cancelSource, SourceID: "cancel@1", ExecPrefix: "."}, &session.InstructionSnapshot{}, 256)
	if !errors.Is(cancelErr, context.Canceled) || cancelSource.reads != 1 {
		t.Fatalf("candidate cancellation: reads=%d err=%v", cancelSource.reads, cancelErr)
	}
	ws := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/remote")}
	for name, text := range map[string]string{"AGENTS.md": "root", "a/CLAUDE.md": "a", "a/b/AGENTS.md": "b", "z/AGENTS.md": "z"} {
		if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	state := &session.InstructionSnapshot{}
	a := prompt.NewMultiAssembler(prompt.RootAssembler{Source: ws, SourceID: "remote@1", ExecPrefix: "."})
	_, err := assembleAndDiscover(t.Context(), a, []session.ExecPath{".", "a/b", "z/deep"}, state, 256)
	if err != nil {
		t.Fatal(err)
	}
	first := ws.reads
	if first > 2*5 || first == 0 {
		t.Fatalf("new-pair reads=%d", first)
	}
	// Turn-0 entries carry no text, so a repeated Assemble re-reads only the
	// root AGENTS.md; nested scopes and negative probes stay cached.
	_, err = assembleAndDiscover(t.Context(), a, []session.ExecPath{".", "a/b", "z/deep"}, state, 256)
	if err != nil || ws.reads != first+1 {
		t.Fatalf("cached reads=%d first=%d error=%v", ws.reads, first, err)
	}
	if len(state.VisitedScopes) != 3 || len(state.Entries) != 5 {
		t.Fatalf("state=%+v", state)
	}
	limited := &session.InstructionSnapshot{}
	_, err = assembleAndDiscover(t.Context(), a, []session.ExecPath{".", session.ExecPath(strings.TrimSuffix(strings.Repeat("deep/", 100), "/"))}, limited, 64)
	if err != nil || !limited.DiscoveryExhausted {
		t.Fatalf("metadata bound state=%+v err=%v", limited, err)
	}
	// Metadata exhaustion stops nested discovery but never the root re-read.
	before := ws.reads
	rendered, err := assembleAndDiscover(t.Context(), a, []session.ExecPath{"new"}, limited, 64)
	if err != nil || ws.reads != before+1 || !limited.DiscoveryExhausted || len(rendered) == 0 || !strings.Contains(rendered[0].Text, "root") {
		t.Fatalf("exhausted reads=%d before=%d rendered=%v err=%v", ws.reads, before, rendered, err)
	}
	before = ws.reads
	probeLimited := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/probe-limited")}
	probeState := &session.InstructionSnapshot{}
	_, err = assembleAndDiscover(t.Context(), prompt.RootAssembler{Source: probeLimited, SourceID: "budget@1", ExecPrefix: "."}, []session.ExecPath{".", "a"}, probeState, 32)
	if err != nil || !probeState.DiscoveryExhausted || len(probeState.Entries) != 1 || probeLimited.reads != 2 {
		t.Fatalf("scope reservation failed before candidate: reads=%d state=%+v err=%v", probeLimited.reads, probeState, err)
	}
	shortState := &session.InstructionSnapshot{}
	many := prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: probeLimited, SourceID: "budget@1", ExecPrefix: "."},
		prompt.RootAssembler{Source: probeLimited, SourceID: "budget@2", ExecPrefix: "."},
	)
	shortMessages, err := assembleAndDiscover(t.Context(), many, []session.ExecPath{".", "a"}, shortState, 32)
	notices := 0
	for _, row := range shortMessages {
		if !row.HasGuidance() {
			notices++
		}
	}
	if err != nil || notices != 1 {
		t.Fatalf("metadata-full notice must be global: notices=%d messages=%v err=%v", notices, shortMessages, err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	_, err = assembleAndDiscover(canceled, a, []session.ExecPath{"unseen"}, &session.InstructionSnapshot{}, 256)
	if !errors.Is(err, context.Canceled) || ws.reads != before {
		t.Fatalf("cancellation read=%d err=%v", ws.reads, err)
	}

	// Two independently admitted bindings share lexical ancestors only within each source.
	const fixtureLatency = 7 * time.Millisecond
	ws.latency = fixtureLatency
	other := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/other"), latency: fixtureLatency}
	for _, name := range []string{"CLAUDE.md", "a/AGENTS.md", "a/b/CLAUDE.md"} {
		if err := other.Write(t.Context(), name, []byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	both := prompt.NewMultiAssembler(prompt.RootAssembler{Source: ws, SourceID: "remote@1", ExecPrefix: "."}, prompt.RootAssembler{Source: other, SourceID: "other@1", ExecPrefix: "."})
	multiState := &session.InstructionSnapshot{}
	_, err = assembleAndDiscover(t.Context(), both, []session.ExecPath{"a/b", "z/deep/branch/leaf"}, multiState, 1024)
	if err != nil || len(multiState.Entries) != 14 || ws.reads-before > 14 || other.reads > 14 {
		t.Fatalf("multi-source cost: entries=%d calls=%d,%d err=%v", len(multiState.Entries), ws.reads-before, other.reads, err)
	}
	calls := ws.reads - before + other.reads
	if cost := ws.cost + other.cost; cost != time.Duration(calls)*fixtureLatency || cost > time.Duration(2*len(multiState.Entries))*fixtureLatency {
		t.Fatalf("fixture remote cost=%v for %d calls and %d pairs", cost, calls, len(multiState.Entries))
	}
	for key, entry := range multiState.Entries {
		if key.Directory == ".." || strings.HasPrefix(string(key.Directory), "../") || !entry.Examined {
			t.Fatalf("unadmitted or unexamined entry: %+v -> %+v", key, entry)
		}
	}
	for _, source := range []*countedHierarchyWorkspace{ws, other} {
		source.reads = 0
	}
	_, err = prompt.DiscoverScopes(t.Context(), both, []session.ExecPath{"a/b", "z/deep/branch/leaf"}, multiState, 1024)
	if err != nil || ws.reads+other.reads != 0 {
		t.Fatalf("shared ancestor reread: calls=%d,%d err=%v", ws.reads, other.reads, err)
	}
	if metadata := multiState.MetadataBytes(); metadata > 1024 {
		t.Fatalf("metadata=%d exceeds allowance", metadata)
	}
	// Previously absent scopes are snapshots too, even if the remote backend changes.
	if err := ws.Write(t.Context(), "z/deep/AGENTS.md", []byte("late")); err != nil {
		t.Fatal(err)
	}
	rows, err := prompt.DiscoverScopes(t.Context(), both, []session.ExecPath{"z/deep"}, multiState, 1024)
	if err != nil || ws.reads+other.reads != 0 {
		t.Fatalf("examined absence reread: calls=%d,%d err=%v", ws.reads, other.reads, err)
	}
	for _, row := range rows {
		if strings.Contains(string(row.Meta.File), "z/deep/AGENTS.md") {
			t.Fatalf("late file entered snapshot: %+v", row)
		}
	}
	revised := prompt.RootAssembler{Source: ws, SourceID: "remote@2", ExecPrefix: "."}
	revisedMessages, err := assembleAndDiscover(t.Context(), revised, []session.ExecPath{"z/deep"}, multiState, 1024)
	if err != nil || ws.reads == 0 {
		t.Fatalf("changed binding revision did not discover: reads=%d err=%v", ws.reads, err)
	}
	foundLate := false
	for _, row := range revisedMessages {
		foundLate = foundLate || row.Meta.SourceID == "remote@2" && row.Meta.File == "z/deep/AGENTS.md" && strings.Contains(row.Text, "late")
	}
	if !foundLate {
		t.Fatalf("new binding revision reused old absence: %v", revisedMessages)
	}
	full := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/full")}
	if err := full.Write(t.Context(), "AGENTS.md", []byte(strings.Repeat("x", 128))); err != nil {
		t.Fatal(err)
	}
	next := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/next")}
	fullMessages, err := assembleAndDiscover(t.Context(), prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: full, SourceID: "full@1", ExecPrefix: "."},
		prompt.RootAssembler{Source: next, SourceID: "next@1", ExecPrefix: "."},
	), []session.ExecPath{".", "deep/new"}, &session.InstructionSnapshot{}, 128)
	if err != nil || next.reads != 0 || full.reads != 1 {
		t.Fatalf("content exhaustion: reads=%d,%d err=%v", full.reads, next.reads, err)
	}
	if len(fullMessages) < 2 || fullMessages[len(fullMessages)-1].HasGuidance() || !strings.Contains(fullMessages[len(fullMessages)-1].Text, "content") {
		t.Fatalf("content exhaustion not disclosed: %v", fullMessages)
	}
}
