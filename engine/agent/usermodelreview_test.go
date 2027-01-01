package agent_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/learning"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// nilReviewStore is the minimal port.SessionStore stand-in for the nil-args
// guard below. The full reviewer behavior (R10: load-but-never-reopen, the fact
// landing in the real user-model store) is integration-tested next to the
// memory adapter in internal/adapter/memory.
type nilReviewStore struct{}

func (nilReviewStore) Load(context.Context, session.SessionID) (*session.Session, error) {
	return nil, nil
}

func (nilReviewStore) Save(context.Context, *session.Session) error { return nil }

// TestNewUserModelReviewerNilArgsPanic guards the composition-root contract.
func TestNewUserModelReviewerNilArgsPanic(t *testing.T) {
	t.Run("nil store", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Error("nil store should panic")
			}
		}()
		_ = agent.NewUserModelReviewer(nil, newEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog()}))
	})
	t.Run("nil engine", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Error("nil engine should panic")
			}
		}()
		_ = agent.NewUserModelReviewer(nilReviewStore{}, nil)
	})
	t.Run("observer nil engine", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Error("nil engine should panic")
			}
		}()
		_ = agent.NewUserModelObserver(nil)
	})
}

func TestUserModelObserverNeedsNoSessionStore(t *testing.T) {
	llm := mockllm.New(mockllm.TextTurn("done"))
	reviewer := agent.NewUserModelObserver(newEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog()}))
	if err := reviewer.Observe(context.Background(), learning.NewTrajectory(
		"completed", "/workspace", session.StopEndTurn, session.Usage{},
		[]session.Message{session.NewUserMessage("I prefer concise answers")},
	)); err != nil {
		t.Fatalf("Observe without SessionStore: %v", err)
	}
	if llm.Calls() != 1 {
		t.Fatalf("reviewer calls = %d, want 1", llm.Calls())
	}
	if err := reviewer.Review(context.Background(), "completed"); err == nil || !strings.Contains(err.Error(), "requires a SessionStore") {
		t.Fatalf("legacy Review error = %v, want documented SessionStore requirement", err)
	}
}

func TestUserModelObserverSkipsHarnessAndProjectInstructionMessages(t *testing.T) {
	instr := session.NewUserMessage(`<project-instructions path="engine/AGENTS.md" scope="engine">REPO-SECRET-PREFERENCE</project-instructions>`)
	instr.UserPromptProvenance = session.UserPromptProvenanceHarness
	instr.Instruction = &session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
		File:           "engine/AGENTS.md",
	}
	notice := session.NewUserMessage("Project instructions: further scopes omitted (content budget exhausted).")
	notice.UserPromptProvenance = session.UserPromptProvenanceHarness
	notice.Instruction = &session.InstructionMeta{NoticeKind: session.InstructionNoticeContentBudget}
	scheduled := session.NewUserMessage("SCHEDULED-HARNESS-DELIVERY")
	scheduled.UserPromptProvenance = session.UserPromptProvenanceHarness
	principal := session.NewUserMessage("I prefer concise answers")
	principal.UserPromptProvenance = session.UserPromptProvenancePrincipal

	t.Run("excludes harness and non-genuine messages from transcript", func(t *testing.T) {
		var observed []port.LLMRequest
		llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
			observed = append(observed, req)
		})}, mockllm.TextTurn("done"))
		reviewer := agent.NewUserModelObserver(newEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog()}))
		if err := reviewer.Observe(context.Background(), learning.NewTrajectory(
			"mixed", "/workspace", session.StopEndTurn, session.Usage{},
			[]session.Message{
				instr,
				notice,
				scheduled,
				session.NewUserMessage(session.CompactionSummaryMarker + "\nOLD-SUMMARY"),
				session.NewUserMessage(session.NoProgressNudgeText),
				principal,
				session.NewUserMessage("Legacy genuine prompt"),
				{Role: session.RoleAssistant, Text: "Understood."},
			},
		)); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		if llm.Calls() != 1 || len(observed) != 1 {
			t.Fatalf("reviewer calls = %d observed = %d, want 1", llm.Calls(), len(observed))
		}
		var promptText string
		for _, m := range observed[0].Messages {
			promptText += m.Text
		}
		for _, forbidden := range []string{"REPO-SECRET-PREFERENCE", "further scopes omitted", "SCHEDULED-HARNESS-DELIVERY", "OLD-SUMMARY", session.NoProgressNudgeText} {
			if strings.Contains(promptText, forbidden) {
				t.Fatalf("transcript leaked non-operator text %q:\n%s", forbidden, promptText)
			}
		}
		for _, want := range []string{"operator: I prefer concise answers", "operator: Legacy genuine prompt", "agent: Understood."} {
			if !strings.Contains(promptText, want) {
				t.Fatalf("transcript missing %q:\n%s", want, promptText)
			}
		}
	})

	t.Run("harness-only transcript is a no-op", func(t *testing.T) {
		llm := mockllm.New(mockllm.TextTurn("done"))
		reviewer := agent.NewUserModelObserver(newEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog()}))
		if err := reviewer.Observe(context.Background(), learning.NewTrajectory(
			"harness-only", "/workspace", session.StopEndTurn, session.Usage{},
			[]session.Message{instr, notice, scheduled},
		)); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		if llm.Calls() != 0 {
			t.Fatalf("reviewer calls = %d, want 0 for harness-only history", llm.Calls())
		}
	})
}
