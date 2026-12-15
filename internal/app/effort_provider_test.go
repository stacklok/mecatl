package app

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memmemory"
	"github.com/stacklok/mecatl/engine/adapter/memproposal"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/nofs"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/learning"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
)

// adapterRecorder records each adapter an entry builds, as "<provider>:<effort>".
type adapterRecorder struct {
	mu    sync.Mutex
	built []string
}

func (r *adapterRecorder) adapter(pid, effort string) port.LLMProvider {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.built = append(r.built, pid+":"+effort)
	return mockllm.New(mockllm.TextTurn(pid + ":" + effort))
}

// twoProviderEffortRegistry builds an OpenAI and an Anthropic entry the way
// buildProviderRegistry does: each shared provider is an effortProvider at the
// operator default over its own Auto adapter.
func twoProviderEffortRegistry(operatorEffort string) (*providerRegistry, *adapterRecorder) {
	rec := &adapterRecorder{}
	reg := &providerRegistry{entries: map[string]providerEntry{}, defaultID: providerOpenAI, meta: newMetadataFixture()}
	for _, pid := range []string{providerOpenAI, providerAnthropic} {
		entry := providerEntry{id: pid, available: true, defaultEffort: operatorEffort,
			remint: func(effort string, _ port.ProviderCapabilities) port.LLMProvider { return rec.adapter(pid, effort) }}
		if pid == providerAnthropic {
			entry.protocol = protocolAnthropicMessages
		}
		entry.provider = reg.newEffortProvider(entry, "", operatorEffort, newEffortAdapters(rec.adapter(pid, ""), func(effort string) port.LLMProvider {
			return entry.remint(effort, port.ProviderCapabilities{})
		}))
		reg.entries[pid] = entry
	}
	return reg, rec
}

func sharedEffort(reg *providerRegistry, pid string) *effortProvider {
	return reg.entries[pid].provider.(*effortProvider)
}

// sessionEffortProvider wraps pid's shared adapters at requested, as a session does.
func sessionEffortProvider(reg *providerRegistry, pid, model, requested string) *effortProvider {
	return reg.newEffortProvider(reg.entries[pid], model, requested, sharedEffort(reg, pid).adapters)
}

func TestEffortStreamUsesTheAppliedAdapter(t *testing.T) {
	reg, rec := twoProviderEffortRegistry("")
	sessionProvider := sessionEffortProvider(reg, providerOpenAI, "gpt-5", "high")
	if _, err := sessionProvider.Stream(context.Background(), port.LLMRequest{}); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	// gpt-5 lists high in the catalog, and a request naming no model is checked
	// against the session's model.
	if want := []string{"openai:", "anthropic:", "openai:high"}; !slices.Equal(rec.built, want) {
		t.Fatalf("adapters built = %q, want %q", rec.built, want)
	}
	if _, err := sessionProvider.Stream(context.Background(), port.LLMRequest{Model: "gpt-5"}); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(rec.built) != 3 {
		t.Fatalf("a level's adapter was built twice: %q", rec.built)
	}
}

// TestEffortChangeWarnsOnce: a level a model doesn't accept is lowered to one it
// lists, or dropped when it lists none below it, and warned once per session and
// model.
func TestEffortChangeWarnsOnce(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	diag := &recordingDiag{}
	reg.diag, sharedEffort(reg, providerAnthropic).diag = diag, diag
	reg.meta.setMetadataFixture(map[string][]modelEntry{providerOpenAI: {
		{ID: "no-effort", Effort: knownEffortLevels(nil)},
		{ID: "low-only", Effort: knownEffortLevels([]string{effortLow})},
	}})
	ctx := context.Background()
	sessionProvider := sessionEffortProvider(reg, providerOpenAI, "no-effort", effortHigh)
	for range 3 {
		if got := sessionProvider.appliedFor(ctx, "no-effort"); got != "" {
			t.Fatalf("applied = %q, want none", got)
		}
	}
	if got := sessionProvider.appliedFor(ctx, "low-only"); got != effortLow {
		t.Fatalf("applied = %q, want low, the highest level it lists below high", got)
	}
	if !diag.has("lists no effort level at or below the requested one") || !diag.has("doesn't accept the requested level") {
		t.Fatalf("WARNs don't say the level was dropped and lowered: %v", diag.messages())
	}
	if n := countMessages(diag, "reasoning-effort: the model"); n != 2 {
		t.Fatalf("effort WARNs = %d, want one per model: %v", n, diag.messages())
	}
	// Children that inherit the session's level share its narration, however many
	// child engines are built.
	for range 3 {
		child := inheritEffort(sessionProvider, sharedEffort(reg, providerAnthropic)).(*effortProvider)
		if got := child.appliedFor(ctx, "claude-haiku-4-5"); got != "" { // the catalog lists no effort
			t.Fatalf("child applied = %q, want none", got)
		}
	}
	if n := countMessages(diag, "reasoning-effort: the model"); n != 3 {
		t.Fatalf("effort WARNs = %d after three inheriting children, want one more", n)
	}
	other := sessionProvider.requesting(effortHigh, &sync.Map{})
	other.appliedFor(ctx, "no-effort")
	if n := countMessages(diag, "reasoning-effort: the model"); n != 4 {
		t.Fatalf("another session's change was not narrated: %d WARNs", n)
	}
}

// TestEffortChatCompletionsDropNamesTheSetting: a Chat Completions model nothing
// knows the levels of gets no effort, and both the per-request and the startup
// warning name models.effort_levels.
func TestEffortChatCompletionsDropNamesTheSetting(t *testing.T) {
	ctx := context.Background()
	reg, _ := twoProviderEffortRegistry("")
	entry := reg.entries[providerOpenAI]
	entry.protocol = protocolOpenAIChatCompletions
	reg.entries[providerOpenAI] = entry
	diag := &recordingDiag{}
	reg.diag = diag
	if got := sessionEffortProvider(reg, providerOpenAI, "chat-model", effortHigh).appliedFor(ctx, "chat-model"); got != "" {
		t.Fatalf("applied = %q, want none", got)
	}
	if !diag.has("the model is on Chat Completions and models.effort_levels doesn't list it") {
		t.Fatalf("drop WARN doesn't name the setting: %v", diag.messages())
	}
	reg.defaultID, reg.defaultModel = providerOpenAI, "chat-model"
	warnOperatorEffortNotAccepted(ctx, reg, effortHigh)
	if !diag.has("the default model is on Chat Completions and models.effort_levels doesn't list it") {
		t.Fatalf("startup WARN doesn't name the setting: %v", diag.messages())
	}
}

// TestProviderEffortLevels pins the provider rules every effort decision reads:
// the mock never sends effort; a Chat Completions model needs known levels; an
// unknown model on a capped provider gets at most high; anything else unknown
// fails open.
func TestProviderEffortLevels(t *testing.T) {
	remint := func(string, port.ProviderCapabilities) port.LLMProvider { return mockllm.New() }
	unknown := effortLevelsResolution{source: effortLevelsUnknown}
	listed := effortLevelsResolution{knownEffortLevels([]string{effortHigh}), effortLevelsFromLive}
	responses := providerEntry{remint: remint, protocol: protocolOpenAIResponses}
	chat := providerEntry{remint: remint, protocol: protocolOpenAIChatCompletions}
	for _, tc := range []struct {
		name, pid string
		entry     providerEntry
		found     bool
		own       effortLevelsResolution
		source    effortLevelsSource
		applied   string
	}{
		{"unknown fails open", "gateway", responses, true, unknown, effortLevelsUnknown, effortMax},
		{"unregistered provider fails open", "gone", providerEntry{}, false, unknown, effortLevelsUnknown, effortMax},
		{"Chat Completions needs known levels", "opencode", chat, true, unknown, effortLevelsNotConfigured, ""},
		{"Chat Completions listing that publishes levels", "opencode", chat, true, listed, effortLevelsFromLive, effortHigh},
		{"the mock never sends effort", providerMock, providerEntry{}, true, listed, effortLevelsNotSent, ""},
		{"unknown on OpenAI is capped at high", providerOpenAI, responses, true, unknown, effortLevelsCapped, effortHigh},
		{"unknown on the ToolHive gateway is capped at high", providerToolhive, responses, true, unknown, effortLevelsCapped, effortHigh},
		{"unknown on OpenRouter is capped at high", providerOpenRouter, responses, true, unknown, effortLevelsCapped, effortHigh},
		{"unknown on Codex is capped at high", providerOpenAICodex, responses, true, unknown, effortLevelsCapped, effortHigh},
		{"a capped provider's listed levels decide", providerOpenAI, responses, true, effortLevelsResolution{knownEffortLevels([]string{effortMax}), effortLevelsFromLive}, effortLevelsFromLive, effortMax},
	} {
		got := providerEffortLevels(tc.pid, tc.entry, tc.found, tc.own)
		if applied := appliedEffort(effortMax, got.effortLevels); got.source != tc.source || applied != tc.applied {
			t.Errorf("%s: source=%q applied=%q, want %q and %q", tc.name, got.source, applied, tc.source, tc.applied)
		}
	}
}

func TestAppliedEffort(t *testing.T) {
	listed := knownEffortLevels([]string{effortLow, effortHigh})
	for _, tc := range []struct {
		name, requested string
		levels          effortLevels
		want            string
	}{
		{"auto sends nothing", "", listed, ""},
		{"listed level", effortHigh, listed, effortHigh},
		{"above every listed level", effortMax, listed, effortHigh},
		{"between listed levels", effortMedium, listed, effortLow},
		{"below every listed level", effortLow, knownEffortLevels([]string{effortMedium, effortHigh}), ""},
		{"known none", effortHigh, knownEffortLevels(nil), ""},
		{"unknown fails open", effortMax, effortLevels{}, effortMax},
	} {
		if got := appliedEffort(tc.requested, tc.levels); got != tc.want {
			t.Errorf("%s: appliedEffort = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestEffortCrossProviderSubagentInherits: a child's model and effort travel
// together as a unit. Inheriting the parent's model inherits the session's
// provider and effort; selecting a different model without an alias effort
// runs at Auto; selecting a cross-provider alias with an effort runs at that
// effort (checked against its own model) while sharing the entry's adapters
// and leaving the shared entry at the operator default.
func TestEffortCrossProviderSubagentInherits(t *testing.T) {
	ctx := context.Background()
	reg, _ := twoProviderEffortRegistry(effortHigh)
	parent := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortMax)

	// Inheriting the parent's model inherits the full (provider, model, effort) tuple.
	inherited, pid, _, _ := resolveChildProvider(Config{}, reg, agents.AgentDef{}, parent, providerOpenAI, "gpt-5")
	if pid != providerOpenAI || inherited != port.LLMProvider(parent) {
		t.Fatalf("model-inheriting child = %T on %q, want parent session provider on %q", inherited, pid, providerOpenAI)
	}

	// Selecting a model without an alias effort resolves to Auto on both same- and cross-provider targets.
	sameNoEffort, _, _, _ := resolveChildProvider(Config{}, reg, agents.AgentDef{Model: "o3-mini"}, parent, providerOpenAI, "gpt-5")
	if got := sameNoEffort.(*effortProvider).requested; got != "" {
		t.Errorf("same-provider child selecting o3-mini without effort requests %q, want Auto", got)
	}
	crossNoEffort, pid, _, _ := resolveChildProvider(Config{}, reg, agents.AgentDef{Provider: providerAnthropic, Model: "claude-opus-4-7"}, parent, providerOpenAI, "gpt-5")
	if pid != providerAnthropic || crossNoEffort.(*effortProvider).requested != "" {
		t.Fatalf("cross-provider child without effort = on %q requesting %q, want Anthropic at Auto", pid, crossNoEffort.(*effortProvider).requested)
	}

	// Selecting a cross-provider alias with effort runs at that effort and shares adapters.
	cfg := Config{ModelAliasTargets: ModelAliases{
		"opus-max": {ProviderID: providerAnthropic, Model: "claude-opus-4-7", Effort: effortMax},
	}}
	child, pid, _, _ := resolveChildProvider(cfg, reg, agents.AgentDef{Model: "opus-max"}, parent, providerOpenAI, "gpt-5")
	wrapped, ok := child.(*effortProvider)
	if !ok || pid != providerAnthropic || wrapped.requested != effortMax {
		t.Fatalf("child = %T on %q requesting %q, want an Anthropic effortProvider requesting max", child, pid, wrapped.requested)
	}
	if got := wrapped.appliedFor(ctx, "claude-opus-4-7"); got != effortMax {
		t.Errorf("claude-opus-4-7 applied = %q, want max", got)
	}
	if got := wrapped.appliedFor(ctx, "claude-opus-4-5"); got != effortHigh {
		t.Errorf("claude-opus-4-5 applied = %q, want high (lists low, medium, high)", got)
	}
	if got := sharedEffort(reg, providerAnthropic).requested; got != effortHigh {
		t.Errorf("shared Anthropic entry requests %q, want the operator default high", got)
	}
	if wrapped.adapters != sharedEffort(reg, providerAnthropic).adapters {
		t.Error("the child does not share the entry's adapters")
	}

	autoParent := sessionEffortProvider(reg, providerOpenAI, "gpt-5", "")
	autoChild, _, _, _ := resolveChildProvider(Config{}, reg, agents.AgentDef{}, autoParent, providerOpenAI, "gpt-5")
	if got := autoChild.(*effortProvider).requested; got != "" {
		t.Errorf("child of an Auto session requests %q, want Auto", got)
	}
}

// TestEffortHousekeepingAtAuto verifies that housekeeping callers — compaction,
// unconfigured/plain slots, the guardrail checker, the ask reviewer, dream
// consolidation, the router classifier, user-model review, and reflection — run
// at Auto even when the operator default or session requests a non-Auto effort.
// (Attempt recovery is additionally covered by TestAttemptRecoveryRoutesThroughReflectionSlotEffort.)
func TestEffortHousekeepingAtAuto(t *testing.T) {
	reg, _ := twoProviderEffortRegistry(effortMax)
	sessionProvider := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortMax)
	openAIAuto := sharedEffort(reg, providerOpenAI).adapters.at("")
	anthropicAuto := sharedEffort(reg, providerAnthropic).adapters.at("")
	if atAuto(sessionProvider) != openAIAuto {
		t.Fatal("atAuto did not return the Auto adapter")
	}
	if plain := mockllm.New(); atAuto(plain) != port.LLMProvider(plain) {
		t.Fatal("atAuto changed a provider that isn't effort-wrapped")
	}

	aliases := ModelAliases{"small": {Model: "gpt-5-mini"}, "other": {ProviderID: providerAnthropic, Model: "claude-haiku-4-5"}}
	for _, tc := range []struct {
		name string
		slot string
		want port.LLMProvider
	}{
		{"unconfigured slot", "", openAIAuto},
		{"same-provider slot", "small", openAIAuto},
		{"other-provider slot", "other", anthropicAuto},
	} {
		cfg := Config{ModelAliasTargets: aliases, ModelSlots: map[string]string{}}
		if tc.slot != "" {
			cfg.ModelSlots[slotCompaction] = tc.slot
		}
		if got, _, _, _ := resolveAuxiliarySlotTarget(cfg, reg, slotCompaction, sessionProvider, providerOpenAI, "gpt-5"); got != tc.want {
			t.Errorf("%s: slot provider is not the Auto adapter", tc.name)
		}
	}

	cfg := Config{Compaction: "cascade", modelProviderRegistry: reg}
	deps := engineDepsForProvider(cfg, sessionProvider, session.ProviderModelID{ProviderID: providerOpenAI, ModelID: "gpt-5"}, func() int { return 128000 },
		memstore.New(), permpolicy.NewPolicy(nil, nil), hookexec.New(nil), nil, prompt.NewMultiAssembler())
	if deps.LLM != port.LLMProvider(sessionProvider) {
		t.Error("the main engine lost the session's effort provider")
	}
	if compactor, ok := deps.Compactor.(agent.CascadeCompactor); !ok || compactor.LLM != openAIAuto {
		t.Errorf("compactor = %T, want a cascade compactor on the Auto adapter", deps.Compactor)
	}

	guard := Config{guardrailConfigured: true, guardrailProviderID: providerAnthropic, guardrailModel: "claude-haiku-4-5"}
	if deps, ok := guardrailsCheckerDeps(guard, reg, sessionProvider, providerOpenAI, ""); !ok || deps.LLM != anthropicAuto {
		t.Errorf("guardrail checker deps ok=%v, want the Anthropic Auto adapter", ok)
	}
	if deps, ok := askAdjudicatorDeps(Config{SubagentAskReviewerModel: "small", ModelAliasTargets: aliases}, reg, sessionProvider, providerOpenAI, "gpt-5"); !ok || deps.LLM != openAIAuto {
		t.Errorf("ask reviewer deps ok=%v, want the OpenAI Auto adapter", ok)
	}

	t.Run("dream consolidation", func(t *testing.T) {
		ctx := context.Background()
		recReg, rec := recordingTwoProviderEffortRegistry(effortXHigh, `{"exact_duplicates":[],"synthesized_replacements":[]}`)
		shared := recReg.entries[providerOpenAI].provider

		catCfg := isolateConfig(t, Config{
			Workspace: t.TempDir(), MemoryDir: t.TempDir(), UserModelDir: t.TempDir(),
			Model: "gpt-5", NoSoul: true, NoShell: true, WebSearchOff: true,
		})
		_, assets, _, _, closeCat, err := buildCatalog(ctx, catCfg, recReg, shared, hookexec.New(nil), nil, memstore.New(), nil)
		if err != nil {
			t.Fatalf("buildCatalog: %v", err)
		}
		t.Cleanup(closeCat)
		if assets.memoryDream == nil || assets.userModelDream == nil {
			t.Fatalf("dream consolidators = (%v, %v), want both non-nil", assets.memoryDream, assets.userModelDream)
		}

		for i := range 2 {
			if _, err := assets.memStore.Remember(ctx, tool.MemoryEntry{
				Key: fmt.Sprintf("proj/fact-%d", i), Value: fmt.Sprintf("project fact %d", i), Description: "fact",
			}, tool.MemoryCurrent{}); err != nil {
				t.Fatalf("save project memory: %v", err)
			}
			if _, err := assets.userModelStore.Remember(ctx, tool.MemoryEntry{
				Key: fmt.Sprintf("user/pref-%d", i), Value: fmt.Sprintf("user preference %d", i), Description: "pref",
			}, tool.MemoryCurrent{}); err != nil {
				t.Fatalf("save user memory: %v", err)
			}
		}

		rec.reset()
		if _, err := assets.memoryDream.GenerateManualPlan(ctx); err != nil {
			t.Fatalf("memoryDream.GenerateManualPlan: %v", err)
		}
		if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
			t.Fatalf("memoryDream calls = %+v, want 1 call at Auto (empty effort)", calls)
		}

		rec.reset()
		if _, err := assets.userModelDream.GenerateManualPlan(ctx); err != nil {
			t.Fatalf("userModelDream.GenerateManualPlan: %v", err)
		}
		if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
			t.Fatalf("userModelDream calls = %+v, want 1 call at Auto (empty effort)", calls)
		}

		// Also cover startUserModelConsolidation directly.
		rec.reset()
		directStore := memmemory.New()
		for i := range 5 {
			if _, err := directStore.Remember(ctx, tool.MemoryEntry{
				Key: fmt.Sprintf("user/direct-%d", i), Value: fmt.Sprintf("direct pref %d", i), Description: "pref",
			}, tool.MemoryCurrent{}); err != nil {
				t.Fatalf("save direct user memory: %v", err)
			}
		}
		consCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if !startUserModelConsolidation(consCtx, Config{Model: "gpt-5", UserModelConsolidateInterval: 5 * time.Millisecond}, directStore, shared) {
			t.Fatal("startUserModelConsolidation did not start")
		}
		deadline := time.Now().Add(2 * time.Second)
		for len(rec.snapshot()) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		if calls := rec.snapshot(); len(calls) == 0 || calls[0].effort != "" {
			t.Fatalf("startUserModelConsolidation calls = %+v, want >=1 call at Auto (empty effort)", calls)
		}
	})

	t.Run("router classifier", func(t *testing.T) {
		ctx := context.Background()
		recReg, rec := recordingTwoProviderEffortRegistry(effortXHigh, `{"category":"fast"}`)
		sessProv := sessionEffortProvider(recReg, providerOpenAI, "gpt-5", effortXHigh)
		routerCfg := Config{
			Model: "gpt-5",
			RouterCategories: []permconfig.RouterCategory{
				{Name: "fast", Description: "mechanical lookup", Model: "gpt-5"},
			},
		}
		router := buildModelRouterTask(routerCfg, recReg, sessProv, providerOpenAI, "gpt-5")
		if router == nil {
			t.Fatal("buildModelRouterTask returned nil")
		}
		rec.reset()
		if res := router.Route(ctx, "find file"); !res.OK || res.Category != "fast" {
			t.Fatalf("router.Route = %+v, want OK category=fast", res)
		}
		if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
			t.Fatalf("router classifier calls = %+v, want 1 call at Auto (empty effort)", calls)
		}
	})

	t.Run("user-model review", func(t *testing.T) {
		ctx := context.Background()
		recReg, rec := recordingTwoProviderEffortRegistry(effortXHigh, "no durable preferences")
		sessProv := sessionEffortProvider(recReg, providerOpenAI, "gpt-5", effortXHigh)
		eng := buildUserModelReviewEngine(Config{Model: "gpt-5", NoSoul: true}, recReg, providerOpenAI, sessProv, memmemory.New())
		env := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "test-v1"}, nofs.New(), memledger.New(), nil)
		sess := session.New("usermodel-review-test", session.ModeDefault, env.Ref(), session.Limits{}, time.Unix(1, 0))
		rec.reset()
		for range eng.Run(ctx, sess, env, agent.RunRequest{Text: "review session"}).Events() {
		}
		if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
			t.Fatalf("user-model review calls = %+v, want 1 call at Auto (empty effort)", calls)
		}
	})

	t.Run("reflection observer", func(t *testing.T) {
		ctx := context.Background()
		recReg, rec := recordingTwoProviderEffortRegistry(effortXHigh, `{"kind":"abstained","candidates":[]}`)
		sessProv := sessionEffortProvider(recReg, providerOpenAI, "gpt-5", effortXHigh)
		reflCfg := Config{
			Model:                 "gpt-5",
			LearningMode:          learning.Review,
			modelProviderRegistry: recReg,
		}
		obs := buildExplicitReflectionObserver(reflCfg, sessProv, session.ProviderModelID{ProviderID: providerOpenAI, ModelID: "gpt-5"}, memmemory.New(), nil, memproposal.New(), nil)
		if obs == nil {
			t.Fatal("buildExplicitReflectionObserver returned nil")
		}
		msgs := []session.Message{
			session.NewUserMessage("remember this preference"),
			session.NewAssistantMessage("noted", "", nil),
		}
		traj := learning.NewTrajectory("refl-auto-test", "/workspace", session.StopEndTurn, session.Usage{}, msgs)
		traj.RunID = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa"
		traj.Kind = session.SessionKindMain
		traj.Current = learning.MessageSpan{Start: 0, End: len(msgs)}

		rec.reset()
		if _, err := obs.reflectWithEventSource(ctx, traj, nil); err != nil {
			t.Fatalf("reflectWithEventSource: %v", err)
		}
		if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
			t.Fatalf("reflection observer calls = %+v, want 1 call at Auto (empty effort)", calls)
		}
	})
}

func TestEffortStartupWarnsWhenDefaultModelRefusesOperatorDefault(t *testing.T) {
	for _, tc := range []struct {
		pid, model string
		warning    string
	}{
		{providerAnthropic, "claude-opus-4-5", "the default model doesn't accept the requested level"}, // lists low, medium, high
		{providerAnthropic, "claude-opus-4-7", ""},                                                     // lists max
		{providerAnthropic, "unknown-model", ""},                                                       // unknown fails open
		{providerOpenAI, "unknown-model", "the default model's effort levels are unknown"},             // capped at high
	} {
		reg, _ := twoProviderEffortRegistry(effortMax)
		diag := &recordingDiag{}
		reg.diag, reg.defaultID, reg.defaultModel = diag, tc.pid, tc.model
		warnOperatorEffortNotAccepted(context.Background(), reg, effortMax)
		if got := countMessages(diag, "reasoning-effort:"); (tc.warning == "") != (got == 0) || (tc.warning != "" && !diag.has(tc.warning)) {
			t.Errorf("%s/%s: startup WARNs = %v, want %q", tc.pid, tc.model, diag.messages(), tc.warning)
		}
	}
}

// TestAwaitEffortLevelsAsksAnUnansweredListerOnce: levels neither the setting
// nor a listing knows, on a provider whose listing hasn't answered, trigger one
// bounded listing, even when the catalog knows the model; an answered provider
// doesn't.
func TestAwaitEffortLevelsAsksAnUnansweredListerOnce(t *testing.T) {
	lister := &fakeLister{models: []modelEntry{{ID: "listed", Effort: knownEffortLevels([]string{effortLow})}}}
	d := discoveryFixture(t, map[string]providerEntry{"custom": {lister: lister}})
	ctx := context.Background()
	awaitEffortLevels(ctx, d.reg, "custom", "gpt-5-unlisted-elsewhere")
	if got := lister.calls.Load(); got != 1 {
		t.Fatalf("listing calls = %d, want 1", got)
	}
	if got := d.reg.modelEffortLevels("custom", "listed"); !got.known || got.source != effortLevelsFromLive {
		t.Fatalf("levels after the wait = %+v, want live", got)
	}
	awaitEffortLevels(ctx, d.reg, "custom", "still-unknown")
	if got := lister.calls.Load(); got != 1 {
		t.Fatalf("listing calls = %d after the provider answered, want 1", got)
	}

	// The Anthropic catalog knows claude-opus-4-5 (low, medium, high); a gateway
	// route's listing still decides.
	route := &fakeLister{models: []modelEntry{{ID: "claude-opus-4-5", Effort: knownEffortLevels([]string{effortMax})}}}
	gw := discoveryFixture(t, map[string]providerEntry{providerToolhiveAnthropic: {lister: route}})
	awaitEffortLevels(ctx, gw.reg, providerToolhiveAnthropic, "claude-opus-4-5")
	if got := route.calls.Load(); got != 1 {
		t.Fatalf("listing calls = %d for a catalogued model, want 1", got)
	}
	if got := gw.reg.modelEffortLevels(providerToolhiveAnthropic, "claude-opus-4-5"); got.source != effortLevelsFromLive || !slices.Equal(got.levels, []string{effortMax}) {
		t.Fatalf("levels after the wait = %+v, want the listing's max", got)
	}
}

// TestAwaitRunEffortLevelsOnlyForAnOperatorDefault: before a run on the shared
// engine, the listing is waited for only when the operator default is a level.
func TestAwaitRunEffortLevelsOnlyForAnOperatorDefault(t *testing.T) {
	for _, tc := range []struct {
		operatorEffort string
		want           int32
	}{{"", 0}, {effortHigh, 1}} {
		lister := &fakeLister{models: []modelEntry{{ID: "listed"}}}
		d := discoveryFixture(t, map[string]providerEntry{"custom": {lister: lister, defaultEffort: tc.operatorEffort}})
		awaitRunEffortLevels(context.Background(), d.reg, "custom", "listed")
		if got := lister.calls.Load(); got != tc.want {
			t.Fatalf("operator default %q: listing calls = %d, want %d", tc.operatorEffort, got, tc.want)
		}
	}
}

// TestEngineDepsReportAppliedEffort: an engine over an effort-wrapped provider
// reports what each model is sent, for its request manifests; an engine on the
// Auto adapter (housekeeping) or the mock reports none.
func TestEngineDepsReportAppliedEffort(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	sessionProvider := sessionEffortProvider(reg, providerAnthropic, "claude-opus-4-7", effortMax)
	deps := engineDepsForProvider(Config{}, sessionProvider, session.ProviderModelID{ProviderID: providerAnthropic, ModelID: "claude-opus-4-7"}, func() int { return 128000 },
		memstore.New(), permpolicy.NewPolicy(nil, nil), hookexec.New(nil), nil, prompt.NewMultiAssembler())
	if deps.AppliedReasoningEffort == nil {
		t.Fatal("an effort-wrapped engine reports no applied effort")
	}
	if got := deps.AppliedReasoningEffort("claude-opus-4-7"); got != effortMax {
		t.Errorf("claude-opus-4-7 applied = %q, want max", got)
	}
	if got := deps.AppliedReasoningEffort("claude-opus-4-5"); got != effortHigh {
		t.Errorf("claude-opus-4-5 applied = %q, want high, the highest level it lists", got)
	}
	if got := deps.AppliedReasoningEffort("claude-haiku-4-5"); got != "" {
		t.Errorf("claude-haiku-4-5 applied = %q, want none: the catalog lists no effort", got)
	}
	for name, provider := range map[string]port.LLMProvider{"housekeeping": atAuto(sessionProvider), "mock": mockllm.New()} {
		deps := engineDepsForProvider(Config{}, provider, session.ProviderModelID{ProviderID: providerAnthropic, ModelID: "claude-opus-4-7"}, func() int { return 128000 },
			memstore.New(), permpolicy.NewPolicy(nil, nil), hookexec.New(nil), nil, prompt.NewMultiAssembler())
		if deps.AppliedReasoningEffort == nil {
			t.Fatalf("%s: the engine reports no applied effort, so its manifests omit it", name)
		}
		if got := deps.AppliedReasoningEffort("claude-opus-4-7"); got != "" {
			t.Errorf("%s: applied = %q, want none", name, got)
		}
	}
}
