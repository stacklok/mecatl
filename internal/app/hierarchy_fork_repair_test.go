package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/serverkit/server"
)

func TestBuildSamePlacementForkKeepsExaminedInstructions(t *testing.T) {
	ws := osfsWorkspaceForHierarchy(t)
	if err := os.WriteFile(filepath.Join(ws.Root(), "nested/draft.txt"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := hcConfiguredFiles(t, ws)
	cfg.Workspace = ws.Root()
	cfg.AllowAllTools, cfg.GuardrailsDisabled = true, true
	var requests []port.LLMRequest
	cfg.MockProvider = mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
		mockllm.ToolCallTurn(session.ToolCall{ID: "read", Name: "Read", Args: json.RawMessage(`{"path":"nested/draft.txt"}`)}), mockllm.TextTurn("parent"), mockllm.TextTurn("fork"), mockllm.TextTurn("fresh"))
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	parent := harnessCreate(t, built, t.Context())
	harnessRun(t, built, t.Context(), parent, "read draft")
	if len(requests) != 2 || !strings.Contains(fmt.Sprint(requests[1].Messages), "NESTED-HIERARCHY") {
		t.Fatalf("parent requests=%v", requests)
	}
	if err := os.WriteFile(filepath.Join(ws.Root(), "AGENTS.md"), []byte("NEW-ROOT"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws.Root(), "nested/CLAUDE.md"), []byte("NEW-NESTED"), 0600); err != nil {
		t.Fatal(err)
	}
	fork, err := built.Service.ForkSessionSuccessor(t.Context(), server.ForkSuccessorRequest{Source: parent})
	if err != nil {
		t.Fatal(err)
	}
	harnessRun(t, built, t.Context(), fork, "continue")
	if len(requests) != 3 {
		t.Fatalf("requests=%d", len(requests))
	}
	got := fmt.Sprint(requests[2].Messages)
	if !strings.Contains(got, "ROOT-HIERARCHY") || !strings.Contains(got, "NESTED-HIERARCHY") || strings.Contains(got, "NEW-ROOT") || strings.Contains(got, "NEW-NESTED") {
		t.Fatalf("fork lost source snapshot: %s", got)
	}
	fresh := harnessCreate(t, built, t.Context())
	harnessRun(t, built, t.Context(), fresh, "fresh")
	if !strings.Contains(fmt.Sprint(requests[3].Messages), "NEW-ROOT") {
		t.Fatalf("fresh session inherited stale snapshot: %v", requests[3].Messages)
	}
}

func TestGenerationInstructionsRetireAndPruneUnmappedSnapshot(t *testing.T) {
	resolver, err := newHarnessCommandResolver(t.Context(), harnessKindPolicy{mode: harnessModeCombine}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	reader := memfs.NewWorkspace("/source")
	if err := reader.Write(t.Context(), "AGENTS.md", []byte("current")); err != nil {
		t.Fatal(err)
	}
	root := prompt.RootAssembler{Source: reader, SourceID: "source", ExecPrefix: "."}
	parentBinding, releaseParent, err := resolver.Borrow(t.Context(), "reused", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	parentGen := generationInstructions{harnessGeneration: parentBinding.(*resolvedCommandBinding).generation, source: root}
	bound, _ := bindInstructionRoots(root)
	boundRoot := bound.(prompt.RootAssembler)
	meta := session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: boundRoot.SourceID, Directory: "nested", Scope: "nested"}}
	if !parentGen.AdmitsInstruction(meta) {
		t.Fatal("active generation rejected its own bound SourceID")
	}

	// Retired generation must fail closed on both admission and assembly.
	resolver.Retire("reused")
	releaseParent()
	if parentGen.AdmitsInstruction(meta) {
		t.Fatal("retired generation admitted persisted instruction")
	}
	if _, err := prompt.AssembleInitial(t.Context(), parentGen, &session.InstructionSnapshot{}, 65536); err == nil {
		t.Fatal("retired generation assembled instructions")
	}

	// Unmapped SourceIDs in a snapshot are discarded on AssembleInitial.
	childBinding, releaseChild, err := resolver.Borrow(t.Context(), "child", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseChild()
	unmapped := session.InstructionKey{SourceID: "root:unmapped", Directory: ".", Scope: "."}
	state := &session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{".": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			unmapped: {File: "AGENTS.md", Bytes: len("retired"), Examined: true},
		},
	}
	childGen := generationInstructions{harnessGeneration: childBinding.(*resolvedCommandBinding).generation, source: root}
	messages, err := prompt.AssembleInitial(t.Context(), childGen, state, 65536)
	if _, stale := state.Entries[unmapped]; err != nil || stale || !strings.Contains(fmt.Sprint(messages), "current") {
		t.Fatalf("unmapped snapshot reused: messages=%v stale=%v err=%v", messages, stale, err)
	}
}

func TestBuildGrandchildAndColdForkKeepPersistedInstructions(t *testing.T) {
	ws := osfsWorkspaceForHierarchy(t)
	if err := os.WriteFile(filepath.Join(ws.Root(), "nested/draft.txt"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := hcConfiguredFiles(t, ws)
	cfg.Workspace = ws.Root()
	cfg.AllowAllTools, cfg.GuardrailsDisabled = true, true
	var requests []port.LLMRequest
	cfg.MockProvider = mockllm.NewWith(
		[]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
		mockllm.ToolCallTurn(session.ToolCall{ID: "r1", Name: "Read", Args: json.RawMessage(`{"path":"nested/draft.txt"}`)}),
		mockllm.TextTurn("parent done"),
		mockllm.TextTurn("grandchild done"),
		mockllm.ToolCallTurn(session.ToolCall{ID: "r2", Name: "Read", Args: json.RawMessage(`{"path":"nested/draft.txt"}`)}),
		mockllm.TextTurn("cold fork done"),
	)
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()

	// Session A discovers nested/CLAUDE.md.
	sessionA := harnessCreate(t, built, t.Context())
	harnessRun(t, built, t.Context(), sessionA, "read draft")
	if len(requests) != 2 || !strings.Contains(fmt.Sprint(requests[1].Messages), "NESTED-HIERARCHY") {
		t.Fatalf("parent requests=%v", requests)
	}

	// Grandchild fork A -> B -> C preserves persisted nested guidance even
	// though B never ran before C forked from it.
	sessionB, err := built.Service.ForkSessionSuccessor(t.Context(), server.ForkSuccessorRequest{Source: sessionA})
	if err != nil {
		t.Fatal(err)
	}
	sessionC, err := built.Service.ForkSessionSuccessor(t.Context(), server.ForkSuccessorRequest{Source: sessionB})
	if err != nil {
		t.Fatal(err)
	}
	harnessRun(t, built, t.Context(), sessionC, "continue grandchild")
	if len(requests) != 3 || strings.Count(fmt.Sprint(requests[2].Messages), "NESTED-HIERARCHY") != 1 {
		t.Fatalf("grandchild fork lost persisted nested guidance: %v", requests[2].Messages)
	}

	// Cold fork after closing A's live session still admits A's persisted
	// nested guidance without revoking or duplicating it on a repeat Read.
	built.Service.CloseSession(sessionA)
	coldFork, err := built.Service.ForkSessionSuccessor(t.Context(), server.ForkSuccessorRequest{Source: sessionA})
	if err != nil {
		t.Fatal(err)
	}
	harnessRun(t, built, t.Context(), coldFork, "read again")
	if len(requests) != 5 {
		t.Fatalf("requests=%d, want 5", len(requests))
	}
	for _, idx := range []int{3, 4} {
		if got := strings.Count(fmt.Sprint(requests[idx].Messages), "NESTED-HIERARCHY"); got != 1 {
			t.Fatalf("cold fork request[%d] nested count = %d, want 1: %v", idx, got, requests[idx].Messages)
		}
	}
}

func TestBuildForkDiscardsRemovedBinding(t *testing.T) {
	execution := osfsWorkspaceForHierarchy(t)
	if err := os.WriteFile(filepath.Join(execution.Root(), "nested/draft.txt"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	old, replacement := memfs.NewWorkspace("/old"), memfs.NewWorkspace("/replacement")
	for _, row := range []struct {
		ws           *memfs.Workspace
		root, nested string
	}{{old, "OLD-ROOT", "OLD-NESTED"}, {replacement, "REPLACEMENT-ROOT", "REPLACEMENT-NESTED"}} {
		if err := row.ws.Write(t.Context(), "AGENTS.md", []byte(row.root)); err != nil {
			t.Fatal(err)
		}
		if err := row.ws.Write(t.Context(), "nested/AGENTS.md", []byte(row.nested)); err != nil {
			t.Fatal(err)
		}
	}
	cfg := hcConfiguredFiles(t, old)
	cfg.Workspace = execution.Root()
	cfg.AllowAllTools, cfg.GuardrailsDisabled = true, true
	cfg.HarnessInstructionSources[0].Scope = HarnessSourceScopePrincipal
	binds := 0
	cfg.HarnessInstructionSources[0].Bind = func(context.Context, HarnessSourceScope) (prompt.InstructionAssembler, func() error, error) {
		binds++
		if binds > 1 {
			return prompt.RootAssembler{Source: replacement, SourceID: "replacement", ExecPrefix: "."}, nil, nil
		}
		return prompt.RootAssembler{Source: old, SourceID: "old", ExecPrefix: "."}, nil, nil
	}
	var requests []port.LLMRequest
	cfg.MockProvider = mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
		mockllm.ToolCallTurn(session.ToolCall{ID: "read", Name: "Read", Args: json.RawMessage(`{"path":"nested/draft.txt"}`)}), mockllm.TextTurn("parent"), mockllm.TextTurn("fork"))
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	parent := harnessCreate(t, built, t.Context())
	harnessRun(t, built, t.Context(), parent, "read")
	if !strings.Contains(fmt.Sprint(requests[1].Messages), "OLD-NESTED") {
		t.Fatalf("parent failed to discover old nested: %v", requests[1].Messages)
	}
	fork, err := built.Service.ForkSessionSuccessor(t.Context(), server.ForkSuccessorRequest{Source: parent})
	if err != nil {
		t.Fatal(err)
	}
	harnessRun(t, built, t.Context(), fork, "continue")
	if binds < 2 || len(requests) != 3 {
		t.Fatalf("binds=%d requests=%d", binds, len(requests))
	}
	got := fmt.Sprint(requests[2].Messages)
	if strings.Contains(got, "OLD-ROOT") || strings.Contains(got, "OLD-NESTED") || !strings.Contains(got, "REPLACEMENT-ROOT") {
		t.Fatalf("removed source reused in fork: %s", got)
	}
}
