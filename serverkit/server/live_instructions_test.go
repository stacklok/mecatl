package server_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/localauthority"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// keepInstructionsCompactor summarizes a conversation while carrying its nested
// instruction messages forward, as a real compactor does.
type keepInstructionsCompactor struct{}

func (keepInstructionsCompactor) Compact(_ context.Context, conv *session.Conversation) ([]session.Message, string, session.AuxiliaryUsage, error) {
	var out []session.Message
	for _, m := range conv.Messages {
		if m.Instruction != nil {
			out = append(out, m)
		}
	}
	return append(out, session.NewUserMessage("short")), "summary", session.AuxiliaryUsage{}, nil
}

// TestInstructionStatePersistsAcrossServiceRestartAndCompactionReloadsRoot pins
// that the turn-0 prefix and discovery state live in the stored session, not a
// process-local cache: a new Service over the same store (and a same-placement
// fork) keeps the guidance the session started with, while manual compaction
// re-reads the root AGENTS.md and keeps carried-forward nested guidance frozen.
func TestInstructionStatePersistsAcrossServiceRestartAndCompactionReloadsRoot(t *testing.T) {
	ctx := context.Background()
	ws := memfs.NewWorkspace("/ws")
	for name, body := range map[string]string{
		"AGENTS.md":        "ROOT-ORIGINAL",
		"engine/AGENTS.md": "ENGINE-ORIGINAL",
		"engine/file.txt":  "file",
		"docs/x.txt":       "x",
	} {
		if err := ws.Write(ctx, name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	store := memstore.New()
	var requests []string
	makeService := func(turns ...mockllm.Turn) *server.Service {
		llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
			var texts []string
			for _, m := range req.Messages {
				texts = append(texts, m.Text)
			}
			requests = append(requests, strings.Join(texts, "\n"))
		})}, turns...)
		eng := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalogWith(fstools.ReadTool{}), Policy: permpolicy.NewPolicy([]governance.Rule{{Scope: governance.ScopeBuiltinDefault, Tool: "Read", Effect: governance.Allow}}, nil), Model: "test-model", Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws@1", ExecPrefix: "."}, Compactor: keepInstructionsCompactor{}, TokenCounter: serviceCompactCounter{}, AuthorityEvaluator: localauthority.New()})
		svc, err := newPlacementTestService(server.Config{Engine: eng, Store: store, PlacementProvider: testPlacementProvider{Root: "/ws", Workspaces: func(string) tool.Workspace { return ws }}, PlacementScope: "test", SharedEngineRoot: "/ws"})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	turn := func(s *server.Service, id session.SessionID) string {
		t.Helper()
		requests = nil
		run, err := s.StartRun(ctx, id, "continue")
		if err != nil {
			t.Fatal(err)
		}
		_ = finalText(t, run)
		s.Persist(ctx, id)
		s.FinishRun(id, run)
		if len(requests) == 0 {
			t.Fatal("run sent no request")
		}
		return requests[len(requests)-1]
	}
	stored := func(id session.SessionID) *session.Session {
		t.Helper()
		got, err := store.Load(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	svc := makeService(
		mockllm.ToolCallTurn(call("r1", "Read", `{"path":"engine/file.txt"}`)),
		mockllm.ToolCallTurn(call("r2", "Read", `{"path":"docs/x.txt"}`)),
		mockllm.TextTurn("ok"),
	)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{MaxTurns: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := turn(svc, sess.ID); !strings.Contains(got, "ROOT-ORIGINAL") || strings.Count(got, "ENGINE-ORIGINAL") != 1 {
		t.Fatalf("first run request = %q", got)
	}
	before := stored(sess.ID)
	initial, discovery := before.InitialContext(), before.InstructionSnapshot()
	if !initial.Assembled || len(initial.Fragments) == 0 {
		t.Fatalf("stored InitialContext = %+v", initial)
	}
	engineKey := session.InstructionKey{SourceID: "ws@1", Directory: "engine", Scope: "engine"}
	docsKey := session.InstructionKey{SourceID: "ws@1", Directory: "docs", Scope: "docs"}
	if e := discovery.Entries[engineKey]; !e.Examined || e.File == "" {
		t.Fatalf("nested scope not persisted: %+v", discovery.Entries)
	}
	if e, ok := discovery.Entries[docsKey]; !ok || !e.Examined || e.File != "" {
		t.Fatalf("negative probe not persisted: %+v", discovery.Entries)
	}
	if len(discovery.VisitedScopes) == 0 {
		t.Fatalf("visited scopes not persisted: %+v", discovery)
	}
	// Same-placement fork inherits both through the store before the edits.
	forkID, err := forkSession(svc, ctx, sess.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if fork := stored(forkID); !reflect.DeepEqual(fork.InitialContext(), initial) || !reflect.DeepEqual(fork.InstructionSnapshot(), discovery) {
		t.Fatalf("fork state = %+v / %+v, want the source's", fork.InitialContext(), fork.InstructionSnapshot())
	}

	for name, body := range map[string]string{"AGENTS.md": "ROOT-CHANGED", "engine/AGENTS.md": "ENGINE-CHANGED"} {
		if err := ws.Write(ctx, name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	svc.Close()

	next := makeService(mockllm.TextTurn("ok"), mockllm.TextTurn("ok"), mockllm.TextTurn("ok"), mockllm.TextTurn("ok"))
	defer next.Close()
	unchanged := func(label string, got string) {
		t.Helper()
		if !strings.Contains(got, "ROOT-ORIGINAL") || strings.Contains(got, "ROOT-CHANGED") || strings.Count(got, "ENGINE-ORIGINAL") != 1 || strings.Contains(got, "ENGINE-CHANGED") {
			t.Fatalf("%s request = %q", label, got)
		}
	}
	unchanged("restarted session", turn(next, sess.ID))
	after := stored(sess.ID)
	if !reflect.DeepEqual(after.InitialContext(), initial) || !reflect.DeepEqual(after.InstructionSnapshot(), discovery) {
		t.Fatalf("restart changed instruction state:\nIC %+v\nwant %+v\nsnapshot %+v\nwant %+v", after.InitialContext(), initial, after.InstructionSnapshot(), discovery)
	}
	unchanged("restarted fork", turn(next, forkID))

	// Manual compaction from a terminal state reloads the root on the next run,
	// while the carried-forward nested guidance stays frozen.
	if !stored(sess.ID).State.IsTerminal() {
		t.Fatalf("session state after run = %q, want terminal", stored(sess.ID).State)
	}
	compactAndReload := func(label string) {
		t.Helper()
		compaction, err := next.CompactSession(ctx, sess.ID, nil)
		if err != nil || !compaction.Changed {
			t.Fatalf("%s: manual compaction = %+v, %v", label, compaction, err)
		}
		if ic := stored(sess.ID).InitialContext(); ic.Assembled {
			t.Fatalf("%s: compaction left InitialContext frozen: %+v", label, ic)
		}
		got := turn(next, sess.ID)
		if !strings.Contains(got, "ROOT-CHANGED") || strings.Contains(got, "ROOT-ORIGINAL") || strings.Count(got, "ENGINE-ORIGINAL") != 1 || strings.Contains(got, "ENGINE-CHANGED") {
			t.Fatalf("%s: post-compaction request = %q", label, got)
		}
	}
	compactAndReload("terminal")

	// And from idle: a reopened session reloads the root edited since.
	if err := ws.Write(ctx, "AGENTS.md", []byte("ROOT-CHANGED again")); err != nil {
		t.Fatal(err)
	}
	loaded, err := next.LoadSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.State != session.StateIdle {
		t.Fatalf("loaded state = %q, want idle", loaded.State)
	}
	compactAndReload("idle")
	if got := requests[len(requests)-1]; !strings.Contains(got, "ROOT-CHANGED again") {
		t.Fatalf("idle compaction did not reload the root: %q", got)
	}
}
