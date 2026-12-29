package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// assertAppendOnly is the strict prefix-stability contract: the system prompt
// and tool definitions are identical and curr's messages extend prev's
// byte-for-byte.
func assertAppendOnly(t *testing.T, label string, prev, curr port.LLMRequest) {
	t.Helper()
	if curr.System != prev.System {
		t.Fatalf("%s: system prompt changed:\nprev=%+v\ncurr=%+v", label, prev.System, curr.System)
	}
	if !reflect.DeepEqual(curr.Tools, prev.Tools) {
		t.Fatalf("%s: tool definitions changed", label)
	}
	if len(curr.Messages) < len(prev.Messages) {
		t.Fatalf("%s: request shrank from %d to %d messages", label, len(prev.Messages), len(curr.Messages))
	}
	for i := range prev.Messages {
		if !reflect.DeepEqual(curr.Messages[i], prev.Messages[i]) {
			t.Fatalf("%s: message %d rewritten:\nprev=%+v\ncurr=%+v", label, i, prev.Messages[i], curr.Messages[i])
		}
	}
}

func assertAppendOnlySeq(t *testing.T, label string, requests []port.LLMRequest) {
	t.Helper()
	for i := 1; i < len(requests); i++ {
		assertAppendOnly(t, fmt.Sprintf("%s[%d]", label, i), requests[i-1], requests[i])
	}
}

// prefixRecorder captures every request across the engines of one test. The
// observer runs on the run goroutine; drain's channel close orders it before
// reads.
type prefixRecorder struct{ requests []port.LLMRequest }

func (r *prefixRecorder) llm(turns ...mockllm.Turn) *mockllm.Provider {
	return mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { r.requests = append(r.requests, req) })}, turns...)
}

// since returns the requests recorded from index from onward.
func (r *prefixRecorder) since(from int) []port.LLMRequest { return r.requests[from:] }

func instructionOpenTag(file, scope string) string {
	return fmt.Sprintf(`%spath=%q scope=%q`, prompt.ProjectInstructionTagPrefix, file, scope)
}

// messageIndices returns the indices of request messages containing text.
func messageIndices(req port.LLMRequest, text string) []int {
	var out []int
	for i, m := range req.Messages {
		if strings.Contains(m.Text, text) {
			out = append(out, i)
		}
	}
	return out
}

func prefixWorkspace(t *testing.T, files map[string]string) *memfs.Workspace {
	t.Helper()
	ws := memfs.NewWorkspace("/ws")
	for name, body := range files {
		if err := ws.Write(t.Context(), name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

func requireEndTurn(t *testing.T, label string, events []session.Event) {
	t.Helper()
	if res := lastResult(t, events); res.Stop != session.StopEndTurn {
		t.Fatalf("%s: stop=%q events=%v", label, res.Stop, typesOf(events))
	}
	for _, ev := range events {
		if ev.Type == session.EvToolResult && ev.ToolResult != nil && ev.ToolResult.IsError {
			t.Fatalf("%s: tool failed: %+v", label, ev.ToolResult)
		}
	}
}

func coldRestart(t *testing.T, sess *session.Session) *session.Session {
	t.Helper()
	line, err := sessnap.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := sessnap.Unmarshal(line)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := restored.InitialContext(), sess.InitialContext(); !reflect.DeepEqual(got, want) {
		t.Fatalf("InitialContext not preserved by sessnap:\n got %+v\nwant %+v", got, want)
	}
	if got, want := restored.InstructionSnapshot(), sess.InstructionSnapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("discovery snapshot not preserved by sessnap:\n got %+v\nwant %+v", got, want)
	}
	return restored
}

// mutableRules is a prompt.RulesSource whose single rule body a test edits
// between runs.
type mutableRules struct{ body string }

func (r *mutableRules) ListRules(context.Context) ([]prompt.Rule, error) {
	return []prompt.Rule{{Name: "style", Body: r.body, Origin: prompt.RuleOriginProject}}, nil
}

func reopen(t *testing.T, sess *session.Session) {
	t.Helper()
	if err := sess.Reopen(); err != nil {
		t.Fatal(err)
	}
}

const (
	prefixEngineRules = "ENGINE-RULES"
	prefixSubRules    = "SUB-RULES"
	prefixDeepRules   = "DEEP-RULES-0123456789"
)

var prefixRootRules = "ROOT-RULES " + strings.Repeat("r", 300)

func prefixStabilityFiles() map[string]string {
	return map[string]string{
		"AGENTS.md":             prefixRootRules,
		"engine/AGENTS.md":      prefixEngineRules,
		"engine/sub/AGENTS.md":  prefixSubRules,
		"engine/deep/AGENTS.md": prefixDeepRules,
		"engine/foo.go":         "package foo",
		"engine/bar.go":         "package bar",
		"engine/qux.go":         "package qux",
		"engine/sub/baz.go":     "package baz",
		"engine/deep/x.go":      "package deep",
	}
}

// TestRequestPrefixIsAppendOnly drives real RootAssembler discovery, real Read
// and Edit tools on memfs, and sessnap round-trips, asserting every request
// extends the previous one byte-for-byte across turns, Reopen, on-disk edits,
// cold restarts, and post-compaction turns.
func TestRequestPrefixIsAppendOnly(t *testing.T) {
	instructions := func(ws *memfs.Workspace) prompt.RootAssembler {
		return prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	}
	rootTag := instructionOpenTag("AGENTS.md", ".")
	engineTag := instructionOpenTag("engine/AGENTS.md", "engine")
	subTag := instructionOpenTag("engine/sub/AGENTS.md", "engine/sub")
	deepTag := instructionOpenTag("engine/deep/AGENTS.md", "engine/deep")

	assertRootOnlyAtTurn0 := func(t *testing.T, label string, req port.LLMRequest) {
		t.Helper()
		if got := messageIndices(req, "ROOT-RULES"); !reflect.DeepEqual(got, []int{0}) || !strings.HasPrefix(req.Messages[0].Text, rootTag+">") {
			t.Fatalf("%s: root AGENTS.md must be only the turn-0 fragment, at %v: %q", label, got, req.Messages[0].Text)
		}
	}
	assertOnce := func(t *testing.T, label string, req port.LLMRequest, text string) int {
		t.Helper()
		got := messageIndices(req, text)
		if len(got) != 1 {
			t.Fatalf("%s: %q delivered at %v, want exactly once", label, text, got)
		}
		return got[0]
	}

	t.Run("turns, reopen, disk edit, and cold reload", func(t *testing.T) {
		ws := prefixWorkspace(t, prefixStabilityFiles())
		// Root, engine, and sub fit; only 5 bytes remain for any further scope.
		limit := len(prefixRootRules) + len(prefixEngineRules) + len(prefixSubRules) + 5
		rec := &prefixRecorder{}
		newRun := func(turns ...mockllm.Turn) *agent.Engine {
			return newEngine(agent.Deps{
				LLM: rec.llm(turns...), Catalog: catalogWith(t, fstools.ReadTool{}, fstools.EditTool{}),
				Instructions: instructions(ws), ProjectInstructionMaxBytes: limit,
			})
		}

		// Run 1: Read discovers engine/, then an Edit in the same scope.
		sess := newSession(t, session.Limits{})
		run1 := newRun(
			mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/foo.go"}`)),
			mockllm.ToolCallTurn(toolCall("e1", "Edit", `{"path":"engine/foo.go","old_string":"package foo","new_string":"package foo2"}`)),
			mockllm.TextTurn("done1"))
		requireEndTurn(t, "run 1", drain(run1.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "one"})))
		r1 := rec.since(0)
		if len(r1) != 3 {
			t.Fatalf("run 1 requests = %d, want 3", len(r1))
		}
		assertAppendOnlySeq(t, "run 1", r1)
		for i, req := range r1 {
			assertRootOnlyAtTurn0(t, fmt.Sprintf("run 1 req %d", i), req)
		}
		if n := countRequestText(r1[0], prefixEngineRules); n != 0 {
			t.Fatalf("nested guidance in the turn-0 request: %d", n)
		}
		at := assertOnce(t, "run 1 req 1", r1[1], prefixEngineRules)
		if at != len(r1[1].Messages)-1 || r1[1].Messages[at-1].Role != session.RoleTool || !strings.HasPrefix(r1[1].Messages[at].Text, engineTag+">") {
			t.Fatalf("engine/AGENTS.md not appended after the tool result: %+v", r1[1].Messages)
		}
		assertOnce(t, "run 1 req 2", r1[2], prefixEngineRules)
		if len(r1[2].Messages) != len(r1[1].Messages)+2 {
			t.Fatalf("Edit in a loaded scope appended more than its call and result: %+v", r1[2].Messages[len(r1[1].Messages):])
		}

		// Mutate the already-delivered nested file on disk; delivered bytes
		// must not change.
		if err := ws.Write(t.Context(), "engine/AGENTS.md", []byte("MUTATED ON DISK")); err != nil {
			t.Fatal(err)
		}

		// Run 2 (Reopen, live snapshot): engine/ is already loaded;
		// engine/sub/ is new.
		reopen(t, sess)
		from := len(rec.requests)
		run2 := newRun(
			mockllm.ToolCallTurn(toolCall("r2", "Read", `{"path":"engine/bar.go"}`), toolCall("r3", "Read", `{"path":"engine/sub/baz.go"}`)),
			mockllm.TextTurn("done2"))
		requireEndTurn(t, "run 2", drain(run2.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "two"})))
		r2 := rec.since(from)
		if len(r2) != 2 {
			t.Fatalf("run 2 requests = %d, want 2", len(r2))
		}
		assertAppendOnly(t, "run 1 -> run 2", r1[len(r1)-1], r2[0])
		assertAppendOnlySeq(t, "run 2", r2)
		for i, req := range r2 {
			assertRootOnlyAtTurn0(t, fmt.Sprintf("run 2 req %d", i), req)
			assertOnce(t, fmt.Sprintf("run 2 req %d", i), req, prefixEngineRules)
			if countRequestText(req, "MUTATED ON DISK") != 0 {
				t.Fatalf("run 2 req %d: on-disk edit replaced delivered guidance", i)
			}
		}
		at = assertOnce(t, "run 2 req 1", r2[1], prefixSubRules)
		if at != len(r2[1].Messages)-1 || !strings.HasPrefix(r2[1].Messages[at].Text, subTag+">") {
			t.Fatalf("engine/sub/AGENTS.md not appended at the turn boundary: %+v", r2[1].Messages)
		}

		// Run 3: cold restart with an empty in-memory InstructionSnapshot.
		cold := coldRestart(t, sess)
		reopen(t, cold)
		from = len(rec.requests)
		run3 := newRun(
			mockllm.ToolCallTurn(toolCall("r4", "Read", `{"path":"engine/qux.go"}`)),
			mockllm.ToolCallTurn(toolCall("r5", "Read", `{"path":"engine/deep/x.go"}`)),
			mockllm.TextTurn("done3"))
		requireEndTurn(t, "run 3", drain(run3.Run(t.Context(), cold, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "three"})))
		r3 := rec.since(from)
		if len(r3) != 3 {
			t.Fatalf("run 3 requests = %d, want 3", len(r3))
		}
		assertAppendOnly(t, "run 2 -> cold run 3", r2[len(r2)-1], r3[0])
		assertAppendOnlySeq(t, "run 3", r3)
		for i, req := range r3 {
			label := fmt.Sprintf("run 3 req %d", i)
			assertRootOnlyAtTurn0(t, label, req)
			assertOnce(t, label, req, prefixEngineRules)
			assertOnce(t, label, req, prefixSubRules)
			if countRequestText(req, "MUTATED ON DISK") != 0 {
				t.Fatalf("%s: cold restart re-read the edited engine/AGENTS.md", label)
			}
		}
		if len(r3[1].Messages) != len(r3[0].Messages)+2 {
			t.Fatalf("Read in a persisted scope re-delivered guidance after cold restart: %+v", r3[1].Messages[len(r3[0].Messages):])
		}
		// Persisted nested bytes still count: only 5 bytes of budget remain.
		last := r3[2].Messages[len(r3[2].Messages)-1]
		wantDeep := deepTag + ` truncated="true">` + "\n" + prefixDeepRules[:5] + "\n</project-instructions>"
		if last.Text != wantDeep {
			t.Fatalf("deep scope not bounded by the remaining budget:\n got %q\nwant %q", last.Text, wantDeep)
		}
		var files []session.ExecPath
		for _, m := range persistedNestedInstructions(cold.Conversation.Messages) {
			files = append(files, m.Instruction.File)
			if m.Instruction.File == "engine/deep/AGENTS.md" && (m.Instruction.Bytes != 5 || !m.Instruction.Partial) {
				t.Fatalf("deep scope meta = %+v", *m.Instruction)
			}
		}
		if want := []session.ExecPath{"engine/AGENTS.md", "engine/sub/AGENTS.md", "engine/deep/AGENTS.md"}; !reflect.DeepEqual(files, want) {
			t.Fatalf("persisted nested instructions = %v, want %v", files, want)
		}
		assertNoOrphanedToolCalls(t, cold.Conversation.Messages)
	})

	t.Run("turn-0 frozen across root, rules, soul, memory, and operator profile edits", func(t *testing.T) {
		ws := prefixWorkspace(t, map[string]string{"AGENTS.md": "ROOT-V1"})
		rules := &mutableRules{body: "RULE-V1"}
		soul := &fakeSoulSrc{body: "SOUL-V1"}
		memory := &fakeIndexSrc{entries: []tool.MemoryEntry{{Key: "pref/v1", Description: "MEMORY-V1"}}}
		profile := &scriptedProfileSource{results: []profileSourceResult{
			{entries: []tool.MemoryEntry{{Key: "user/editor", Value: "PROFILE-V1"}}},
			{entries: []tool.MemoryEntry{{Key: "user/editor", Value: "PROFILE-V2"}}},
		}}
		asm := prompt.NewMultiAssembler(
			instructions(ws),
			prompt.RulesAssembler{Src: rules, TrustTier: session.InstructionTrustTierProject},
			prompt.SoulAssembler{Src: soul, TrustTier: session.InstructionTrustTierUser},
			prompt.MemoryIndexAssembler{Src: memory},
			prompt.OperatorProfileAssembler{Src: profile, HasRetrievalTools: true},
		)
		rec := &prefixRecorder{}
		run := func(sess *session.Session, label string) []port.LLMRequest {
			t.Helper()
			from := len(rec.requests)
			eng := newEngine(agent.Deps{LLM: rec.llm(mockllm.TextTurn("done")), Catalog: catalogWith(t, fstools.ReadTool{}), Instructions: asm})
			requireEndTurn(t, label, drain(eng.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: label})))
			return rec.since(from)
		}
		sess := newSession(t, session.Limits{})
		r1 := run(sess, "one")
		turn0 := r1[0].Messages[:5]
		for i, want := range []string{"ROOT-V1", "RULE-V1", "SOUL-V1", "MEMORY-V1", "PROFILE-V1"} {
			if !strings.Contains(turn0[i].Text, want) {
				t.Fatalf("run 1 turn-0 fragment %d = %q, want %q", i, turn0[i].Text, want)
			}
		}

		if err := ws.Write(t.Context(), "AGENTS.md", []byte("ROOT-V2")); err != nil {
			t.Fatal(err)
		}
		rules.body, soul.body = "RULE-V2", "SOUL-V2"
		memory.entries = []tool.MemoryEntry{{Key: "pref/v2", Description: "MEMORY-V2"}}

		reopen(t, sess)
		r2 := run(sess, "two")
		assertAppendOnly(t, "run 1 -> reopened run 2", r1[len(r1)-1], r2[0])
		cold := coldRestart(t, sess)
		reopen(t, cold)
		r3 := run(cold, "three")
		assertAppendOnly(t, "run 2 -> cold run 3", r2[len(r2)-1], r3[0])
		for label, req := range map[string]port.LLMRequest{"reopen": r2[0], "cold": r3[0]} {
			if !reflect.DeepEqual(req.Messages[:5], turn0) || countRequestText(req, "-V2") != 0 {
				t.Fatalf("%s: turn-0 fragments changed after on-disk/source edits:\n got %+v\nwant %+v", label, req.Messages[:5], turn0)
			}
		}
	})

	t.Run("large persisted nested scope cannot starve root on cold restart", func(t *testing.T) {
		ws := prefixWorkspace(t, prefixStabilityFiles())
		limit := len(prefixRootRules) + len(prefixEngineRules)
		rec := &prefixRecorder{}
		newRun := func(turns ...mockllm.Turn) *agent.Engine {
			return newEngine(agent.Deps{LLM: rec.llm(turns...), Catalog: catalogWith(t, fstools.ReadTool{}), Instructions: instructions(ws), ProjectInstructionMaxBytes: limit})
		}
		sess := newSession(t, session.Limits{})
		run1 := newRun(mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/foo.go"}`)), mockllm.TextTurn("done1"))
		requireEndTurn(t, "run 1", drain(run1.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "one"})))
		r1 := rec.since(0)
		rootFragment := r1[0].Messages[0]
		if !strings.HasPrefix(rootFragment.Text, rootTag+">") || !strings.Contains(rootFragment.Text, prefixRootRules) {
			t.Fatalf("run 1 root fragment truncated: %q", rootFragment.Text)
		}
		assertOnce(t, "run 1 req 1", r1[1], prefixEngineRules)

		// A synthetic persisted scope alone claims the whole budget.
		reopen(t, sess)
		big := instructionOpenTag("engine/big/AGENTS.md", "engine/big") + ">\nBIG-RULES\n</project-instructions>"
		if err := sess.RecordHarnessInstruction(big, session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine/big", Scope: "engine/big"},
			File:           "engine/big/AGENTS.md",
			Bytes:          limit,
		}); err != nil {
			t.Fatal(err)
		}
		cold := coldRestart(t, sess)
		from := len(rec.requests)
		run2 := newRun(mockllm.ToolCallTurn(toolCall("r2", "Read", `{"path":"engine/sub/baz.go"}`)), mockllm.TextTurn("done2"))
		requireEndTurn(t, "cold run", drain(run2.Run(t.Context(), cold, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "two"})))
		r2 := rec.since(from)
		if len(r2) != 2 {
			t.Fatalf("cold run requests = %d, want 2", len(r2))
		}
		if !reflect.DeepEqual(r2[0].Messages[0], rootFragment) || strings.Contains(r2[0].Messages[0].Text, `truncated="true"`) || strings.Contains(r2[0].Messages[0].Text, `omitted="true"`) {
			t.Fatalf("persisted nested bytes altered root AGENTS.md on turn 0:\n got %q\nwant %q", r2[0].Messages[0].Text, rootFragment.Text)
		}
		assertAppendOnlySeq(t, "cold run", r2)
		for i, req := range r2 {
			assertOnce(t, fmt.Sprintf("cold run req %d", i), req, prefixEngineRules)
			assertOnce(t, fmt.Sprintf("cold run req %d", i), req, "BIG-RULES")
			if countRequestText(req, prefixSubRules) != 0 {
				t.Fatalf("cold run req %d: exhausted budget still delivered engine/sub guidance", i)
			}
		}
	})

	for _, tc := range []struct {
		name      string
		compactor func() agent.Compactor
		manual    bool
	}{
		{"heuristic manual compaction", func() agent.Compactor { return agent.HeuristicCompactor{KeepLastTurns: 3} }, true},
		{"heuristic auto compaction", func() agent.Compactor { return agent.HeuristicCompactor{KeepLastTurns: 3} }, false},
		{"cascade manual compaction", func() agent.Compactor { return agent.CascadeCompactor{KeepLastTurns: 3} }, true},
		{"cascade auto compaction", func() agent.Compactor {
			return agent.CascadeCompactor{KeepLastTurns: 3, LLM: mockllm.New(mockllm.TextTurn("CASCADE-SUMMARY")), Model: "m"}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := prefixWorkspace(t, prefixStabilityFiles())
			rec := &prefixRecorder{}
			sess := newSession(t, session.Limits{})
			run1 := newEngine(agent.Deps{LLM: rec.llm(mockllm.ToolCallTurn(toolCall("r1", "Read", `{"path":"engine/foo.go"}`)), mockllm.TextTurn("done1")), Catalog: catalogWith(t, fstools.ReadTool{}), Instructions: instructions(ws)})
			requireEndTurn(t, "run 1", drain(run1.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "one"})))
			reopen(t, sess)
			// Bulk after the delivery so compaction drops nested guidance.
			for i := 0; i < 30; i++ {
				id := session.ToolCallID(fmt.Sprintf("big%d", i))
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/foo.go"}`))}))
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
			}
			sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))

			deps := agent.Deps{
				LLM: rec.llm(
					mockllm.ToolCallTurn(toolCall("r2", "Read", `{"path":"engine/bar.go"}`)),
					mockllm.ToolCallTurn(toolCall("r3", "Read", `{"path":"engine/sub/baz.go"}`)),
					mockllm.TextTurn("done2")),
				Catalog: catalogWith(t, fstools.ReadTool{}), Instructions: instructions(ws), Compactor: tc.compactor(),
			}
			if !tc.manual {
				// Compact once at the first boundary only, so later turns are
				// comparable.
				windowCalls := 0
				deps.ContextWindow = func() int {
					windowCalls++
					if windowCalls == 1 {
						return 400
					}
					return 0
				}
				deps.CompactionRatio = 0.8
			}
			eng := newEngine(deps)
			if tc.manual {
				res, err := eng.CompactSession(t.Context(), sess)
				if err != nil || !res.Changed {
					t.Fatalf("CompactSession = %+v, %v", res, err)
				}
			}
			from := len(rec.requests)
			events := drain(eng.Run(t.Context(), sess, agent.EnvForWS(ws, nil), agent.RunRequest{Text: "two"}))
			requireEndTurn(t, "run 2", events)
			compactions := 0
			for _, ev := range events {
				if ev.Type == session.EvCompaction {
					compactions++
				}
			}
			if want := map[bool]int{true: 0, false: 1}[tc.manual]; compactions != want {
				t.Fatalf("automatic compactions = %d, want %d", compactions, want)
			}
			r2 := rec.since(from)
			if len(r2) != 3 {
				t.Fatalf("run 2 requests = %d, want 3", len(r2))
			}
			assertAppendOnlySeq(t, "post-compaction", r2)
			for i, req := range r2 {
				label := fmt.Sprintf("post-compaction req %d", i)
				assertRootOnlyAtTurn0(t, label, req)
				assertOnce(t, label, req, prefixEngineRules)
			}
			if len(r2[1].Messages) != len(r2[0].Messages)+2 {
				t.Fatalf("carried-forward engine/ scope was re-injected: %+v", r2[1].Messages[len(r2[0].Messages):])
			}
			at := assertOnce(t, "post-compaction req 2", r2[2], prefixSubRules)
			if at != len(r2[2].Messages)-1 || !strings.HasPrefix(r2[2].Messages[at].Text, subTag+">") {
				t.Fatalf("engine/sub/AGENTS.md not appended after compaction: %+v", r2[2].Messages)
			}

			msgs := sess.Conversation.Messages
			carried := -1
			for i, m := range msgs {
				if strings.Contains(m.Text, "ROOT-RULES") {
					t.Fatalf("root AGENTS.md persisted into the conversation at %d", i)
				}
				if m.Instruction != nil && m.Instruction.File == "engine/AGENTS.md" {
					if carried >= 0 {
						t.Fatal("engine/AGENTS.md duplicated in the compacted conversation")
					}
					carried = i
				}
			}
			if carried < 1 {
				t.Fatalf("engine/AGENTS.md lost by compaction: %+v", msgs)
			}
			m, prev := msgs[carried], msgs[carried-1]
			if m.UserPromptProvenance != session.UserPromptProvenanceHarness || m.Instruction.Scope != "engine" || !strings.HasPrefix(m.Text, engineTag+">") {
				t.Fatalf("carried instruction not verbatim: %+v", m)
			}
			if prev.Instruction != nil || (!strings.HasPrefix(prev.Text, session.CompactionSummaryMarker) && !strings.Contains(prev.Text, "CASCADE-SUMMARY")) {
				t.Fatalf("carried instruction is not right after the compaction summary: prev=%+v", prev)
			}
			if err := session.ValidateToolPairing(msgs); err != nil {
				t.Fatal(err)
			}
		})
	}
}
