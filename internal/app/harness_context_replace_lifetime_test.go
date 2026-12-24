package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/osfs"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
)

type changingPolicyGlobal struct {
	reads int
	empty bool
}

func (g *changingPolicyGlobal) Assemble(context.Context, *session.InstructionSnapshot, int) ([]session.Message, []prompt.InstructionManifest, error) {
	g.reads++
	if g.empty {
		return nil, nil, nil
	}
	return []session.Message{session.NewUserMessage(fmt.Sprintf("global-%d", g.reads))}, []prompt.InstructionManifest{{Kind: prompt.InstructionKind, HasGuidance: true, Provenance: prompt.InstructionProvenanceCustom}}, nil
}

func TestBuildReplacePolicyGlobalStableAcrossReadDiscovery(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "file.txt"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := osfs.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	kinds := harnessEmptyKinds()
	kinds.Instructions = permconfig.HarnessContextKind{Sources: []string{"project", "global"}, Mode: "replace"}
	cfg := harnessPolicyConfig(t, permconfig.HarnessContextSection{EnabledSources: []string{"project", "global"}, Kinds: kinds})
	cfg.Workspace, cfg.AllowAllTools, cfg.GuardrailsDisabled = root, true, true
	global := &changingPolicyGlobal{}
	cfg.HarnessInstructionSources = []HarnessSourceRegistration[prompt.InstructionAssembler]{
		{ID: "project", Provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, Bind: func(context.Context, HarnessSourceScope) (prompt.InstructionAssembler, func() error, error) {
			return prompt.RootAssembler{Source: ws, SourceID: "project", ExecPrefix: "."}, nil, nil
		}},
		{ID: "global", Provenance: HarnessProvenancePolicy{Fixed: harnessDriverTier}, Bind: func(context.Context, HarnessSourceScope) (prompt.InstructionAssembler, func() error, error) {
			return global, nil, nil
		}},
	}
	var requests []port.LLMRequest
	cfg.MockProvider = mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { requests = append(requests, req) })},
		mockllm.ToolCallTurn(session.NewToolCall("read", "Read", []byte(`{"path":"nested/file.txt"}`))), mockllm.TextTurn("done"))
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	harnessRun(t, built, t.Context(), harnessCreate(t, built, t.Context()), "read nested")
	if len(requests) != 2 || !strings.Contains(harnessRequestText(requests[0]), "global-1") || !strings.Contains(harnessRequestText(requests[1]), "global-1") || global.reads != 1 {
		t.Fatalf("replace global changed on nested Read: requests=%d reads=%d", len(requests), global.reads)
	}
}

func TestReplacePolicyGlobalLivesForOneRun(t *testing.T) {
	ws := memfs.NewWorkspace("/repo")
	if err := ws.Write(t.Context(), "nested/AGENTS.md", []byte("project-nested")); err != nil {
		t.Fatal(err)
	}
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			global := &changingPolicyGlobal{empty: empty}
			project := fixedInstructionAssembler{id: "project", inner: prompt.RootAssembler{Source: ws, SourceID: "repo", ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
			independent := fixedInstructionAssembler{id: "global", inner: global, provenance: HarnessProvenancePolicy{Fixed: harnessDriverTier}, projectAdmitted: true}
			policy := policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{project, independent}}
			run := prompt.BindRun(policy)
			state := &session.InstructionSnapshot{}
			first, _, err := prompt.AssembleWithManifest(t.Context(), run, state, 65536)
			if err != nil {
				t.Fatal(err)
			}
			if empty && len(first) != 0 || !empty && !strings.Contains(fmt.Sprint(first), "global-1") {
				t.Fatalf("initial guidance: %v", first)
			}
			next, _, err := prompt.DiscoverScopesWithManifest(t.Context(), run, []session.ExecPath{"nested"}, state, 65536)
			if err != nil {
				t.Fatal(err)
			}
			if empty != strings.Contains(fmt.Sprint(next), "project-nested") || strings.Contains(fmt.Sprint(next), "global") {
				// A turn-0 winner stays frozen for the run; otherwise the first
				// source with nested guidance wins.
				t.Fatalf("nested discovery under replace: empty=%v next=%v", empty, next)
			}
			if global.reads != 1 {
				t.Fatalf("global reads after new directory = %d", global.reads)
			}
			if _, _, err := prompt.AssembleWithManifest(t.Context(), prompt.BindRun(policy), &session.InstructionSnapshot{}, 65536); err != nil || global.reads != 2 {
				t.Fatalf("new run global reads = %d, err=%v", global.reads, err)
			}
		})
	}
}

func TestReplacePolicySeedsPersistedWinnerAfterRestart(t *testing.T) {
	a, b := memfs.NewWorkspace("/a"), memfs.NewWorkspace("/b")
	for ws, files := range map[*memfs.Workspace]map[string]string{
		a: {"other/AGENTS.md": "a-other"},
		b: {"nested/AGENTS.md": "b-nested", "other/AGENTS.md": "b-other"},
	} {
		for name, text := range files {
			if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	root := func(id string, ws *memfs.Workspace) prompt.InstructionAssembler {
		return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
	}
	policy := policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{root("a", a), root("b", b)}}

	// Run 1: no turn-0 guidance; the first nested discovery pins b.
	run := prompt.BindRun(policy)
	state := &session.InstructionSnapshot{}
	if _, _, err := prompt.AssembleWithManifest(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	delivered, _, err := prompt.DiscoverScopesWithManifest(t.Context(), run, []session.ExecPath{"nested"}, state, 65536)
	if err != nil || len(delivered) != 1 || delivered[0].Instruction == nil || delivered[0].Instruction.SourceID != "b" {
		t.Fatalf("run 1 delivery = %v err=%v", delivered, err)
	}
	meta := *delivered[0].Instruction

	// Cold restart: only the persisted metadata survives, seeded after turn 0.
	run = prompt.BindRun(policy)
	state = &session.InstructionSnapshot{}
	if _, _, err := prompt.AssembleWithManifest(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	sourceID, ok := prompt.AdmitPersistedInstruction(run, meta)
	if !ok || sourceID != "b" {
		t.Fatalf("persisted b admission = %q %v", sourceID, ok)
	}
	state.Scopes = append(state.Scopes, session.InstructionScope{SourceID: sourceID, Directory: meta.Directory, File: session.SourcePath(meta.File), Bytes: meta.Bytes, Examined: true})
	next, _, err := prompt.DiscoverScopesWithManifest(t.Context(), run, []session.ExecPath{"other"}, state, 65536)
	if err != nil || !strings.Contains(fmt.Sprint(next), "b-other") || strings.Contains(fmt.Sprint(next), "a-other") {
		t.Fatalf("restarted replace winner not seeded from persisted guidance: %v err=%v", next, err)
	}
}

// TestReplacePolicyColdRestartWinnerThroughEngine drives the replace winner
// through real agent.Engine runs and a sessnap cold reload: neither source has
// root guidance, so run 1's nested discovery pins source b, and run 2 must stay
// pinned to b even where source a also has guidance.
func TestReplacePolicyColdRestartWinnerThroughEngine(t *testing.T) {
	exec, a, b := memfs.NewWorkspace("/exec"), memfs.NewWorkspace("/a"), memfs.NewWorkspace("/b")
	for ws, files := range map[*memfs.Workspace]map[string]string{
		exec: {"nested/a.go": "package nested", "other/b.go": "package other"},
		a:    {"other/AGENTS.md": "A-OTHER-RULES"},
		b:    {"nested/AGENTS.md": "B-NESTED-RULES", "other/AGENTS.md": "B-OTHER-RULES"},
	} {
		for name, text := range files {
			if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	root := func(id string, ws *memfs.Workspace) prompt.InstructionAssembler {
		return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
	}
	policy := policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{root("a", a), root("b", b)}}
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/exec", Revision: "test"}
	run := func(sess *session.Session, path, text string) []port.LLMRequest {
		t.Helper()
		var requests []port.LLMRequest
		catalog := tool.NewCatalog()
		catalog.MustRegister(fstools.ReadTool{})
		llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
			mockllm.ToolCallTurn(session.NewToolCall("read", "Read", []byte(`{"path":"`+path+`"}`))), mockllm.TextTurn("done"))
		engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalog, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Instructions: policy})
		var stop session.StopReason
		for ev := range engine.Run(t.Context(), sess, tool.MustEnvironment(ref, exec, memledger.New(), nil), agent.RunRequest{Text: text}).Events() {
			if ev.Type == session.EvResult && ev.Result != nil {
				stop = ev.Result.Stop
			}
		}
		if stop != session.StopEndTurn || len(requests) != 2 {
			t.Fatalf("run %q stop=%q requests=%d", text, stop, len(requests))
		}
		return requests
	}

	sess := session.New("replace", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	first := run(sess, "nested/a.go", "read nested")
	if !strings.Contains(harnessRequestText(first[1]), "B-NESTED-RULES") {
		t.Fatalf("run 1 did not pin source b: %s", harnessRequestText(first[1]))
	}
	snap, err := sessnap.Of(sess)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Reopen(); err != nil {
		t.Fatal(err)
	}
	second := run(restored, "other/b.go", "read other")
	text := harnessRequestText(second[1])
	if !strings.Contains(text, "B-OTHER-RULES") || strings.Contains(text, "A-OTHER-RULES") || strings.Count(text, "B-NESTED-RULES") != 1 {
		t.Fatalf("restarted replace winner not pinned to source b: %s", text)
	}
	if strings.Contains(fmt.Sprint(restored.Conversation.Messages), "A-OTHER-RULES") {
		t.Fatal("source a guidance entered the conversation after restart")
	}
}

func TestReplacePolicyGlobalBodyStableAcrossNewDirectory(t *testing.T) {
	ws := memfs.NewWorkspace("/repo")
	if err := ws.Write(t.Context(), "nested/AGENTS.md", []byte("nested")); err != nil {
		t.Fatal(err)
	}
	global := &changingPolicyGlobal{}
	policy := prompt.BindRun(policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{
		fixedInstructionAssembler{id: "global", inner: global, provenance: HarnessProvenancePolicy{Fixed: harnessDriverTier}},
		fixedInstructionAssembler{id: "project", inner: prompt.RootAssembler{Source: ws, SourceID: "repo", ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true},
	}})
	state := &session.InstructionSnapshot{}
	first, _, err := prompt.AssembleWithManifest(t.Context(), policy, state, 65536)
	if err != nil || !strings.Contains(fmt.Sprint(first), "global-1") {
		t.Fatalf("first=%v err=%v", first, err)
	}
	second, _, err := prompt.DiscoverScopesWithManifest(t.Context(), policy, []session.ExecPath{"nested"}, state, 65536)
	if err != nil || len(second) != 0 || global.reads != 1 {
		t.Fatalf("global winner changed: second=%v reads=%d err=%v", second, global.reads, err)
	}
}
