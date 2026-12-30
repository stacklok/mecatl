package agent_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type scriptedProfileSource struct {
	mu      sync.Mutex
	results []profileSourceResult
	calls   int
}
type profileSourceResult struct {
	entries []tool.MemoryEntry
	err     error
}

func (s *scriptedProfileSource) List(context.Context, string) ([]tool.MemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.results[min(s.calls, len(s.results)-1)]
	s.calls++
	return append([]tool.MemoryEntry(nil), r.entries...), r.err
}

// requireNoProfileOutsideTurnZero asserts the operator profile never reaches
// the system prompt layers or the persisted conversation.
func requireNoProfileOutsideTurnZero(t *testing.T, sess *session.Session, requests []port.LLMRequest, sentinels ...string) {
	t.Helper()
	for i, req := range requests {
		for _, layer := range []string{req.System.StablePrefix, req.System.VolatileSuffix} {
			if strings.Contains(layer, "operator-profile") {
				t.Fatalf("request %d: profile in system prompt: %q", i, layer)
			}
		}
	}
	for _, m := range sess.Conversation.Messages {
		for _, s := range append([]string{"operator-profile"}, sentinels...) {
			if strings.Contains(m.Text, s) {
				t.Fatalf("turn-0 fragment persisted in conversation (%q): %q", s, m.Text)
			}
		}
	}
}

func TestOperatorProfileFrozenAcrossTurns(t *testing.T) {
	first := tool.MemoryEntry{Key: "user/editor", Value: "vim"}
	second := first
	second.Value = "zed"
	src := &scriptedProfileSource{results: []profileSourceResult{{entries: []tool.MemoryEntry{first}}, {entries: []tool.MemoryEntry{second}}}}
	var requests []port.LLMRequest
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })},
		mockllm.ToolCallTurn(toolCall("c1", "Ping", `{}`)), mockllm.TextTurn("done"))
	eng := newEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t, &fakeTool{name: "Ping", exec: okExec}), Instructions: prompt.OperatorProfileAssembler{Src: src}})
	sess := session.New("profile-frozen", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	drain(eng.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "hi"}))

	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	if src.calls != 1 {
		t.Fatalf("source List calls = %d, want 1 (read once at turn 0, not per request)", src.calls)
	}
	for i, req := range requests {
		if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Text, "vim") || strings.Contains(req.Messages[0].Text, "zed") {
			t.Fatalf("request %d turn-0 fragment = %#v, want frozen vim profile", i, req.Messages)
		}
	}
	if !reflect.DeepEqual(requests[0].Messages[0], requests[1].Messages[0]) || !reflect.DeepEqual(requests[0].System, requests[1].System) {
		t.Fatalf("turn-0 prefix changed across requests:\n%#v\n%#v", requests[0], requests[1])
	}
	requireNoProfileOutsideTurnZero(t, sess, requests, "vim", "zed")
}

func TestOperatorProfileCoexistsWithMemoryIndex(t *testing.T) {
	src := &scriptedProfileSource{results: []profileSourceResult{{entries: []tool.MemoryEntry{{Key: "user/editor", Value: "zed"}}}}}
	index := &fakeIndexSrc{entries: []tool.MemoryEntry{{Key: "project/deploy", Description: "manual gate"}}}
	var request port.LLMRequest
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(got port.LLMRequest) { request = got })}, mockllm.TextTurn("done"))
	eng := newEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog(), Instructions: prompt.NewMultiAssembler(
		prompt.MemoryIndexAssembler{Src: index},
		prompt.OperatorProfileAssembler{Src: src},
	)})
	sess := session.New("profile-index", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	drain(eng.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "deploy"}))

	if len(request.Messages) < 3 || !strings.Contains(request.Messages[0].Text, "project/deploy") || !strings.Contains(request.Messages[1].Text, "zed") {
		t.Fatalf("memory-index and profile fragments not both in turn 0: %#v", request.Messages)
	}
	requireNoProfileOutsideTurnZero(t, sess, []port.LLMRequest{request}, "project/deploy", "zed")
}

func TestOperatorProfileSourceErrorIsFailSoft(t *testing.T) {
	src := &scriptedProfileSource{results: []profileSourceResult{{err: errors.New("boom")}}}
	var request port.LLMRequest
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(got port.LLMRequest) { request = got })}, mockllm.TextTurn("done"))
	eng := newEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog(), Instructions: prompt.OperatorProfileAssembler{Src: src}})
	sess := session.New("profile-fail", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	requireEndTurn(t, "profile-fail", drain(eng.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "hi"})))

	if src.calls != 1 {
		t.Fatalf("source List calls = %d, want 1", src.calls)
	}
	if len(request.Messages) != 1 || request.Messages[0].Text != "hi" {
		t.Fatalf("expected no profile fragment, got %#v", request.Messages)
	}
	requireNoProfileOutsideTurnZero(t, sess, []port.LLMRequest{request})
}
