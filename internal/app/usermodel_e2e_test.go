package app

import (
	"context"
	"encoding/json"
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
	"github.com/stacklok/mecatl/internal/adapter/memory"
)

// drainRun consumes a run's events to completion, returning the terminal result
// text. Any permission ask is auto-allowed.
func drainRun(run interface {
	Events() <-chan session.Event
	Approve(string, session.ApprovalVerdict) error
}) string {
	var final string
	for ev := range run.Events() {
		if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
			run.Approve(ev.Ask.AskID, session.VerdictAllowOnce)
		}
		if ev.Type == session.EvResult && ev.Result != nil {
			final = ev.Result.Text
		}
	}
	return final
}

// TestUserModelE2E is the headline (R8) Phase-2a proof:
//
//   - "Session A" writes a fact through the REAL RememberUser tool the catalog wires
//     (memory.NewUserModelTools over the configured user-model dir) — exercising the
//     enforced "user/" prefix, the write-time injection scan, and persistence.
//   - The same composition wiring (buildInstructionAssembler → prompt.OperatorProfileAssembler
//     over a SEPARATE memory.Store opened on the SAME dir) is wired into a main engine
//     whose provider OBSERVES the request, and a run asserts the turn-0 REQUEST carries
//     the <operator-profile-data> fence with the saved fact — proving the cross-session store
//     round-trips and the assembler injects it on a subsequent session's turn 0.
//   - A THIRD section drives the FULL composition (app.Build → server.Service) over the
//     same user-model dir and asserts the per-session engine does NOT PERSIST the fence
//     into the conversation — the composition-level ephemeral guard (a composition-only
//     re-persist regression, e.g. recordPrompt re-acquiring the fragments, would be
//     caught here even though the Build mock provider is not request-observable).
//
// The turn-0 instruction fragments are EPHEMERAL: they are prepended
// to the LLMRequest per-run, NEVER persisted into Conversation.Messages. So the proof
// is the fence on the REQUEST the provider received (observed via mockllm's request
// observer), and the test ALSO asserts it never lands in the persisted conversation
// (both at the engine layer AND through the full Service path).
//
// (The canned mock provider cannot be scripted to emit a tool call, so session A's
// WRITE is driven via the tool directly — the same tool.Execute the model would
// invoke. The agent-driven RememberUser write is covered end to end in the agent
// reviewer unit test and the adapter tool tests.)
//
// All offline: mock provider, real temp dirs.
func TestUserModelE2E(t *testing.T) {
	ctx := context.Background()

	workspace := t.TempDir()
	userModelDir := t.TempDir()

	// --- Session A's effect: write a fact through the real RememberUser tool. ----
	storeA, err := memory.New(userModelDir)
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	var remember tool.Tool
	for _, tl := range memory.NewUserModelTools(storeA) {
		if tl.Spec().Name == memory.RememberUserToolName {
			remember = tl
		}
	}
	rememberArgs, _ := json.Marshal(map[string]any{
		"key":         "comm-style",
		"value":       "Préfère 日本語 and terse, direct answers — no preamble.",
		"description": "communication style",
	})
	res, err := remember.Execute(ctx, session.NewToolCall("c1", memory.RememberUserToolName, rememberArgs), memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("RememberUser write: err=%v isError=%v content=%q", err, res.IsError, res.Content)
	}
	for _, tc := range []struct {
		name        string
		key         string
		value       string
		description string
	}{
		{name: "compound value name", key: "openrouter_api_key", value: "secretvalue0123456789abc"},
		{name: "compound description name", key: "provider", value: "openrouter", description: "aws-secret-access-key: descriptionsecret0123456789"},
	} {
		args, _ := json.Marshal(map[string]any{"key": tc.key, "value": tc.value, "description": tc.description})
		got, executeErr := remember.Execute(ctx, session.NewToolCall(session.ToolCallID("secret-"+tc.name), memory.RememberUserToolName, args), memEnvironment("/ws"))
		if executeErr != nil || !got.IsError {
			t.Fatalf("RememberUser %s: err=%v isError=%v content=%q", tc.name, executeErr, got.IsError, got.Content)
		}
	}
	benignArgs, _ := json.Marshal(map[string]any{
		"key": "token-budget", "value": "benignvalue0123456789abc", "description": "token budget identifier",
	})
	if got, executeErr := remember.Execute(ctx, session.NewToolCall("benign", memory.RememberUserToolName, benignArgs), memEnvironment("/ws")); executeErr != nil || got.IsError {
		t.Fatalf("RememberUser benign compound name: err=%v isError=%v content=%q", executeErr, got.IsError, got.Content)
	}

	// Persistence to disk: the write is durable under the dir (storeA released its
	// lock after the op). The cross-PROCESS round-trip is then proven below by the
	// SEPARATE store opened over the SAME dir.
	if _, ok, _ := storeA.Recall(ctx, "user/comm-style"); !ok {
		t.Fatalf("RememberUser did not persist to the user-model store")
	}
	if _, ok, _ := storeA.Recall(ctx, "user/token-budget"); !ok {
		t.Fatal("benign compound-name memory was not persisted")
	}
	for _, key := range []string{"user/openrouter_api_key", "user/provider"} {
		if _, ok, _ := storeA.Recall(ctx, key); ok {
			t.Fatalf("rejected compound-name secret %q was persisted", key)
		}
	}

	// --- Session B: the SAME composition wiring (buildInstructionAssembler over a
	// fresh store on the SAME dir) injected into a request-observing main engine. The
	// turn-0 REQUEST must carry the <user-model> fence with the saved fact, and the
	// fact must NOT be persisted into the conversation (ephemeral).
	storeB, err := memory.New(userModelDir)
	if err != nil {
		t.Fatalf("memory.New (session B store): %v", err)
	}
	// soulSrc + project memStore nil — isolate the user-model block (matches the old
	// NoSoul:true). The cast mirrors composition (the adapter satisfies the port).
	asm := buildInstructionAssembler(nil, nil, nil, session.InstructionTrustTierUser, nil, storeB, true, false)

	obs := &observedReq{}
	prov := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(obs.observer())}, mockllm.TextTurn("done"))
	eng := agent.NewEngine(agent.Deps{
		LLM:          prov,
		Catalog:      tool.NewCatalog(),
		Instructions: asm,
	})

	sess := session.New("sB", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 3}, time.Now())
	run := eng.Run(ctx, sess, memEnvironment("/ws"), agent.RunRequest{Text: "hello"})
	for ev := range run.Events() {
		_ = ev
	}

	// The full Unicode fact rides a frozen turn-0 InitialContext fragment, not the volatile system suffix.
	func() {
		obs.mu.Lock()
		defer obs.mu.Unlock()
		var foundInReq bool
		for _, userMessage := range obs.userMsgs {
			if strings.Contains(userMessage, "<operator-profile-data") && strings.Contains(userMessage, "comm-style") && strings.Contains(userMessage, "Préfère 日本語 and terse, direct answers — no preamble.") && strings.Contains(userMessage, "token-budget") && strings.Contains(userMessage, "benignvalue0123456789abc") {
				foundInReq = true
				break
			}
		}
		if !foundInReq {
			t.Fatalf("request turn-0 messages are missing the operator profile with the saved fact:\n%+v", obs.userMsgs)
		}
		for _, system := range obs.systems {
			if strings.Contains(system, "operator-profile-data") || strings.Contains(system, "comm-style") {
				t.Fatalf("operator profile leaked into system prompt: %q", system)
			}
		}
	}()
	// Ephemeral: the fence must NOT be persisted into the conversation.
	for _, m := range sess.Conversation.Messages {
		if strings.Contains(m.Text, "<user-model>") || strings.Contains(m.Text, "<operator-profile-data") || strings.Contains(m.Text, "Préfère 日本語") {
			t.Fatalf("operator profile must NOT be persisted into the conversation:\n%+v", messageTexts(sess.Conversation.Messages))
		}
	}

	// --- Section 3: the FULL composition (app.Build → server.Service) over the same
	// user-model dir. The composition wires the SAME OperatorProfileAssembler; after a run,
	// the per-session engine's PERSISTED conversation must carry ZERO turn-0 fragments
	// — the composition-level ephemeral guard. (The Build mock provider is not
	// request-observable, so the request-side prepend proof stays at the engine layer
	// above; here we guard the persistence side end to end through the Service.)
	built, err := buildIsolated(t, ctx, Config{
		Workspace:    workspace,
		UseMock:      true,
		UserModelDir: userModelDir,
		NoSoul:       true, // isolate the user-model block from the soul
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()

	svc := built.Service
	svcSess, err := svc.CreateSession(ctx, session.ModeDefault, defaultLimits())
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	svcRun, err := svc.StartRun(ctx, svcSess.ID, "hello")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	drainRun(svcRun)

	got, err := svc.GetSession(ctx, svcSess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	for _, m := range got.Conversation.Messages {
		if strings.Contains(m.Text, "<user-model>") || strings.Contains(m.Text, "<operator-profile-data") || strings.Contains(m.Text, "Préfère 日本語") {
			t.Fatalf("composition path persisted operator-profile data:\n%+v", messageTexts(got.Conversation.Messages))
		}
	}
}

// TestUserModelOperatorProfileFrozenAcrossTurnsAndRevokedByNoUserModel drives
// three real Builds over one durable store and one user-model dir:
//
//  1. Turn 1 freezes the operator profile into the session's turn-0
//     InitialContext (user-model provenance, user trust tier). It never rides the
//     volatile system suffix or the persisted conversation.
//  2. After the store changes, turn 2 on a reopened Build still sends the frozen
//     turn-1 fragment, byte for byte.
//  3. Reopening with NoUserModel revokes the frozen fragment from the session
//     and from the request.
func TestUserModelOperatorProfileFrozenAcrossTurnsAndRevokedByNoUserModel(t *testing.T) {
	ctx := context.Background()
	workspace, storeDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir()
	const (
		frozenFact  = "FROZEN-FACT-terse-answers"
		mutatedFact = "MUTATED-FACT-verbose-answers"
	)
	seed := func(value string) {
		t.Helper()
		store, err := memory.New(userModelDir)
		if err != nil {
			t.Fatalf("memory.New: %v", err)
		}
		var current tool.MemoryCurrent
		if rec, ok, err := store.Inspect(ctx, "user/comm-style"); err != nil {
			t.Fatalf("inspect user fact: %v", err)
		} else if ok {
			current = tool.MemoryCurrent{Exists: true, Version: rec.Current.Version}
		}
		if _, err := store.Remember(ctx, tool.MemoryEntry{Key: "user/comm-style", Value: value, Description: "communication style"}, current); err != nil {
			t.Fatalf("seed user fact: %v", err)
		}
	}
	profileMessages := func(msgs []session.Message) []string {
		var out []string
		for _, m := range msgs {
			if strings.Contains(m.Text, "<operator-profile-data") {
				out = append(out, m.Text)
			}
		}
		return out
	}
	frozenFragments := func(sess *session.Session) []session.InitialContextFragment {
		var out []session.InitialContextFragment
		for _, f := range sess.InitialContext().Fragments {
			if f.Meta.Provenance == prompt.InstructionProvenanceUserModel {
				out = append(out, f)
			}
		}
		return out
	}
	// turn builds over the shared store, runs one prompt, and returns the
	// requests the model saw plus the reopened persisted session.
	turn := func(cfg Config, id session.SessionID, text string) (session.SessionID, []port.LLMRequest, *session.Session) {
		t.Helper()
		var (
			mu       sync.Mutex
			requests []port.LLMRequest
		)
		cfg.Workspace, cfg.StoreDir, cfg.UserModelDir, cfg.NoSoul, cfg.UseMock = workspace, storeDir, userModelDir, true, true
		cfg.MockProvider = mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) {
			mu.Lock()
			defer mu.Unlock()
			requests = append(requests, r)
		})}, mockllm.TextTurn("done"))
		built, err := buildIsolated(t, ctx, cfg)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()
		if id == "" {
			created, err := built.Service.CreateSession(ctx, session.ModeDefault, defaultLimits())
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			id = created.ID
		}
		run, err := built.Service.StartRun(ctx, id, text)
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		drainRun(run)
		built.Service.Persist(ctx, id)
		built.Service.FinishRun(id, run)
		got, err := built.Service.GetSession(ctx, id)
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		return id, append([]port.LLMRequest(nil), requests...), got
	}

	// Turn 1: freeze.
	seed(frozenFact)
	id, reqs1, sess1 := turn(Config{}, "", "turn one")
	frags := frozenFragments(sess1)
	if len(frags) != 1 || frags[0].Meta.TrustTier != session.InstructionTrustTierUser || !strings.Contains(frags[0].Text, frozenFact) {
		t.Fatalf("turn 1 InitialContext user-model fragments = %+v, want one user-tier fragment with %q", frags, frozenFact)
	}
	frozenText := frags[0].Text
	if len(reqs1) == 0 {
		t.Fatal("turn 1 sent no request")
	}
	for i, r := range reqs1 {
		if got := profileMessages(r.Messages); len(got) != 1 || got[0] != frozenText {
			t.Fatalf("turn 1 request %d profile messages = %q, want exactly the frozen fragment", i, got)
		}
		if suffix := r.System.VolatileSuffix; strings.Contains(suffix, "<operator-profile-data") || strings.Contains(suffix, frozenFact) {
			t.Fatalf("turn 1 request %d leaked the profile into the volatile suffix: %q", i, suffix)
		}
	}
	if got := profileMessages(sess1.Conversation.Messages); len(got) != 0 || strings.Contains(strings.Join(messageTexts(sess1.Conversation.Messages), "\n"), frozenFact) {
		t.Fatalf("operator profile persisted into the conversation: %q", messageTexts(sess1.Conversation.Messages))
	}

	// Turn 2: the store changed, the frozen fragment must not.
	seed(mutatedFact)
	_, reqs2, sess2 := turn(Config{}, id, "turn two")
	if len(reqs2) == 0 {
		t.Fatal("turn 2 sent no request")
	}
	for i, r := range reqs2 {
		if got := profileMessages(r.Messages); len(got) != 1 || got[0] != frozenText {
			t.Fatalf("turn 2 request %d profile messages = %q, want the byte-identical frozen turn-1 fragment", i, got)
		}
		if strings.Contains(r.System.Render(), mutatedFact) {
			t.Fatalf("turn 2 request %d carries the mutated fact in the system prompt", i)
		}
	}
	if got := frozenFragments(sess2); len(got) != 1 || got[0].Text != frozenText {
		t.Fatalf("turn 2 persisted fragments = %+v, want the frozen turn-1 text", got)
	}

	// Turn 3: NoUserModel revokes the frozen fragment.
	_, reqs3, sess3 := turn(Config{NoUserModel: true}, id, "turn three")
	if len(reqs3) == 0 {
		t.Fatal("turn 3 sent no request")
	}
	for i, r := range reqs3 {
		for _, m := range r.Messages {
			if strings.Contains(m.Text, "<operator-profile-data") || strings.Contains(m.Text, frozenFact) || strings.Contains(m.Text, mutatedFact) {
				t.Fatalf("turn 3 request %d still carries the revoked profile: %q", i, m.Text)
			}
		}
		if got := r.System.Render(); strings.Contains(got, frozenFact) || strings.Contains(got, mutatedFact) {
			t.Fatalf("turn 3 request %d carries a user fact in the system prompt", i)
		}
	}
	if got := frozenFragments(sess3); len(got) != 0 {
		t.Fatalf("turn 3 InitialContext still has user-model fragments after NoUserModel: %+v", got)
	}
}

func messageTexts(msgs []session.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role)+": "+m.Text)
	}
	return out
}
