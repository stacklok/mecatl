package app

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestBuildRunBindsProjectMemoryToTheRunWorkspace proves the real composition
// hands project memory the run's workspace. With ownership enforced and a memory
// directory, project memory is built per caller and per workspace, and it reads
// the workspace from the run context that Config.RunContext decorates. A model
// calling Remember must therefore succeed; a composition that drops the hook
// fails closed with "workspace is required for project memory".
func TestBuildRunBindsProjectMemoryToTheRunWorkspace(t *testing.T) {
	call := session.NewToolCall("remember-1", "Remember", []byte(`{"key":"testing/framework","value":"go test","description":"how the tests run"}`))
	built, err := buildIsolated(t, t.Context(), Config{
		Workspace: t.TempDir(), NoSoul: true, OwnershipEnforced: true, MemoryDir: t.TempDir(),
		MockProvider: mockllm.New(mockllm.ToolCallTurn(call), mockllm.TextTurn("noted")),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()

	ctx := session.WithPrincipal(t.Context(), &session.Principal{Issuer: "test", Subject: "alice", GrantType: session.GrantTypeUser})
	sess, err := built.Service.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault)
	if err != nil {
		t.Fatal(err)
	}
	run, err := built.Service.StartRun(ctx, sess.ID, "remember how the tests run")
	if err != nil {
		t.Fatal(err)
	}
	var result *session.ToolResult
	for ev := range run.Events() {
		if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
			run.Approve(ev.Ask.AskID, session.VerdictAllowOnce)
		}
		if ev.Type == session.EvToolResult && ev.ToolResult != nil && ev.ToolResult.CallID == call.ID {
			result = ev.ToolResult
		}
	}
	built.Service.FinishRun(sess.ID, run)
	if result == nil {
		t.Fatal("the Remember call produced no tool result")
	}
	if result.IsError || strings.Contains(result.Content, "workspace is required") {
		t.Fatalf("Remember failed: %q", result.Content)
	}
}
