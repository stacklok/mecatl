package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type mutableRulesSource struct{ body *string }

func (s mutableRulesSource) ListRules(context.Context) ([]prompt.Rule, error) {
	return []prompt.Rule{{Name: "style", Body: *s.body, Origin: prompt.RuleOriginProject}}, nil
}

type (
	soulSrc            struct{}
	memorySrc          struct{}
	operatorProfileSrc struct{}
)

func (soulSrc) Load(context.Context) (string, error) { return "soul", nil }
func (memorySrc) Index(context.Context) ([]tool.MemoryEntry, error) {
	return []tool.MemoryEntry{{Key: "k/memory", Description: "MEMORY-ENTRY"}}, nil
}
func (operatorProfileSrc) List(context.Context, string) ([]tool.MemoryEntry, error) {
	return []tool.MemoryEntry{{Key: "user/identity", Value: "USER-MODEL-ENTRY"}}, nil
}

func TestKeepInitialFilterFailsClosed(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	project := func(sourceID string) session.InitialContextFragment {
		return session.InitialContextFragment{
			Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: sourceID, Scope: "."}, Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject}}
	}
	userRules := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceRules, TrustTier: session.InstructionTrustTierUser}}
	projectRules := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceRules, TrustTier: session.InstructionTrustTierProject}}
	soul := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceSoul, TrustTier: session.InstructionTrustTierUser}}
	memory := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceMemory, TrustTier: session.InstructionTrustTierUser}}
	userModel := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceUserModel, TrustTier: session.InstructionTrustTierUser}}
	unknownTier := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceCustom}}
	ruleBody := "rule"
	rulesSrc := mutableRulesSource{body: &ruleBody}
	withRules := prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: rulesSrc, TrustTier: session.InstructionTrustTierProject}, prompt.RulesAssembler{Src: rulesSrc, TrustTier: session.InstructionTrustTierUser})
	withUserRulesOnly := prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: rulesSrc, TrustTier: session.InstructionTrustTierUser})
	withProjectRulesOnly := prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: rulesSrc, TrustTier: session.InstructionTrustTierProject})
	nilSrc := prompt.NewMultiAssembler(root, prompt.RulesAssembler{TrustTier: session.InstructionTrustTierProject}, prompt.RulesAssembler{TrustTier: session.InstructionTrustTierUser},
		prompt.SoulAssembler{TrustTier: session.InstructionTrustTierUser}, prompt.MemoryIndexAssembler{}, prompt.OperatorProfileAssembler{})
	withGlobals := prompt.NewMultiAssembler(root, prompt.SoulAssembler{Src: soulSrc{}, TrustTier: session.InstructionTrustTierUser},
		prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}})
	withProjectSoul := prompt.NewMultiAssembler(root, prompt.SoulAssembler{Src: soulSrc{}, TrustTier: session.InstructionTrustTierProject})
	untieredProject := session.InitialContextFragment{
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Scope: "."}, Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierUser}}
	globalNotice := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceProject, NoticeKind: session.InstructionNoticeMetadataBudget}}
	sourcedNotice := session.InitialContextFragment{Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceProject, InstructionKey: session.InstructionKey{SourceID: "ws"}, NoticeKind: session.InstructionNoticeContentBudget}}
	for _, tc := range []struct {
		name     string
		asm      prompt.InstructionAssembler
		admitted bool
		frag     session.InitialContextFragment
		want     bool
	}{
		{"admitted current source", root, true, project("ws"), true},
		{"admitted removed source", root, true, project("gone"), false},
		{"admitted project rules", withRules, true, projectRules, true},
		{"admitted project rules bare root", root, true, projectRules, false},
		{"admitted project rules tier mismatch", withUserRulesOnly, true, projectRules, false},
		{"admitted project rules nil sources", nilSrc, true, projectRules, false},
		{"admitted user rules", withRules, true, userRules, true},
		{"admitted user rules nil sources", nilSrc, true, userRules, false},
		{"admitted soul", withGlobals, true, soul, true},
		{"admitted soul bare root", root, true, soul, false},
		{"admitted soul nil sources", nilSrc, true, soul, false},
		{"admitted soul tier mismatch", withProjectSoul, true, soul, false},
		{"admitted memory", withGlobals, true, memory, true},
		{"admitted memory bare root", root, true, memory, false},
		{"admitted memory nil sources", nilSrc, true, memory, false},
		{"admitted user model", withGlobals, true, userModel, true},
		{"admitted user model bare root", root, true, userModel, false},
		{"admitted user model nil sources", nilSrc, true, userModel, false},
		{"admitted unknown tier", root, true, unknownTier, true},
		{"admitted sourced notice", root, true, sourcedNotice, true},
		{"denied project", root, false, project("ws"), false},
		{"denied project provenance with user tier", root, false, untieredProject, false},
		{"denied project rules", withProjectRulesOnly, false, projectRules, false},
		{"denied unknown tier", root, false, unknownTier, false},
		{"denied user rules", withRules, false, userRules, true},
		{"denied user rules bare root", root, false, userRules, false},
		{"denied user rules nil sources", nilSrc, false, userRules, false},
		{"denied soul", withGlobals, false, soul, true},
		{"denied soul bare root", root, false, soul, false},
		{"denied memory", withGlobals, false, memory, true},
		{"denied user model", withGlobals, false, userModel, true},
		{"denied global notice", root, false, globalNotice, true},
		{"denied sourced notice", root, false, sourcedNotice, false},
		{"no assembler", nil, true, userRules, false},
		{"non-admitter keeps source-less", fixedInstructions{}, false, userRules, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keep := keepInitialFilter(tc.asm, tc.admitted)
			if got := keep != nil && keep(tc.frag.Meta); got != tc.want {
				t.Fatalf("keepInitial = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAutoCompactionDefersInitialContextReload drives maybeCompact during an
// open tool loop after an in-run edit of root AGENTS.md or a project rule. The
// active run keeps its turn-0 prefix, review facts, root budget snapshot, and
// the open turn's reasoning, while the session's InitialContext is marked
// ReloadPending (staying Assembled with root discovery entries intact) and
// persisted so fork:true children still inherit the live prefix verbatim. The
// next fresh run reloads the edited guidance, keeps carried-forward nested
// guidance verbatim, clears reasoning only when the prefix content changed, and
// admits the reloaded guidance.
func TestAutoCompactionDefersInitialContextReload(t *testing.T) {
	for _, edit := range []string{"none", "root", "rules"} {
		t.Run("edit="+edit, func(t *testing.T) {
			ctx := t.Context()
			ws := memfs.NewWorkspace("/ws")
			for name, body := range map[string]string{"AGENTS.md": "ROOT-V1", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.txt": "x"} {
				if err := ws.Write(ctx, name, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			ruleBody := "RULE-V1"
			instructions := prompt.NewMultiAssembler(
				prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
				prompt.RulesAssembler{Src: mutableRulesSource{body: &ruleBody}, TrustTier: session.InstructionTrustTierProject},
			)
			store := memstore.New()
			e := NewEngine(Deps{
				Catalog: tool.NewCatalog(), Instructions: instructions, Store: store,
				Compactor: HeuristicCompactor{KeepLastTurns: 3}, ContextWindow: func() int { return 400 }, CompactionRatio: 0.8,
			})
			sess := session.New("reload", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
			sess.BeginRunFor("run-1", nil)
			if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
				t.Fatal(err)
			}
			nestedKey := session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}
			if err := sess.RecordHarnessInstruction("ENGINE-RULES", session.InstructionMeta{
				InstructionKey: nestedKey,
				File:           "engine/AGENTS.md", Bytes: len("ENGINE-RULES"), Provenance: session.InstructionProvenanceProject,
			}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 30; i++ {
				id := session.ToolCallID(fmt.Sprintf("big%d", i))
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/x.txt"}`))}))
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
			}
			sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
			sess.Conversation.Append(session.NewUserMessage("continue"))

			newRun := func() *Run {
				return &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 64), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
			}
			verdicts := func(r *Run) map[string]bool {
				facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
				out := make(map[string]bool, len(facts))
				for _, fact := range facts {
					for _, marker := range []string{"ROOT-V1", "ROOT-V2", "RULE-V1", "RULE-V2", "ENGINE-RULES"} {
						if strings.Contains(fact.Statement, marker) {
							out[marker] = fact.PositiveVerdict
						}
					}
				}
				return out
			}
			r := newRun()
			env := testEnvironment(ws, nil)
			e.initRunInstructions(ctx, r, sess, env)
			before, beforeFrags := sess.InitialContext(), slices.Clone(r.initialFragments)
			if !before.Assembled || len(before.Fragments) != 2 {
				t.Fatalf("run-start InitialContext = %+v", before)
			}
			rootKey := session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}
			if _, ok := sess.InstructionSnapshot().Entries[rootKey]; !ok {
				t.Fatalf("run-start snapshot lacks the root entry: %+v", sess.InstructionSnapshot())
			}
			// An open tool loop whose reasoning was produced under the frozen
			// prefix (the first assembly itself invalidates any older reasoning).
			open := session.NewAssistantMessage("", "OPEN-REASONING", []session.ToolCall{session.NewToolCall("open", "Read", json.RawMessage(`{"path":"engine/x.txt"}`))})
			open.ReasoningItemID = "rs_open"
			sess.Conversation.Append(open)
			sess.Conversation.Append(session.NewToolMessage(session.NewToolResult("open", "x")))
			switch edit {
			case "root":
				if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-V2")); err != nil {
					t.Fatal(err)
				}
			case "rules":
				ruleBody = "RULE-V2"
			}
			if err := sess.BeginTurn(); err != nil {
				t.Fatal(err)
			}
			req := e.buildRequest(ctx, r, sess, env)
			if !e.maybeCompact(ctx, r, sess, 0, &req) {
				t.Fatal("compaction did not run")
			}

			// The active run keeps its prefix and review facts.
			if !reflect.DeepEqual(r.initialFragments, beforeFrags) || !reflect.DeepEqual(req.Messages[:2], before.Messages()) {
				t.Fatalf("run fragments/request changed mid-run: run=%+v req=%+v", r.initialFragments, req.Messages[:2])
			}
			if got, want := verdicts(r), map[string]bool{"ROOT-V1": true, "RULE-V1": true, "ENGINE-RULES": true}; !maps.Equal(got, want) {
				t.Fatalf("mid-run verdicts = %v, want %v", got, want)
			}
			after := sess.InitialContext()
			if !after.Assembled || !after.ReloadPending || !reflect.DeepEqual(after.Fragments, before.Fragments) {
				t.Fatalf("compacted InitialContext = %+v, want assembled+ReloadPending with fragments retained", after)
			}
			r.instructionScopes.mu.Lock()
			live := r.instructionScopes.snapshot.Clone()
			r.instructionScopes.mu.Unlock()
			if !reflect.DeepEqual(live, sess.InstructionSnapshot()) {
				t.Fatalf("live scopes snapshot %+v diverged from session %+v", live, sess.InstructionSnapshot())
			}
			if _, ok := live.Entries[rootKey]; !ok {
				t.Fatalf("root entry dropped mid-run: %+v", live.Entries)
			}
			if _, ok := live.Entries[nestedKey]; !ok {
				t.Fatalf("nested entry lost: %+v", live.Entries)
			}
			// A fork:true subagent started later in the same run inherits the
			// parent's live prefix verbatim (never re-reading edited disk guidance)
			// with ReloadPending cleared and the root snapshot entry preserved.
			forkChild := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}})
			_, forkState := forkChildInstructions(ctx, forkChild, env, parentCaps{forkSession: sess}, nil)
			if !forkState.initial.Assembled || forkState.initial.ReloadPending || len(forkState.initial.Fragments) != 1 || !strings.Contains(forkState.initial.Fragments[0].Text, "ROOT-V1") {
				t.Fatalf("fork child InitialContext = %+v, want frozen ROOT-V1 without ReloadPending", forkState.initial)
			}
			if _, ok := forkState.snapshot.Entries[rootKey]; !ok {
				t.Fatalf("fork child snapshot lost root entry: %+v", forkState.snapshot.Entries)
			}
			foundOpen := false
			for _, m := range sess.Conversation.Messages {
				if len(m.ToolCalls) == 1 && m.ToolCalls[0].ID == "open" {
					foundOpen = true
					if m.Reasoning != "OPEN-REASONING" || m.ReasoningItemID != "rs_open" {
						t.Fatalf("open tool-use turn lost reasoning mid-run: %+v", m)
					}
				}
			}
			if !foundOpen {
				t.Fatalf("open tool-use turn missing after compaction: %+v", sess.Conversation.Messages)
			}
			stored, err := store.Load(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			if storedIC := stored.InitialContext(); !storedIC.Assembled || !storedIC.ReloadPending || len(stored.Conversation.Messages) != len(sess.Conversation.Messages) {
				t.Fatalf("compaction not persisted: ic=%+v messages=%d", storedIC, len(stored.Conversation.Messages))
			}
			storedEntries := stored.InstructionSnapshot().Entries
			if _, ok := storedEntries[rootKey]; !ok {
				t.Fatalf("persisted snapshot lost root entry: %+v", storedEntries)
			}
			if _, ok := storedEntries[nestedKey]; !ok {
				t.Fatalf("persisted snapshot lost nested entry: %+v", storedEntries)
			}

			// Finish the loop; the next run reloads the edited guidance.
			sess.Conversation.Append(session.NewAssistantMessage("done", "DONE-REASONING", nil))
			if err := sess.Complete(); err != nil {
				t.Fatal(err)
			}
			if err := sess.Reopen(); err != nil {
				t.Fatal(err)
			}
			sess.BeginRunFor("run-2", nil)
			r2 := newRun()
			e.initRunInstructions(ctx, r2, sess, env)
			changed := edit != "none"
			next := sess.InitialContext()
			if !next.Assembled || next.ReloadPending || next.EqualContent(before) == changed || !reflect.DeepEqual(r2.initialFragments, next.Fragments) {
				t.Fatalf("next-run InitialContext = %+v (changed=%v)", next, changed)
			}
			nested := 0
			reasoning := false
			for _, m := range sess.Conversation.Messages {
				if isPersistedNestedInstruction(m) && m.Text == "ENGINE-RULES" {
					nested++
				}
				reasoning = reasoning || m.Reasoning != ""
			}
			if nested != 1 {
				t.Fatalf("nested guidance not carried forward verbatim: %+v", sess.Conversation.Messages)
			}
			if reasoning == changed {
				t.Fatalf("reasoning retained=%v, want %v", reasoning, !changed)
			}
			want := map[string]bool{"ROOT-V1": true, "RULE-V1": true, "ENGINE-RULES": true}
			switch edit {
			case "root":
				want = map[string]bool{"ROOT-V2": true, "RULE-V1": true, "ENGINE-RULES": true}
			case "rules":
				want = map[string]bool{"ROOT-V1": true, "RULE-V2": true, "ENGINE-RULES": true}
			}
			if got := verdicts(r2); !maps.Equal(got, want) {
				t.Fatalf("next-run verdicts = %v, want %v", got, want)
			}
		})
	}
}

// TestResumedRunKeepsMidRunInstructionsAdvisory pins that when a run that
// auto-compacted mid-run (setting ReloadPending) parks on an approval and
// resumes under the same RunID, continuously or after a cold restart, it keeps
// its pre-park turn-0 prefix and reasoning byte-identical (deferring reload of
// edited AGENTS.md and rules until a fresh run) while a mid-run nested delivery
// stays advisory until the next fresh run admits all guidance at run start.
func TestResumedRunKeepsMidRunInstructionsAdvisory(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%v", cold), func(t *testing.T) {
			ctx := t.Context()
			ws := memfs.NewWorkspace("/ws")
			for name, body := range map[string]string{"AGENTS.md": "ROOT-V1", "engine/AGENTS.md": "ENGINE-RULES", "engine/x.txt": "x", "web/AGENTS.md": "WEB-RULES", "web/y.txt": "y"} {
				if err := ws.Write(ctx, name, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			ruleBody := "RULE-V1"
			instructions := prompt.NewMultiAssembler(
				prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
				prompt.RulesAssembler{Src: mutableRulesSource{body: &ruleBody}, TrustTier: session.InstructionTrustTierProject},
			)
			e := NewEngine(Deps{
				Catalog: tool.NewCatalog(), Instructions: instructions,
				Compactor: HeuristicCompactor{KeepLastTurns: 3}, ContextWindow: func() int { return 400 }, CompactionRatio: 0.8,
			})
			sess := session.New("resume", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
			sess.BeginRunFor("run-1", nil)
			if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := sess.RecordHarnessInstruction("ENGINE-RULES", session.InstructionMeta{
				InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
				File:           "engine/AGENTS.md", Bytes: len("ENGINE-RULES"), Provenance: session.InstructionProvenanceProject,
			}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 30; i++ {
				id := session.ToolCallID(fmt.Sprintf("big%d", i))
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/x.txt"}`))}))
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
			}
			sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
			sess.Conversation.Append(session.NewUserMessage("continue"))

			env := testEnvironment(ws, nil)
			newRun := func() *Run {
				return &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 64), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
			}
			verdicts := func(r *Run) map[string]bool {
				facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
				out := make(map[string]bool, len(facts))
				for _, fact := range facts {
					for _, marker := range []string{"ROOT-V1", "ROOT-V2", "RULE-V1", "RULE-V2", "ENGINE-RULES", "WEB-RULES"} {
						if strings.Contains(fact.Statement, marker) {
							out[marker] = fact.PositiveVerdict
						}
					}
				}
				return out
			}

			r1 := newRun()
			e.initRunInstructions(ctx, r1, sess, env)
			if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-V2")); err != nil {
				t.Fatal(err)
			}
			ruleBody = "RULE-V2"
			if err := sess.BeginTurn(); err != nil {
				t.Fatal(err)
			}
			req := e.buildRequest(ctx, r1, sess, env)
			if !e.maybeCompact(ctx, r1, sess, 0, &req) {
				t.Fatal("compaction did not run")
			}
			if ic := sess.InitialContext(); !ic.Assembled || !ic.ReloadPending {
				t.Fatalf("auto-compaction InitialContext = %+v, want Assembled && ReloadPending", ic)
			}
			r1.noteInstructionTargets(ws.Root(), session.NewToolCall("read", "Read", json.RawMessage(`{"path":"web/y.txt"}`)))
			e.flushPendingInstructions(ctx, r1, sess)
			if got, want := verdicts(r1), map[string]bool{"ROOT-V1": true, "RULE-V1": true, "ENGINE-RULES": true, "WEB-RULES": false}; !maps.Equal(got, want) {
				t.Fatalf("run-1 verdicts = %v, want %v", got, want)
			}

			// A completed turn, then park the same run on an Ask in an open
			// tool-use turn.
			sess.Conversation.Append(session.NewAssistantMessage("interim", "OLD-REASONING", nil))
			sess.Conversation.Append(session.NewUserMessage("go on"))
			open := session.NewAssistantMessage("", "OPEN-REASONING", []session.ToolCall{session.NewToolCall("w1", "Write", json.RawMessage(`{"path":"out.txt","content":"x"}`))})
			open.ReasoningItemID = "rs_open"
			sess.Conversation.Append(open)
			if err := sess.PauseForApproval(session.PendingAsk{AskID: "ask-1", Tool: "Write", Call: "w1"}); err != nil {
				t.Fatal(err)
			}
			if cold {
				line, err := sessnap.Marshal(sess)
				if err != nil {
					t.Fatal(err)
				}
				if sess, err = sessnap.Unmarshal(line); err != nil {
					t.Fatal(err)
				}
			}
			if sess.RunID() != "run-1" || sess.State != session.StateAwaiting {
				t.Fatalf("parked session RunID=%q state=%q", sess.RunID(), sess.State)
			}

			// Resuming run-1 keeps the pre-park prefix and reasoning byte-identical
			// (ReloadPending stays set for the next fresh run) and keeps mid-run
			// nested guidance advisory.
			beforeResume := sess.InitialContext()
			r2 := newRun()
			r2.resumedRun = true
			e.initRunInstructions(ctx, r2, sess, env)
			resumed := sess.InitialContext()
			if !resumed.Assembled || !resumed.ReloadPending || !reflect.DeepEqual(resumed, beforeResume) {
				t.Fatalf("resumed run changed InitialContext = %+v, want %+v", resumed, beforeResume)
			}
			want := map[string]bool{"ROOT-V1": true, "RULE-V1": true, "ENGINE-RULES": true, "WEB-RULES": false}
			if got := verdicts(r2); !maps.Equal(got, want) {
				t.Fatalf("resumed run-1 verdicts = %v, want %v", got, want)
			}
			msgs := sess.Conversation.Messages
			if m := msgs[len(msgs)-3]; m.Text != "interim" || m.Reasoning != "OLD-REASONING" {
				t.Fatalf("completed turn lost reasoning on byte-identical resume: %+v", m)
			}
			if m := msgs[len(msgs)-1]; m.Reasoning != "OPEN-REASONING" || m.ReasoningItemID != "rs_open" {
				t.Fatalf("open tool-use turn lost reasoning: %+v", m)
			}

			// A fresh run reloads the edited guidance, clears ReloadPending and
			// stale reasoning, and admits everything at run start.
			if _, err := sess.ResumeWith(); err != nil {
				t.Fatal(err)
			}
			sess.Conversation.Append(session.NewToolMessage(session.NewToolResult("w1", "ok")))
			sess.Conversation.Append(session.NewAssistantMessage("done", "", nil))
			if err := sess.Complete(); err != nil {
				t.Fatal(err)
			}
			if err := sess.Reopen(); err != nil {
				t.Fatal(err)
			}
			sess.BeginRunFor("run-2", nil)
			r3 := newRun()
			e.initRunInstructions(ctx, r3, sess, env)
			if next := sess.InitialContext(); !next.Assembled || next.ReloadPending {
				t.Fatalf("fresh run InitialContext = %+v, want Assembled && !ReloadPending", next)
			}
			if m := sess.Conversation.Messages[len(sess.Conversation.Messages)-5]; m.Text != "interim" || m.Reasoning != "" {
				t.Fatalf("fresh run did not clear reasoning after prefix reload: %+v", m)
			}
			want = map[string]bool{"ROOT-V2": true, "RULE-V2": true, "ENGINE-RULES": true, "WEB-RULES": true}
			if got := verdicts(r3); !maps.Equal(got, want) {
				t.Fatalf("run-2 verdicts = %v, want %v", got, want)
			}
		})
	}
}

func TestForkChildInheritsFrozenInitialContext(t *testing.T) {
	ctx := t.Context()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-EDITED-ON-DISK")); err != nil {
		t.Fatal(err)
	}
	parent := session.New("parent", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	rootFrag := session.InitialContextFragment{
		Text: "ROOT-FROZEN",
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}, File: "AGENTS.md", Bytes: 11, Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject},
	}
	parent.RestoreInitialContext(session.InitialContext{Fragments: []session.InitialContextFragment{
		rootFrag,
		{Text: "PARENT-SOUL", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceSoul, TrustTier: session.InstructionTrustTierUser}},
		{Text: "PARENT-MEMORY", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceMemory, TrustTier: session.InstructionTrustTierUser}},
	}, ProjectAdmitted: true, Assembled: true})
	parent.ReplaceInstructionSnapshot(session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{".": {}},
		Entries:       map[session.InstructionKey]session.InstructionEntry{{SourceID: "ws", Directory: ".", Scope: "."}: {File: "AGENTS.md", Bytes: 11, Examined: true}},
		ReplaceWinner: "ws",
	})
	local := testEnvironment(ws, nil)
	noFS := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "/ws", Revision: "in-tree-v1"}, ws, memledger.New(), nil)
	childRule := "CHILD-RULE"
	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	for _, tc := range []struct {
		name         string
		instructions prompt.InstructionAssembler
		denied       bool
		env          tool.Environment
		frozen       bool
		texts        []string
		winner       string
	}{
		{"scoped", root, false, local, true, []string{"ROOT-FROZEN"}, "ws"},
		{"scoped with own rules", prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: mutableRulesSource{body: &childRule}, TrustTier: session.InstructionTrustTierUser}), false, local, true, []string{"ROOT-FROZEN", "CHILD-RULE"}, "ws"},
		{"nofs", root, false, noFS, true, []string{"ROOT-FROZEN"}, ""},
		{"different source", prompt.RootAssembler{Source: ws, SourceID: "child-only", ExecPrefix: "."}, false, local, false, nil, ""},
		{"ingestion denied", root, true, local, false, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: tc.instructions, ProjectIngestionDenied: tc.denied})
			_, state := forkChildInstructions(ctx, child, tc.env, parentCaps{forkSession: parent}, nil)
			if state.initial.Assembled != tc.frozen {
				t.Fatalf("inherited InitialContext = %+v, want frozen=%v", state.initial, tc.frozen)
			}
			var texts []string
			for _, frag := range state.initial.Fragments {
				texts = append(texts, frag.Text)
			}
			if len(texts) != len(tc.texts) {
				t.Fatalf("inherited fragments = %q, want %q", texts, tc.texts)
			}
			for i, want := range tc.texts {
				if !strings.Contains(texts[i], want) {
					t.Fatalf("inherited fragments = %q, want %q", texts, tc.texts)
				}
			}
			if strings.Contains(strings.Join(texts, "\n"), "EDITED-ON-DISK") {
				t.Fatalf("child re-read edited project guidance: %q", texts)
			}
			if state.initial.Assembled && !reflect.DeepEqual(state.initial.Fragments[0], rootFrag) {
				t.Fatalf("inherited root fragment altered: %+v", state.initial.Fragments[0])
			}
			if state.snapshot.ReplaceWinner != tc.winner {
				t.Fatalf("inherited ReplaceWinner = %q, want %q", state.snapshot.ReplaceWinner, tc.winner)
			}
			if tc.env.Ref().Kind == session.EnvKindNoFS && (len(state.snapshot.Entries) != 0 || len(state.snapshot.VisitedScopes) != 0) {
				t.Fatalf("NoFS child inherited discovery state: %+v", state.snapshot)
			}
			if tc.winner != "" && !maps.Equal(state.snapshot.VisitedScopes, map[session.ExecPath]struct{}{".": {}}) {
				t.Fatalf("scoped child VisitedScopes = %v", state.snapshot.VisitedScopes)
			}

			// The inherited prefix is a fixed point of the child's run start.
			sess := session.New("child", session.ModeDefault, tc.env.Ref(), session.Limits{}, time.Unix(0, 0))
			sess.RestoreInitialContext(state.initial)
			sess.ReplaceInstructionSnapshot(state.snapshot)
			r := &Run{diag: child.deps.Diagnostics, events: make(chan session.Event, 16)}
			child.initRunInstructions(ctx, r, sess, tc.env)
			if tc.frozen && !reflect.DeepEqual(sess.InitialContext(), state.initial) {
				t.Fatalf("child run start changed the inherited prefix:\n got %+v\nwant %+v", sess.InitialContext(), state.initial)
			}
		})
	}
}

// failingInstructionAssembler contributes nothing and fails turn-0 assembly
// while *fail is set, leaving the other contributors' fragments partial.
type failingInstructionAssembler struct{ fail *bool }

func (a failingInstructionAssembler) AssembleInitial(context.Context, *session.InstructionSnapshot, int) ([]prompt.RenderedInstruction, error) {
	if *a.fail {
		return nil, fmt.Errorf("transient assembly failure")
	}
	return nil, nil
}

// failedAssemblyFixture is a root + project-rules + failing assembler engine
// over a workspace whose AGENTS.md reads ROOT-V1.
func failedAssemblyFixture(t *testing.T, fail *bool) (*Engine, *memfs.Workspace, tool.Environment) {
	t.Helper()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(t.Context(), "AGENTS.md", []byte("ROOT-V1")); err != nil {
		t.Fatal(err)
	}
	ruleBody := "RULE-V1"
	e := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
		prompt.RulesAssembler{Src: mutableRulesSource{body: &ruleBody}, TrustTier: session.InstructionTrustTierProject},
		failingInstructionAssembler{fail: fail},
	)})
	return e, ws, testEnvironment(ws, nil)
}

// TestFailedTurn0AssemblyRecordsSentFragments pins that a failed turn-0
// assembly records exactly the fragments sent (the partial guidance plus the
// unavailable notice) unassembled, so reasoning produced under that prefix is
// cleared when a later run assembles a different one, even one equal to the
// prefix before the failure.
func TestFailedTurn0AssemblyRecordsSentFragments(t *testing.T) {
	ctx := t.Context()
	fail := false
	e, _, env := failedAssemblyFixture(t, &fail)
	sess := session.New("failed", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
		t.Fatal(err)
	}
	sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
	newRun := func() *Run { return &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16)} }

	sess.BeginRunFor("run-0", nil)
	e.initRunInstructions(ctx, newRun(), sess, env)
	before := sess.InitialContext()
	if !before.Assembled || len(before.Fragments) != 2 {
		t.Fatalf("run-0 InitialContext = %+v", before)
	}
	if err := sess.InvalidateInitialContext(); err != nil {
		t.Fatal(err)
	}

	fail = true
	sess.BeginRunFor("run-1", nil)
	r1 := newRun()
	e.initRunInstructions(ctx, r1, sess, env)
	failed := sess.InitialContext()
	if failed.Assembled || len(failed.Fragments) != 3 || !reflect.DeepEqual(failed.Fragments, r1.initialFragments) {
		t.Fatalf("failed InitialContext = %+v, want the sent fragments %+v unassembled", failed, r1.initialFragments)
	}
	if notice := failed.Fragments[2]; notice.Text != instructionErrorWarning || notice.Meta.NoticeKind != session.InstructionNoticeUnavailable || notice.Meta.DeliveredInRunID != "run-1" {
		t.Fatalf("unavailable notice = %+v", notice)
	}
	if !reflect.DeepEqual(failed.Fragments[:2], before.Fragments) {
		t.Fatalf("partial fragments = %+v, want %+v", failed.Fragments[:2], before.Fragments)
	}
	// Reasoning produced under the failed run's prefix.
	asst := &sess.Conversation.Messages[1]
	asst.Reasoning, asst.ReasoningItemID, asst.ProviderPhase = "THINKING", "rs_1", "final_answer"

	fail = false
	sess.BeginRunFor("run-2", nil)
	e.initRunInstructions(ctx, newRun(), sess, env)
	after := sess.InitialContext()
	if !after.Assembled || !after.EqualContent(before) {
		t.Fatalf("retried InitialContext = %+v, want %+v", after, before)
	}
	if asst := sess.Conversation.Messages[1]; asst.Reasoning != "" || asst.ReasoningItemID != "" || asst.ProviderPhase != "final_answer" {
		t.Fatalf("reasoning from the failed prefix not cleared: %+v", asst)
	}
}

// TestResumedFailedAssemblyRunKeepsMidRunInstructionsAdvisory pins that when
// a run whose turn-0 assembly failed parks and resumes under the same RunID,
// continuously or after a cold restart, before or after leaving the awaiting
// state, guidance first assembled on resume earns no PositiveVerdict while
// guidance sent at that run's start keeps it, and a fresh run admits both.
func TestResumedFailedAssemblyRunKeepsMidRunInstructionsAdvisory(t *testing.T) {
	for _, cold := range []bool{false, true} {
		for _, resumeFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("cold=%v resumeFirst=%v", cold, resumeFirst), func(t *testing.T) {
				ctx := t.Context()
				fail := true
				e, ws, env := failedAssemblyFixture(t, &fail)
				sess := session.New("resume", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
				sess.BeginRunFor("run-1", nil)
				if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
					t.Fatal(err)
				}
				newRun := func() *Run {
					return &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
				}
				verdicts := func(r *Run) map[string]bool {
					facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
					out := make(map[string]bool, len(facts))
					for _, fact := range facts {
						for _, marker := range []string{"ROOT-V1", "ROOT-EDITED-MID-RUN", "RULE-V1"} {
							if strings.Contains(fact.Statement, marker) {
								out[marker] = fact.PositiveVerdict
							}
						}
					}
					return out
				}

				r1 := newRun()
				e.initRunInstructions(ctx, r1, sess, env)
				if ic := sess.InitialContext(); ic.Assembled || len(ic.Fragments) != 3 {
					t.Fatalf("failed run-1 InitialContext = %+v", ic)
				}
				if got, want := verdicts(r1), map[string]bool{"ROOT-V1": true, "RULE-V1": true}; !maps.Equal(got, want) {
					t.Fatalf("run-1 verdicts = %v, want %v", got, want)
				}

				// Edit guidance mid-run, then park the same run on an Ask.
				if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-EDITED-MID-RUN")); err != nil {
					t.Fatal(err)
				}
				if err := sess.BeginTurn(); err != nil {
					t.Fatal(err)
				}
				sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall("w1", "Write", json.RawMessage(`{"path":"out.txt","content":"x"}`))}))
				if err := sess.PauseForApproval(session.PendingAsk{AskID: "ask-1", Tool: "Write", Call: "w1"}); err != nil {
					t.Fatal(err)
				}
				if cold {
					line, err := sessnap.Marshal(sess)
					if err != nil {
						t.Fatal(err)
					}
					if sess, err = sessnap.Unmarshal(line); err != nil {
						t.Fatal(err)
					}
				}
				if sess.RunID() != "run-1" || sess.State != session.StateAwaiting {
					t.Fatalf("parked session RunID=%q state=%q", sess.RunID(), sess.State)
				}
				if resumeFirst {
					if _, err := sess.ResumeWith(); err != nil {
						t.Fatal(err)
					}
				}

				// Resuming run-1 re-assembles, but the edit stays advisory.
				fail = false
				r2 := newRun()
				e.initRunInstructions(ctx, r2, sess, env)
				ic := sess.InitialContext()
				if !ic.Assembled || len(ic.Fragments) != 2 {
					t.Fatalf("resumed run-1 InitialContext = %+v", ic)
				}
				for _, frag := range ic.Fragments {
					edited := strings.Contains(frag.Text, "ROOT-EDITED-MID-RUN")
					if stamped := frag.Meta.DeliveredInRunID == "run-1"; stamped != edited {
						t.Fatalf("fragment %q DeliveredInRunID = %q", frag.Text, frag.Meta.DeliveredInRunID)
					}
				}
				if got, want := verdicts(r2), map[string]bool{"ROOT-EDITED-MID-RUN": false, "RULE-V1": true}; !maps.Equal(got, want) {
					t.Fatalf("resumed run-1 verdicts = %v, want %v", got, want)
				}

				// A fresh run admits it at run start.
				if !resumeFirst {
					if _, err := sess.ResumeWith(); err != nil {
						t.Fatal(err)
					}
				}
				sess.Conversation.Append(session.NewToolMessage(session.NewToolResult("w1", "ok")))
				sess.Conversation.Append(session.NewAssistantMessage("done", "", nil))
				if err := sess.Complete(); err != nil {
					t.Fatal(err)
				}
				if err := sess.Reopen(); err != nil {
					t.Fatal(err)
				}
				sess.BeginRunFor("run-2", nil)
				r3 := newRun()
				e.initRunInstructions(ctx, r3, sess, env)
				if got, want := verdicts(r3), map[string]bool{"ROOT-EDITED-MID-RUN": true, "RULE-V1": true}; !maps.Equal(got, want) {
					t.Fatalf("run-2 verdicts = %v, want %v", got, want)
				}
			})
		}
	}
}

// TestForkChildReasoningFollowsInheritedPrefix drives the real fork child
// session setup: provider reasoning inherited from the parent conversation
// survives only when the child's prefix equals the parent's; ProviderPhase
// and ToolCall.ItemID always survive.
func TestForkChildReasoningFollowsInheritedPrefix(t *testing.T) {
	ctx := t.Context()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-FROZEN")); err != nil {
		t.Fatal(err)
	}
	parent := session.New("parent", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	parent.RestoreInitialContext(session.InitialContext{Fragments: []session.InitialContextFragment{{
		Text: "ROOT-FROZEN",
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}, File: "AGENTS.md", Bytes: 11, Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject},
	}}, ProjectAdmitted: true, Assembled: true})
	call := session.NewToolCall("c1", "Read", json.RawMessage(`{"path":"AGENTS.md"}`))
	call.ItemID = "fc_1"
	asst := session.NewAssistantMessage("", "THINKING", []session.ToolCall{call})
	asst.ReasoningItemID, asst.ProviderPhase = "rs_1", "commentary"
	parent.Conversation.Append(session.NewUserMessage("task"))
	parent.Conversation.Append(asst)
	parent.Conversation.Append(session.NewToolMessage(session.NewToolResult("c1", "ROOT-FROZEN")))

	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	childRule := "CHILD-RULE"
	env := testEnvironment(ws, nil)
	for _, tc := range []struct {
		name          string
		instructions  prompt.InstructionAssembler
		denyProject   bool
		keepReasoning bool
	}{
		{"matching prefix", root, false, true},
		{"child adds its own rules", prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: mutableRulesSource{body: &childRule}, TrustTier: session.InstructionTrustTierUser}), false, false},
		{"different source", prompt.RootAssembler{Source: ws, SourceID: "child-only", ExecPrefix: "."}, false, false},
		{"child denies project ingestion", prompt.NewMultiAssembler(root, prompt.RulesAssembler{Src: mutableRulesSource{body: &childRule}, TrustTier: session.InstructionTrustTierUser}), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: tc.instructions, ProjectIngestionDenied: tc.denyProject})
			history, state := forkChildInstructions(ctx, child, env, parentCaps{forkSession: parent}, session.CloneMessages(parent.Conversation.Messages))
			if tc.denyProject && state.initial.Assembled {
				t.Fatalf("denied child unexpectedly assembled inherited prefix: %+v", state.initial)
			}
			sess, errResult, ok := (&SubagentTool{childEngine: child}).buildChildSession("call", "child", "", "", session.ModeDefault, nil, env, session.Limits{}, history, state)
			if !ok {
				t.Fatalf("buildChildSession: %+v", errResult)
			}
			// An unassembled inherited prefix is resolved on the child's first run.
			child.initRunInstructions(ctx, &Run{diag: child.deps.Diagnostics, events: make(chan session.Event, 16)}, sess, env)
			got := sess.Conversation.Messages[1]
			if (got.Reasoning == "THINKING") != tc.keepReasoning || (got.ReasoningItemID == "rs_1") != tc.keepReasoning {
				t.Fatalf("Reasoning=%q ReasoningItemID=%q, want kept=%v", got.Reasoning, got.ReasoningItemID, tc.keepReasoning)
			}
			if got.ProviderPhase != "commentary" || len(got.ToolCalls) != 1 || got.ToolCalls[0].ItemID != "fc_1" {
				t.Fatalf("ProviderPhase/ToolCall.ItemID not preserved: %+v", got)
			}
		})
	}
}

type stubRootAdmitter struct {
	sourceID   string
	allowProj  bool
	allowOther bool
}

func (stubRootAdmitter) AssembleInitial(context.Context, *session.InstructionSnapshot, int) ([]prompt.RenderedInstruction, error) {
	return nil, nil
}

func (a stubRootAdmitter) AdmitsInstruction(meta session.InstructionMeta) bool {
	if meta.SourceID != a.sourceID || meta.Scope != "." {
		return false
	}
	if meta.Provenance == session.InstructionProvenanceProject {
		return a.allowProj
	}
	return a.allowOther
}

func TestKeepRootFilterFailsClosed(t *testing.T) {
	if keepRootFilter(nil, true) != nil || keepRootFilter(nil, false) != nil {
		t.Fatal("nil assembler must yield nil keepRootFilter")
	}
	projOnly := stubRootAdmitter{sourceID: "proj", allowProj: true}
	nonProj := stubRootAdmitter{sourceID: "driver", allowOther: true}
	ws := memfs.NewWorkspace("/ws")
	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	for _, tc := range []struct {
		name     string
		assembly prompt.InstructionAssembler
		admitted bool
		sourceID string
		want     bool
	}{
		{"empty source rejected", projOnly, true, "", false},
		{"project source admitted when trusted", projOnly, true, "proj", true},
		{"project source rejected when untrusted", projOnly, false, "proj", false},
		{"root assembler admitted when trusted", root, true, "ws", true},
		{"root assembler rejected when untrusted", root, false, "ws", false},
		{"non-project source admitted when trusted", nonProj, true, "driver", true},
		{"non-project source survives when untrusted", nonProj, false, "driver", true},
		{"unknown source rejected", nonProj, true, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepRootFilter(tc.assembly, tc.admitted)(tc.sourceID); got != tc.want {
				t.Fatalf("keepRootFilter(admitted=%v)(%q) = %v, want %v", tc.admitted, tc.sourceID, got, tc.want)
			}
		})
	}
}

// TestResumedContinuationTrustFlipKeepsNewGuidanceAdvisory pins that a
// same-RunID continuation (such as an authorization continuation or failed-step
// retry where State is Running, not Awaiting) stamps newly admitted turn-0
// guidance with DeliveredInRunID so mid-run trust flips cannot elevate guidance
// to PositiveVerdict within the same run.
func TestResumedContinuationTrustFlipKeepsNewGuidanceAdvisory(t *testing.T) {
	ctx := t.Context()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-TRUST-FLIP")); err != nil {
		t.Fatal(err)
	}
	ruleBody := "RULE-AT-START"
	asm := prompt.NewMultiAssembler(
		prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
		prompt.RulesAssembler{Src: mutableRulesSource{body: &ruleBody}, TrustTier: session.InstructionTrustTierUser},
	)
	env := testEnvironment(ws, nil)
	sess := session.New("authz-flip", session.ModeDefault, env.Ref(), session.Limits{}, time.Unix(0, 0))
	sess.BeginRunFor("run-1", nil)

	verdicts := func(r *Run) map[string]bool {
		facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
		out := make(map[string]bool, len(facts))
		for _, fact := range facts {
			for _, marker := range []string{"ROOT-TRUST-FLIP", "RULE-AT-START"} {
				if strings.Contains(fact.Statement, marker) {
					out[marker] = fact.PositiveVerdict
				}
			}
		}
		return out
	}

	// Run-1 starts untrusted and succeeds in assembling only RULE-AT-START.
	eUntrusted := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: asm, ProjectIngestionDenied: true})
	r1 := &Run{diag: eUntrusted.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	eUntrusted.initRunInstructions(ctx, r1, sess, env)
	if !sess.InitialContext().Assembled {
		t.Fatalf("expected assembled InitialContext, got %+v", sess.InitialContext())
	}

	// Continuation of run-1 (StateRunning, resumedRun=true) after trust flips on.
	eTrusted := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: asm, ProjectIngestionDenied: false})
	rCont := &Run{diag: eTrusted.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true, resumedRun: true}
	eTrusted.initRunInstructions(ctx, rCont, sess, env)
	if got, want := verdicts(rCont), map[string]bool{"ROOT-TRUST-FLIP": false, "RULE-AT-START": true}; !maps.Equal(got, want) {
		t.Fatalf("continued run-1 verdicts = %v, want %v", got, want)
	}

	// Fresh run-2 admits ROOT-TRUST-FLIP at run start.
	if err := sess.Complete(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Reopen(); err != nil {
		t.Fatal(err)
	}
	sess.BeginRunFor("run-2", nil)
	r2 := &Run{diag: eTrusted.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	eTrusted.initRunInstructions(ctx, r2, sess, env)
	if got, want := verdicts(r2), map[string]bool{"ROOT-TRUST-FLIP": true, "RULE-AT-START": true}; !maps.Equal(got, want) {
		t.Fatalf("run-2 verdicts = %v, want %v", got, want)
	}
}

// TestRunStartRevokesFrozenGlobalFragmentsNoLongerClaimed pins that frozen
// rules, soul, memory, and user_model fragments are revoked at run start, so
// InitialContext is re-assembled rather than reused, when their contributor is
// removed, kept with a nil source, or re-stamped with a different trust tier.
func TestRunStartRevokesFrozenGlobalFragmentsNoLongerClaimed(t *testing.T) {
	ctx := t.Context()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT")); err != nil {
		t.Fatal(err)
	}
	ruleBody := "RULE"
	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	project, user := session.InstructionTrustTierProject, session.InstructionTrustTierUser
	rules := func(src prompt.RulesSource, tier session.InstructionTrustTier) prompt.InstructionAssembler {
		return prompt.RulesAssembler{Src: src, TrustTier: tier}
	}
	soul := func(src prompt.SoulSource, tier session.InstructionTrustTier) prompt.InstructionAssembler {
		return prompt.SoulAssembler{Src: src, TrustTier: tier}
	}
	build := func(r, s prompt.InstructionAssembler, m, u prompt.InstructionAssembler) prompt.InstructionAssembler {
		return prompt.NewMultiAssembler(root, r, s, m, u)
	}
	frozen := build(
		rules(mutableRulesSource{body: &ruleBody}, project), soul(soulSrc{}, project),
		prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}},
	)

	for _, tc := range []struct {
		name string
		next prompt.InstructionAssembler
		want map[string]session.InstructionTrustTier // provenance -> tier of the surviving fragment; absent means revoked
	}{
		{"rules removed", prompt.NewMultiAssembler(root, soul(soulSrc{}, project), prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "soul": project, "memory": user, "user_model": user}},
		{"soul removed", prompt.NewMultiAssembler(root, rules(mutableRulesSource{body: &ruleBody}, project), prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "rules": project, "memory": user, "user_model": user}},
		{"memory removed", prompt.NewMultiAssembler(root, rules(mutableRulesSource{body: &ruleBody}, project), soul(soulSrc{}, project), prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "rules": project, "soul": project, "user_model": user}},
		{"user model removed", prompt.NewMultiAssembler(root, rules(mutableRulesSource{body: &ruleBody}, project), soul(soulSrc{}, project), prompt.MemoryIndexAssembler{Src: memorySrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "rules": project, "soul": project, "memory": user}},
		{"all nil sources", build(rules(nil, project), soul(nil, project), prompt.MemoryIndexAssembler{}, prompt.OperatorProfileAssembler{}),
			map[string]session.InstructionTrustTier{"project": project}},
		{"rules tier flips", build(rules(mutableRulesSource{body: &ruleBody}, user), soul(soulSrc{}, project), prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "rules": user, "soul": project, "memory": user, "user_model": user}},
		{"soul tier flips", build(rules(mutableRulesSource{body: &ruleBody}, project), soul(soulSrc{}, user), prompt.MemoryIndexAssembler{Src: memorySrc{}}, prompt.OperatorProfileAssembler{Src: operatorProfileSrc{}}),
			map[string]session.InstructionTrustTier{"project": project, "rules": project, "soul": user, "memory": user, "user_model": user}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := session.New("revoke", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
			env := testEnvironment(ws, nil)
			newRun := func(e *Engine) *Run {
				return &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
			}
			byProvenance := func(frags []session.InitialContextFragment) map[string]session.InstructionTrustTier {
				out := make(map[string]session.InstructionTrustTier, len(frags))
				for _, f := range frags {
					if _, dup := out[f.Meta.Provenance]; dup {
						t.Fatalf("duplicate %q fragment: %+v", f.Meta.Provenance, frags)
					}
					out[f.Meta.Provenance] = f.Meta.TrustTier
				}
				return out
			}

			sess.BeginRunFor("run-1", nil)
			first := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: frozen})
			first.initRunInstructions(ctx, newRun(first), sess, env)
			ic := sess.InitialContext()
			if want := map[string]session.InstructionTrustTier{"project": project, "rules": project, "soul": project, "memory": user, "user_model": user}; !ic.Assembled || !maps.Equal(byProvenance(ic.Fragments), want) {
				t.Fatalf("frozen InitialContext = %+v", ic)
			}
			if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
				t.Fatal(err)
			}
			sess.Conversation.Append(session.NewAssistantMessage("done", "", nil))
			if err := sess.Complete(); err != nil {
				t.Fatal(err)
			}
			if err := sess.Reopen(); err != nil {
				t.Fatal(err)
			}

			sess.BeginRunFor("run-2", nil)
			second := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: tc.next})
			r := newRun(second)
			second.initRunInstructions(ctx, r, sess, env)
			next := sess.InitialContext()
			if !next.Assembled || !maps.Equal(byProvenance(next.Fragments), tc.want) {
				t.Fatalf("next InitialContext = %+v, want provenances/tiers %v", next, tc.want)
			}
			if !reflect.DeepEqual(r.initialFragments, next.Fragments) {
				t.Fatalf("run fragments %+v differ from recorded %+v", r.initialFragments, next.Fragments)
			}
		})
	}
}
