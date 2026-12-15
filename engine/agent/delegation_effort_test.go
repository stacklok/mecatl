package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
)

func TestDelegationToolSchemasExposeReasoningEffortEnum(t *testing.T) {
	wantEnum := []string{"auto", "low", "medium", "high", "xhigh", "max"}

	checkProp := func(name string, raw json.RawMessage) {
		t.Helper()
		var prop struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		}
		if err := json.Unmarshal(raw, &prop); err != nil {
			t.Fatalf("%s reasoning_effort schema decode: %v", name, err)
		}
		if prop.Type != "string" || !slices.Equal(prop.Enum, wantEnum) {
			t.Fatalf("%s reasoning_effort = {type:%q enum:%v}, want string %v", name, prop.Type, prop.Enum, wantEnum)
		}
	}

	var subSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(NewSubagentTool(markerEngineWithEffort("m", "auto")).Spec().Schema, &subSchema); err != nil {
		t.Fatalf("decode Subagent schema: %v", err)
	}
	checkProp("Subagent", subSchema.Properties["reasoning_effort"])

	var parSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(NewParallelTool(markerEngineWithEffort("m", "auto"), routerForker{}).Spec().Schema, &parSchema); err != nil {
		t.Fatalf("decode Parallel schema: %v", err)
	}
	checkProp("Parallel", parSchema.Properties["reasoning_effort"])

	var tmSchema struct {
		Properties struct {
			Members struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"members"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(NewTeamTool(func(*team.Team, MemberSpec, string) MemberBuild { return MemberBuild{} }).Spec().Schema, &tmSchema); err != nil {
		t.Fatalf("decode Team schema: %v", err)
	}
	checkProp("Team.members[]", tmSchema.Properties.Members.Items.Properties["reasoning_effort"])
}

func TestDelegationReasoningEffortValidationRejectsInvalidTokens(t *testing.T) {
	invalid := []string{"minimal", "turbo", "   ", "high\n"}

	st := NewSubagentTool(markerEngineWithEffort("m", "auto"),
		WithSubagentProvider("parent"),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		})).(*SubagentTool)

	pt := NewParallelTool(markerEngineWithEffort("m", "auto"), routerForker{},
		WithParallelProvider("parent"),
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		})).(*ParallelTool)

	tt := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		effort := ""
		if spec.Selector != nil {
			effort = spec.Selector.Target.ReasoningEffort
		}
		return MemberBuild{Engine: markerEngineWithEffort("m", effort), Provider: "parent"}
	}).(*TeamTool)

	for _, bad := range invalid {
		subArgs, _ := json.Marshal(subagentArgs{Prompt: "work", ReasoningEffort: bad})
		res, err := st.Execute(t.Context(), session.NewToolCall("sub-bad", "Subagent", subArgs), memEnv("/ws"))
		if err != nil || !res.IsError || !strings.Contains(res.Content, "invalid reasoning_effort") || !strings.Contains(res.Content, "auto, low, medium, high, xhigh, max") {
			t.Fatalf("Subagent(%q) = (%+v, %v), want invalid reasoning_effort error", bad, res, err)
		}

		parArgs, _ := json.Marshal(parallelArgs{Tasks: []string{"t1"}, ReasoningEffort: bad})
		res, err = pt.Execute(t.Context(), session.NewToolCall("par-bad", "Parallel", parArgs), memEnv("/ws"))
		if err != nil || !res.IsError || !strings.Contains(res.Content, "invalid reasoning_effort") {
			t.Fatalf("Parallel(%q) = (%+v, %v), want invalid reasoning_effort error", bad, res, err)
		}

		tmArgs, _ := json.Marshal(teamArgs{Goal: "g", Members: []TeamMemberArg{{Name: "lead", Role: "r", ReasoningEffort: bad}}})
		res, err = tt.Execute(t.Context(), session.NewToolCall("tm-bad", "Team", tmArgs), memEnv("/ws"))
		if err != nil || !res.IsError || !strings.Contains(res.Content, "invalid reasoning_effort") {
			t.Fatalf("Team(%q) = (%+v, %v), want invalid reasoning_effort error", bad, res, err)
		}
	}

	// provider + reasoning_effort without model still requires model across all three tools.
	res, err := st.Execute(t.Context(), session.NewToolCall("sub-prov", "Subagent", json.RawMessage(`{"prompt":"x","provider":"openai","reasoning_effort":"low"}`)), memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "`provider` requires `model`") {
		t.Fatalf("Subagent provider+effort without model = (%+v, %v)", res, err)
	}
	res, err = pt.Execute(t.Context(), session.NewToolCall("par-prov", "Parallel", json.RawMessage(`{"tasks":["x"],"provider":"openai","reasoning_effort":"low"}`)), memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "`provider` requires `model`") {
		t.Fatalf("Parallel provider+effort without model = (%+v, %v)", res, err)
	}
	res, err = tt.Execute(t.Context(), session.NewToolCall("tm-prov", "Team", json.RawMessage(`{"goal":"g","members":[{"name":"lead","role":"r","provider":"openai","reasoning_effort":"low"}]}`)), memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "`provider` requires `model`") {
		t.Fatalf("Team provider+effort without model = (%+v, %v)", res, err)
	}
}

func TestSubagentReasoningEffortStandaloneRoutedAndPrecedence(t *testing.T) {
	store := memstore.New()
	var built []ModelTarget
	declineRouted := false
	factory := func(target ModelTarget) (*Engine, bool) {
		built = append(built, target)
		if declineRouted && target.Model == "routed-model" {
			return nil, false
		}
		return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
	}

	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "medium"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentSelectorResolver(func(provider, model string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{
				Target:                 ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "max"},
				ActualProvider:         "anthropic",
				ProviderBearing:        provider != "",
				ExplicitRouterCategory: map[string]string{"model-router": model}[provider],
			}, nil
		}),
		WithSubagentEngineFactory(factory)).(*SubagentTool)

	// 1. Standalone reasoning_effort (trimmed + uppercased) without model or router.
	var childID session.SessionID
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-standalone", "Subagent", json.RawMessage(`{"prompt":"lookup","reasoning_effort":" LOW "}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				childID = session.SessionID(ev.Subagent.ChildID)
			}
		},
		parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("standalone effort failed: res=%+v err=%v", res, err)
	}
	wantStandalone := ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "low"}
	if len(built) != 1 || built[0] != wantStandalone {
		t.Fatalf("standalone target = %+v, want %+v", built, wantStandalone)
	}
	persisted, err := store.Load(t.Context(), childID)
	if err != nil || persisted.ReasoningEffort != "low" {
		t.Fatalf("standalone persisted effort = %q (err=%v), want low", persisted.ReasoningEffort, err)
	}

	// 2. Standalone reasoning_effort with automatic router: router still runs, call-level effort wins over routed effort.
	built = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-routed", "Subagent", json.RawMessage(`{"prompt":"lookup","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-model", reasoningEffort: "xhigh", ok: true}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("routed + standalone effort failed: res=%+v err=%v", res, err)
	}
	wantRouted := ModelTarget{Provider: "anthropic", Model: "routed-model", ReasoningEffort: "low"}
	if len(built) != 1 || built[0] != wantRouted {
		t.Fatalf("routed target = %+v, want %+v", built, wantRouted)
	}

	// 3. Route declined with standalone effort: falls back to default model WITH the requested effort.
	built = nil
	declineRouted = true
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-route-decline", "Subagent", json.RawMessage(`{"prompt":"lookup","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-model", reasoningEffort: "xhigh", ok: true}
			},
		})
	declineRouted = false
	if err != nil || res.IsError {
		t.Fatalf("route-declined standalone effort failed: res=%+v err=%v", res, err)
	}
	if len(built) != 2 || built[1] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "high"}) {
		t.Fatalf("route-declined fallback targets = %+v, want fallback with effort=high", built)
	}

	// 4. Precedence over alias & model-router category authored effort ("max"), including "auto" reset.
	for _, tc := range []struct {
		name, args, wantEffort string
	}{
		{"alias_omitted_keeps_alias", `{"prompt":"x","model":"deep"}`, "max"},
		{"alias_override_low", `{"prompt":"x","model":"deep","reasoning_effort":"low"}`, "low"},
		{"alias_override_auto", `{"prompt":"x","model":"deep","reasoning_effort":"auto"}`, "auto"},
		{"router_category_override", `{"prompt":"x","provider":"model-router","model":"deep","reasoning_effort":"low"}`, "low"},
	} {
		built = nil
		res, err = st.ExecuteWithParent(t.Context(),
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", tc.name, res, err)
		}
		if len(built) != 1 || built[0].ReasoningEffort != tc.wantEffort {
			t.Fatalf("%s built = %+v, want effort=%q", tc.name, built, tc.wantEffort)
		}
	}
}

func TestSubagentReasoningEffortSpecialistsWritableForkAndResume(t *testing.T) {
	store := memstore.New()
	var (
		roTargets        []ModelTarget
		rwTargets        []ModelTarget
		agentROTargets   []ModelTarget
		agentRWTargets   []ModelTarget
		declineAgentSpec bool
	)

	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "medium"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentSelectorResolver(func(_, model string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{Target: ModelTarget{Model: model, ReasoningEffort: "max"}}, nil
		}),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			roTargets = append(roTargets, target)
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
		WithWritableChildEngine(markerEngineWithEffort("DEFAULT-RW", "medium")),
		WithWritableEngineFactory(func(target ModelTarget) (*Engine, bool) {
			rwTargets = append(rwTargets, target)
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
		WithAgentEngines(map[string]*Engine{"reviewer": markerEngineWithEffort("REVIEWER", "low")}, []AgentMeta{{Name: "reviewer"}}),
		WithAgentModelEngineFactory(func(_ string, target ModelTarget) (*Engine, bool) {
			agentROTargets = append(agentROTargets, target)
			if declineAgentSpec {
				return nil, false
			}
			model := target.Model
			if model == "" {
				model = "REVIEWER"
			}
			return markerEngineWithEffort(model, target.ReasoningEffort), true
		}),
		WithAgentWritableEngineFactory(func(_ string) (*Engine, bool) {
			return markerEngineWithEffort("REVIEWER-RW", "low"), true
		}),
		WithAgentWritableModelEngineFactory(func(_ string, target ModelTarget) (*Engine, bool) {
			agentRWTargets = append(agentRWTargets, target)
			if declineAgentSpec {
				return nil, false
			}
			model := target.Model
			if model == "" {
				model = "REVIEWER-RW"
			}
			return markerEngineWithEffort(model, target.ReasoningEffort), true
		}),
	).(*SubagentTool)

	// 1. Named specialist read-only standalone effort & agent+model+effort override.
	res, err := st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-ro", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("specialist ro effort failed: res=%+v err=%v", res, err)
	}
	if len(agentROTargets) != 1 || agentROTargets[0] != (ModelTarget{ReasoningEffort: "high"}) {
		t.Fatalf("specialist ro target = %+v, want {ReasoningEffort:high}", agentROTargets)
	}

	agentROTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-model", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","model":"opus","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("specialist agent+model+effort failed: res=%+v err=%v", res, err)
	}
	if len(agentROTargets) != 1 || agentROTargets[0] != (ModelTarget{Model: "opus", ReasoningEffort: "low"}) {
		t.Fatalf("specialist agent+model+effort target = %+v, want {Model:opus ReasoningEffort:low}", agentROTargets)
	}

	// 2. Named specialist read-write standalone effort allowed; read-write + agent + model still rejected.
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-rw", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","mode":"read-write","reasoning_effort":"xhigh"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("specialist rw effort failed: res=%+v err=%v", res, err)
	}
	if len(agentRWTargets) != 1 || agentRWTargets[0] != (ModelTarget{ReasoningEffort: "xhigh"}) {
		t.Fatalf("specialist rw target = %+v, want {ReasoningEffort:xhigh}", agentRWTargets)
	}
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-rw-model", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","mode":"read-write","model":"opus","reasoning_effort":"xhigh"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || !res.IsError {
		t.Fatalf("read-write+agent+model must still be rejected: res=%+v err=%v", res, err)
	}

	// 3. Fail-closed when specialist factory declines (e.g. inline MCP def).
	declineAgentSpec = true
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-decline", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
		t.Fatalf("declined specialist effort must fail closed: res=%+v err=%v", res, err)
	}
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-spec-rw-decline", "Subagent", json.RawMessage(`{"prompt":"x","agent":"reviewer","mode":"read-write","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
		t.Fatalf("declined writable specialist effort must fail closed: res=%+v err=%v", res, err)
	}
	declineAgentSpec = false

	// 4. Writable explorer standalone effort.
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-rw-effort", "Subagent", json.RawMessage(`{"prompt":"x","mode":"read-write","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("writable explorer effort failed: res=%+v err=%v", res, err)
	}
	if len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT-RW", ReasoningEffort: "high"}) {
		t.Fatalf("writable explorer target = %+v", rwTargets)
	}

	// 5. Fork + reasoning_effort allowed (both read-only and read-write); fork + model + effort rejected.
	roTargets = nil
	var forkChildID session.SessionID
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-fork", "Subagent", json.RawMessage(`{"prompt":"continue","fork":true,"reasoning_effort":"low"}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				forkChildID = session.SessionID(ev.Subagent.ChildID)
			}
		},
		parentCaps{
			children:    newChildRunRegistry(),
			forkHistory: func() []session.Message { return []session.Message{session.NewUserMessage("prior")} },
		})
	if err != nil || res.IsError {
		t.Fatalf("fork + effort failed: res=%+v err=%v", res, err)
	}
	if len(roTargets) != 1 || roTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "low"}) {
		t.Fatalf("fork target = %+v", roTargets)
	}
	forkPersisted, err := store.Load(t.Context(), forkChildID)
	if err != nil || forkPersisted.ReasoningEffort != "low" {
		t.Fatalf("fork persisted effort = %q (err=%v), want low", forkPersisted.ReasoningEffort, err)
	}

	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-fork-model", "Subagent", json.RawMessage(`{"prompt":"continue","fork":true,"model":"m","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{children: newChildRunRegistry(), forkHistory: func() []session.Message { return nil }})
	if err != nil || !res.IsError {
		t.Fatalf("fork+model must still be rejected: res=%+v err=%v", res, err)
	}

	// 6. Resume + reasoning_effort persists across subsequent resume without reasoning_effort.
	roTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume-1", "Subagent", json.RawMessage(`{"prompt":"dig deeper","resume":"`+string(forkChildID)+`","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("resume+effort failed: res=%+v err=%v", res, err)
	}
	if len(roTargets) != 1 || roTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "high"}) {
		t.Fatalf("resume+effort target = %+v", roTargets)
	}
	resumed1, err := store.Load(t.Context(), forkChildID)
	if err != nil || resumed1.ReasoningEffort != "high" {
		t.Fatalf("resumed persisted effort = %q (err=%v), want high", resumed1.ReasoningEffort, err)
	}

	// Subsequent resume omitting reasoning_effort keeps the persisted "high".
	roTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume-2", "Subagent", json.RawMessage(`{"prompt":"keep going","resume":"`+string(forkChildID)+`"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("resume without effort failed: res=%+v err=%v", res, err)
	}
	if len(roTargets) != 1 || roTargets[0].ReasoningEffort != "high" {
		t.Fatalf("second resume target = %+v, want persisted high", roTargets)
	}

	// Background resume + reasoning_effort also persists.
	reg := newChildRunRegistry()
	roTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume-bg", "Subagent", json.RawMessage(`{"prompt":"bg follow-up","resume":"`+string(forkChildID)+`","background":true,"reasoning_effort":"max"}`)),
		memEnv("/ws"), nil, parentCaps{children: reg})
	if err != nil || res.IsError {
		t.Fatalf("bg resume+effort failed: res=%+v err=%v", res, err)
	}
	if doneCh, ok := reg.doneChFor(string(forkChildID)); ok {
		<-doneCh
	}
	resumedBG, err := store.Load(t.Context(), forkChildID)
	if err != nil || resumedBG.ReasoningEffort != "max" {
		t.Fatalf("bg resumed persisted effort = %q (err=%v), want max", resumedBG.ReasoningEffort, err)
	}

	// Legacy persisted child (empty ProviderID/ModelID) resumed with reasoning_effort re-mints and persists.
	legacyID := session.SessionID("subagent-legacy")
	legacySess := newChildSessionInEnvironment(legacyID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, st.childEngine.now())
	if err := store.Save(t.Context(), legacySess); err != nil {
		t.Fatalf("save legacy session: %v", err)
	}
	roTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-legacy-resume", "Subagent", json.RawMessage(`{"prompt":"continue","resume":"subagent-legacy","reasoning_effort":"auto"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("legacy resume+effort failed: res=%+v err=%v", res, err)
	}
	if len(roTargets) != 1 || roTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "auto"}) {
		t.Fatalf("legacy resume target = %+v", roTargets)
	}
	legacyAfter, err := store.Load(t.Context(), legacyID)
	if err != nil || legacyAfter.ReasoningEffort != "auto" {
		t.Fatalf("legacy resumed persisted effort = %q (err=%v), want auto", legacyAfter.ReasoningEffort, err)
	}

	// resume + model + reasoning_effort still rejected.
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume-model", "Subagent", json.RawMessage(`{"prompt":"x","resume":"`+string(forkChildID)+`","model":"m","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || !res.IsError {
		t.Fatalf("resume+model must still be rejected: res=%+v err=%v", res, err)
	}
}

func TestParallelReasoningEffortStandaloneRoutedPrecedenceAndJudge(t *testing.T) {
	var (
		mu    sync.Mutex
		built []ModelTarget
	)
	judgeRan := false
	judge := branchJudgeFunc(func(context.Context, []BranchSummary, string) (int, string, session.AuxiliaryUsage, error) {
		judgeRan = true
		return 0, "best", session.AuxiliaryUsage{}, nil
	})
	pt := NewParallelTool(markerEngineWithEffort("DEFAULT", "high"), routerForker{},
		WithParallelProvider("parent"),
		WithParallelJudge(judge),
		WithParallelSelectorResolver(func(_, _ string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{Target: ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "max"}, ActualProvider: "anthropic"}, nil
		}),
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			mu.Lock()
			built = append(built, target)
			mu.Unlock()
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		})).(*ParallelTool)

	// 1. Standalone reasoning_effort with automatic routing + join=judge: branches get routed model with overridden effort; judge still runs unchanged.
	res, err := pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("par-1", "Parallel", json.RawMessage(`{"tasks":["branch a","branch b"],"join":"judge","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "xhigh", ok: true}
			},
		})
	if err != nil || res.IsError || !judgeRan {
		t.Fatalf("parallel routed + standalone effort failed: res=%+v err=%v judgeRan=%v", res, err, judgeRan)
	}
	// First call is preflight defaultEffortEngine; subsequent calls are routed branches with overridden "low".
	foundRouted := 0
	for _, tgt := range built {
		if tgt.ReasoningEffort != "low" {
			t.Fatalf("expected every parallel target to carry effort=low, got %+v", built)
		}
		if tgt.Model == "routed-m" {
			foundRouted++
		}
	}
	if foundRouted != 2 {
		t.Fatalf("expected 2 routed branches with effort=low, got %+v", built)
	}

	// 2. Explicit model + reasoning_effort overrides alias authored effort ("max" -> "auto").
	built = nil
	res, err = pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("par-2", "Parallel", json.RawMessage(`{"tasks":["a"],"model":"deep","reasoning_effort":"auto"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("parallel explicit model + effort failed: res=%+v err=%v", res, err)
	}
	if len(built) != 1 || built[0] != (ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "auto"}) {
		t.Fatalf("parallel explicit target = %+v", built)
	}

	// 3. Fail-closed when engineFactory is nil.
	noFactory := NewParallelTool(markerEngineWithEffort("DEFAULT", "high"), routerForker{}).(*ParallelTool)
	res, err = noFactory.Execute(t.Context(), session.NewToolCall("par-fail", "Parallel", json.RawMessage(`{"tasks":["a"],"reasoning_effort":"low"}`)), memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
		t.Fatalf("parallel without engineFactory must fail closed: res=%+v err=%v", res, err)
	}
}

type branchJudgeFunc func(context.Context, []BranchSummary, string) (int, string, session.AuxiliaryUsage, error)

func (f branchJudgeFunc) Judge(ctx context.Context, c []BranchSummary, criteria string) (int, string, session.AuxiliaryUsage, error) {
	return f(ctx, c, criteria)
}

func TestTeamReasoningEffortStandaloneRoutedPrecedenceAndFailClosed(t *testing.T) {
	store := memstore.New()
	var targets []ModelTarget
	declineRoute := false
	tt := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		var tgt ModelTarget
		if spec.Selector != nil {
			tgt = spec.Selector.Target
		}
		targets = append(targets, tgt)
		if declineRoute && tgt.Model == "routed-m" {
			return MemberBuild{}
		}
		model := tgt.Model
		if model == "" {
			model = "DEFAULT"
		}
		return MemberBuild{
			Engine:   markerEngineWithEffort(model, tgt.ReasoningEffort),
			Provider: "parent",
		}
	},
		WithTeamToolStore(store),
		WithTeamSelectorResolver(func(_, _ string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{Target: ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "max"}, ActualProvider: "anthropic"}, nil
		}),
	).(*TeamTool)

	// 1. Standalone member reasoning_effort keeps automatic routing active and overrides routed effort; explicit model+effort overrides alias effort.
	args, _ := json.Marshal(teamArgs{
		Goal: "goal",
		Members: []TeamMemberArg{
			{Name: "lead", Role: "lead", ReasoningEffort: "low"},
			{Name: "worker", Role: "work", Model: "deep", ReasoningEffort: "auto"},
		},
	})
	res, err := tt.ExecuteWithParent(t.Context(),
		session.NewToolCall("team-1", "Team", args),
		memEnv(t.TempDir()), nil,
		parentCaps{
			children:          newChildRunRegistry(),
			parentSessionID:   "p",
			parentIncarnation: session.NewIncarnationID(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "xhigh", ok: true}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("team effort failed: res=%+v err=%v", res, err)
	}
	if len(targets) != 2 ||
		targets[0] != (ModelTarget{Provider: "anthropic", Model: "routed-m", ReasoningEffort: "low"}) ||
		targets[1] != (ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "auto"}) {
		t.Fatalf("team built targets = %+v", targets)
	}
	leadSess, err := store.Load(t.Context(), "team-p-team-1-lead")
	if err != nil || leadSess.ReasoningEffort != "low" {
		t.Fatalf("lead persisted effort = %q (err=%v), want low", leadSess.ReasoningEffort, err)
	}
	workerSess, err := store.Load(t.Context(), "team-p-team-1-worker")
	if err != nil || workerSess.ReasoningEffort != "auto" {
		t.Fatalf("worker persisted effort = %q (err=%v), want auto", workerSess.ReasoningEffort, err)
	}

	// 2. Route declined on standalone effort still preserves the requested effort on fallback retry.
	targets = nil
	declineRoute = true
	args2, _ := json.Marshal(teamArgs{Goal: "goal", Members: []TeamMemberArg{{Name: "lead", Role: "lead", ReasoningEffort: "high"}}})
	res, err = tt.ExecuteWithParent(t.Context(),
		session.NewToolCall("team-2", "Team", args2),
		memEnv(t.TempDir()), nil,
		parentCaps{
			children:          newChildRunRegistry(),
			parentSessionID:   "p",
			parentIncarnation: session.NewIncarnationID(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "xhigh", ok: true}
			},
		})
	declineRoute = false
	if err != nil || res.IsError {
		t.Fatalf("team route-declined effort failed: res=%+v err=%v", res, err)
	}
	if len(targets) != 2 || targets[1] != (ModelTarget{ReasoningEffort: "high"}) {
		t.Fatalf("team fallback targets = %+v, want retry with effort=high", targets)
	}

	// 3. Fail-closed when static factory ignores spec.Selector.Target.ReasoningEffort.
	staticTeam := NewTeamTool(func(_ *team.Team, _ MemberSpec, _ string) MemberBuild {
		return MemberBuild{Engine: NewEngine(Deps{LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: allowAllInt(), Model: "static"})}
	}).(*TeamTool)
	res, err = staticTeam.Execute(t.Context(),
		session.NewToolCall("team-fail", "Team", json.RawMessage(`{"goal":"g","members":[{"name":"lead","role":"r","reasoning_effort":"high"}]}`)),
		memEnv(t.TempDir()))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
		t.Fatalf("team static factory must fail closed on reasoning_effort: res=%+v err=%v", res, err)
	}
}

func TestSubagentReasoningEffortFailClosedWithoutFactories(t *testing.T) {
	noFactory := NewSubagentTool(markerEngineWithEffort("DEFAULT", "auto"),
		WithWritableChildEngine(markerEngineWithEffort("DEFAULT-RW", "auto")),
		WithAgentEngines(map[string]*Engine{"rev": markerEngineWithEffort("REV", "auto")}, []AgentMeta{{Name: "rev"}}),
		WithAgentWritableEngineFactory(func(string) (*Engine, bool) { return markerEngineWithEffort("REV-RW", "auto"), true }),
	).(*SubagentTool)

	for _, tc := range []struct {
		name, args string
	}{
		{"ro_standalone", `{"prompt":"x","reasoning_effort":"low"}`},
		{"rw_standalone", `{"prompt":"x","mode":"read-write","reasoning_effort":"low"}`},
		{"agent_ro", `{"prompt":"x","agent":"rev","reasoning_effort":"low"}`},
		{"agent_rw", `{"prompt":"x","agent":"rev","mode":"read-write","reasoning_effort":"low"}`},
		{"fork", `{"prompt":"x","fork":true,"reasoning_effort":"low"}`},
	} {
		res, err := noFactory.ExecuteWithParent(t.Context(),
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnv("/ws"), nil,
			parentCaps{children: newChildRunRegistry(), forkHistory: func() []session.Message { return nil }})
		if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
			t.Fatalf("%s without factory must fail closed: res=%+v err=%v", tc.name, res, err)
		}
	}
}
