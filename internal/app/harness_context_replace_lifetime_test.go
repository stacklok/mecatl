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

func (g *changingPolicyGlobal) AssembleInitial(context.Context, *session.InstructionSnapshot, int) ([]prompt.RenderedInstruction, error) {
	g.reads++
	if g.empty {
		return nil, nil
	}
	return []prompt.RenderedInstruction{{Meta: session.InstructionMeta{Provenance: prompt.InstructionProvenanceCustom}, Text: fmt.Sprintf("global-%d", g.reads)}}, nil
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
			first, err := prompt.AssembleInitial(t.Context(), run, state, 65536)
			if err != nil {
				t.Fatal(err)
			}
			if empty && len(first) != 0 || !empty && !strings.Contains(fmt.Sprint(first), "global-1") {
				t.Fatalf("initial guidance: %v", first)
			}
			next, err := prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"nested"}, state, 65536)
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
			if _, err := prompt.AssembleInitial(t.Context(), prompt.BindRun(policy), &session.InstructionSnapshot{}, 65536); err != nil || global.reads != 2 {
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
	if _, err := prompt.AssembleInitial(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	delivered, err := prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"nested"}, state, 65536)
	if err != nil || len(delivered) != 1 || delivered[0].Meta.SourceID != "b" || state.ReplaceWinner != "b" {
		t.Fatalf("run 1 delivery = %v winner=%q err=%v", delivered, state.ReplaceWinner, err)
	}
	meta := delivered[0].Meta

	// Cold restart of a legacy snapshot without ReplaceWinner: only the
	// persisted metadata survives, seeded after turn 0.
	run = prompt.BindRun(policy)
	state = &session.InstructionSnapshot{}
	if _, err := prompt.AssembleInitial(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	if !prompt.AdmitNestedInstruction(run, meta) {
		t.Fatal("persisted b not admitted")
	}
	if state.Entries == nil {
		state.Entries = map[session.InstructionKey]session.InstructionEntry{}
	}
	state.Entries[meta.InstructionKey] = session.InstructionEntry{File: session.SourcePath(meta.File), Bytes: meta.Bytes, Examined: true}
	next, err := prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"other"}, state, 65536)
	if err != nil || !strings.Contains(fmt.Sprint(next), "b-other") || strings.Contains(fmt.Sprint(next), "a-other") || state.ReplaceWinner != "b" {
		t.Fatalf("restarted replace winner not seeded from persisted guidance: %v winner=%q err=%v", next, state.ReplaceWinner, err)
	}

	// A reused InitialContext skips Assemble: discovery alone resolves the
	// recorded winner, with no persisted entry to inspect.
	run = prompt.BindRun(policy)
	state = &session.InstructionSnapshot{ReplaceWinner: "b"}
	next, err = prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"other"}, state, 65536)
	if err != nil || !strings.Contains(fmt.Sprint(next), "b-other") || strings.Contains(fmt.Sprint(next), "a-other") {
		t.Fatalf("recorded replace winner not pinned for discovery: %v err=%v", next, err)
	}
}

// TestReplacePolicyWinnerIsSessionSticky drives replace-mode policy [s0, s1]
// through real engine runs. s1 wins run 1; once s0 gains root guidance, s1
// stays the winner across a continuous run, a cold sessnap restart, and a
// manual compaction reload. Removing s1 from policy revokes its turn-0 and
// nested guidance and fails over to s0.
func TestReplacePolicyWinnerIsSessionSticky(t *testing.T) {
	newSources := func(t *testing.T) (exec, s0, s1 *memfs.Workspace) {
		exec, s0, s1 = memfs.NewWorkspace("/exec"), memfs.NewWorkspace("/s0"), memfs.NewWorkspace("/s1")
		for ws, files := range map[*memfs.Workspace]map[string]string{
			exec: {"nested/x.go": "package nested", "other/y.go": "package other"},
			s0:   {"nested/AGENTS.md": "S0-NESTED", "other/AGENTS.md": "S0-OTHER"},
			s1:   {"AGENTS.md": "S1-ROOT", "nested/AGENTS.md": "S1-NESTED", "other/AGENTS.md": "S1-OTHER"},
		} {
			for name, text := range files {
				if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
					t.Fatal(err)
				}
			}
		}
		return exec, s0, s1
	}
	root := func(id string, ws *memfs.Workspace) prompt.InstructionAssembler {
		return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
	}
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/exec", Revision: "test"}
	run := func(t *testing.T, sess *session.Session, exec *memfs.Workspace, policy prompt.InstructionAssembler, path, text string) []port.LLMRequest {
		t.Helper()
		var requests []port.LLMRequest
		catalog := tool.NewCatalog()
		catalog.MustRegister(fstools.ReadTool{})
		llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
			mockllm.ToolCallTurn(session.NewToolCall(session.ToolCallID("read-"+text), "Read", []byte(`{"path":"`+path+`"}`))), mockllm.TextTurn("done"))
		engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalog, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Instructions: policy, Compactor: agent.HeuristicCompactor{KeepLastTurns: 3}})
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
	firstRun := func(t *testing.T) (*session.Session, *memfs.Workspace, *memfs.Workspace, *memfs.Workspace) {
		exec, s0, s1 := newSources(t)
		sess := session.New("sticky", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
		first := run(t, sess, exec, policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{root("s0", s0), root("s1", s1)}}, "nested/x.go", "one")
		if text := harnessRequestText(first[1]); !strings.Contains(text, "S1-ROOT") || !strings.Contains(text, "S1-NESTED") || strings.Contains(text, "S0-NESTED") {
			t.Fatalf("run 1 did not select s1: %s", text)
		}
		if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "s1" {
			t.Fatalf("run 1 recorded winner %q", winner)
		}
		// s0 now gains root guidance, which would win a fresh priority scan.
		if err := s0.Write(t.Context(), "AGENTS.md", []byte("S0-ROOT")); err != nil {
			t.Fatal(err)
		}
		return sess, exec, s0, s1
	}
	reopen := func(t *testing.T, sess *session.Session) *session.Session {
		t.Helper()
		if err := sess.Reopen(); err != nil {
			t.Fatal(err)
		}
		return sess
	}
	coldRestart := func(t *testing.T, sess *session.Session) *session.Session {
		t.Helper()
		snap, err := sessnap.Of(sess)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := snap.Restore()
		if err != nil {
			t.Fatal(err)
		}
		return reopen(t, restored)
	}

	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *session.Session, *memfs.Workspace) *session.Session
		want    string
	}{
		{name: "continuous", prepare: func(t *testing.T, sess *session.Session, _ *memfs.Workspace) *session.Session { return reopen(t, sess) }, want: "S1-ROOT"},
		{name: "cold restart", prepare: func(t *testing.T, sess *session.Session, _ *memfs.Workspace) *session.Session {
			return coldRestart(t, sess)
		}, want: "S1-ROOT"},
		{name: "compaction", prepare: func(t *testing.T, sess *session.Session, s1 *memfs.Workspace) *session.Session {
			for i := range 30 {
				id := session.ToolCallID(fmt.Sprintf("pad%d", i))
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", []byte(`{"path":"nested/x.go"}`))}))
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
			}
			sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
			// The reload must re-read the sticky winner, not keep the frozen prefix.
			if err := s1.Write(t.Context(), "AGENTS.md", []byte("S1-ROOT-V2")); err != nil {
				t.Fatal(err)
			}
			engine := agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Compactor: agent.HeuristicCompactor{KeepLastTurns: 3}})
			if res, err := engine.CompactSession(t.Context(), sess); err != nil || !res.Changed {
				t.Fatalf("CompactSession = %+v, %v", res, err)
			}
			return reopen(t, sess)
		}, want: "S1-ROOT-V2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, exec, s0, s1 := firstRun(t)
			sess = tc.prepare(t, sess, s1)
			second := run(t, sess, exec, policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{root("s0", s0), root("s1", s1)}}, "other/y.go", "two")
			turn0 := second[0].Messages[0].Text
			if !strings.Contains(turn0, tc.want) || !strings.Contains(harnessRequestText(second[1]), "S1-OTHER") || strings.Contains(harnessRequestText(second[1]), "S0-") {
				t.Fatalf("replace winner not sticky: turn0=%q request=%s", turn0, harnessRequestText(second[1]))
			}
			if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "s1" {
				t.Fatalf("sticky winner changed to %q", winner)
			}
		})
	}

	t.Run("winner removed from policy", func(t *testing.T) {
		sess, exec, s0, _ := firstRun(t)
		sess = coldRestart(t, sess)
		second := run(t, sess, exec, policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{root("s0", s0)}}, "nested/x.go", "two")
		text := harnessRequestText(second[1])
		if !strings.Contains(second[0].Messages[0].Text, "S0-ROOT") || !strings.Contains(text, "S0-NESTED") || strings.Contains(text, "S1-") {
			t.Fatalf("removed winner did not fail over to s0: %s", text)
		}
		if strings.Contains(fmt.Sprint(sess.Conversation.Messages, sess.InitialContext()), "S1-") {
			t.Fatal("removed winner's guidance survived revocation")
		}
		if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "s0" {
			t.Fatalf("failover recorded winner %q", winner)
		}
	})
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

type funcInstructionAssembler func() []prompt.RenderedInstruction

func (f funcInstructionAssembler) AssembleInitial(context.Context, *session.InstructionSnapshot, int) ([]prompt.RenderedInstruction, error) {
	return f(), nil
}

// TestReplaceWinnerTrustFlip drives replace-mode runs through a
// trusted → untrusted → trusted flip. A driver-tier winner is not project
// guidance, so it survives the untrusted run and still wins once trust returns,
// even though a higher-priority project source has since gained guidance. A
// project-tier winner and its root entries are pruned while untrusted.
func TestReplaceWinnerTrustFlip(t *testing.T) {
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/exec", Revision: "test"}
	exec := memfs.NewWorkspace("/exec")
	run := func(t *testing.T, sess *session.Session, sources func(admitted bool) []prompt.InstructionAssembler, admitted bool, text string) port.LLMRequest {
		t.Helper()
		var requests []port.LLMRequest
		llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })}, mockllm.TextTurn("done"))
		policy := policyInstructionAssembler{mode: harnessModeReplace, sources: sources(admitted)}
		engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Instructions: policy, ProjectIngestionDenied: !admitted})
		var stop session.StopReason
		for ev := range engine.Run(t.Context(), sess, tool.MustEnvironment(ref, exec, memledger.New(), nil), agent.RunRequest{Text: text}).Events() {
			if ev.Type == session.EvResult && ev.Result != nil {
				stop = ev.Result.Stop
			}
		}
		if stop != session.StopEndTurn || len(requests) != 1 {
			t.Fatalf("run %q stop=%q requests=%d", text, stop, len(requests))
		}
		if err := sess.Reopen(); err != nil {
			t.Fatal(err)
		}
		return requests[0]
	}
	project := func(id string, ws *memfs.Workspace, admitted bool) prompt.InstructionAssembler {
		return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: admitted}
	}

	t.Run("driver winner survives", func(t *testing.T) {
		s0 := memfs.NewWorkspace("/s0")
		var higherUserBody string
		higherUser := prompt.InstructionAssembler(funcInstructionAssembler(func() []prompt.RenderedInstruction {
			if higherUserBody == "" {
				return nil
			}
			return []prompt.RenderedInstruction{{Meta: session.InstructionMeta{Provenance: prompt.InstructionProvenanceCustom}, Text: higherUserBody}}
		}))
		global := &changingPolicyGlobal{}
		sources := func(admitted bool) []prompt.InstructionAssembler {
			return []prompt.InstructionAssembler{
				project("s0", s0, admitted),
				fixedInstructionAssembler{id: "user", inner: higherUser, provenance: HarnessProvenancePolicy{Fixed: harnessUserTier}, projectAdmitted: admitted},
				fixedInstructionAssembler{id: "driver", inner: global, provenance: HarnessProvenancePolicy{Fixed: harnessDriverTier}, projectAdmitted: admitted},
			}
		}
		sess := session.New("flip-driver", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
		if req := run(t, sess, sources, true, "one"); !strings.Contains(harnessRequestText(req), "global-1") {
			t.Fatalf("run 1 did not select the driver source: %s", harnessRequestText(req))
		}
		if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "harness:driver" {
			t.Fatalf("run 1 recorded winner %q", winner)
		}
		// Both the higher-priority project source and the higher-priority user
		// source gain guidance: if the untrusted run pruned harness:driver, the
		// user source would win the untrusted rescan instead of driver.
		if err := s0.Write(t.Context(), "AGENTS.md", []byte("S0-ROOT")); err != nil {
			t.Fatal(err)
		}
		higherUserBody = "USER-HIGHER"
		for i, admitted := range []bool{false, true} {
			req := run(t, sess, sources, admitted, fmt.Sprintf("flip-%d", i))
			if text := harnessRequestText(req); !strings.Contains(text, "global-") || strings.Contains(text, "S0-ROOT") || strings.Contains(text, "USER-HIGHER") {
				t.Fatalf("admitted=%v: driver winner displaced: %s", admitted, text)
			}
			if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "harness:driver" {
				t.Fatalf("admitted=%v: sticky winner changed to %q", admitted, winner)
			}
		}
	})

	t.Run("project winner pruned", func(t *testing.T) {
		s0, s1 := memfs.NewWorkspace("/s0"), memfs.NewWorkspace("/s1")
		if err := s1.Write(t.Context(), "AGENTS.md", []byte("S1-ROOT")); err != nil {
			t.Fatal(err)
		}
		sources := func(admitted bool) []prompt.InstructionAssembler {
			return []prompt.InstructionAssembler{project("s0", s0, admitted), project("s1", s1, admitted)}
		}
		sess := session.New("flip-project", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
		if req := run(t, sess, sources, true, "one"); !strings.Contains(harnessRequestText(req), "S1-ROOT") {
			t.Fatalf("run 1 did not select s1: %s", harnessRequestText(req))
		}
		snap := sess.InstructionSnapshot()
		if snap.ReplaceWinner != "s1" || len(snap.Entries) == 0 {
			t.Fatalf("run 1 snapshot = %+v", snap)
		}
		req := run(t, sess, sources, false, "two")
		snap = sess.InstructionSnapshot()
		if snap.ReplaceWinner != "" || len(snap.Entries) != 0 || strings.Contains(harnessRequestText(req), "S1-ROOT") || strings.Contains(fmt.Sprint(sess.InitialContext()), "S1-ROOT") {
			t.Fatalf("untrusted run kept project winner or root entries: snapshot=%+v request=%s", snap, harnessRequestText(req))
		}
		// s0 gains guidance while untrusted; with the winner pruned, the next
		// trusted run rescans by priority.
		if err := s0.Write(t.Context(), "AGENTS.md", []byte("S0-ROOT")); err != nil {
			t.Fatal(err)
		}
		if req := run(t, sess, sources, true, "three"); !strings.Contains(harnessRequestText(req), "S0-ROOT") || strings.Contains(harnessRequestText(req), "S1-ROOT") {
			t.Fatalf("trusted rescan after pruning: %s", harnessRequestText(req))
		}
		if winner := sess.InstructionSnapshot().ReplaceWinner; winner != "s0" {
			t.Fatalf("rescan recorded winner %q", winner)
		}
	})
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
	first, err := prompt.AssembleInitial(t.Context(), policy, state, 65536)
	if err != nil || !strings.Contains(fmt.Sprint(first), "global-1") {
		t.Fatalf("first=%v err=%v", first, err)
	}
	second, err := prompt.DiscoverScopes(t.Context(), policy, []session.ExecPath{"nested"}, state, 65536)
	if err != nil || len(second) != 0 || global.reads != 1 {
		t.Fatalf("global winner changed: second=%v reads=%d err=%v", second, global.reads, err)
	}
}

// TestReplacementIncompleteNotice pins the replace-mode notice on both the
// sticky-winner Assemble branch and the pinned-winner DiscoverScopes branch:
// it is appended only when the winner's guidance was truncated and a
// lower-priority source exists that replacement kept from loading.
func TestReplacementIncompleteNotice(t *testing.T) {
	const limit = 256
	long := strings.Repeat("x", 1000)
	for _, branch := range []string{"assemble", "discover"} {
		for _, tc := range []struct {
			name       string
			complete   bool
			winnerLast bool
			want       bool
		}{
			{name: "truncated winner", want: true},
			{name: "complete winner", complete: true},
			{name: "truncated last winner", winnerLast: true},
		} {
			t.Run(branch+"/"+tc.name, func(t *testing.T) {
				files := map[string]string{"AGENTS.md": "A-ROOT", "nested/AGENTS.md": "A-NESTED"}
				target := map[string]string{"assemble": "AGENTS.md", "discover": "nested/AGENTS.md"}[branch]
				if !tc.complete {
					files[target] = long
				}
				a, b := memfs.NewWorkspace("/a"), memfs.NewWorkspace("/b")
				for ws, files := range map[*memfs.Workspace]map[string]string{a: files, b: {"AGENTS.md": "B-ROOT"}} {
					for name, text := range files {
						if err := ws.Write(t.Context(), name, []byte(text)); err != nil {
							t.Fatal(err)
						}
					}
				}
				root := func(id string, ws *memfs.Workspace) prompt.InstructionAssembler {
					return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
				}
				sources := []prompt.InstructionAssembler{root("a", a), root("b", b)}
				if tc.winnerLast {
					sources[0], sources[1] = sources[1], sources[0]
				}
				run := prompt.BindRun(policyInstructionAssembler{mode: harnessModeReplace, sources: sources})
				state := &session.InstructionSnapshot{ReplaceWinner: "a"}
				rendered, err := prompt.AssembleInitial(t.Context(), run, state, limit)
				if err != nil {
					t.Fatal(err)
				}
				if branch == "discover" {
					if replacementNoticed(rendered) {
						t.Fatalf("complete turn-0 winner noticed: %v", rendered)
					}
					if rendered, err = prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"nested"}, state, limit); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Contains(fmt.Sprint(rendered), "B-ROOT") {
					t.Fatalf("lower-priority source loaded under replace: %v", rendered)
				}
				want := "xxx"
				if tc.complete {
					want = "A-"
				}
				if !strings.Contains(fmt.Sprint(rendered), want) {
					t.Fatalf("winner guidance not delivered: %v", rendered)
				}
				if got := replacementNoticed(rendered); got != tc.want {
					t.Fatalf("replacement notice = %v, want %v: %v", got, tc.want, rendered)
				}
			})
		}
	}
}

func replacementNoticed(rendered []prompt.RenderedInstruction) bool {
	for _, ri := range rendered {
		if ri.Meta.NoticeKind == session.InstructionNoticeReplacementIncomplete {
			return ri.Text == replacementIncompleteNotice
		}
	}
	return false
}
