package agent_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

const runStartPrompt = "RUN_START_PROMPT"

func hasRunStartPrompt(msgs []session.Message) bool {
	return slices.ContainsFunc(msgs, func(m session.Message) bool {
		return m.Role == session.RoleUser && strings.Contains(m.Text, runStartPrompt)
	})
}

func newRunStartSession(id session.SessionID) (*session.Session, tool.Environment) {
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	sess := session.New(id, session.ModeYolo, ref, session.Limits{}, time.Now())
	return sess, tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)
}

// requireCrashSnapshot loads what the store holds and proves it is the shape a
// crash must leave: the prompt is present, the state is running, and the
// existing Abandon repair returns it to an idle session that keeps the prompt.
func requireCrashSnapshot(t *testing.T, store port.SessionStore, id session.SessionID) {
	t.Helper()
	loaded, err := store.Load(t.Context(), id)
	if err != nil {
		t.Fatalf("Load before the run could make progress: %v", err)
	}
	if loaded.State != session.StateRunning {
		t.Fatalf("stored state = %q, want %q", loaded.State, session.StateRunning)
	}
	if !hasRunStartPrompt(loaded.Conversation.Messages) {
		t.Fatalf("stored transcript has no prompt: %+v", loaded.Conversation.Messages)
	}
	if err := loaded.Abandon(); err != nil {
		t.Fatalf("Abandon on the stored snapshot: %v", err)
	}
	if loaded.State != session.StateIdle || !hasRunStartPrompt(loaded.Conversation.Messages) {
		t.Fatalf("after Abandon state = %q, prompt kept = %t; want idle with the prompt", loaded.State, hasRunStartPrompt(loaded.Conversation.Messages))
	}
}

// TestRunSavesPromptBeforeFirstModelCall pins that the snapshot already says
// running and holds the prompt when the first model request is issued, so a
// process that dies during that call leaves a session Abandon can repair.
func TestRunSavesPromptBeforeFirstModelCall(t *testing.T) {
	store := newStateRecordingStore()
	sess, env := newRunStartSession("run-start-model")

	var once sync.Once
	var atRequest *session.Session
	var loadErr error
	llm := mockllm.NewWith(
		[]mockllm.Option{mockllm.WithRequestObserver(func(port.LLMRequest) {
			once.Do(func() { atRequest, loadErr = store.Load(context.Background(), sess.ID) })
		})},
		mockllm.TextTurn("done"),
	)
	engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t), Policy: allowAll(), Model: "test", Store: store})
	drain(engine.Run(t.Context(), sess, env, agent.RunRequest{Text: runStartPrompt}))

	if loadErr != nil {
		t.Fatalf("Load at the first model request: %v", loadErr)
	}
	if atRequest.State != session.StateRunning || !hasRunStartPrompt(atRequest.Conversation.Messages) {
		t.Fatalf("snapshot at the first model request: state %q, prompt present %t; want running with the prompt",
			atRequest.State, hasRunStartPrompt(atRequest.Conversation.Messages))
	}
}

// TestRunSavesPromptBeforeLongToolCall holds a tool open and reads the store
// while it runs: the snapshot is running and holds the prompt, and the Abandon
// repair applies to it.
func TestRunSavesPromptBeforeLongToolCall(t *testing.T) {
	store := newStateRecordingStore()
	sess, env := newRunStartSession("run-start-tool")
	park := newNamedParkTool("WaitRead")
	llm := mockllm.New(
		mockllm.ToolCallTurn(toolCall("c0", "WaitRead", `{}`)),
		mockllm.TextTurn("done"),
	)
	engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t, park), Policy: allowAll(), Model: "test", Store: store})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := engine.Run(ctx, sess, env, agent.RunRequest{Text: runStartPrompt})
	closed := make(chan struct{})
	go func() {
		drain(run)
		close(closed)
	}()
	select {
	case <-park.started:
	case <-time.After(10 * time.Second):
		t.Fatal("tool never started")
	}

	requireCrashSnapshot(t, store, sess.ID)

	cancel()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not end after cancellation")
	}
}

// standardRunEvents is the event-type sequence of a one-tool, two-turn mockllm
// run. It is the sequence the run produced before the start save existed: the
// save is persistence only and emits no event.
var standardRunEvents = []session.EventType{
	session.EvSessionInit,
	session.EvUserPrompt,
	session.EvTurnStart,
	session.EvTurnEnd,
	session.EvToolCall,
	session.EvToolResultAvailable,
	session.EvToolResult,
	session.EvTurnStart,
	session.EvMessageDelta,
	session.EvTurnEnd,
	session.EvResult,
}

// TestRunStartSaveIsOneExtraSaveAndNoEvent pins, for a one-tool two-turn run,
// the exact state of every save (the start save, the save after dispatch, the
// terminal save: one more than before) and the exact event sequence, so the
// extra save provably adds no event.
func TestRunStartSaveIsOneExtraSaveAndNoEvent(t *testing.T) {
	store := newStateRecordingStore()
	sess, env := newRunStartSession("run-start-count")
	quick := &fakeTool{name: "QuickRead", readOnly: true, exec: func(_ context.Context, in session.ToolCall, _ tool.Workspace) (session.ToolResult, error) {
		return session.NewToolResult(in.ID, "ok"), nil
	}}
	llm := mockllm.New(
		mockllm.ToolCallTurn(toolCall("c0", "QuickRead", `{}`)),
		mockllm.TextTurn("done"),
	)
	engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t, quick), Policy: allowAll(), Model: "test", Store: store})
	// drain returns only after the run goroutine has closed the event channel,
	// which happens after every save of the run.
	events := drain(engine.Run(t.Context(), sess, env, agent.RunRequest{Text: runStartPrompt}))

	store.mu.Lock()
	states := slices.Clone(store.saved[sess.ID])
	store.mu.Unlock()
	if want := []session.State{session.StateRunning, session.StateRunning, session.StateCompleted}; !slices.Equal(states, want) {
		t.Errorf("saved states = %v, want %v (start, after dispatch, terminal)", states, want)
	}
	if got := typesOf(events); !slices.Equal(got, standardRunEvents) {
		t.Fatalf("event types = %v, want %v", got, standardRunEvents)
	}
}
