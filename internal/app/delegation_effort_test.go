package app

import (
	"context"
	"encoding/json"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// repeatingEffortLLM always responds with a single text turn carrying its
// "<provider>:<appliedEffort>" tag (or a JSON judge winner when prompted as judge),
// so cached effortAdapters can serve unlimited child turns in composition tests.
type repeatingEffortLLM struct {
	reply func(req port.LLMRequest) string
}

func (r repeatingEffortLLM) Stream(_ context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	text := r.reply(req)
	return func(yield func(port.Chunk, error) bool) {
		if !yield(port.Chunk{Kind: port.ChunkText, Text: text}, nil) {
			return
		}
		yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopEndTurn}, nil)
	}, nil
}

func (repeatingEffortLLM) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

type recordedRequest struct {
	Provider string
	Model    string
	Applied  string
}

func repeatingEffortRegistry() (*providerRegistry, *sync.Mutex, *[]recordedRequest) {
	var (
		mu   sync.Mutex
		reqs []recordedRequest
	)
	reg := &providerRegistry{entries: map[string]providerEntry{}, defaultID: providerOpenAI, meta: newMetadataFixture()}
	makeAdapter := func(pid, effort string) port.LLMProvider {
		return repeatingEffortLLM{reply: func(req port.LLMRequest) string {
			mu.Lock()
			reqs = append(reqs, recordedRequest{Provider: pid, Model: req.Model, Applied: effort})
			mu.Unlock()
			if strings.Contains(req.System.StablePrefix, "judge") ||
				(len(req.Messages) > 0 && strings.Contains(req.Messages[0].Text, "Branch 0")) {
				return `{"winner":0,"rationale":"` + pid + `:` + effort + `"}`
			}
			return pid + ":" + effort
		}}
	}
	for _, pid := range []string{providerOpenAI, providerAnthropic} {
		p := pid
		entry := providerEntry{
			id:        p,
			available: true,
			remint:    func(effort string, _ port.ProviderCapabilities) port.LLMProvider { return makeAdapter(p, effort) },
		}
		if p == providerAnthropic {
			entry.protocol = protocolAnthropicMessages
		}
		entry.provider = reg.newEffortProvider(entry, "", "", newEffortAdapters(makeAdapter(p, ""), func(effort string) port.LLMProvider {
			return entry.remint(effort, port.ProviderCapabilities{})
		}))
		reg.entries[p] = entry
	}
	return reg, &mu, &reqs
}

type manifestSink struct {
	mu        sync.Mutex
	manifests []session.RequestManifestPayload
}

func (s *manifestSink) Emit(_ context.Context, ev session.Event) {
	if ev.Type == session.EvRequestManifest && ev.RequestManifest != nil {
		s.mu.Lock()
		s.manifests = append(s.manifests, *ev.RequestManifest)
		s.mu.Unlock()
	}
}

type memForker struct{}

func (memForker) Fork(_ context.Context, env tool.Environment, _ string) (tool.Environment, func() error, string, error) {
	return env, func() error { return nil }, "", nil
}

func TestDelegationEffortVocabularyMatchesApp(t *testing.T) {
	want := append([]string{"inherit", effortAuto}, effortVocabulary...)
	extractEnum := func(name string, raw json.RawMessage) []string {
		t.Helper()
		var prop struct {
			Enum []string `json:"enum"`
		}
		if err := json.Unmarshal(raw, &prop); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
		return prop.Enum
	}

	dummy := agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "m"})

	var subSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(agent.NewSubagentTool(dummy).Spec().Schema, &subSchema); err != nil {
		t.Fatalf("Subagent schema: %v", err)
	}
	if got := extractEnum("Subagent", subSchema.Properties["reasoning_effort"]); !slices.Equal(got, want) {
		t.Fatalf("Subagent enum = %v, want %v", got, want)
	}

	var parSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(agent.NewParallelTool(dummy, memForker{}).Spec().Schema, &parSchema); err != nil {
		t.Fatalf("Parallel schema: %v", err)
	}
	if got := extractEnum("Parallel", parSchema.Properties["reasoning_effort"]); !slices.Equal(got, want) {
		t.Fatalf("Parallel enum = %v, want %v", got, want)
	}

	var tmSchema struct {
		Properties struct {
			Members struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"members"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(agent.NewTeamTool(func(*team.Team, agent.MemberSpec, string) agent.MemberBuild { return agent.MemberBuild{} }).Spec().Schema, &tmSchema); err != nil {
		t.Fatalf("Team schema: %v", err)
	}
	if got := extractEnum("Team", tmSchema.Properties.Members.Items.Properties["reasoning_effort"]); !slices.Equal(got, want) {
		t.Fatalf("Team enum = %v, want %v", got, want)
	}
}

func TestDelegationReasoningEffortStepDownManifestAndResume(t *testing.T) {
	ctx := context.Background()
	reg, _, _ := repeatingEffortRegistry()
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
			// Supports only up to high: requesting max must step down to high via effortProvider.
			{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh})},
		},
		providerAnthropic: {
			{ID: "claude-opus", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax})},
		},
	})

	sink := &manifestSink{}
	parentProv := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortMedium)
	cfg := Config{
		Model:                 "gpt-5",
		Diagnostics:           port.NopDiagnostics{},
		MetricsRoleScoper:     func(string) (port.EventSink, port.ToolCallRecorder) { return sink, nil },
		enableDurableEvidence: true,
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

	// 1. Standalone reasoning_effort="max" on gpt-5 (capped to high) steps down uniformly via effortProvider,
	// persists requested "max" on the child session, and records requested="max"/applied="high" on EvRequestManifest.
	res, err := subTool.Execute(ctx,
		session.NewToolCall("call-stepdown", "Subagent", json.RawMessage(`{"prompt":"check","reasoning_effort":"max"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("step-down subagent failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("expected effortProvider step-down to openai:high, got %q", res.Content)
	}
	persisted, err := store.Load(ctx, "subagent-call-stepdown")
	if err != nil || persisted.ReasoningEffort != "max" {
		t.Fatalf("step-down persisted ReasoningEffort = %q (err=%v), want requested 'max'", persisted.ReasoningEffort, err)
	}
	sink.mu.Lock()
	if len(sink.manifests) == 0 ||
		sink.manifests[len(sink.manifests)-1].ReasoningEffort != "max" ||
		sink.manifests[len(sink.manifests)-1].AppliedReasoningEffort != "high" {
		t.Fatalf("step-down EvRequestManifest = %+v, want requested=max applied=high", sink.manifests)
	}
	sink.mu.Unlock()

	// 2. Resume that child with reasoning_effort="auto", verify Auto adapter + manifest + persistence on follow-up resume.
	res, err = subTool.Execute(ctx,
		session.NewToolCall("call-resume-auto", "Subagent", json.RawMessage(`{"prompt":"summarize","resume":"subagent-call-stepdown","reasoning_effort":"auto"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("resume auto failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:\n") && !strings.HasSuffix(strings.TrimSpace(res.Content), "openai:") {
		t.Fatalf("resume auto expected openai auto adapter response, got %q", res.Content)
	}
	persisted, err = store.Load(ctx, "subagent-call-stepdown")
	if err != nil || persisted.ReasoningEffort != "auto" {
		t.Fatalf("resumed persisted ReasoningEffort = %q (err=%v), want auto", persisted.ReasoningEffort, err)
	}
	sink.mu.Lock()
	lastManifest := sink.manifests[len(sink.manifests)-1]
	sink.mu.Unlock()
	if lastManifest.ReasoningEffort != "auto" || lastManifest.AppliedReasoningEffort != session.AppliedReasoningEffortNone {
		t.Fatalf("resume auto EvRequestManifest = %+v, want requested=auto applied=%q", lastManifest, session.AppliedReasoningEffortNone)
	}
	// Follow-up resume omitting reasoning_effort stays at Auto.
	res, err = subTool.Execute(ctx,
		session.NewToolCall("call-resume-keep", "Subagent", json.RawMessage(`{"prompt":"continue","resume":"subagent-call-stepdown"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("follow-up resume failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:\n") && !strings.HasSuffix(strings.TrimSpace(res.Content), "openai:") {
		t.Fatalf("follow-up resume expected persisted openai auto adapter, got %q", res.Content)
	}

	// 3. Alias & router-category precedence: omitted keeps "max", "low" overrides, "auto" resets to Auto.
	for _, tc := range []struct {
		name, args, wantBody string
	}{
		{"alias_omitted", `{"prompt":"check","model":"deep"}`, "anthropic:max"},
		{"alias_override_low", `{"prompt":"check","model":"deep","reasoning_effort":"low"}`, "anthropic:low"},
		{"alias_override_auto", `{"prompt":"check","model":"deep","reasoning_effort":"auto"}`, "anthropic:"},
		{"router_cat_override_low", `{"prompt":"check","provider":"model-router","model":"deep-cat","reasoning_effort":"low"}`, "anthropic:low"},
	} {
		res, err := subTool.Execute(ctx,
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnvironment("/ws"))
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", tc.name, res, err)
		}
		if tc.wantBody == "anthropic:" {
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
	reg, _, _ := repeatingEffortRegistry()
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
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
	}
	defs := agents.NewRegistry([]agents.AgentDef{
		{Name: "pinned-spec", Description: "Pinned specialist", Model: "deep", Tools: []string{"Read"}},
		{Name: "unpinned-spec", Description: "Unpinned specialist", Tools: []string{"Read"}},
		{Name: "inline-spec", Description: "Inline MCP specialist", Tools: []string{"Read"}, MCPServers: []agents.AgentMCPServer{{Name: "in", URL: "http://127.0.0.1:1/sse"}}},
	})

	// 1. Real buildSubagentTool executes specialists through effortProvider (read-only, writable, agent+model, step-down, inline-MCP fail-closed).
	store := memstore.New()
	subTool, closeMCP := buildSubagentTool(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), defs, nil, store, nil, catalogAssets{}, false)
	defer func() {
		if closeMCP != nil {
			_ = closeMCP()
		}
	}()

	for _, tc := range []struct {
		name, args, wantBody string
	}{
		{"ro_pinned_override", `{"prompt":"check","agent":"pinned-spec","reasoning_effort":"low"}`, "anthropic:low"},
		{"ro_unpinned_stepdown", `{"prompt":"check","agent":"unpinned-spec","reasoning_effort":"max"}`, "openai:high"},
		{"rw_pinned_override", `{"prompt":"edit","agent":"pinned-spec","mode":"read-write","reasoning_effort":"low"}`, "anthropic:low"},
		{"rw_unpinned_stepdown", `{"prompt":"edit","agent":"unpinned-spec","mode":"read-write","reasoning_effort":"max"}`, "openai:high"},
		{"agent_model_override", `{"prompt":"check","agent":"unpinned-spec","model":"gpt-5","reasoning_effort":"low"}`, "openai:low"},
	} {
		res, err := subTool.Execute(ctx,
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnvironment("/ws"))
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", tc.name, res, err)
		}
		if !strings.Contains(res.Content, tc.wantBody) {
			t.Fatalf("%s expected live effortProvider response %q, got %q", tc.name, tc.wantBody, res.Content)
		}
	}
	for _, tc := range []struct{ name, args string }{
		{"inline_ro", `{"prompt":"check","agent":"inline-spec","reasoning_effort":"low"}`},
		{"inline_rw", `{"prompt":"edit","agent":"inline-spec","mode":"read-write","reasoning_effort":"low"}`},
	} {
		res, err := subTool.Execute(ctx,
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnvironment("/ws"))
		if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
			t.Fatalf("%s must fail closed for inline MCP specialist: res=%+v err=%v", tc.name, res, err)
		}
	}

	// 2. Real TeamTool wired with buildMemberSelectorEngine executes default, defined specialist, and no-FS members through effortProvider.
	runTeam := func(noFS bool, member agent.TeamMemberArg, wantBody string) {
		t.Helper()
		factory := buildMemberSelectorEngine(cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), defs, nil, nil, nil, false, nil, catalogAssets{}, noFS)
		teamTool := agent.NewTeamTool(
			func(tm *team.Team, spec agent.MemberSpec, routedModel string) agent.MemberBuild {
				var sel agent.ResolvedModelSelector
				if spec.Selector != nil {
					sel = *spec.Selector
				} else if routedModel != "" {
					sel = agent.ResolvedModelSelector{Target: agent.ModelTarget{Model: routedModel}}
				}
				return factory(tm, spec, sel)
			},
			agent.WithTeamToolReadLedgerFactory(func() tool.ReadLedger { return memledger.New() }),
			agent.WithTeamSelectorResolver(buildSubagentSelectorResolver(cfg, reg, providerOpenAI)),
		)
		args, _ := json.Marshal(struct {
			Goal    string                `json:"goal"`
			Members []agent.TeamMemberArg `json:"members"`
		}{Goal: "report effort", Members: []agent.TeamMemberArg{member}})
		res, err := teamTool.Execute(ctx, session.NewToolCall(session.ToolCallID("team-"+member.Name), "Team", args), memEnvironment("/ws"))
		if err != nil || res.IsError {
			t.Fatalf("Team(%s) failed: res=%+v err=%v", member.Name, res, err)
		}
		if !strings.Contains(res.Content, wantBody) {
			t.Fatalf("Team(%s) expected live effortProvider response %q, got %q", member.Name, wantBody, res.Content)
		}
	}
	runTeam(false, agent.TeamMemberArg{Name: "arch", Role: "design", Agent: "pinned-spec", ReasoningEffort: effortLow}, "anthropic:low")
	runTeam(false, agent.TeamMemberArg{Name: "worker", Role: "check", ReasoningEffort: effortMax}, "openai:high")
	runTeam(true, agent.TeamMemberArg{Name: "nofs", Role: "check", ReasoningEffort: effortLow}, "openai:low")

	// 3. No-FS Subagent tool honors standalone reasoning_effort through effortProvider.
	noFSTool := buildNoFSSubagentTool(ctx, cfg, reg, parentProv, providerOpenAI, "gpt-5", hookexec.New(nil), memstore.New(), catalogAssets{})
	res, err := noFSTool.Execute(ctx,
		session.NewToolCall("call-nofs", "Subagent", json.RawMessage(`{"prompt":"check","reasoning_effort":"max"}`)),
		memEnvironment(""))
	if err != nil || res.IsError {
		t.Fatalf("no-FS subagent standalone effort failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("no-FS subagent expected openai:high step-down, got %q", res.Content)
	}

	// 4. Real writable explorer composition (mode:"read-write" without agent) and writable resume
	// exercise buildWritableSubagentTargetEngineFactory through effortProvider.
	res, err = subTool.Execute(ctx,
		session.NewToolCall("call-rw-explorer", "Subagent", json.RawMessage(`{"prompt":"edit","mode":"read-write","reasoning_effort":"max"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("writable explorer standalone effort failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("writable explorer expected stepped-down openai:high, got %q", res.Content)
	}
	rwSess, err := store.Load(ctx, "subagent-call-rw-explorer")
	if err != nil || rwSess.ReasoningEffort != "max" {
		t.Fatalf("writable explorer persisted ReasoningEffort = %q (err=%v), want max", rwSess.ReasoningEffort, err)
	}
	res, err = subTool.Execute(ctx,
		session.NewToolCall("call-rw-resume", "Subagent", json.RawMessage(`{"prompt":"finish","mode":"read-write","resume":"subagent-call-rw-explorer","reasoning_effort":"low"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("writable explorer resume effort failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:low") {
		t.Fatalf("writable explorer resume expected openai:low, got %q", res.Content)
	}
	rwSess, err = store.Load(ctx, "subagent-call-rw-explorer")
	if err != nil || rwSess.ReasoningEffort != "low" {
		t.Fatalf("writable explorer resumed ReasoningEffort = %q (err=%v), want low", rwSess.ReasoningEffort, err)
	}
}

func TestDelegationReasoningEffortParallelCompositionAndJudge(t *testing.T) {
	ctx := context.Background()
	reg, mu, reqs := repeatingEffortRegistry()
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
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
	}

	branchChild := buildParallelChildEngine(cfg, reg, parentProv, providerOpenAI, "gpt-5", nil)
	judgeEngine := buildParallelJudgeEngine(cfg, reg, providerOpenAI, parentProv)
	parallelTool := agent.NewParallelTool(branchChild, memForker{},
		agent.WithParallelProvider(providerOpenAI),
		agent.WithParallelJudge(agent.NewEngineJudge(judgeEngine)),
		agent.WithParallelSelectorResolver(buildSubagentSelectorResolver(cfg, reg, providerOpenAI)),
		agent.WithParallelEngineFactory(buildParallelTargetEngineFactory(cfg, reg, parentProv, providerOpenAI, nil)),
	)

	// 1. Standalone reasoning_effort="max" with join="judge": branches step down to openai:high while judge stays at parent openai:medium.
	res, err := parallelTool.Execute(ctx,
		session.NewToolCall("par-comp-1", "Parallel", json.RawMessage(`{"tasks":["approach a","approach b"],"join":"judge","reasoning_effort":"max"}`)),
		memEnvironment("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("Parallel composition standalone+judge failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "openai:high") {
		t.Fatalf("Parallel branches expected stepped-down openai:high, got %q", res.Content)
	}
	mu.Lock()
	gotReqs := append([]recordedRequest(nil), (*reqs)...)
	*reqs = nil
	mu.Unlock()
	branchHigh, judgeMedium := 0, 0
	for _, r := range gotReqs {
		if r.Provider == providerOpenAI && r.Model == "gpt-5" && r.Applied == effortHigh {
			branchHigh++
		}
		if r.Provider == providerOpenAI && r.Model == "gpt-5" && r.Applied == effortMedium {
			judgeMedium++
		}
	}
	if branchHigh != 2 || judgeMedium != 1 {
		t.Fatalf("expected 2 branch requests at high + 1 judge request at parent medium, got %+v", gotReqs)
	}

	// 2. Explicit alias with reasoning_effort="low" overrides alias "max", and "auto" resets to Auto.
	for _, tc := range []struct {
		name, args, wantApplied string
	}{
		{"alias_low", `{"tasks":["a"],"model":"deep","reasoning_effort":"low"}`, effortLow},
		{"alias_auto", `{"tasks":["a"],"model":"deep","reasoning_effort":"auto"}`, ""},
	} {
		mu.Lock()
		*reqs = nil
		mu.Unlock()
		res, err := parallelTool.Execute(ctx,
			session.NewToolCall(session.ToolCallID("par-"+tc.name), "Parallel", json.RawMessage(tc.args)),
			memEnvironment("/ws"))
		if err != nil || res.IsError {
			t.Fatalf("Parallel %s failed: res=%+v err=%v", tc.name, res, err)
		}
		mu.Lock()
		got := append([]recordedRequest(nil), (*reqs)...)
		mu.Unlock()
		if len(got) != 1 || got[0].Provider != providerAnthropic || got[0].Model != "claude-opus" || got[0].Applied != tc.wantApplied {
			t.Fatalf("Parallel %s requests = %+v, want anthropic/claude-opus applied=%q", tc.name, got, tc.wantApplied)
		}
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

	// With DiscoverModels: StablePrefix also mentions effort_levels (and omits effort_levels_known).
	withDiscovery := capture(catalogAssets{modelInventory: newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: providerOpenAI, Id: model, EffortLevels: []string{"low", "high"}, EffortLevelsKnown: true}})})
	for _, want := range []string{"reasoning_effort", "effort_levels"} {
		if !strings.Contains(withDiscovery.StablePrefix, want) {
			t.Errorf("StablePrefix with DiscoverModels missing %q", want)
		}
	}
	if strings.Contains(withDiscovery.StablePrefix, "effort_levels_known") {
		t.Errorf("StablePrefix with DiscoverModels should not mention dropped effort_levels_known")
	}

	// Also prove through buildIsolated() with fully isolated XDG/UserModelDir state.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", "")
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	var builtCaptured prompt.Layered
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
		builtCaptured = req.System
	})}, mockllm.TextTurn("ok"))
	built, err := buildIsolated(t, ctx, Config{
		Workspace: workspace, Model: "mock", StoreDir: t.TempDir(), UserModelDir: t.TempDir(), NoSoul: true, NoUserModel: true,
		MockProvider: provider,
	})
	if err != nil {
		t.Fatalf("buildIsolated: %v", err)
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
		t.Fatalf("buildIsolated() StablePrefix missing delegation reasoning_effort guidance")
	}
}
