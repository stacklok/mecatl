package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func TestDelegationReasoningEffortStepDownAndAliasPrecedence(t *testing.T) {
	ctx := context.Background()
	reg, _ := twoProviderEffortRegistry("")
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
			// Supports only up to high: requesting max must step down to high via effortProvider.
			{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh})},
		},
		providerAnthropic: {
			{ID: "claude-opus", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax})},
		},
	})

	parentProv := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortMedium)
	cfg := Config{
		Model:       "gpt-5",
		Diagnostics: port.NopDiagnostics{},
		ModelAliasTargets: ModelAliases{
			"deep": {ProviderID: providerAnthropic, Model: "claude-opus", Effort: effortMax},
		},
		RouterCategories: []permconfig.RouterCategory{
			{Name: "deep-cat", Description: "Deep analysis", Model: "deep"},
		},
	}

	store := memstore.New()
	subTool, closeMCP := buildSubagentTool(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), agents.NewRegistry(nil), nil, store, nil, catalogAssets{}, false)
	defer func() {
		if closeMCP != nil {
			_ = closeMCP()
		}
	}()

	// 1. Standalone reasoning_effort="max" on gpt-5 (capped to high) steps down uniformly via effortProvider.
	res, err := subTool.Execute(ctx,
		session.NewToolCall("call-stepdown", "Subagent", json.RawMessage(`{"prompt":"check","reasoning_effort":"max"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("step-down subagent failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("expected effortProvider step-down to openai:high, got %q", res.Content)
	}

	// 2. Alias with authored effort="max": explicit reasoning_effort="low" wins; "auto" resets to Auto; omitted preserves "max".
	for _, tc := range []struct {
		name, args, wantBody string
	}{
		{"alias_omitted", `{"prompt":"check","model":"deep"}`, "anthropic:max"},
		{"alias_override_low", `{"prompt":"check","model":"deep","reasoning_effort":"low"}`, "anthropic:low"},
		{"alias_override_auto", `{"prompt":"check","model":"deep","reasoning_effort":"auto"}`, "anthropic:"},
		{"router_cat_override_medium", `{"prompt":"check","provider":"model-router","model":"deep-cat","reasoning_effort":"medium"}`, "anthropic:medium"},
	} {
		res, err := subTool.Execute(ctx,
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnvironment("/ws"))
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", tc.name, res, err)
		}
		if tc.wantBody == "anthropic:" {
			// Verify auto adapter (empty effort) responded with "anthropic:" followed by whitespace/newline/end.
			if !strings.Contains(res.Content, "anthropic:\n") && !strings.HasSuffix(strings.TrimSpace(res.Content), "anthropic:") {
				t.Fatalf("%s expected anthropic auto adapter response, got %q", tc.name, res.Content)
			}
		} else if !strings.Contains(res.Content, tc.wantBody) {
			t.Fatalf("%s expected %q in result, got %q", tc.name, tc.wantBody, res.Content)
		}
	}
}

func TestDelegationReasoningEffortSpecialistsTeamAndNoFS(t *testing.T) {
	ctx := context.Background()
	reg, _ := twoProviderEffortRegistry("")
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
			{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})},
		},
		providerAnthropic: {
			{ID: "claude-opus", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax})},
		},
	})
	parentProv := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortMedium)
	cfg := Config{
		Model:       "gpt-5",
		Diagnostics: port.NopDiagnostics{},
		ModelAliasTargets: ModelAliases{
			"deep": {ProviderID: providerAnthropic, Model: "claude-opus", Effort: effortMax},
		},
	}
	defs := agents.NewRegistry([]agents.AgentDef{
		{Name: "pinned-spec", Description: "Pinned specialist", Model: "deep", Tools: []string{"Read"}},
		{Name: "unpinned-spec", Description: "Unpinned specialist", Tools: []string{"Read"}},
		{Name: "inline-spec", Description: "Inline MCP specialist", Tools: []string{"Read"}, MCPServers: []agents.AgentMCPServer{{Name: "in", URL: "http://127.0.0.1:1/sse"}}},
	})

	// 1. Read-only & writable specialist target factories support effort-only overrides on both pinned and unpinned specialists, and decline inline MCP.
	roFactory := buildAgentTargetEngineFactory(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", defs, nil, hookexec.New(nil), nil, nil)
	rwFactory := buildAgentWritableTargetEngineFactory(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", defs, nil, hookexec.New(nil), nil)

	for _, tc := range []struct {
		name      string
		factory   func(string, agent.ModelTarget) (*agent.Engine, bool)
		agentName string
		effort    string
		wantModel string
	}{
		{"ro_pinned", roFactory, "pinned-spec", effortLow, "claude-opus"},
		{"ro_unpinned", roFactory, "unpinned-spec", effortHigh, "gpt-5"},
		{"rw_pinned", rwFactory, "pinned-spec", effortLow, "claude-opus"},
		{"rw_unpinned", rwFactory, "unpinned-spec", effortXHigh, "gpt-5"},
	} {
		eng, ok := tc.factory(tc.agentName, agent.ModelTarget{ReasoningEffort: tc.effort})
		if !ok || eng == nil {
			t.Fatalf("%s: expected engine, got (%v, %v)", tc.name, eng, ok)
		}
		if eng.Model() != tc.wantModel || eng.ReasoningEffort() != tc.effort {
			t.Fatalf("%s: got model=%q effort=%q, want %q/%q", tc.name, eng.Model(), eng.ReasoningEffort(), tc.wantModel, tc.effort)
		}
	}
	if eng, ok := roFactory("inline-spec", agent.ModelTarget{ReasoningEffort: effortLow}); ok || eng != nil {
		t.Fatalf("inline MCP specialist must be declined on read-only effort override, got (%v, %v)", eng, ok)
	}
	if eng, ok := rwFactory("inline-spec", agent.ModelTarget{ReasoningEffort: effortLow}); ok || eng != nil {
		t.Fatalf("inline MCP specialist must be declined on writable effort override, got (%v, %v)", eng, ok)
	}

	// 2. Team buildMemberSelectorEngine honors effort-only selectors on default, defined specialist, and no-FS members.
	memberFactory := buildMemberSelectorEngine(cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), defs, nil, nil, nil, false, nil, catalogAssets{}, false)
	tm := team.New("t-effort")

	defBuild := memberFactory(tm, agent.MemberSpec{Name: "arch", AgentType: "pinned-spec"}, agent.ResolvedModelSelector{Target: agent.ModelTarget{ReasoningEffort: effortLow}})
	if defBuild.Close != nil {
		defer func() { _ = defBuild.Close() }()
	}
	if defBuild.Engine == nil || defBuild.Engine.Model() != "claude-opus" || defBuild.Engine.ReasoningEffort() != effortLow {
		t.Fatalf("defined team member effort-only = model=%q effort=%q, want claude-opus/low", defBuild.Engine.Model(), defBuild.Engine.ReasoningEffort())
	}

	defaultBuild := memberFactory(tm, agent.MemberSpec{Name: "worker"}, agent.ResolvedModelSelector{Target: agent.ModelTarget{ReasoningEffort: effortHigh}})
	if defaultBuild.Close != nil {
		defer func() { _ = defaultBuild.Close() }()
	}
	if defaultBuild.Engine == nil || defaultBuild.Engine.Model() != "gpt-5" || defaultBuild.Engine.ReasoningEffort() != effortHigh {
		t.Fatalf("default team member effort-only = model=%q effort=%q, want gpt-5/high", defaultBuild.Engine.Model(), defaultBuild.Engine.ReasoningEffort())
	}

	noFSMemberFactory := buildMemberSelectorEngine(cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), defs, nil, nil, nil, false, nil, catalogAssets{}, true)
	noFSBuild := noFSMemberFactory(tm, agent.MemberSpec{Name: "nofs"}, agent.ResolvedModelSelector{Target: agent.ModelTarget{ReasoningEffort: effortLow}})
	if noFSBuild.Close != nil {
		defer func() { _ = noFSBuild.Close() }()
	}
	if noFSBuild.Engine == nil || noFSBuild.Engine.Model() != "gpt-5" || noFSBuild.Engine.ReasoningEffort() != effortLow {
		t.Fatalf("no-FS team member effort-only = model=%q effort=%q, want gpt-5/low", noFSBuild.Engine.Model(), noFSBuild.Engine.ReasoningEffort())
	}

	// 3. No-FS Subagent tool honors standalone reasoning_effort.
	noFSTool := buildNoFSSubagentTool(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), memstore.New(), catalogAssets{})
	res, err := noFSTool.Execute(ctx,
		session.NewToolCall("call-nofs", "Subagent", json.RawMessage(`{"prompt":"check","reasoning_effort":"high"}`)),
		memEnvironment(""))
	if err != nil || res.IsError {
		t.Fatalf("no-FS subagent standalone effort failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("no-FS subagent expected openai:high, got %q", res.Content)
	}
}

func TestDelegationReasoningEffortSystemPromptThroughRealFactory(t *testing.T) {
	ctx := context.Background()
	const model = "gpt-5"

	capture := func(assets catalogAssets) prompt.Layered {
		t.Helper()
		var captured prompt.Layered
		provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
			captured = req.System
		})}, mockllm.TextTurn("ok"))
		factory := sessionEngineFactory(Config{Model: model}, regForTest(provider, providerOpenAI, model), provider,
			memstore.New(), permpolicy.NewPolicy(defaultRules(), nil), hookexec.New(nil), nil,
			prompt.RootAssembler{}, assets, nil)
		built, err := factory(ctx, server.ProviderSelector{}, nil, server.ProfileDefault, "", session.ModeDefault)
		if err != nil {
			t.Fatalf("sessionEngineFactory: %v", err)
		}
		t.Cleanup(func() { _ = built.Close() })
		sess := session.New("effort-prompt", session.ModeDefault,
			session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 1}, time.Now())
		for range built.Engine.Run(ctx, sess, memEnvironment("/ws"), agent.RunRequest{Text: "hi"}).Events() {
		}
		return captured
	}

	// Without DiscoverModels: delegation reasoning_effort guidance still reaches StablePrefix via engine/prompt/builder.go.
	withoutDiscovery := capture(catalogAssets{})
	if !strings.Contains(withoutDiscovery.StablePrefix, "reasoning_effort") {
		t.Fatalf("StablePrefix without DiscoverModels missing delegation reasoning_effort guidance")
	}

	// With DiscoverModels: StablePrefix also mentions effort_levels / effort_levels_known.
	withDiscovery := capture(catalogAssets{modelInventory: newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: providerOpenAI, Id: model, EffortLevels: []string{"low", "high"}, EffortLevelsKnown: true}})})
	for _, want := range []string{"reasoning_effort", "effort_levels", "effort_levels_known"} {
		if !strings.Contains(withDiscovery.StablePrefix, want) {
			t.Errorf("StablePrefix with DiscoverModels missing %q", want)
		}
	}

	// Also prove through Build().
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	var builtCaptured prompt.Layered
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
		builtCaptured = req.System
	})}, mockllm.TextTurn("ok"))
	built, err := Build(ctx, Config{
		Workspace: workspace, Model: "mock", StoreDir: t.TempDir(), NoSoul: true, NoUserModel: true,
		MockProvider: provider,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(built.Close)
	sess, err := built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := built.Service.StartRunContent(ctx, sess.ID, "hi", nil)
	if err != nil {
		t.Fatalf("StartRunContent: %v", err)
	}
	for range run.Events() {
	}
	if !strings.Contains(builtCaptured.StablePrefix, "reasoning_effort") {
		t.Fatalf("Build() StablePrefix missing delegation reasoning_effort guidance")
	}
}
