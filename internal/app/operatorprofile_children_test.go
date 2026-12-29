package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memmemory"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/memory"
)

func rememberProfile(ctx context.Context, t *testing.T, store tool.MemoryStore, entry tool.MemoryEntry) {
	t.Helper()
	current, found, err := store.Inspect(ctx, entry.Key)
	if err != nil {
		t.Fatal(err)
	}
	expected := tool.MemoryCurrent{Exists: found}
	if found {
		expected.Version = current.Current.Version
	}
	if _, err := store.Remember(ctx, entry, expected); err != nil {
		t.Fatal(err)
	}
}

func TestUserFacingChildRolesInjectFrozenTurnZeroOperatorProfile(t *testing.T) {
	for _, role := range []string{"task", "parallel", "member:lead"} {
		t.Run(role, func(t *testing.T) {
			store := memmemory.New()
			rememberProfile(context.Background(), t, store, tool.MemoryEntry{Key: "user/output/language", Value: "Prefer French by default."})
			var requests []port.LLMRequest
			provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { requests = append(requests, req) })}, mockllm.TextTurn("done"), mockllm.TextTurn("done"))
			cfg := Config{Model: "m", operatorProfileSource: store}
			eng := newChildEngineForProvider(cfg, role, provider, testProviderModel("m"), fixedDefaultWindow, tool.NewCatalog(), prompt.Config{})

			runChildProfileTurn(t, eng, "child-1", "Answer in English, exactly.")
			rememberProfile(context.Background(), t, store, tool.MemoryEntry{Key: "user/output/language", Value: "Prefer Japanese by default."})
			runChildProfileTurn(t, eng, "child-2", "Keep this prompt verbatim.")
			if len(requests) != 2 || len(requests[0].Messages) < 2 || len(requests[1].Messages) < 2 {
				t.Fatalf("unexpected child requests: %#v", requests)
			}
			if !strings.Contains(requests[0].Messages[0].Text, "Prefer French") || !strings.Contains(requests[1].Messages[0].Text, "Prefer Japanese") {
				t.Fatalf("fresh child sessions did not load turn-0 operator profile: %#v", requests)
			}
			if strings.Contains(requests[0].System.VolatileSuffix, "operator-profile-data") || strings.Contains(requests[1].System.VolatileSuffix, "operator-profile-data") {
				t.Fatalf("operator profile leaked into System.VolatileSuffix: %#v", requests)
			}
			if got := requests[0].Messages[len(requests[0].Messages)-1]; got.Role != session.RoleUser || got.Text != "Answer in English, exactly." {
				t.Fatalf("genuine user prompt lost final-message precedence: %+v", got)
			}
		})
	}
}

func TestSpecialistNameContainingJudgeRetainsHarnessContext(t *testing.T) {
	store := memmemory.New()
	rememberProfile(context.Background(), t, store, tool.MemoryEntry{Key: "user/editor", Value: "helix"})
	cfg := Config{
		Model:                 "m",
		operatorProfileSource: store,
		harnessInstructions:   hcAssembler("SPECIALIST-CONTEXT"),
	}
	provider := mockllm.New(mockllm.TextTurn("done"))
	deps := childEngineDepsForProvider(cfg, "task:review-judge", provider, testProviderModel("m"), fixedDefaultWindow, tool.NewCatalog(), prompt.Config{}, nil)
	if deps.Instructions == nil {
		t.Fatal("ordinary named specialist lost harness instructions")
	}
	rendered, err := prompt.AssembleInitial(context.Background(), deps.Instructions, &session.InstructionSnapshot{}, 65536)
	if err != nil {
		t.Fatalf("AssembleInitial: %v", err)
	}
	var joined strings.Builder
	for _, r := range rendered {
		joined.WriteString(r.Text)
	}
	if !strings.Contains(joined.String(), "SPECIALIST-CONTEXT") || !strings.Contains(joined.String(), "helix") {
		t.Fatalf("ordinary named specialist missing context or operator profile: %q", joined.String())
	}

	judge := childEngineDepsForProvider(cfg, "parallel-judge", provider, testProviderModel("m"), fixedDefaultWindow, tool.NewCatalog(), prompt.Config{}, nil)
	if judge.OperatorProfileSource != nil || judge.Instructions != nil {
		t.Fatal("internal parallel judge inherited user-facing context")
	}
}

func TestInternalPurposeChildRolesExcludeOperatorProfile(t *testing.T) {
	store := memmemory.New()
	cfg := Config{Model: "m", operatorProfileSource: store, harnessInstructions: hcAssembler("INTERNAL-ROLE-MUST-NOT-SEE")}
	provider := mockllm.New()
	for _, role := range []string{"guardrail-reviewer", "model-router", "parallel-judge", "ask-reviewer", "usermodel-review"} {
		if got := childOperatorProfileSource(cfg, role); got != nil {
			t.Errorf("internal role %q inherited operator profile", role)
		}
		deps := childEngineDepsForProvider(cfg, role, provider, testProviderModel("m"), fixedDefaultWindow, tool.NewCatalog(), prompt.Config{}, nil)
		if deps.Instructions != nil {
			t.Errorf("internal role %q inherited harness instructions", role)
		}
	}
}

func TestOperatorProfileSourceIsCallerScoped(t *testing.T) {
	store := memory.NewCallerStore(memmemory.New(), false)
	alice := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "issuer", Subject: "alice"})
	bob := session.WithPrincipal(context.Background(), &session.Principal{Issuer: "issuer", Subject: "bob"})
	rememberProfile(alice, t, store, tool.MemoryEntry{Key: "user/preference", Value: "alice-profile"})
	rememberProfile(bob, t, store, tool.MemoryEntry{Key: "user/preference", Value: "bob-profile"})

	var requests []port.LLMRequest
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { requests = append(requests, req) })}, mockllm.TextTurn("done"), mockllm.TextTurn("done"))
	eng := agent.NewEngine(agent.Deps{LLM: provider, Catalog: tool.NewCatalog(), Instructions: prompt.OperatorProfileAssembler{Src: store}})
	for i, ctx := range []context.Context{alice, bob} {
		sess := session.New(session.SessionID(fmt.Sprintf("profile-%d", i)), session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 2}, time.Unix(0, 0))
		for range eng.Run(ctx, sess, memEnvironment("/ws"), agent.RunRequest{Text: "hello"}).Events() {
		}
	}
	if len(requests) != 2 || len(requests[0].Messages) < 2 || len(requests[1].Messages) < 2 ||
		!strings.Contains(requests[0].Messages[0].Text, "alice-profile") || strings.Contains(requests[0].Messages[0].Text, "bob-profile") ||
		!strings.Contains(requests[1].Messages[0].Text, "bob-profile") || strings.Contains(requests[1].Messages[0].Text, "alice-profile") {
		t.Fatalf("caller profiles crossed boundaries: %#v", requests)
	}
}

func runChildProfileTurn(t *testing.T, eng *agent.Engine, id, text string) {
	t.Helper()
	sess := session.New(session.SessionID(id), session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 2}, time.Unix(0, 0))
	run := eng.Run(context.Background(), sess, memEnvironment("/ws"), agent.RunRequest{Text: text})
	for range run.Events() {
	}
	for _, message := range sess.Conversation.Messages {
		if strings.Contains(message.Text, "operator-profile-data") {
			t.Fatalf("operator profile persisted in child history: %+v", message)
		}
	}
}
