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
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type mutableRulesSource struct{ body *string }

func (s mutableRulesSource) ListRules(context.Context) ([]prompt.Rule, error) {
	return []prompt.Rule{{Name: "style", Body: *s.body, Origin: prompt.RuleOriginProject}}, nil
}

func TestKeepInitialFilterFailsClosed(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	root := prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}
	project := func(sourceID string) session.InitialContextFragment {
		return session.InitialContextFragment{Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject,
			Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: sourceID, Scope: "."}, Provenance: session.InstructionProvenanceProject}}
	}
	userRules := session.InitialContextFragment{Provenance: session.InstructionProvenanceRules, TrustTier: session.InstructionTrustTierUser}
	projectRules := session.InitialContextFragment{Provenance: session.InstructionProvenanceRules, TrustTier: session.InstructionTrustTierProject}
	unknownTier := session.InitialContextFragment{Provenance: session.InstructionProvenanceCustom}
	untieredProject := session.InitialContextFragment{Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierUser,
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Scope: "."}}}
	globalNotice := session.InitialContextFragment{Provenance: session.InstructionProvenanceProject, Meta: session.InstructionMeta{NoticeKind: session.InstructionNoticeMetadataBudget}}
	sourcedNotice := session.InitialContextFragment{Provenance: session.InstructionProvenanceProject, Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws"}, NoticeKind: session.InstructionNoticeContentBudget}}
	for _, tc := range []struct {
		name     string
		asm      prompt.InstructionAssembler
		admitted bool
		frag     session.InitialContextFragment
		want     bool
	}{
		{"admitted current source", root, true, project("ws"), true},
		{"admitted removed source", root, true, project("gone"), false},
		{"admitted project rules", root, true, projectRules, true},
		{"admitted unknown tier", root, true, unknownTier, true},
		{"admitted sourced notice", root, true, sourcedNotice, true},
		{"denied project", root, false, project("ws"), false},
		{"denied project provenance with user tier", root, false, untieredProject, false},
		{"denied project rules", root, false, projectRules, false},
		{"denied unknown tier", root, false, unknownTier, false},
		{"denied user rules", root, false, userRules, true},
		{"denied global notice", root, false, globalNotice, true},
		{"denied sourced notice", root, false, sourcedNotice, false},
		{"no assembler", nil, true, userRules, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepInitialFilter(tc.asm, tc.admitted)(tc.frag); got != tc.want {
				t.Fatalf("keepInitial = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAutoCompactionReloadsInitialContext drives maybeCompact after an
// in-run edit of root AGENTS.md or a project rule: the reload refreshes the
// InitialContext and the live discovery snapshot, keeps carried-forward nested
// guidance verbatim, clears reasoning only when the prefix content changed,
// and grants PositiveVerdict only to content admitted at run start, for owned
// and shared review roots alike.
func TestAutoCompactionReloadsInitialContext(t *testing.T) {
	for _, edit := range []string{"none", "root", "rules"} {
		for _, owned := range []bool{true, false} {
			t.Run(fmt.Sprintf("edit=%s owned=%v", edit, owned), func(t *testing.T) {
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
				e := NewEngine(Deps{
					Catalog: tool.NewCatalog(), Instructions: instructions,
					Compactor: HeuristicCompactor{KeepLastTurns: 3}, ContextWindow: func() int { return 400 }, CompactionRatio: 0.8,
				})
				sess := session.New("reload", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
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

				r := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 64)}
				if owned {
					r.reviewRoot, r.ownsReviewRoot = newReviewRoot(nil, nil, nil), true
				}
				env := testEnvironment(ws, nil)
				e.initRunInstructions(ctx, r, sess, env)
				before := sess.InitialContext()
				if !before.Frozen || len(before.Fragments) != 2 {
					t.Fatalf("run-start InitialContext = %+v", before)
				}
				// Reasoning produced under the frozen prefix (the first assembly
				// itself invalidates any older reasoning).
				sess.Conversation.Messages[len(sess.Conversation.Messages)-2].Reasoning = "REASONING"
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

				after := sess.InitialContext()
				changed := edit != "none"
				if !after.Frozen || after.EqualContent(before) == changed {
					t.Fatalf("reloaded InitialContext = %+v (changed=%v)", after, changed)
				}
				if !reflect.DeepEqual(r.initialFragments, after.Fragments) || !reflect.DeepEqual(req.Messages[:2], after.Messages()) {
					t.Fatalf("run fragments/request not refreshed: run=%+v req=%+v", r.initialFragments, req.Messages[:2])
				}
				r.instructionScopes.mu.Lock()
				live := r.instructionScopes.snapshot.Clone()
				r.instructionScopes.mu.Unlock()
				if !reflect.DeepEqual(live, sess.InstructionSnapshot()) {
					t.Fatalf("live scopes snapshot %+v diverged from session %+v", live, sess.InstructionSnapshot())
				}
				if _, ok := live.Entries[session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}]; !ok {
					t.Fatalf("carried-forward nested scope not re-seeded: %+v", live.Entries)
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

				if !owned {
					r.reviewRoot = newReviewRoot(nil, nil, nil)
					e.establishReviewPrincipal(r, sess)
				}
				facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
				if len(facts) != 3 {
					t.Fatalf("facts = %+v, want root, rules, nested", facts)
				}
				want := []bool{edit != "root", edit != "rules", true}
				for i, fact := range facts {
					if fact.PositiveVerdict != want[i] {
						t.Fatalf("fact %d (%s) PositiveVerdict = %v, want %v", i, fact.Statement, fact.PositiveVerdict, want[i])
					}
				}
			})
		}
	}
}

// TestResumedRunKeepsMidRunInstructionsAdvisory pins that guidance first seen
// during a run (an auto-compaction reload of edited AGENTS.md and rules, or a
// mid-run nested delivery) earns no PositiveVerdict when that same RunID is
// resumed from an approval park, continuously or after a cold restart, and
// earns it only once a fresh run admits it at run start.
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
					for _, marker := range []string{"ROOT-V2", "RULE-V2", "ENGINE-RULES", "WEB-RULES"} {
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
			for _, frag := range sess.InitialContext().Fragments {
				if frag.Meta.DeliveredInRunID != "run-1" {
					t.Fatalf("reloaded fragment %q DeliveredInRunID = %q, want run-1", frag.Text, frag.Meta.DeliveredInRunID)
				}
			}
			r1.noteInstructionTargets(ws.Root(), session.NewToolCall("read", "Read", json.RawMessage(`{"path":"web/y.txt"}`)))
			e.flushPendingInstructions(ctx, r1, sess)
			want := map[string]bool{"ROOT-V2": false, "RULE-V2": false, "ENGINE-RULES": true, "WEB-RULES": false}
			if got := verdicts(r1); !maps.Equal(got, want) {
				t.Fatalf("run-1 verdicts = %v, want %v", got, want)
			}

			// Park the same run on an Ask.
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

			// Resuming run-1 must not elevate guidance first seen during it.
			r2 := newRun()
			e.initRunInstructions(ctx, r2, sess, env)
			if got := verdicts(r2); !maps.Equal(got, want) {
				t.Fatalf("resumed run-1 verdicts = %v, want %v", got, want)
			}

			// A fresh run admits it all at run start.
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
			want = map[string]bool{"ROOT-V2": true, "RULE-V2": true, "ENGINE-RULES": true, "WEB-RULES": true}
			if got := verdicts(r3); !maps.Equal(got, want) {
				t.Fatalf("run-2 verdicts = %v, want %v", got, want)
			}
		})
	}
}

// reloadFailingAssembler fails turn-0 assembly while *fail is set.
type reloadFailingAssembler struct {
	prompt.RootAssembler
	fail *bool
}

func (a reloadFailingAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	if *a.fail {
		return nil, fmt.Errorf("transient assembly failure")
	}
	return a.RootAssembler.Assemble(ctx, state, maxContentBytes)
}

// TestAutoCompactionReloadErrorKeepsPriorInitialContext pins that a failed
// post-compaction reload keeps the frozen InitialContext, the run's turn-0
// fragments, and the discovery snapshot intact.
func TestAutoCompactionReloadErrorKeepsPriorInitialContext(t *testing.T) {
	ctx := t.Context()
	ws := memfs.NewWorkspace("/ws")
	for name, body := range map[string]string{"AGENTS.md": "ROOT-V1", "engine/x.txt": "x"} {
		if err := ws.Write(ctx, name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	fail := false
	e := NewEngine(Deps{
		Catalog: tool.NewCatalog(), Instructions: reloadFailingAssembler{RootAssembler: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, fail: &fail},
		Compactor: HeuristicCompactor{KeepLastTurns: 3}, ContextWindow: func() int { return 400 }, CompactionRatio: 0.8,
	})
	sess := session.New("reload-error", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		id := session.ToolCallID(fmt.Sprintf("big%d", i))
		sess.Conversation.Append(session.NewAssistantMessage("", "", []session.ToolCall{session.NewToolCall(id, "Read", json.RawMessage(`{"path":"engine/x.txt"}`))}))
		sess.Conversation.Append(session.NewToolMessage(session.NewToolResult(id, strings.Repeat("data ", 120))))
	}
	sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
	sess.Conversation.Append(session.NewUserMessage("continue"))

	r := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 64)}
	env := testEnvironment(ws, nil)
	e.initRunInstructions(ctx, r, sess, env)
	before, beforeSnap, beforeFrags := sess.InitialContext(), sess.InstructionSnapshot(), slices.Clone(r.initialFragments)
	if !before.Frozen || len(before.Fragments) != 1 {
		t.Fatalf("run-start InitialContext = %+v", before)
	}
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-V2")); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	req := e.buildRequest(ctx, r, sess, env)
	if !e.maybeCompact(ctx, r, sess, 0, &req) {
		t.Fatal("compaction did not run")
	}
	if after := sess.InitialContext(); !reflect.DeepEqual(after, before) {
		t.Fatalf("failed reload changed InitialContext:\n got %+v\nwant %+v", after, before)
	}
	if !reflect.DeepEqual(r.initialFragments, beforeFrags) {
		t.Fatalf("failed reload changed run fragments: %+v", r.initialFragments)
	}
	if !reflect.DeepEqual(sess.InstructionSnapshot(), beforeSnap) {
		t.Fatalf("failed reload changed discovery snapshot:\n got %+v\nwant %+v", sess.InstructionSnapshot(), beforeSnap)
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
		Text: "ROOT-FROZEN", Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject, HasGuidance: true,
		Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}, File: "AGENTS.md", Bytes: 11, Provenance: session.InstructionProvenanceProject},
	}
	parent.RestoreInitialContext(session.InitialContext{Fragments: []session.InitialContextFragment{
		rootFrag,
		{Text: "PARENT-SOUL", Provenance: session.InstructionProvenanceSoul, TrustTier: session.InstructionTrustTierUser, HasGuidance: true},
		{Text: "PARENT-MEMORY", Provenance: session.InstructionProvenanceMemory, TrustTier: session.InstructionTrustTierUser, HasGuidance: true},
	}, ProjectAdmitted: true, Frozen: true})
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
			if state.initial.Frozen != tc.frozen {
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
			if state.initial.Frozen && !reflect.DeepEqual(state.initial.Fragments[0], rootFrag) {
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
