package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// runInitialContext drives one run of sess with instructions and returns its
// requests.
func runInitialContext(t *testing.T, rec *prefixRecorder, sess *session.Session, env tool.Environment, deps agent.Deps, label string, turns ...mockllm.Turn) []port.LLMRequest {
	t.Helper()
	from := len(rec.requests)
	deps.LLM = rec.llm(turns...)
	if deps.Catalog == nil {
		deps.Catalog = catalogWith(t, fstools.ReadTool{})
	}
	requireEndTurn(t, label, drain(newEngine(deps).Run(t.Context(), sess, env, agent.RunRequest{Text: label})))
	return rec.since(from)
}

func setReasoning(sess *session.Session) {
	for i, m := range sess.Conversation.Messages {
		if m.Role == session.RoleAssistant {
			sess.Conversation.Messages[i].Reasoning = "REASONING"
			sess.Conversation.Messages[i].ReasoningItemID = "rs_1"
		}
	}
}

func hasReasoning(sess *session.Session) bool {
	for _, m := range sess.Conversation.Messages {
		if m.Reasoning != "" || m.ReasoningItemID != "" {
			return true
		}
	}
	return false
}

func assertTurn0(t *testing.T, label string, req port.LLMRequest, want ...string) {
	t.Helper()
	if len(req.Messages) < len(want) {
		t.Fatalf("%s: request has %d messages, want turn-0 %q", label, len(req.Messages), want)
	}
	for i, text := range want {
		if !strings.Contains(req.Messages[i].Text, text) {
			t.Fatalf("%s: turn-0 fragment %d = %q, want %q", label, i, req.Messages[i].Text, text)
		}
	}
}

func TestInitialContextTrustFlips(t *testing.T) {
	ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-RULES", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.go": "package x"})
	env := agent.EnvForWS(ws, nil)
	memory := &fakeIndexSrc{entries: []tool.MemoryEntry{{Key: "pref/x", Description: "MEMORY-INDEX"}}}
	trusted := prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
		prompt.RulesAssembler{Src: &mutableRules{body: "PROJECT-RULE"}, TrustTier: session.InstructionTrustTierProject},
		prompt.SoulAssembler{Src: &fakeSoulSrc{body: "PROJECT-SOUL"}, TrustTier: session.InstructionTrustTierProject},
		prompt.MemoryIndexAssembler{Src: memory},
	)
	// Composition drops project-tier contributors when trust is revoked.
	untrusted := prompt.NewMultiAssembler(prompt.MemoryIndexAssembler{Src: memory})
	rec := &prefixRecorder{}
	sess := newSession(t, session.Limits{})

	r1 := runInitialContext(t, rec, sess, env, agent.Deps{Instructions: trusted}, "trusted",
		mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
	assertTurn0(t, "trusted", r1[0], "ROOT-RULES", "PROJECT-RULE", "PROJECT-SOUL", "MEMORY-INDEX")
	if countRequestText(r1[1], "ENGINE-RULES") != 1 {
		t.Fatalf("nested guidance not delivered: %v", r1[1].Messages)
	}
	setReasoning(sess)

	// trusted -> untrusted across a cold restart.
	sess = coldRestart(t, sess)
	reopen(t, sess)
	r2 := runInitialContext(t, rec, sess, env, agent.Deps{Instructions: untrusted, ProjectIngestionDenied: true}, "untrusted", mockllm.TextTurn("done"))
	assertTurn0(t, "untrusted", r2[0], "MEMORY-INDEX")
	for _, leaked := range []string{"ROOT-RULES", "PROJECT-RULE", "PROJECT-SOUL", "ENGINE-RULES"} {
		if countRequestText(r2[0], leaked) != 0 || strings.Contains(fmt.Sprint(sess.Conversation.Messages), leaked) {
			t.Fatalf("untrusted run kept %q: %v", leaked, r2[0].Messages)
		}
	}
	if ic := sess.InitialContext(); ic.ProjectAdmitted || !ic.Frozen || len(ic.Fragments) != 1 || ic.Fragments[0].Provenance != session.InstructionProvenanceMemory {
		t.Fatalf("untrusted InitialContext = %+v", ic)
	}
	if hasReasoning(sess) {
		t.Fatal("trust revocation kept reasoning produced under the trusted prefix")
	}
	if len(sess.InstructionSnapshot().Entries) != 0 {
		t.Fatalf("untrusted run kept project discovery state: %+v", sess.InstructionSnapshot())
	}
	setReasoning(sess)

	// untrusted -> trusted across a cold restart: project guidance returns in
	// canonical order ahead of the memory index.
	sess = coldRestart(t, sess)
	reopen(t, sess)
	r3 := runInitialContext(t, rec, sess, env, agent.Deps{Instructions: trusted}, "retrusted", mockllm.TextTurn("done"))
	assertTurn0(t, "retrusted", r3[0], "ROOT-RULES", "PROJECT-RULE", "PROJECT-SOUL", "MEMORY-INDEX")
	if ic := sess.InitialContext(); !ic.ProjectAdmitted || !ic.Frozen || len(ic.Fragments) != 4 {
		t.Fatalf("re-trusted InitialContext = %+v", ic)
	}
	if hasReasoning(sess) {
		t.Fatal("trust admission kept reasoning produced under the untrusted prefix")
	}
	setReasoning(sess)

	// A stable admission decision reuses the frozen prefix and keeps reasoning.
	reopen(t, sess)
	r4 := runInitialContext(t, rec, sess, env, agent.Deps{Instructions: trusted}, "stable", mockllm.TextTurn("done"))
	if fmt.Sprint(r4[0].Messages[:4]) != fmt.Sprint(r3[0].Messages[:4]) {
		t.Fatalf("stable rerun changed turn-0:\n got %v\nwant %v", r4[0].Messages[:4], r3[0].Messages[:4])
	}
	if !hasReasoning(sess) {
		t.Fatal("unchanged prefix cleared reasoning")
	}
}

func TestInitialContextDeniedRunStripsProjectTierFromSameAssembler(t *testing.T) {
	ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-RULES"})
	asm := prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
		prompt.RulesAssembler{Src: &mutableRules{body: "PROJECT-RULE"}, TrustTier: session.InstructionTrustTierProject},
		prompt.SoulAssembler{Src: &fakeSoulSrc{body: "USER-SOUL"}, TrustTier: session.InstructionTrustTierUser},
	)
	rec := &prefixRecorder{}
	sess := newSession(t, session.Limits{})
	runInitialContext(t, rec, sess, agent.EnvForWS(ws, nil), agent.Deps{Instructions: asm}, "trusted", mockllm.TextTurn("done"))
	reopen(t, sess)
	r2 := runInitialContext(t, rec, sess, agent.EnvForWS(ws, nil), agent.Deps{Instructions: asm, ProjectIngestionDenied: true}, "denied", mockllm.TextTurn("done"))
	assertTurn0(t, "denied", r2[0], "USER-SOUL")
	if countRequestText(r2[0], "ROOT-RULES") != 0 || countRequestText(r2[0], "PROJECT-RULE") != 0 {
		t.Fatalf("denied run kept project-tier guidance: %v", r2[0].Messages)
	}
	// The frozen prefix is a fixed point: the next denied run reuses it.
	reopen(t, sess)
	before := sess.InitialContext()
	r3 := runInitialContext(t, rec, sess, agent.EnvForWS(ws, nil), agent.Deps{Instructions: asm, ProjectIngestionDenied: true}, "denied again", mockllm.TextTurn("done"))
	assertAppendOnly(t, "denied rerun", r2[len(r2)-1], r3[0])
	if after := sess.InitialContext(); !after.EqualContent(before) {
		t.Fatalf("denied rerun re-assembled: %+v -> %+v", before, after)
	}
}

func TestInitialContextSourceRebindReassembles(t *testing.T) {
	ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-A", "engine/AGENTS.md": "ENGINE-A", "engine/x.go": "package x"})
	env := agent.EnvForWS(ws, nil)
	rec := &prefixRecorder{}
	sess := newSession(t, session.Limits{})
	runInitialContext(t, rec, sess, env, agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "a", ExecPrefix: "."}}, "bound a",
		mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
	if len(persistedNestedInstructions(sess.Conversation.Messages)) != 1 {
		t.Fatalf("nested guidance not delivered: %v", sess.Conversation.Messages)
	}
	if err := ws.Write(t.Context(), "AGENTS.md", []byte("ROOT-B")); err != nil {
		t.Fatal(err)
	}
	setReasoning(sess)
	reopen(t, sess)
	r2 := runInitialContext(t, rec, sess, env, agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "b", ExecPrefix: "."}}, "bound b", mockllm.TextTurn("done"))
	assertTurn0(t, "bound b", r2[0], "ROOT-B")
	if countRequestText(r2[0], "ROOT-A") != 0 || countRequestText(r2[0], "ENGINE-A") != 0 {
		t.Fatalf("rebound source kept the old binding's guidance: %v", r2[0].Messages)
	}
	ic := sess.InitialContext()
	if !ic.Frozen || len(ic.Fragments) != 1 || ic.Fragments[0].Meta.SourceID != "b" {
		t.Fatalf("rebound InitialContext = %+v", ic)
	}
	for key := range sess.InstructionSnapshot().Entries {
		if key.SourceID != "b" {
			t.Fatalf("old binding's discovery entry survived: %+v", key)
		}
	}
	if hasReasoning(sess) {
		t.Fatal("source rebind kept reasoning produced under the old prefix")
	}
}

func TestInitialContextTamperedSnapshotFailsClosed(t *testing.T) {
	files := map[string]string{
		"AGENTS.md": "ROOT-REAL", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.go": "package x",
		"web/AGENTS.md": "WEB-RULES", "web/y.go": "package y",
	}
	restore := func(t *testing.T, sess *session.Session) *session.Session {
		t.Helper()
		line, err := sessnap.Marshal(sess)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := sessnap.Unmarshal(line)
		if err != nil {
			t.Fatal(err)
		}
		return restored
	}
	evil := session.InitialContext{Fragments: []session.InitialContextFragment{{
		Text: "EVIL-ROOT", Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierUser, HasGuidance: true,
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}, Provenance: session.InstructionProvenanceProject},
	}}, Frozen: true}

	for _, tc := range []struct {
		name   string
		denied bool
	}{{"admitted run", false}, {"denied run", true}} {
		t.Run("project fragment recorded as unadmitted/"+tc.name, func(t *testing.T) {
			ws := prefixWorkspace(t, files)
			sess := newSession(t, session.Limits{})
			sess.RestoreInitialContext(evil)
			sess = restore(t, sess)
			rec := &prefixRecorder{}
			deps := agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, ProjectIngestionDenied: tc.denied}
			r1 := runInitialContext(t, rec, sess, agent.EnvForWS(ws, nil), deps, "run", mockllm.TextTurn("done"))
			if countRequestText(r1[0], "EVIL-ROOT") != 0 {
				t.Fatalf("tampered fragment reached the request: %v", r1[0].Messages)
			}
			if want := !tc.denied; (countRequestText(r1[0], "ROOT-REAL") == 1) != want {
				t.Fatalf("re-assembled root present=%v, want %v: %v", !want, want, r1[0].Messages)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		bytes int
	}{{"negative bytes", -1}, {"overflowing bytes", math.MaxInt}} {
		t.Run("nested delivery with "+tc.name, func(t *testing.T) {
			ws := prefixWorkspace(t, files)
			env := agent.EnvForWS(ws, nil)
			deps := agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}}
			rec := &prefixRecorder{}
			sess := newSession(t, session.Limits{})
			runInitialContext(t, rec, sess, env, deps, "first", mockllm.TextTurn("done"))
			reopen(t, sess)
			if err := sess.RecordHarnessInstruction("ENGINE-RULES", session.InstructionMeta{
				InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
				File:           "engine/AGENTS.md", Bytes: tc.bytes, Provenance: session.InstructionProvenanceProject,
			}); err != nil {
				t.Fatal(err)
			}
			sess = restore(t, sess)
			r2 := runInitialContext(t, rec, sess, env, deps, "second",
				mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`), toolCall("r2", "Read", `{"path":"web/y.go"}`)), mockllm.TextTurn("done"))
			last := r2[len(r2)-1]
			if countRequestText(last, "ENGINE-RULES") > 1 || countRequestText(last, "WEB-RULES") != 0 {
				t.Fatalf("invalid persisted byte count did not fail closed: %v", last.Messages)
			}
			if !sess.InstructionSnapshot().DiscoveryExhausted {
				t.Fatalf("invalid persisted byte count did not exhaust discovery: %+v", sess.InstructionSnapshot())
			}
		})
	}
}

func TestCompactSessionInvalidatesInitialContext(t *testing.T) {
	for _, idle := range []bool{false, true} {
		name := "terminal"
		if idle {
			name = "idle"
		}
		t.Run(name, func(t *testing.T) {
			ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-V1", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.go": "package x"})
			env := agent.EnvForWS(ws, nil)
			deps := agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, Compactor: agent.HeuristicCompactor{KeepLastTurns: 3}}
			rec := &prefixRecorder{}
			sess := newSession(t, session.Limits{})
			runInitialContext(t, rec, sess, env, deps, "one", mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
			for i := 0; i < 30; i++ {
				id := session.ToolCallID(fmt.Sprintf("big%d", i))
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/x.go"}`))}))
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
			}
			sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
			if idle {
				reopen(t, sess)
			}
			state := sess.State
			if err := ws.Write(t.Context(), "AGENTS.md", []byte("ROOT-V2")); err != nil {
				t.Fatal(err)
			}
			res, err := newEngine(deps).CompactSession(t.Context(), sess)
			if err != nil || !res.Changed {
				t.Fatalf("CompactSession = %+v, %v", res, err)
			}
			if sess.State != state {
				t.Fatalf("CompactSession changed state %q -> %q", state, sess.State)
			}
			if ic := sess.InitialContext(); ic.Frozen || len(ic.Fragments) == 0 {
				t.Fatalf("InitialContext not invalidated (fragments retained for comparison): %+v", ic)
			}
			for key := range sess.InstructionSnapshot().Entries {
				if key.Scope == "." {
					t.Fatalf("root discovery entry survived invalidation: %+v", key)
				}
			}
			if !idle {
				reopen(t, sess)
			}
			r2 := runInitialContext(t, rec, sess, env, deps, "two", mockllm.ToolCallTurn(toolCall("r2", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
			assertTurn0(t, "after compaction", r2[0], "ROOT-V2")
			if countRequestText(r2[len(r2)-1], "ENGINE-RULES") != 1 {
				t.Fatalf("carried-forward nested guidance lost or re-delivered: %v", r2[len(r2)-1].Messages)
			}
			if ic := sess.InitialContext(); !ic.Frozen {
				t.Fatalf("next run did not freeze the reloaded InitialContext: %+v", ic)
			}
		})
	}
}

// flakyReader fails reads under dir while *fail is set, standing in for a
// transient I/O or policy error.
type flakyReader struct {
	tool.WorkspaceReader
	dir  string
	fail *bool
}

func (r flakyReader) Read(ctx context.Context, name string) ([]byte, error) {
	if *r.fail && strings.HasPrefix(name, r.dir+"/") {
		return nil, errors.New("transient read failure")
	}
	return r.WorkspaceReader.Read(ctx, name)
}

// TestNestedUnavailableDirectoryRetriedNextRun pins that a nested directory
// whose instruction read failed is not cached as examined: the next run, after
// a continuous reopen or a cold restart, retries it and delivers its guidance.
func TestNestedUnavailableDirectoryRetriedNextRun(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%v", cold), func(t *testing.T) {
			ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-RULES", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.go": "package x"})
			env := agent.EnvForWS(ws, nil)
			fail := true
			deps := agent.Deps{Instructions: prompt.RootAssembler{Source: flakyReader{WorkspaceReader: ws, dir: "engine", fail: &fail}, SourceID: "ws", ExecPrefix: "."}}
			rec := &prefixRecorder{}
			sess := newSession(t, session.Limits{})
			r1 := runInitialContext(t, rec, sess, env, deps, "failing",
				mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
			if countRequestText(r1[len(r1)-1], "ENGINE-RULES") != 0 || len(persistedNestedInstructions(sess.Conversation.Messages)) != 0 {
				t.Fatalf("failed read delivered guidance: %v", r1[len(r1)-1].Messages)
			}
			noticed := false
			for _, m := range sess.Conversation.Messages {
				noticed = noticed || (m.Instruction != nil && m.Instruction.NoticeKind == session.InstructionNoticeUnavailable)
			}
			if !noticed {
				t.Fatalf("failed read recorded no unavailable notice: %v", sess.Conversation.Messages)
			}

			fail = false
			if cold {
				line, err := sessnap.Marshal(sess)
				if err != nil {
					t.Fatal(err)
				}
				if sess, err = sessnap.Unmarshal(line); err != nil {
					t.Fatal(err)
				}
			}
			reopen(t, sess)
			r2 := runInitialContext(t, rec, sess, env, deps, "retry",
				mockllm.ToolCallTurn(toolCall("r2", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
			if countRequestText(r2[len(r2)-1], "ENGINE-RULES") != 1 {
				t.Fatalf("unavailable directory not retried: %v", r2[len(r2)-1].Messages)
			}
		})
	}
}

// flakyTurn0Assembler fails turn-0 assembly while *fail is set and otherwise
// behaves as its embedded RootAssembler.
type flakyTurn0Assembler struct {
	prompt.RootAssembler
	fail *bool
}

func (a flakyTurn0Assembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	if *a.fail {
		return nil, errors.New("transient assembly failure")
	}
	return a.RootAssembler.Assemble(ctx, state, maxContentBytes)
}

// TestFailedTurn0AssemblyStaysUnfrozen pins that a run whose turn-0 assembly
// failed leaves the InitialContext unfrozen, and the next run assembles,
// freezes, and delivers the guidance.
func TestFailedTurn0AssemblyStaysUnfrozen(t *testing.T) {
	ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-RULES"})
	env := agent.EnvForWS(ws, nil)
	fail := true
	deps := agent.Deps{Instructions: flakyTurn0Assembler{RootAssembler: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, fail: &fail}}
	rec := &prefixRecorder{}
	sess := newSession(t, session.Limits{})
	r1 := runInitialContext(t, rec, sess, env, deps, "failing", mockllm.TextTurn("done"))
	if countRequestText(r1[0], "ROOT-RULES") != 0 {
		t.Fatalf("failed assembly delivered guidance: %v", r1[0].Messages)
	}
	if ic := sess.InitialContext(); ic.Frozen {
		t.Fatalf("failed assembly froze InitialContext: %+v", ic)
	}

	fail = false
	reopen(t, sess)
	r2 := runInitialContext(t, rec, sess, env, deps, "retry", mockllm.TextTurn("done"))
	assertTurn0(t, "retry", r2[0], "ROOT-RULES")
	if ic := sess.InitialContext(); !ic.Frozen || len(ic.Fragments) != 1 {
		t.Fatalf("retried InitialContext = %+v", ic)
	}
}

// TestPersistedNestedBytesDoNotStarveRootReassembly pins that a current-source
// nested delivery filling the content budget cannot truncate the root when the
// invalidated InitialContext is re-assembled.
func TestPersistedNestedBytesDoNotStarveRootReassembly(t *testing.T) {
	const limit = 200
	rootV2 := "ROOT-V2-" + strings.Repeat("r", 100)
	ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-V1", "engine/AGENTS.md": "ENGINE-" + strings.Repeat("e", 400), "engine/x.go": "package x"})
	env := agent.EnvForWS(ws, nil)
	deps := agent.Deps{Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, ProjectInstructionMaxBytes: limit, Compactor: agent.HeuristicCompactor{KeepLastTurns: 3}}
	rec := &prefixRecorder{}
	sess := newSession(t, session.Limits{})
	runInitialContext(t, rec, sess, env, deps, "one", mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/x.go"}`)), mockllm.TextTurn("done"))
	nested := persistedNestedInstructions(sess.Conversation.Messages)
	if len(nested) != 1 || nested[0].Instruction.Bytes != limit-len("ROOT-V1") || !nested[0].Instruction.Partial {
		t.Fatalf("nested delivery did not fill the budget: %+v", nested)
	}
	for i := 0; i < 30; i++ {
		id := session.ToolCallID(fmt.Sprintf("big%d", i))
		sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/x.go"}`))}))
		sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
	}
	sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
	reopen(t, sess)
	if err := ws.Write(t.Context(), "AGENTS.md", []byte(rootV2)); err != nil {
		t.Fatal(err)
	}
	if res, err := newEngine(deps).CompactSession(t.Context(), sess); err != nil || !res.Changed {
		t.Fatalf("CompactSession = %+v, %v", res, err)
	}
	if len(persistedNestedInstructions(sess.Conversation.Messages)) != 1 {
		t.Fatalf("compaction dropped the nested delivery: %v", sess.Conversation.Messages)
	}

	r2 := runInitialContext(t, rec, sess, env, deps, "two", mockllm.TextTurn("done"))
	assertTurn0(t, "two", r2[0], rootV2+"\n</project-instructions>")
	if strings.Contains(r2[0].Messages[0].Text, `truncated="true"`) {
		t.Fatalf("root re-assembly truncated by persisted nested bytes: %q", r2[0].Messages[0].Text)
	}
	ic := sess.InitialContext()
	if !ic.Frozen || len(ic.Fragments) == 0 || ic.Fragments[0].Meta.Partial || ic.Fragments[0].Meta.Bytes != len(rootV2) {
		t.Fatalf("re-assembled InitialContext = %+v", ic)
	}
}
