package prompt_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
)

func TestRootAssemblerMatchesDiscoverInstructions(t *testing.T) {
	ws := memfs.NewWorkspace("/proj")
	if err := ws.Write(t.Context(), "AGENTS.md", []byte("be terse")); err != nil {
		t.Fatal(err)
	}
	want, err := prompt.DiscoverInstructions(t.Context(), ws, ".")
	if err != nil {
		t.Fatal(err)
	}
	got, err := prompt.Assemble(t.Context(), prompt.RootAssembler{Source: ws, SourceID: "proj", ExecPrefix: "."}, &session.InstructionSnapshot{}, 65536)
	if err != nil || len(got) != len(want) {
		t.Fatalf("got=%v want=%v err=%v", got, want, err)
	}
	for i := range want {
		if got[i].Text != want[i].Text || got[i].Meta.File != want[i].Meta.File {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
}

func TestRootAssemblerReservesFullSelectedPath(t *testing.T) {
	ws := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/budget")}
	if err := ws.Write(t.Context(), "prefix/sub/child/CLAUDE.md", []byte("child guidance")); err != nil {
		t.Fatal(err)
	}
	const sourceID, prefix, target = "source@revision-42", "prefix/sub", "child"
	dirs := []string{".", "prefix", "prefix/sub", "prefix/sub/child"}
	limit := len(".") + 1 + len(target) + 1 // turn 0 records ".", then the target
	for _, dir := range dirs {
		file := ""
		if dir == "prefix/sub/child" {
			file = "prefix/sub/child/CLAUDE.md"
		}
		limit += len(sourceID) + len(dir) + len(file) + 1
	}
	a := prompt.RootAssembler{Source: ws, SourceID: sourceID, ExecPrefix: prefix}
	state := &session.InstructionSnapshot{}
	messages, err := assembleAndDiscover(t.Context(), a, []session.ExecPath{target}, state, limit)
	if err != nil || state.MetadataBytes() != limit || state.DiscoveryExhausted || len(messages) != 1 || messages[0].Meta.File != "child/CLAUDE.md" || !strings.Contains(messages[0].Text, "child guidance") {
		t.Fatalf("exact cap: metadata=%d limit=%d entries=%v messages=%v err=%v", state.MetadataBytes(), limit, state.Entries, messages, err)
	}
	before := ws.reads
	short := &session.InstructionSnapshot{}
	_, err = assembleAndDiscover(t.Context(), a, []session.ExecPath{target}, short, limit-1)
	if err != nil || !short.DiscoveryExhausted || short.MetadataBytes() > limit-1 || ws.reads-before > 2*(len(short.Entries)) {
		t.Fatalf("short cap: metadata=%d entries=%v reads=%d err=%v", short.MetadataBytes(), short.Entries, ws.reads-before, err)
	}
	for key := range short.Entries {
		if key.Directory == "prefix/sub/child" {
			t.Fatal("probed a scope without reserving its full selected path")
		}
	}
}

func TestRootAssemblerDeepTargetIsBudgetBoundedAndCancelable(t *testing.T) {
	ws := &countedHierarchyWorkspace{Workspace: memfs.NewWorkspace("/deep")}
	target := session.ExecPath(strings.TrimSuffix(strings.Repeat("x/", 30000), "/"))
	a := prompt.RootAssembler{Source: ws, SourceID: "deep@1", ExecPrefix: "prefix"}
	const limit = 61000
	state := &session.InstructionSnapshot{}
	_, err := assembleAndDiscover(t.Context(), a, []session.ExecPath{target}, state, limit)
	if err != nil || !state.DiscoveryExhausted || state.MetadataBytes() > limit || len(state.Entries) > 200 || ws.reads > 2*len(state.Entries) {
		t.Fatalf("deep target: metadata=%d entries=%d reads=%d err=%v", state.MetadataBytes(), len(state.Entries), ws.reads, err)
	}
	if allocs := testing.AllocsPerRun(1, func() {
		_, assembleErr := assembleAndDiscover(t.Context(), a, []session.ExecPath{target}, &session.InstructionSnapshot{}, limit)
		if assembleErr != nil {
			panic(assembleErr)
		}
	}); allocs > 1000 {
		t.Fatalf("deep target allocated for unexamined ancestors: %.0f allocations", allocs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := ws.reads
	_, err = assembleAndDiscover(ctx, a, []session.ExecPath{target}, &session.InstructionSnapshot{}, limit)
	if err != context.Canceled || ws.reads != before {
		t.Fatalf("canceled deep target: reads=%d err=%v", ws.reads-before, err)
	}
}

func TestRootAssemblerHonorsHigherConfiguredContentLimit(t *testing.T) {
	ws := memfs.NewWorkspace("/large")
	body := strings.Repeat("x", 70000)
	if err := ws.Write(t.Context(), "AGENTS.md", []byte(body)); err != nil {
		t.Fatal(err)
	}
	state := &session.InstructionSnapshot{}
	messages, err := prompt.Assemble(t.Context(), prompt.RootAssembler{Source: ws, SourceID: "large", ExecPrefix: "."}, state, 90000)
	if err != nil || len(messages) != 1 || messages[0].Meta.Partial || messages[0].Meta.Omitted || !strings.HasSuffix(messages[0].Text, "\n"+body+"\n</project-instructions>") || state.MetadataBytes() > 90000 {
		t.Fatalf("higher content limit not honored: metadata=%d messages=%v err=%v", state.MetadataBytes(), messages, err)
	}
}

func TestRootAssemblerEmptyWorkspace(t *testing.T) {
	ws := memfs.NewWorkspace("/proj")
	got, err := prompt.Assemble(t.Context(), prompt.RootAssembler{Source: ws, SourceID: "proj", ExecPrefix: "."}, &session.InstructionSnapshot{}, 65536)
	if err != nil || len(got) != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestAssembleItemsIsRawAndAssembleFinalizesOnce(t *testing.T) {
	ws := memfs.NewWorkspace("/proj")
	if err := ws.Write(context.Background(), "AGENTS.md", []byte("byte-stable instructions")); err != nil {
		t.Fatal(err)
	}
	a := prompt.NewMultiAssembler(prompt.RootAssembler{Source: ws, SourceID: "proj", ExecPrefix: "."})
	items, err := prompt.AssembleItems(t.Context(), a, &session.InstructionSnapshot{}, 0)
	want := []prompt.InstructionItem{{
		Provenance:  prompt.InstructionProvenanceProject,
		TrustTier:   session.InstructionTrustTierProject,
		Body:        "byte-stable instructions",
		HasGuidance: true,
		Meta: session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: "proj", Directory: ".", Scope: "."},
			File:           "AGENTS.md",
			Bytes:          len("byte-stable instructions"),
			Provenance:     prompt.InstructionProvenanceProject,
		},
	}}
	if err != nil || !reflect.DeepEqual(items, want) {
		t.Fatalf("raw items=%+v err=%v", items, err)
	}
	state := &session.InstructionSnapshot{}
	got, err := prompt.Assemble(t.Context(), a, state, 0)
	if err != nil || len(got) != 1 || strings.Count(got[0].Text, prompt.ProjectInstructionTagPrefix) != 1 ||
		got[0].Text != "<project-instructions path=\"AGENTS.md\" scope=\".\">\nbyte-stable instructions\n</project-instructions>" ||
		got[0].Meta != want[0].Meta || got[0].TrustTier != session.InstructionTrustTierProject || !got[0].HasGuidance {
		t.Fatalf("rendered=%+v err=%v", got, err)
	}
	if entry := state.Entries[want[0].Meta.InstructionKey]; entry.Bytes != got[0].Meta.Bytes || entry.File != "AGENTS.md" {
		t.Fatalf("entry=%+v", entry)
	}
	frag := got[0].InitialContextFragment()
	if frag.Text != got[0].Text || frag.Meta != got[0].Meta || frag.TrustTier != got[0].TrustTier || frag.Provenance != got[0].Provenance || !frag.HasGuidance {
		t.Fatalf("fragment=%+v", frag)
	}
	msg := got[0].Message()
	if msg.Role != session.RoleUser || msg.Text != got[0].Text || msg.UserPromptProvenance != session.UserPromptProvenanceHarness || msg.Instruction == nil || *msg.Instruction != got[0].Meta {
		t.Fatalf("message=%+v", msg)
	}
	// Repeated turn-0 assembly re-reads the root without double-counting it.
	again, err := prompt.Assemble(t.Context(), a, state, 0)
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("again=%+v err=%v", again, err)
	}
}
