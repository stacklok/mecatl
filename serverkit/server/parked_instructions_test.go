package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// TestUnguidedParkedApprovalKeepsExaminedAbsence pins that a guidance-free
// session parked on an approval resumes with the absence it examined, live or
// reloaded, rather than picking up an AGENTS.md created while parked.
func TestUnguidedParkedApprovalKeepsExaminedAbsence(t *testing.T) {
	for _, resume := range []string{"live", "reloaded"} {
		t.Run(resume, func(t *testing.T) {
			ctx := context.Background()
			ws := memfs.NewWorkspace("/ws")
			var requests []string
			llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
				for _, m := range req.Messages {
					requests = append(requests, m.Text)
				}
			})}, mockllm.ToolCallTurn(session.NewToolCall("w1", "Write", json.RawMessage(`{"path":"a.go"}`))), mockllm.TextTurn("approved"), mockllm.TextTurn("next"))
			cat := tool.NewCatalog()
			var executed atomic.Int64
			cat.MustRegister(&writeAskTool{ran: &executed})
			eng := agent.NewEngine(agent.Deps{LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test", Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws@1", ExecPrefix: "."}})
			svc, err := newPlacementTestService(server.Config{Engine: eng, Store: memstore.New(), PlacementProvider: testPlacementProvider{Root: "/ws", Workspaces: func(string) tool.Workspace { return ws }}, PlacementScope: "test", SharedEngineRoot: "/ws"})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			first, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			var live *agent.Run
			var askID string
			if resume == "reloaded" {
				askID = driveServiceToAwaiting(t, svc, first.ID)
			} else {
				live, err = svc.StartRun(ctx, first.ID, "go")
				if err != nil {
					t.Fatal(err)
				}
				for ev := range live.Events() {
					if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
						askID = ev.Ask.AskID
						svc.Persist(ctx, first.ID)
						break
					}
				}
				if askID == "" {
					t.Fatal("run did not ask for approval")
				}
			}
			if err := ws.Write(ctx, "AGENTS.md", []byte("created while parked")); err != nil {
				t.Fatal(err)
			}
			requests = nil
			run, err := svc.ApproveRun(ctx, first.ID, askID, session.VerdictAllowOnce, "")
			if err != nil {
				t.Fatal(err)
			}
			if live != nil {
				if run != nil {
					t.Fatal("live approval unexpectedly started another run")
				}
				run = live
			}
			_ = finalText(t, run)
			svc.Persist(ctx, first.ID)
			svc.FinishRun(first.ID, run)
			if got := strings.Join(requests, "\n"); strings.Contains(got, "created while parked") {
				t.Fatalf("parked absence was refreshed: %q", got)
			}
		})
	}
}

func TestLiveInstructionsRetainedAcrossParkedApproval(t *testing.T) {
	ctx := context.Background()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("parked guidance")); err != nil {
		t.Fatal(err)
	}
	var requests []string
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
		for _, m := range req.Messages {
			requests = append(requests, m.Text)
		}
	})}, mockllm.ToolCallTurn(session.NewToolCall("w1", "Write", json.RawMessage(`{"path":"a.go"}`))), mockllm.TextTurn("approved"))
	cat := tool.NewCatalog()
	var executed atomic.Int64
	cat.MustRegister(&writeAskTool{ran: &executed})
	store := memstore.New()
	eng := agent.NewEngine(agent.Deps{LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test", Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws@1", ExecPrefix: "."}})
	svc, err := newPlacementTestService(server.Config{Engine: eng, Store: store, PlacementProvider: testPlacementProvider{Root: "/ws", Workspaces: func(string) tool.Workspace { return ws }}, PlacementScope: "test", SharedEngineRoot: "/ws"})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	askID := driveServiceToAwaiting(t, svc, sess.ID)
	if err := ws.Write(ctx, "AGENTS.md", []byte("changed while parked")); err != nil {
		t.Fatal(err)
	}
	requests = nil
	run, err := svc.ApproveRun(ctx, sess.ID, askID, session.VerdictAllowOnce, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = finalText(t, run)
	svc.Persist(ctx, sess.ID)
	svc.FinishRun(sess.ID, run)
	if executed.Load() != 1 {
		t.Fatalf("write executions = %d", executed.Load())
	}
	if got := strings.Join(requests, "\n"); !strings.Contains(got, "parked guidance") || strings.Contains(got, "changed while parked") {
		t.Fatalf("resumed provider request = %q", got)
	}
}

func TestEndSessionRefusedWhileRunActive(t *testing.T) {
	ctx := context.Background()
	ws := memfs.NewWorkspace("/ws")
	if err := ws.Write(ctx, "AGENTS.md", []byte("guidance")); err != nil {
		t.Fatal(err)
	}
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("one")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test", Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws@1", ExecPrefix: "."}})
	svc, err := newPlacementTestService(server.Config{Engine: eng, Store: memstore.New(), PlacementProvider: testPlacementProvider{Root: "/ws", Workspaces: func(string) tool.Workspace { return ws }}, PlacementScope: "test", SharedEngineRoot: "/ws"})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	a, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.StartRun(ctx, a.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	_ = finalText(t, run)
	svc.Persist(ctx, a.ID)
	if err := svc.EndSession(ctx, a.ID); !errors.Is(err, server.ErrFailedPrecondition) {
		t.Fatalf("active close = %v", err)
	}
	svc.FinishRun(a.ID, run)
	if err := svc.EndSession(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
}
