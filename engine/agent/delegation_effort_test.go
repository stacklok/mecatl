package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	wantEnum := []string{"inherit", "auto", "low", "medium", "high", "xhigh", "max"}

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
		if err != nil || !res.IsError || !strings.Contains(res.Content, "invalid reasoning_effort") || !strings.Contains(res.Content, "inherit, auto, low, medium, high, xhigh, max") {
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

	// 4. Writable explorer standalone effort & writable fork + effort.
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-rw-effort", "Subagent", json.RawMessage(`{"prompt":"x","mode":"read-write","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("writable explorer effort failed: res=%+v err=%v", res, err)
	}
	if len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT-RW", ReasoningEffort: "high"}) {
		t.Fatalf("writable explorer target = %+v", rwTargets)
	}

	rwTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-rw-fork", "Subagent", json.RawMessage(`{"prompt":"continue","mode":"read-write","fork":true,"reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children:    newChildRunRegistry(),
			forkHistory: func() []session.Message { return []session.Message{session.NewUserMessage("prior")} },
		})
	if err != nil || res.IsError {
		t.Fatalf("writable fork + effort failed: res=%+v err=%v", res, err)
	}
	if len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT-RW", ReasoningEffort: "low"}) {
		t.Fatalf("writable fork target = %+v", rwTargets)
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

	// Writable resume + reasoning_effort updates and persists effort via writableEngineFactory.
	rwTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-resume-rw", "Subagent", json.RawMessage(`{"prompt":"apply edit","mode":"read-write","resume":"`+string(forkChildID)+`","reasoning_effort":"medium"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("writable resume+effort failed: res=%+v err=%v", res, err)
	}
	if len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "medium"}) {
		t.Fatalf("writable resume target = %+v", rwTargets)
	}
	resumedRW, err := store.Load(t.Context(), forkChildID)
	if err != nil || resumedRW.ReasoningEffort != "medium" {
		t.Fatalf("writable resumed persisted effort = %q (err=%v), want medium", resumedRW.ReasoningEffort, err)
	}

	// Legacy persisted child (empty ProviderID/ModelID) resumed with reasoning_effort re-mints, persists,
	// AND a subsequent resume omitting reasoning_effort keeps the persisted effort.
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
	// Follow-up resume omitting reasoning_effort must still honor persisted "auto".
	roTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-legacy-resume-2", "Subagent", json.RawMessage(`{"prompt":"continue again","resume":"subagent-legacy"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("second legacy resume failed: res=%+v err=%v", res, err)
	}
	if len(roTargets) != 1 || roTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "auto"}) {
		t.Fatalf("second legacy resume target = %+v, want persisted auto", roTargets)
	}
	// Writable legacy resume with explicit reasoning_effort uses writableEngineFactory.
	rwTargets = nil
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-legacy-resume-rw", "Subagent", json.RawMessage(`{"prompt":"edit","mode":"read-write","resume":"subagent-legacy","reasoning_effort":"high"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("writable legacy resume+effort failed: res=%+v err=%v", res, err)
	}
	if len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT-RW", ReasoningEffort: "high"}) {
		t.Fatalf("writable legacy resume target = %+v", rwTargets)
	}
	legacyRWAfter, err := store.Load(t.Context(), legacyID)
	if err != nil || legacyRWAfter.ReasoningEffort != "high" {
		t.Fatalf("writable legacy persisted effort = %q (err=%v), want high", legacyRWAfter.ReasoningEffort, err)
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
	store := memstore.New()
	var (
		mu            sync.Mutex
		built         []ModelTarget
		declineRouted bool
	)
	judgeEngine := NewEngine(Deps{
		LLM: mockllm.New(
			mockllm.TextTurn(`{"winner":0,"rationale":"branch 0 wins"}`),
			mockllm.TextTurn(`{"winner":0,"rationale":"branch 0 wins"}`),
		),
		Catalog:         tool.NewCatalog(),
		Policy:          allowAllInt(),
		Model:           "PARENT-JUDGE",
		ReasoningEffort: "high",
	})
	judge := NewEngineJudge(judgeEngine)
	pt := NewParallelTool(markerEngineWithEffort("DEFAULT", "high"), routerForker{},
		WithParallelProvider("parent"),
		WithParallelStore(store),
		WithParallelJudge(judge),
		WithParallelSelectorResolver(func(_, _ string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{Target: ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "max"}, ActualProvider: "anthropic"}, nil
		}),
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			mu.Lock()
			built = append(built, target)
			decline := declineRouted
			mu.Unlock()
			if decline && target.Model == "routed-m" {
				return nil, false
			}
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		})).(*ParallelTool)

	// 1. Standalone reasoning_effort WITHOUT router: exercises defaultEffortEngine path directly
	// and stamps "low" on every persisted branch session while judge stays on parent model/effort.
	branchIDs := map[session.SessionID]struct{}{}
	res, err := pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("par-standalone", "Parallel", json.RawMessage(`{"tasks":["branch a","branch b"],"join":"judge","reasoning_effort":"low"}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvParallelBranch && ev.Parallel != nil && ev.Parallel.ChildID != "" {
				mu.Lock()
				branchIDs[session.SessionID(ev.Parallel.ChildID)] = struct{}{}
				mu.Unlock()
			}
		},
		parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("parallel standalone effort without router failed: res=%+v err=%v", res, err)
	}
	if len(built) != 1 || built[0] != (ModelTarget{Provider: "parent", Model: "DEFAULT", ReasoningEffort: "low"}) {
		t.Fatalf("standalone without router built = %+v, want single defaultEffortEngine at effort=low", built)
	}
	if len(branchIDs) != 2 {
		t.Fatalf("expected 2 persisted branch IDs for standalone Parallel call, got %v", branchIDs)
	}
	for id := range branchIDs {
		bs, loadErr := store.Load(t.Context(), id)
		if loadErr != nil || bs.ReasoningEffort != "low" {
			t.Fatalf("standalone branch %s persisted effort = %q (err=%v), want low", id, bs.ReasoningEffort, loadErr)
		}
	}
	if judgeEngine.Model() != "PARENT-JUDGE" || judgeEngine.ReasoningEffort() != "high" {
		t.Fatalf("judge engine mutated: model=%q effort=%q", judgeEngine.Model(), judgeEngine.ReasoningEffort())
	}

	// 2. Standalone reasoning_effort with route-declined fallback: falls back to defaultEffortEngine (NOT t.childEngine).
	built = nil
	branchIDs = map[session.SessionID]struct{}{}
	declineRouted = true
	res, err = pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("par-decline", "Parallel", json.RawMessage(`{"tasks":["branch a"],"reasoning_effort":"xhigh"}`)),
		memEnv("/ws"),
		func(ev session.Event) {
			if ev.Type == session.EvParallelBranch && ev.Parallel != nil && ev.Parallel.ChildID != "" {
				mu.Lock()
				branchIDs[session.SessionID(ev.Parallel.ChildID)] = struct{}{}
				mu.Unlock()
			}
		},
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "low", ok: true}
			},
		})
	declineRouted = false
	if err != nil || res.IsError {
		t.Fatalf("parallel route-declined effort failed: res=%+v err=%v", res, err)
	}
	if len(branchIDs) != 1 {
		t.Fatalf("expected 1 unique branch ID on route-declined call, got %v", branchIDs)
	}
	for id := range branchIDs {
		declinedSess, loadErr := store.Load(t.Context(), id)
		if loadErr != nil || declinedSess.ReasoningEffort != "xhigh" {
			t.Fatalf("route-declined branch persisted effort = %q (err=%v), want xhigh (not parent high)", declinedSess.ReasoningEffort, loadErr)
		}
	}

	// 3. Standalone reasoning_effort with automatic routing + join=judge: branches get routed model with overridden effort.
	built = nil
	res, err = pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("par-1", "Parallel", json.RawMessage(`{"tasks":["branch a","branch b"],"join":"judge","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "xhigh", ok: true}
			},
		})
	if err != nil || res.IsError {
		t.Fatalf("parallel routed + standalone effort failed: res=%+v err=%v", res, err)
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

	// 4. Explicit model + reasoning_effort overrides alias authored effort ("max" -> "auto").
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

	// 5. Fail-closed when engineFactory is nil.
	noFactory := NewParallelTool(markerEngineWithEffort("DEFAULT", "high"), routerForker{}).(*ParallelTool)
	res, err = noFactory.Execute(t.Context(), session.NewToolCall("par-fail", "Parallel", json.RawMessage(`{"tasks":["a"],"reasoning_effort":"low"}`)), memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
		t.Fatalf("parallel without engineFactory must fail closed: res=%+v err=%v", res, err)
	}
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

	// 3. Named specialist member with standalone reasoning_effort, model+effort, and provider-bearing rejection.
	var specSeen []MemberSpec
	specTeam := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		specSeen = append(specSeen, spec)
		effort := ""
		if spec.Selector != nil {
			effort = spec.Selector.Target.ReasoningEffort
		}
		return MemberBuild{Engine: markerEngineWithEffort("SPEC", effort), Provider: "parent"}
	}, WithTeamSelectorResolver(func(provider, model string) (ResolvedModelSelector, error) {
		return ResolvedModelSelector{
			Target:          ModelTarget{Provider: provider, Model: model, ReasoningEffort: "max"},
			ActualProvider:  provider,
			ProviderBearing: provider != "",
		}, nil
	})).(*TeamTool)
	specArgs, _ := json.Marshal(teamArgs{
		Goal: "goal",
		Members: []TeamMemberArg{
			{Name: "lead", Role: "lead", Agent: "reviewer", ReasoningEffort: "low"},
			{Name: "peer", Role: "review", Agent: "reviewer", Model: "opus", ReasoningEffort: "high"},
		},
	})
	res, err = specTeam.Execute(t.Context(), session.NewToolCall("team-spec", "Team", specArgs), memEnv(t.TempDir()))
	if err != nil || res.IsError {
		t.Fatalf("team named specialist effort failed: res=%+v err=%v", res, err)
	}
	if len(specSeen) != 2 ||
		specSeen[0].AgentType != "reviewer" || specSeen[0].Selector == nil || specSeen[0].Selector.Target != (ModelTarget{ReasoningEffort: "low"}) ||
		specSeen[1].AgentType != "reviewer" || specSeen[1].Selector == nil || specSeen[1].Selector.Target != (ModelTarget{Model: "opus", ReasoningEffort: "high"}) {
		t.Fatalf("unexpected team specialist specs: %+v", specSeen)
	}
	badSpecArgs, _ := json.Marshal(teamArgs{
		Goal:    "goal",
		Members: []TeamMemberArg{{Name: "lead", Role: "lead", Agent: "reviewer", Provider: "anthropic", Model: "opus", ReasoningEffort: "low"}},
	})
	res, err = specTeam.Execute(t.Context(), session.NewToolCall("team-spec-bad", "Team", badSpecArgs), memEnv(t.TempDir()))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "provider-bearing") {
		t.Fatalf("team named specialist provider-bearing + effort must fail: res=%+v err=%v", res, err)
	}

	// 4. Supervisor.AddMember fails closed BEFORE forking workspace and removes member from team when factory declines reasoning_effort (returns nil Engine).
	forkCalled := false
	countingForker := forkerFunc(func(_ context.Context, env tool.Environment, _ string) (tool.Environment, func() error, string, error) {
		forkCalled = true
		return env, func() error { return nil }, "", nil
	})
	tm := team.New("sup-fail")
	sup := NewSupervisor(tm, memEnv(t.TempDir()), func(_ MemberSpec, _ string) MemberBuild {
		return MemberBuild{}
	}, WithForker(countingForker))
	if err := sup.AddMember(t.Context(), MemberSpec{
		Name: "lead", Lead: true, Mutating: true, InitialPrompt: "go",
		Selector: &ResolvedModelSelector{Target: ModelTarget{ReasoningEffort: "high"}},
	}); !errors.Is(err, ErrNilEngine) {
		t.Fatalf("Supervisor.AddMember must fail closed with ErrNilEngine when factory declines, got %v", err)
	}
	if forkCalled {
		t.Fatal("Supervisor.AddMember must reject declined factory before invoking forker")
	}
	if len(tm.Members()) != 0 {
		t.Fatalf("rejected member must be removed from team.Team, got %+v", tm.Members())
	}

	// 5. Fail-closed at TeamTool when factory declines effort-only override by returning a nil Engine.
	decliningTeam := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		if spec.Selector != nil && spec.Selector.Target.ReasoningEffort != "" {
			return MemberBuild{}
		}
		return MemberBuild{Engine: markerEngineWithEffort("static", "")}
	}).(*TeamTool)
	res, err = decliningTeam.Execute(t.Context(),
		session.NewToolCall("team-fail", "Team", json.RawMessage(`{"goal":"g","members":[{"name":"lead","role":"r","reasoning_effort":"high"}]}`)),
		memEnv(t.TempDir()))
	if err != nil || !res.IsError || !strings.Contains(res.Content, ErrNilEngine.Error()) {
		t.Fatalf("team declining factory must fail closed on reasoning_effort: res=%+v err=%v", res, err)
	}

	// 6. Regression (0dfa2f0): effort-only selector + declined automatic route + empty build.Provider
	// must NOT stamp the declined routed provider onto the member session.
	supStore := memstore.New()
	tm2 := team.New("sup-decline-prov")
	sup2 := NewSupervisor(tm2, memEnv(t.TempDir()), func(spec MemberSpec, routedModel string) MemberBuild {
		if routedModel != "" {
			return MemberBuild{}
		}
		return MemberBuild{Engine: markerEngineWithEffort("fallback-m", spec.Selector.Target.ReasoningEffort)}
	}, WithMemberStore(supStore), WithMemberSessionPrefix(TeamSessionPrefix+"sup-decline-prov"), withParentCaps(parentCaps{
		routeDecision: func(context.Context, string) modelRoutingResult {
			return modelRoutingResult{category: "deep", provider: "routed-prov", model: "routed-m", reasoningEffort: "max", ok: true}
		},
	}))
	if err := sup2.AddMember(t.Context(), MemberSpec{
		Name: "lead", Lead: true, InitialPrompt: "go",
		Selector: &ResolvedModelSelector{Target: ModelTarget{ReasoningEffort: "low"}},
	}); err != nil {
		t.Fatalf("AddMember declined route with effort-only selector: %v", err)
	}
	memberSess, err := supStore.Load(t.Context(), MemberSessionID("sup-decline-prov", "lead"))
	if err != nil {
		t.Fatalf("load member session: %v", err)
	}
	if memberSess.ProviderID != "" {
		t.Fatalf("declined route with empty build.Provider must not stamp routed provider, got %q", memberSess.ProviderID)
	}
	if memberSess.ReasoningEffort != "low" {
		t.Fatalf("effort-only member ReasoningEffort = %q, want low", memberSess.ReasoningEffort)
	}
}

type forkerFunc func(context.Context, tool.Environment, string) (tool.Environment, func() error, string, error)

func (f forkerFunc) Fork(ctx context.Context, env tool.Environment, label string) (tool.Environment, func() error, string, error) {
	return f(ctx, env, label)
}

func TestSubagentReasoningEffortFailClosedWithoutFactories(t *testing.T) {
	store := memstore.New()
	legacyID := session.SessionID("subagent-nofac-legacy")
	legacySess := newChildSessionInEnvironment(legacyID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, markerEngineWithEffort("DEFAULT", "auto").now())
	if err := store.Save(t.Context(), legacySess); err != nil {
		t.Fatalf("save legacy session: %v", err)
	}

	noFactory := NewSubagentTool(markerEngineWithEffort("DEFAULT", "auto"),
		WithSubagentStore(store),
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
		{"resume_ro", `{"prompt":"x","resume":"subagent-nofac-legacy","reasoning_effort":"low"}`},
		{"resume_rw", `{"prompt":"x","mode":"read-write","resume":"subagent-nofac-legacy","reasoning_effort":"low"}`},
	} {
		res, err := noFactory.ExecuteWithParent(t.Context(),
			session.NewToolCall(session.ToolCallID("call-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnv("/ws"), nil,
			parentCaps{children: newChildRunRegistry(), forkHistory: func() []session.Message { return nil }})
		if err != nil || !res.IsError || !strings.Contains(res.Content, "reasoning_effort") {
			t.Fatalf("%s without factory must fail closed: res=%+v err=%v", tc.name, res, err)
		}
	}

	// Resume when factory returns an engine with empty ReasoningEffort must not persist an untruthful effort.
	persistedID := session.SessionID("subagent-silent-fac")
	persistedSess := newChildSessionInEnvironment(persistedID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, markerEngineWithEffort("DEFAULT", "low").now())
	persistedSess.ProviderID = "parent"
	persistedSess.ModelID = "DEFAULT"
	persistedSess.ReasoningEffort = "low"
	if err := store.Save(t.Context(), persistedSess); err != nil {
		t.Fatalf("save persisted session: %v", err)
	}
	silentFactory := NewSubagentTool(markerEngineWithEffort("DEFAULT", "low"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			return markerEngineWithEffort(target.Model, ""), true
		})).(*SubagentTool)
	res, err := silentFactory.ExecuteWithParent(t.Context(),
		session.NewToolCall("call-silent-resume", "Subagent", json.RawMessage(`{"prompt":"x","resume":"subagent-silent-fac","reasoning_effort":"max"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("silent factory resume failed: res=%+v err=%v", res, err)
	}
	loaded, err := store.Load(t.Context(), persistedID)
	if err != nil || loaded.ReasoningEffort != "low" {
		t.Fatalf("silent factory resume must not overwrite persisted effort untruthfully: got %q (err=%v), want low", loaded.ReasoningEffort, err)
	}
}

func TestSubagentRoutableSpecialistAndResolverlessModelEffort(t *testing.T) {
	var (
		roTargets   []ModelTarget
		rwTargets   []ModelTarget
		specTargets []ModelTarget
		decline     bool
	)
	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "medium"),
		WithSubagentProvider("parent"),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			roTargets = append(roTargets, target)
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
		WithWritableChildEngine(markerEngineWithEffort("DEFAULT-RW", "medium")),
		WithWritableEngineFactory(func(target ModelTarget) (*Engine, bool) {
			rwTargets = append(rwTargets, target)
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
		WithAgentEngines(map[string]*Engine{"rev": markerEngineWithEffort("REV", "medium")}, []AgentMeta{{Name: "rev"}}),
		WithRoutableAgents([]string{"rev"}),
		WithAgentModelEngineFactory(func(_ string, target ModelTarget) (*Engine, bool) {
			specTargets = append(specTargets, target)
			if decline && target.Model == "routed-m" {
				return nil, false
			}
			model := target.Model
			if model == "" {
				model = "REV"
			}
			return markerEngineWithEffort(model, target.ReasoningEffort), true
		}),
	).(*SubagentTool)

	// 1. Resolver-less model + reasoning_effort (both read-only and writable).
	res, err := st.Execute(t.Context(), session.NewToolCall("c-ro-m", "Subagent", json.RawMessage(`{"prompt":"x","model":"m1","reasoning_effort":"low"}`)), memEnv("/ws"))
	if err != nil || res.IsError || len(roTargets) != 1 || roTargets[0] != (ModelTarget{Model: "m1", ReasoningEffort: "low"}) {
		t.Fatalf("resolver-less RO model+effort: res=%+v err=%v targets=%+v", res, err, roTargets)
	}
	res, err = st.Execute(t.Context(), session.NewToolCall("c-rw-m", "Subagent", json.RawMessage(`{"prompt":"x","mode":"read-write","model":"m2","reasoning_effort":"high"}`)), memEnv("/ws"))
	if err != nil || res.IsError || len(rwTargets) != 1 || rwTargets[0] != (ModelTarget{Model: "m2", ReasoningEffort: "high"}) {
		t.Fatalf("resolver-less RW model+effort: res=%+v err=%v targets=%+v", res, err, rwTargets)
	}

	// 2. Routable specialist + standalone reasoning_effort: route hit overrides routed effort.
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("c-spec-route", "Subagent", json.RawMessage(`{"prompt":"x","agent":"rev","reasoning_effort":"low"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "max", ok: true}
			},
		})
	if err != nil || res.IsError || len(specTargets) != 1 || specTargets[0] != (ModelTarget{Provider: "anthropic", Model: "routed-m", ReasoningEffort: "low"}) {
		t.Fatalf("routable specialist hit: res=%+v err=%v targets=%+v", res, err, specTargets)
	}

	// 3. Routable specialist + standalone reasoning_effort: route decline falls back to effort-only specialist rebuild.
	specTargets = nil
	decline = true
	res, err = st.ExecuteWithParent(t.Context(),
		session.NewToolCall("c-spec-decline", "Subagent", json.RawMessage(`{"prompt":"x","agent":"rev","reasoning_effort":"xhigh"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			children: newChildRunRegistry(),
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "routed-m", reasoningEffort: "low", ok: true}
			},
		})
	if err != nil || res.IsError || len(specTargets) != 2 || specTargets[1] != (ModelTarget{ReasoningEffort: "xhigh"}) {
		t.Fatalf("routable specialist decline fallback: res=%+v err=%v targets=%+v", res, err, specTargets)
	}
}

func TestDelegationReasoningEffortInheritNoOp(t *testing.T) {
	store := memstore.New()
	var subFacCalls int
	st := NewSubagentTool(markerEngineWithEffort("DEFAULT", "medium"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithSubagentSelectorResolver(func(_, _ string) (ResolvedModelSelector, error) {
			return ResolvedModelSelector{
				Target:         ModelTarget{Provider: "anthropic", Model: "claude-opus", ReasoningEffort: "max"},
				ActualProvider: "anthropic",
			}, nil
		}),
		WithSubagentEngineFactory(func(target ModelTarget) (*Engine, bool) {
			subFacCalls++
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
	).(*SubagentTool)

	// 1. Standalone Subagent with "inherit" does not call factory and keeps default engine effort.
	res, err := st.Execute(t.Context(), session.NewToolCall("inh-sub", "Subagent", json.RawMessage(`{"prompt":"x","reasoning_effort":"inherit"}`)), memEnv("/ws"))
	if err != nil || res.IsError || subFacCalls != 0 {
		t.Fatalf("Subagent standalone inherit: res=%+v err=%v facCalls=%d", res, err, subFacCalls)
	}
	sess, err := store.Load(t.Context(), "subagent-inh-sub")
	if err != nil || sess.ReasoningEffort != "medium" {
		t.Fatalf("Subagent standalone inherit persisted=%q (err=%v), want medium", sess.ReasoningEffort, err)
	}

	// 2. Subagent with alias + "inherit" preserves alias effort ("max"), unlike "auto".
	res, err = st.Execute(t.Context(), session.NewToolCall("inh-alias", "Subagent", json.RawMessage(`{"prompt":"x","model":"deep","reasoning_effort":"inherit"}`)), memEnv("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("Subagent alias inherit: res=%+v err=%v", res, err)
	}
	sess, err = store.Load(t.Context(), "subagent-inh-alias")
	if err != nil || sess.ReasoningEffort != "max" {
		t.Fatalf("Subagent alias inherit persisted=%q (err=%v), want max", sess.ReasoningEffort, err)
	}

	// 3. Resume with "inherit" preserves the resumed child's persisted effort ("max").
	res, err = st.Execute(t.Context(), session.NewToolCall("inh-resume", "Subagent", json.RawMessage(`{"prompt":"more","resume":"subagent-inh-alias","reasoning_effort":"inherit"}`)), memEnv("/ws"))
	if err != nil || res.IsError {
		t.Fatalf("Subagent resume inherit: res=%+v err=%v", res, err)
	}
	sess, err = store.Load(t.Context(), "subagent-inh-alias")
	if err != nil || sess.ReasoningEffort != "max" {
		t.Fatalf("Subagent resume inherit persisted=%q (err=%v), want max", sess.ReasoningEffort, err)
	}

	// 4. Parallel with "inherit" preserves routed effort without overriding.
	var parSeen ModelTarget
	pt := NewParallelTool(markerEngineWithEffort("DEFAULT", "medium"), routerForker{},
		WithParallelProvider("parent"),
		WithParallelEngineFactory(func(target ModelTarget) (*Engine, bool) {
			parSeen = target
			return markerEngineWithEffort(target.Model, target.ReasoningEffort), true
		}),
	).(*ParallelTool)
	res, err = pt.ExecuteWithParent(t.Context(),
		session.NewToolCall("inh-par", "Parallel", json.RawMessage(`{"tasks":["t1"],"reasoning_effort":"inherit"}`)),
		memEnv("/ws"), nil,
		parentCaps{
			routeDecision: func(context.Context, string) modelRoutingResult {
				return modelRoutingResult{category: "deep", provider: "anthropic", model: "opus", reasoningEffort: "high", ok: true}
			},
		})
	if err != nil || res.IsError || parSeen != (ModelTarget{Provider: "anthropic", Model: "opus", ReasoningEffort: "high"}) {
		t.Fatalf("Parallel inherit routed target = %+v (res=%+v err=%v), want high", parSeen, res, err)
	}

	// 5. Team member with "inherit" leaves spec.Selector nil when no model/route is set.
	var tmSpec MemberSpec
	tt := NewTeamTool(func(_ *team.Team, spec MemberSpec, _ string) MemberBuild {
		tmSpec = spec
		return MemberBuild{Engine: markerEngineWithEffort("DEFAULT", "medium"), Provider: "parent"}
	}).(*TeamTool)
	res, err = tt.Execute(t.Context(),
		session.NewToolCall("inh-team", "Team", json.RawMessage(`{"goal":"g","members":[{"name":"lead","role":"r","reasoning_effort":"inherit"}]}`)),
		memEnv(t.TempDir()))
	if err != nil || res.IsError || tmSpec.Selector != nil {
		t.Fatalf("Team inherit spec.Selector = %+v (res=%+v err=%v), want nil", tmSpec.Selector, res, err)
	}
}

func TestDelegationReasoningEffortFactoryDeclinePaths(t *testing.T) {
	store := memstore.New()
	now := markerEngineWithEffort("DEFAULT", "auto").now()

	// Seed three resumable child sessions:
	// 1) bound (provider+model+effort)
	boundID := session.SessionID("subagent-decline-bound")
	boundSess := newChildSessionInEnvironment(boundID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, now)
	boundSess.ProviderID = "parent"
	boundSess.ModelID = "DEFAULT"
	boundSess.ReasoningEffort = "low"
	if err := store.Save(t.Context(), boundSess); err != nil {
		t.Fatalf("save bound session: %v", err)
	}
	// 2) legacy provider-less with no persisted effort
	legacyPlainID := session.SessionID("subagent-decline-legacy-plain")
	legacyPlain := newChildSessionInEnvironment(legacyPlainID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, now)
	if err := store.Save(t.Context(), legacyPlain); err != nil {
		t.Fatalf("save legacy plain session: %v", err)
	}
	// 3) legacy provider-less WITH persisted effort
	legacyEffortID := session.SessionID("subagent-decline-legacy-effort")
	legacyEffort := newChildSessionInEnvironment(legacyEffortID, session.ModeDefault, memEnv("/ws"), session.Limits{MaxTurns: 5}, now)
	legacyEffort.ReasoningEffort = "high"
	if err := store.Save(t.Context(), legacyEffort); err != nil {
		t.Fatalf("save legacy effort session: %v", err)
	}

	decliningSub := NewSubagentTool(markerEngineWithEffort("DEFAULT", "auto"),
		WithSubagentProvider("parent"),
		WithSubagentStore(store),
		WithWritableChildEngine(markerEngineWithEffort("DEFAULT-RW", "auto")),
		WithSubagentEngineFactory(func(ModelTarget) (*Engine, bool) { return nil, false }),
		WithWritableEngineFactory(func(ModelTarget) (*Engine, bool) { return nil, false }),
	).(*SubagentTool)

	for _, tc := range []struct {
		name, args, wantSubstr string
	}{
		{"ro_standalone", `{"prompt":"x","reasoning_effort":"low"}`, "failed to apply `reasoning_effort`"},
		{"rw_standalone", `{"prompt":"x","mode":"read-write","reasoning_effort":"low"}`, "failed to apply `reasoning_effort`"},
		{"resume_bound_effort", `{"prompt":"x","resume":"subagent-decline-bound","reasoning_effort":"max"}`, "unknown or unavailable"},
		{"resume_legacy_explicit_effort", `{"prompt":"x","resume":"subagent-decline-legacy-plain","reasoning_effort":"max"}`, "failed to apply `reasoning_effort`"},
		{"resume_rw_legacy_explicit_effort", `{"prompt":"x","mode":"read-write","resume":"subagent-decline-legacy-plain","reasoning_effort":"max"}`, "failed to apply `reasoning_effort`"},
	} {
		res, err := decliningSub.ExecuteWithParent(t.Context(),
			session.NewToolCall(session.ToolCallID("dec-"+tc.name), "Subagent", json.RawMessage(tc.args)),
			memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
		if err != nil || !res.IsError || !strings.Contains(res.Content, tc.wantSubstr) {
			t.Fatalf("%s factory decline = (%+v, %v), want error containing %q", tc.name, res, err, tc.wantSubstr)
		}
	}

	// Legacy provider-less session with persisted ReasoningEffort and NO explicit args.ReasoningEffort:
	// factory decline falls back gracefully to the prebuilt engine rather than failing resume.
	res, err := decliningSub.ExecuteWithParent(t.Context(),
		session.NewToolCall("dec-legacy-fallback", "Subagent", json.RawMessage(`{"prompt":"x","resume":"subagent-decline-legacy-effort"}`)),
		memEnv("/ws"), nil, parentCaps{children: newChildRunRegistry()})
	if err != nil || res.IsError {
		t.Fatalf("legacy persisted-effort factory decline should fall back gracefully: res=%+v err=%v", res, err)
	}

	// Parallel standalone reasoning_effort fails closed when engineFactory declines (returns nil, false).
	decliningPar := NewParallelTool(markerEngineWithEffort("DEFAULT", "auto"), routerForker{},
		WithParallelProvider("parent"),
		WithParallelEngineFactory(func(ModelTarget) (*Engine, bool) { return nil, false }),
	).(*ParallelTool)
	res, err = decliningPar.Execute(t.Context(),
		session.NewToolCall("dec-par", "Parallel", json.RawMessage(`{"tasks":["a"],"reasoning_effort":"high"}`)),
		memEnv("/ws"))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "failed to apply `reasoning_effort`") {
		t.Fatalf("Parallel factory decline = (%+v, %v), want failed to apply reasoning_effort error", res, err)
	}
}
