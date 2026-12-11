package app

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func requestedOf(t *testing.T, provider port.LLMProvider) string {
	t.Helper()
	ep, ok := provider.(*effortProvider)
	if !ok {
		return ""
	}
	return ep.requested
}

func TestAliasEffortSessionAndPlanPrecedence(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
			{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})},
			{ID: "gpt-other", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})},
		},
		providerAnthropic: {
			{ID: "claude-opus", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax})},
		},
	})

	baseCfg := Config{
		Model:              "gpt-5",
		defaultAliasEffort: "medium",
		ReasoningEffort:    "high",
		ModelAliasTargets: ModelAliases{
			"main":       {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "medium"},
			"main-plan":  {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "xhigh"},
			"plan-plain": {ProviderID: providerOpenAI, Model: "gpt-other"},
			"plan-auto":  {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "auto"},
			"plan-cross": {ProviderID: providerAnthropic, Model: "claude-opus", Effort: "max"},
		},
		ModelSlots:            map[string]string{slotPlan: "main-plan"},
		modelProviderRegistry: reg,
	}

	// Default mode: models.default alias effort beats YAML reasoning-effort.
	got := resolvedSessionProjection(baseCfg, reg, server.ProviderSelector{}, session.ModeDefault)
	if got.ModelID != "gpt-5" || got.RequestedReasoningEffort != "medium" || got.ReasoningEffort != "medium" {
		t.Fatalf("default mode projection = %+v, want gpt-5 medium/medium", got)
	}

	// Plan mode on the SAME model: picks up plan alias effort (xhigh) and promotes from shared engine.
	gotPlan := resolvedSessionProjection(baseCfg, reg, server.ProviderSelector{}, session.ModePlan)
	if gotPlan.ModelID != "gpt-5" || gotPlan.RequestedReasoningEffort != "xhigh" || gotPlan.ReasoningEffort != "xhigh" {
		t.Fatalf("plan mode projection = %+v, want gpt-5 xhigh/xhigh", gotPlan)
	}
	needs := modeNeedsEngine(baseCfg)
	if needs == nil || !needs(session.ModePlan) || needs(session.ModeDefault) {
		t.Fatalf("modeNeedsEngine for same-model plan effort switch: nil=%v plan=%v default=%v", needs == nil, needs != nil && needs(session.ModePlan), needs != nil && needs(session.ModeDefault))
	}

	// CLI --reasoning-effort beats both models.default and models.slots.plan alias efforts.
	cliCfg := baseCfg
	cliCfg.ReasoningEffort = "low"
	cliCfg.ReasoningEffortFlagSet = true
	if got := resolvedSessionProjection(cliCfg, reg, server.ProviderSelector{}, session.ModeDefault); got.RequestedReasoningEffort != "low" {
		t.Fatalf("CLI --reasoning-effort default = %+v, want low", got)
	}
	if got := resolvedSessionProjection(cliCfg, reg, server.ProviderSelector{}, session.ModePlan); got.RequestedReasoningEffort != "low" {
		t.Fatalf("CLI --reasoning-effort plan = %+v, want low", got)
	}

	// CLI --reasoning-effort auto explicitly beats alias effort.
	cliAuto := baseCfg
	cliAuto.ReasoningEffort = "auto"
	cliAuto.ReasoningEffortFlagSet = true
	if got := resolvedSessionProjection(cliAuto, reg, server.ProviderSelector{}, session.ModePlan); got.RequestedReasoningEffort != "" {
		t.Fatalf("CLI --reasoning-effort auto = %+v, want Auto", got)
	}

	// Per-session /effort beats CLI --reasoning-effort and aliases (including explicit "auto").
	if got := resolvedSessionProjection(cliCfg, reg, server.ProviderSelector{ReasoningEffort: "high"}, session.ModePlan); got.RequestedReasoningEffort != "high" {
		t.Fatalf("per-session /effort high = %+v, want high", got)
	}
	if got := resolvedSessionProjection(baseCfg, reg, server.ProviderSelector{ReasoningEffort: "auto"}, session.ModePlan); got.RequestedReasoningEffort != "" {
		t.Fatalf("per-session /effort auto = %+v, want Auto", got)
	}

	// Explicit /models selection resets to Auto: neither models.default's alias effort nor the
	// YAML reasoning-effort applies, even when the selector happens to name the configured
	// default pair. models.slots.plan alias effort still applies when entering Plan mode on
	// that provider.
	explicitSel := server.ProviderSelector{ProviderID: providerOpenAI, ModelID: "gpt-other"}
	if got := resolvedSessionProjection(baseCfg, reg, explicitSel, session.ModeDefault); got.RequestedReasoningEffort != "" {
		t.Fatalf("explicit /models default mode = %+v, want Auto (not YAML high, not models.default medium)", got)
	}
	explicitDefaultPair := server.ProviderSelector{ProviderID: providerOpenAI, ModelID: "gpt-5"}
	if got := resolvedSessionProjection(baseCfg, reg, explicitDefaultPair, session.ModeDefault); got.RequestedReasoningEffort != "" {
		t.Fatalf("explicit selector matching default pair = %+v, want Auto", got)
	}
	if got := resolvedSessionProjection(baseCfg, reg, explicitSel, session.ModePlan); got.ModelID != "gpt-5" || got.RequestedReasoningEffort != "xhigh" {
		t.Fatalf("explicit /models plan mode = %+v, want gpt-5 xhigh", got)
	}

	// Plan slot omitting effort resolves to Auto, NOT models.default's effort and NOT the
	// YAML reasoning-effort (baseCfg sets high).
	planPlainCfg := baseCfg
	planPlainCfg.ModelSlots = map[string]string{slotPlan: "plan-plain"}
	if got := resolvedSessionProjection(planPlainCfg, reg, server.ProviderSelector{}, session.ModePlan); got.ModelID != "gpt-other" || got.RequestedReasoningEffort != "" {
		t.Fatalf("plan alias without effort = %+v, want gpt-other Auto (not default alias medium)", got)
	}

	// Plan slot with explicit effort: auto overrides YAML reasoning-effort: high.
	planAutoCfg := baseCfg
	planAutoCfg.ModelSlots = map[string]string{slotPlan: "plan-auto"}
	if got := resolvedSessionProjection(planAutoCfg, reg, server.ProviderSelector{}, session.ModePlan); got.RequestedReasoningEffort != "" {
		t.Fatalf("plan alias effort: auto = %+v, want Auto", got)
	}

	// Unset plan slot keeps models.default alias effort in Plan mode.
	noPlanCfg := baseCfg
	noPlanCfg.ModelSlots = nil
	if got := resolvedSessionProjection(noPlanCfg, reg, server.ProviderSelector{}, session.ModePlan); got.RequestedReasoningEffort != "medium" {
		t.Fatalf("unset plan slot = %+v, want medium from models.default", got)
	}

	// Cross-provider plan slot falls back to ordinary model AND ordinary alias effort.
	crossPlanCfg := baseCfg
	crossPlanCfg.ModelSlots = map[string]string{slotPlan: "plan-cross"}
	if got := resolvedSessionProjection(crossPlanCfg, reg, server.ProviderSelector{}, session.ModePlan); got.ModelID != "gpt-5" || got.RequestedReasoningEffort != "medium" {
		t.Fatalf("cross-provider plan fallback = %+v, want gpt-5 medium", got)
	}

	// models.default explicit effort: auto overrides YAML reasoning-effort: high.
	defAutoCfg := baseCfg
	defAutoCfg.defaultAliasEffort = "auto"
	defAutoCfg.ModelSlots = nil
	if got := resolvedSessionProjection(defAutoCfg, reg, server.ProviderSelector{}, session.ModeDefault); got.RequestedReasoningEffort != "" {
		t.Fatalf("models.default effort: auto = %+v, want Auto", got)
	}
}

func TestAliasEffortCLIDefaultModelAndSettingsFold(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	content := `reasoning-effort: high
models:
  default_provider: openai
  aliases:
    neon:
      model: gpt-5
      effort: medium
    neon-plan:
      model: gpt-5
      effort: xhigh
    quick:
      provider: anthropic
      model: claude-haiku-4-5
      effort: low
  default: neon
  slots:
    plan: neon-plan
`
	if err := os.WriteFile(settingsPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	res := permconfig.New(permconfig.Options{ExplicitFiles: []string{settingsPath}})

	// YAML models.default with optional-provider object alias binds default_provider AND preserves effort.
	cfg := Config{permResolver: res}
	cfg = foldOperatorReasoningEffort(cfg)
	cliKeys := captureCLIModelKeys(cfg)
	cfg = foldOperatorModelSlots(cfg)
	cfg = foldOperatorDefaultProvider(cfg)
	cfg = bindOperatorModelProvider(cfg, cliKeys)
	cfg = foldOperatorPairModelDefault(cfg, cliKeys)
	cfg, err := applyDeploymentDefaultTarget(cfg)
	if err != nil {
		t.Fatalf("applyDeploymentDefaultTarget: %v", err)
	}
	if cfg.DefaultProvider != "openai" || cfg.DefaultModel != "gpt-5" || cfg.defaultAliasEffort != "medium" {
		t.Fatalf("YAML default fold = (provider=%q model=%q effort=%q), want (openai, gpt-5, medium)", cfg.DefaultProvider, cfg.DefaultModel, cfg.defaultAliasEffort)
	}
	if got := cfg.ModelAliasTargets["neon-plan"]; got != (ModelTarget{ProviderID: "openai", Model: "gpt-5", Effort: "xhigh"}) {
		t.Fatalf("bound neon-plan alias = %+v", got)
	}

	// CLI --model <alias> picks up alias model, provider, and effort.
	cliModelCfg := Config{Model: "neon-plan", permResolver: res}
	cliModelCfg = foldOperatorReasoningEffort(cliModelCfg)
	cliKeys2 := captureCLIModelKeys(cliModelCfg)
	cliModelCfg = foldOperatorModelSlots(cliModelCfg)
	cliModelCfg = foldOperatorDefaultProvider(cliModelCfg)
	cliModelCfg = bindOperatorModelProvider(cliModelCfg, cliKeys2)
	cliModelCfg = foldOperatorPairModelDefault(cliModelCfg, cliKeys2)
	cliModelCfg, err = applyDeploymentDefaultTarget(cliModelCfg)
	if err != nil {
		t.Fatalf("applyDeploymentDefaultTarget CLI --model: %v", err)
	}
	if cliModelCfg.Model != "gpt-5" || cliModelCfg.defaultAliasEffort != "xhigh" {
		t.Fatalf("CLI --model neon-plan = (model=%q effort=%q), want (gpt-5, xhigh)", cliModelCfg.Model, cliModelCfg.defaultAliasEffort)
	}

	// CLI --model-alias replaces the whole YAML target, clearing YAML effort.
	overrideCfg := Config{ModelAliases: map[string]string{"neon": "gpt-5-mini"}, permResolver: res}
	cliKeys3 := captureCLIModelKeys(overrideCfg)
	overrideCfg = foldOperatorModelSlots(overrideCfg)
	overrideCfg = foldOperatorDefaultProvider(overrideCfg)
	overrideCfg = bindOperatorModelProvider(overrideCfg, cliKeys3)
	if got, ok := lookupModelAliasTarget(overrideCfg, "neon"); !ok || got.Model != "gpt-5-mini" || got.Effort != "" {
		t.Fatalf("CLI --model-alias override = %+v, want gpt-5-mini with empty effort", got)
	}
}

func TestAliasEffortAgentDefRootSession(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI:    {{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})}},
		providerAnthropic: {{ID: "claude-opus", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})}},
	})
	cfg := Config{
		Model:           "gpt-5",
		ReasoningEffort: "high",
		ModelAliasTargets: ModelAliases{
			"opus":  {ProviderID: providerAnthropic, Model: "claude-opus", Effort: "xhigh"},
			"quick": {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "auto"},
		},
	}

	// Def alias effort xhigh wins over YAML reasoning-effort: high.
	_, pid, model, aliasEffort, _, err := resolveAgentDefRootProviderModel(
		cfg, reg, agents.AgentDef{Name: "arch", Model: "opus"}, sharedEffort(reg, providerOpenAI), providerOpenAI, server.ProviderSelector{})
	if err != nil || pid != providerAnthropic || model != "claude-opus" || aliasEffort != "xhigh" {
		t.Fatalf("agent def root = (%q, %q, %q, %v), want (anthropic, claude-opus, xhigh, nil)", pid, model, aliasEffort, err)
	}
	_, eff, _ := sessionProviderOptionsForAlias(context.Background(), cfg, reg, sharedEffort(reg, providerAnthropic), pid, model, "", aliasEffort)
	if eff.requested != "xhigh" || eff.applied != "xhigh" {
		t.Fatalf("agent def root effort = %+v, want xhigh/xhigh", eff)
	}

	// Def alias effort: auto overrides YAML reasoning-effort: high.
	_, pid, model, aliasEffort, _, err = resolveAgentDefRootProviderModel(
		cfg, reg, agents.AgentDef{Name: "fast", Model: "quick"}, sharedEffort(reg, providerOpenAI), providerOpenAI, server.ProviderSelector{})
	if err != nil || aliasEffort != "auto" {
		t.Fatalf("agent def auto = (%q, %v), want auto", aliasEffort, err)
	}
	_, eff, _ = sessionProviderOptionsForAlias(context.Background(), cfg, reg, sharedEffort(reg, providerOpenAI), pid, model, "", aliasEffort)
	if eff.requested != "" || eff.applied != "" {
		t.Fatalf("agent def auto effort = %+v, want Auto", eff)
	}

	// Explicit sel.ModelID drops the def alias effort and pins Auto: the model and
	// its effort travel together, so YAML reasoning-effort: high does not apply.
	_, pid, model, aliasEffort, _, err = resolveAgentDefRootProviderModel(
		cfg, reg, agents.AgentDef{Name: "arch", Model: "opus"}, sharedEffort(reg, providerOpenAI), providerOpenAI, server.ProviderSelector{ModelID: "claude-opus"})
	if err != nil || aliasEffort != effortAuto {
		t.Fatalf("explicit model override aliasEffort = %q, err=%v; want %q", aliasEffort, err, effortAuto)
	}
	_, eff, _ = sessionProviderOptionsForAlias(context.Background(), cfg, reg, sharedEffort(reg, providerAnthropic), pid, model, "", aliasEffort)
	if eff.requested != "" || eff.applied != "" {
		t.Fatalf("explicit model override effort = %+v, want Auto", eff)
	}
}

func TestAliasEffortDelegatedChildrenSameAndCrossProvider(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI:    {{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})}},
		providerAnthropic: {{ID: "claude-haiku", Effort: knownEffortLevels([]string{effortLow, effortMedium})}},
	})
	parentProvider := sessionEffortProvider(reg, providerOpenAI, "gpt-5", "xhigh")

	cfg := Config{
		Model: "gpt-5",
		ModelAliasTargets: ModelAliases{
			"same-low":    {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "low"},
			"same-auto":   {ProviderID: providerOpenAI, Model: "gpt-5", Effort: "auto"},
			"same-plain":  {ProviderID: providerOpenAI, Model: "gpt-5"},
			"cross-high":  {ProviderID: providerAnthropic, Model: "claude-haiku", Effort: "high"}, // steps down to medium via effort_levels!
			"cross-auto":  {ProviderID: providerAnthropic, Model: "claude-haiku", Effort: "auto"},
			"cross-plain": {ProviderID: providerAnthropic, Model: "claude-haiku"},
		},
		RouterCategories: []permconfig.RouterCategory{
			{Name: "quick", Description: "quick tasks", Model: "same-low"},
			{Name: "deep", Description: "deep tasks", Model: "same-plain"},
			{Name: "haiku-pinned", Description: "haiku pinned", Model: "cross-high"},
			{Name: "haiku-auto", Description: "haiku auto", Model: "cross-auto"},
		},
	}

	// 1. resolveChildProvider (agent defs & models.subagent):
	// Model-inheriting child (unset/inherit model, no models.subagent) inherits parent xhigh.
	cp, pid, model, _ := resolveChildProvider(cfg, reg, agents.AgentDef{Name: "inherit"}, parentProvider, providerOpenAI, "gpt-5")
	if pid != providerOpenAI || model != "gpt-5" || requestedOf(t, cp) != "xhigh" {
		t.Fatalf("model-inheriting child = (%q, %q, req=%q), want (openai, gpt-5, xhigh)", pid, model, requestedOf(t, cp))
	}
	// Agent def switching provider with no model selects that provider's default model at Auto.
	cp, pid, _, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "switch-prov", Provider: providerAnthropic}, parentProvider, providerOpenAI, "gpt-5")
	if pid != providerAnthropic || requestedOf(t, cp) != "" {
		t.Fatalf("provider-switching def without model = (%q, req=%q), want (anthropic, Auto)", pid, requestedOf(t, cp))
	}
	// Same-provider child with explicit effort pins to low (overrides parent xhigh).
	cp, pid, model, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "a", Model: "same-low"}, parentProvider, providerOpenAI, "gpt-5")
	if pid != providerOpenAI || model != "gpt-5" || requestedOf(t, cp) != "low" {
		t.Fatalf("same-provider pinned child = (%q, %q, req=%q), want (openai, gpt-5, low)", pid, model, requestedOf(t, cp))
	}
	// Same-provider child with explicit effort: auto runs at Auto.
	cp, _, _, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "b", Model: "same-auto"}, parentProvider, providerOpenAI, "gpt-5")
	if requestedOf(t, cp) != "" {
		t.Fatalf("same-provider auto child requested = %q, want Auto", requestedOf(t, cp))
	}
	// Same-provider child selecting an alias without effort resolves to Auto (tuple travels together).
	cp, _, _, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "c", Model: "same-plain"}, parentProvider, providerOpenAI, "gpt-5")
	if requestedOf(t, cp) != "" {
		t.Fatalf("same-provider plain-alias child requested = %q, want Auto", requestedOf(t, cp))
	}
	// Cross-provider child with explicit effort pins AND clamps via effortProvider (high -> medium for claude-haiku).
	cp, pid, model, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "d", Model: "cross-high"}, parentProvider, providerOpenAI, "gpt-5")
	if pid != providerAnthropic || model != "claude-haiku" || requestedOf(t, cp) != "high" {
		t.Fatalf("cross-provider pinned child = (%q, %q, req=%q)", pid, model, requestedOf(t, cp))
	}
	if applied := appliedEffortReporter(cp)(model); applied != "medium" {
		t.Fatalf("cross-provider clamped applied effort = %q, want medium", applied)
	}
	// Cross-provider child with explicit effort: auto runs at Auto.
	cp, _, _, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "e", Model: "cross-auto"}, parentProvider, providerOpenAI, "gpt-5")
	if requestedOf(t, cp) != "" {
		t.Fatalf("cross-provider auto child requested = %q, want Auto", requestedOf(t, cp))
	}
	// Cross-provider child selecting an alias without effort resolves to Auto (tuple travels together).
	cp, _, _, _ = resolveChildProvider(cfg, reg, agents.AgentDef{Name: "f", Model: "cross-plain"}, parentProvider, providerOpenAI, "gpt-5")
	if requestedOf(t, cp) != "" {
		t.Fatalf("cross-provider plain-alias child requested = %q, want Auto", requestedOf(t, cp))
	}

	// 2. Explicit selector resolver + target factories (same-model different-effort categories):
	resolver := buildSubagentSelectorResolver(cfg, reg, providerOpenAI)
	selQuick, err := resolver("model-router", "quick")
	if err != nil || selQuick.Target.Model != "gpt-5" || selQuick.Target.ReasoningEffort != "low" {
		t.Fatalf("router category quick = (%+v, %v), want gpt-5 low", selQuick, err)
	}
	selDeep, err := resolver("model-router", "deep")
	if err != nil || selDeep.Target.Model != "gpt-5" || selDeep.Target.ReasoningEffort != "auto" {
		t.Fatalf("router category deep (omitted effort) = (%+v, %v), want gpt-5 auto", selDeep, err)
	}
	selAuto, err := resolver("", "same-auto")
	if err != nil || selAuto.Target.ReasoningEffort != "auto" {
		t.Fatalf("direct alias same-auto = (%+v, %v), want auto", selAuto, err)
	}
	selLiteral, err := resolver("", "gpt-5")
	if err != nil || selLiteral.Target.ReasoningEffort != "auto" {
		t.Fatalf("direct literal model selector = (%+v, %v), want auto", selLiteral, err)
	}

	// Target engine factories apply target.ReasoningEffort on both same-provider and cross-provider targets.
	subFactory := buildSubagentTargetEngineFactory(cfg, reg, parentProvider, providerOpenAI, nil)
	engQuick, ok := subFactory(selQuick.Target)
	if !ok || engQuick == nil {
		t.Fatal("subagent target factory declined quick target")
	}
	engDeep, ok := subFactory(selDeep.Target)
	if !ok || engDeep == nil {
		t.Fatal("subagent target factory declined deep target")
	}
	parFactory := buildParallelTargetEngineFactory(cfg, reg, parentProvider, providerOpenAI, nil)
	if eng, ok := parFactory(selQuick.Target); !ok || eng == nil {
		t.Fatal("parallel target factory declined quick target")
	}
	wrFactory := buildWritableSubagentTargetEngineFactory(cfg, reg, parentProvider, providerOpenAI)
	if eng, ok := wrFactory(selQuick.Target); !ok || eng == nil {
		t.Fatal("writable target factory declined quick target")
	}

	// Verify childEffortProvider directly for same-provider & cross-provider targets:
	if got := requestedOf(t, childEffortProvider(reg, parentProvider, parentProvider, providerOpenAI, "low")); got != "low" {
		t.Fatalf("childEffortProvider same-provider low = %q", got)
	}
	if got := requestedOf(t, childEffortProvider(reg, parentProvider, parentProvider, providerOpenAI, "auto")); got != "" {
		t.Fatalf("childEffortProvider same-provider auto = %q", got)
	}
	if got := requestedOf(t, childEffortProvider(reg, parentProvider, parentProvider, providerOpenAI, "")); got != "xhigh" {
		t.Fatalf("childEffortProvider same-provider inherit = %q", got)
	}

	// Team member selector: router category omitting effort inherits parent (not models.subagent's low).
	teamCfg := cfg
	teamCfg.SubagentModel = "same-low"
	memberFactory := buildMemberSelectorEngine(teamCfg, reg, parentProvider, providerOpenAI, "gpt-5", hookexec.New(nil), agents.NewRegistry(nil), skillIndex{}, nil, nil, false, nil, catalogAssets{}, false)
	mb := memberFactory(nil, agent.MemberSpec{Name: "m1"}, selDeep)
	if mb.Engine == nil {
		t.Fatal("team member build failed")
	}
	if mb.Close != nil {
		_ = mb.Close()
	}
}

func TestAliasEffortHousekeepingSlotsAndStartupWarnings(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	diag := &recordingDiag{}
	reg.diag = diag
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI:    {{ID: "gpt-5-mini", Effort: knownEffortLevels([]string{effortLow, effortMedium})}},
		providerAnthropic: {{ID: "claude-haiku", Effort: knownEffortLevels([]string{effortLow})}},
	})

	sessionProvider := sessionEffortProvider(reg, providerOpenAI, "gpt-5-mini", "xhigh")
	openAIAuto := atAuto(sessionProvider)
	anthropicAuto := atAuto(sharedEffort(reg, providerAnthropic))

	aliases := ModelAliases{
		"slot-low":      {ProviderID: providerOpenAI, Model: "gpt-5-mini", Effort: "low"},
		"slot-auto":     {ProviderID: providerOpenAI, Model: "gpt-5-mini", Effort: "auto"},
		"slot-plain":    {ProviderID: providerOpenAI, Model: "gpt-5-mini"},
		"cross-low":     {ProviderID: providerAnthropic, Model: "claude-haiku", Effort: "low"},
		"cross-too-hi":  {ProviderID: providerAnthropic, Model: "claude-haiku", Effort: "max"},
		"unbound-alias": {Model: "gpt-5-mini", Effort: "max"}, // no ProviderID -> checked against the default provider
	}

	// Housekeeping slot with explicit effort overrides atAuto — even when fallbackProvider was already unwrapped by atAuto!
	cfg := Config{
		ModelAliasTargets:     aliases,
		ModelSlots:            map[string]string{slotCompaction: "slot-low", slotTitle: "cross-low", slotAskReviewer: "slot-auto", slotGuardrail: "cross-low", slotReflection: "slot-low"},
		modelProviderRegistry: reg,
	}
	p, pid, mdl, ok := resolveAuxiliarySlotTarget(cfg, reg, slotCompaction, openAIAuto, providerOpenAI, "gpt-5-mini")
	if !ok || pid != providerOpenAI || mdl != "gpt-5-mini" || requestedOf(t, p) != "low" {
		t.Fatalf("compaction slot with effort:low = (pid=%q mdl=%q req=%q ok=%v)", pid, mdl, requestedOf(t, p), ok)
	}
	p, pid, mdl, ok = resolveAuxiliarySlotTarget(cfg, reg, slotTitle, openAIAuto, providerOpenAI, "gpt-5-mini")
	if !ok || pid != providerAnthropic || mdl != "claude-haiku" || requestedOf(t, p) != "low" {
		t.Fatalf("cross-provider title slot with effort:low = (pid=%q mdl=%q req=%q ok=%v)", pid, mdl, requestedOf(t, p), ok)
	}

	// Explicit effort: auto and omitted effort both stay at Auto (exact Auto adapter).
	p, _, _, ok = resolveAuxiliarySlotTarget(cfg, reg, slotAskReviewer, sessionProvider, providerOpenAI, "gpt-5-mini")
	if !ok || p != openAIAuto {
		t.Fatalf("slot with effort:auto should stay at Auto adapter")
	}
	plainCfg := cfg
	plainCfg.ModelSlots = map[string]string{slotCompaction: "slot-plain"}
	p, _, _, ok = resolveAuxiliarySlotTarget(plainCfg, reg, slotCompaction, sessionProvider, providerOpenAI, "gpt-5-mini")
	if !ok || p != openAIAuto {
		t.Fatalf("slot omitting effort should stay at Auto adapter")
	}

	// --subagent-ask-reviewer <alias> honors alias effort too.
	askDeps, ok := askAdjudicatorDeps(Config{SubagentAskReviewerModel: "cross-low", ModelAliasTargets: aliases}, reg, openAIAuto, providerOpenAI, "gpt-5-mini")
	if !ok || requestedOf(t, askDeps.LLM) != "low" {
		t.Fatalf("ask-reviewer flag alias effort = (ok=%v req=%q), want low", ok, requestedOf(t, askDeps.LLM))
	}
	askAutoDeps, ok := askAdjudicatorDeps(Config{SubagentAskReviewerModel: "slot-plain", ModelAliasTargets: aliases}, reg, sessionProvider, providerOpenAI, "gpt-5-mini")
	if !ok || askAutoDeps.LLM != openAIAuto {
		t.Fatalf("ask-reviewer flag plain alias should stay at Auto")
	}

	// Guardrail slot honors alias effort (and stays atAuto when omitted).
	gPID, gModel, gEffort, _, gOK, err := resolveGuardrailBindingWithEffort(cfg, reg)
	if err != nil || !gOK || gPID != providerAnthropic || gModel != "claude-haiku" || gEffort != "low" {
		t.Fatalf("guardrail binding = (%q, %q, %q, %v, %v)", gPID, gModel, gEffort, gOK, err)
	}
	gCfg := cfg
	gCfg.guardrailConfigured = true
	gCfg.guardrailProviderID, gCfg.guardrailModel, gCfg.guardrailEffort = gPID, gModel, gEffort
	gDeps, ok := guardrailsCheckerDeps(gCfg, reg, openAIAuto, providerOpenAI, "")
	if !ok || requestedOf(t, gDeps.LLM) != "low" {
		t.Fatalf("guardrail checker deps effort = (ok=%v req=%q), want low", ok, requestedOf(t, gDeps.LLM))
	}
	gAutoCfg := gCfg
	gAutoCfg.guardrailEffort = ""
	gAutoDeps, ok := guardrailsCheckerDeps(gAutoCfg, reg, sessionProvider, providerOpenAI, "")
	if !ok || gAutoDeps.LLM != anthropicAuto {
		t.Fatalf("guardrail checker without effort should stay at Auto")
	}

	// Startup warning fires once for cross-too-hi (claude-haiku only accepts low, not max) and
	// once for unbound-alias (no provider: resolved against the default provider, whose
	// gpt-5-mini lists only low and medium). It does NOT fire for slot-low, cross-low or slot-auto.
	warnConfiguredAliasEfforts(context.Background(), cfg, reg)
	msgs := diag.messages()
	if len(msgs) != 2 || !diag.has(`model alias "cross-too-hi"`) || !diag.has(`model alias "unbound-alias"`) {
		t.Fatalf("startup alias warnings = %v, want exactly 2 warnings (cross-too-hi, unbound-alias)", msgs)
	}
}

func TestAliasEffortSameModelPlanModeE2E(t *testing.T) {
	listing := `{"object":"list","data":[{"id":"gw-reasoner","reasoning":{"supported_efforts":["low","medium","high","xhigh"]}}]}`
	upstream := &effortUpstream{listing: listing}
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.yaml")
	content := `reasoning-effort: low
models:
  default_provider: openai
  effort_levels:
    openai:
      gw-reasoner: [low, medium, high, xhigh]
  aliases:
    neon:
      model: gw-reasoner
      effort: medium
    neon-plan:
      model: gw-reasoner
      effort: xhigh
  default: neon
  slots:
    plan: neon-plan
`
	if err := os.WriteFile(settingsPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	built, err := buildIsolated(t, context.Background(), Config{
		Workspace: t.TempDir(), StoreDir: t.TempDir(), MemoryDir: t.TempDir(), UserModelDir: t.TempDir(), NoSoul: true,
		ProviderOverrides:    permconfig.ProviderOverrides{providerOpenAI: {BaseURL: srv.URL}},
		LLMMaxAttempts:       1,
		PermissionConfigs:    []string{settingsPath},
		envDetector:          fakeEnv(map[string]string{"OPENAI_API_KEY": "fixture-key"}),
		liveModelHTTPClient:  srv.Client(),
		liveModelRefreshSync: true,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(built.Close)

	ctx := context.Background()
	sess, err := built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Turn 1: default mode uses neon's medium effort (overriding YAML reasoning-effort: low).
	echo, sent := effortRun(t, built, upstream, sess.ID)
	if echo != "medium" || sent != "medium" {
		t.Fatalf("default mode turn: echo=%q sent=%q, want medium/medium", echo, sent)
	}

	// Switch to Plan mode on the SAME model: engine promotes/rebuilds and uses neon-plan's xhigh.
	if _, err := built.Service.SetMode(ctx, sess.ID, session.ModePlan); err != nil {
		t.Fatalf("SetMode(plan): %v", err)
	}
	echo, sent = effortRun(t, built, upstream, sess.ID)
	if echo != "xhigh" || sent != "xhigh" {
		t.Fatalf("plan mode turn: echo=%q sent=%q, want xhigh/xhigh", echo, sent)
	}

	// Switch back to Default mode: engine rebuilds back to neon's medium.
	if _, err := built.Service.SetMode(ctx, sess.ID, session.ModeDefault); err != nil {
		t.Fatalf("SetMode(default): %v", err)
	}
	echo, sent = effortRun(t, built, upstream, sess.ID)
	if echo != "medium" || sent != "medium" {
		t.Fatalf("returned to default mode: echo=%q sent=%q, want medium/medium", echo, sent)
	}
}

func TestChildEffortProviderToleratesUncomparableProvider(t *testing.T) {
	provider := correlationObservingProvider{observe: func(context.Context, port.LLMRequest) {}}
	for _, effort := range []string{"", "bogus"} {
		got := childEffortProvider(nil, provider, provider, "", effort)
		if _, ok := got.(correlationObservingProvider); !ok {
			t.Fatalf("effort %q: got %T, want the unchanged provider", effort, got)
		}
	}
	if sameProvider(provider, provider) {
		t.Fatal("an uncomparable provider must not be reported as the same value")
	}
	one := &effortProvider{}
	if !sameProvider(one, one) || sameProvider(one, &effortProvider{}) {
		t.Fatal("pointer providers compare by identity")
	}
}

// A --default-model alias effort belongs to the --default-model model only. When an
// operator models.default supplies the final session model, its own alias effort applies
// (none for a concrete id), never the --default-model alias's.
func TestAliasEffortOperatorDefaultOverridesDefaultModelAliasEffort(t *testing.T) {
	for _, tc := range []struct {
		name, modelsDefault, wantModel, wantEffort string
	}{
		{"concrete models.default", "claude-opus-4-1", "claude-opus-4-1", ""},
		{"alias models.default", "deep", "gpt-5", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settingsPath := filepath.Join(t.TempDir(), "settings.yaml")
			content := "models:\n  aliases:\n    fast:\n      model: claude-haiku-4-5\n      effort: low\n    deep:\n      model: gpt-5\n      effort: high\n  default: " + tc.modelsDefault + "\n"
			if err := os.WriteFile(settingsPath, []byte(content), 0o600); err != nil {
				t.Fatalf("write settings: %v", err)
			}
			res := permconfig.New(permconfig.Options{ExplicitFiles: []string{settingsPath}})
			cfg := Config{DefaultModel: "fast", permResolver: res}
			cfg = foldOperatorReasoningEffort(cfg)
			cliKeys := captureCLIModelKeys(cfg)
			cfg = foldOperatorModelSlots(cfg)
			cfg = foldOperatorDefaultProvider(cfg)
			cfg = bindOperatorModelProvider(cfg, cliKeys)
			cfg = foldOperatorPairModelDefault(cfg, cliKeys)
			cfg, err := applyDeploymentDefaultTarget(cfg)
			if err != nil {
				t.Fatalf("applyDeploymentDefaultTarget: %v", err)
			}
			// The registry stamps cfg.defaultAliasEffort into the shared default provider,
			// so the effort must already be final before buildProvider runs.
			cfg = settleOperatorDefaultEffort(cfg, cliKeys)
			if cfg.defaultAliasEffort != tc.wantEffort {
				t.Fatalf("pre-registry default effort = %q, want %q", cfg.defaultAliasEffort, tc.wantEffort)
			}
			cfg = foldOperatorModelDefault(cfg, cliKeys)
			if cfg.Model != tc.wantModel || cfg.defaultAliasEffort != tc.wantEffort {
				t.Fatalf("final default = (model=%q effort=%q), want (%q, %q)", cfg.Model, cfg.defaultAliasEffort, tc.wantModel, tc.wantEffort)
			}
		})
	}
}

// Every newly created child freezes its concrete initial effort ("auto" or tier)
// so resuming it after the parent changes /effort or leaves plan mode keeps the
// child's original effort, while legacy empty ("") snapshots remain backward-compatible.
func TestAliasEffortChildFrozenAtCreationAndLegacyResume(t *testing.T) {
	reg, _ := twoProviderEffortRegistry("")
	parentXHigh := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortXHigh)
	parentAuto := sessionEffortProvider(reg, providerOpenAI, "gpt-5", "")
	parentLow := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortLow)

	cfg := Config{
		Model: "gpt-5",
		ModelAliasTargets: ModelAliases{
			"low-alias":   {ProviderID: providerOpenAI, Model: "gpt-5", Effort: effortLow},
			"plain-alias": {ProviderID: providerOpenAI, Model: "gpt-5"},
		},
	}

	// effectiveChildEffort produces concrete tokens for every creation path:
	if got := effectiveChildEffort(parentXHigh, ""); got != effortXHigh {
		t.Fatalf("inherited child under xhigh parent = %q, want xhigh", got)
	}
	if got := effectiveChildEffort(parentAuto, ""); got != effortAuto {
		t.Fatalf("inherited child under auto parent = %q, want auto", got)
	}
	if got := effectiveChildEffort(parentXHigh, effortLow); got != effortLow {
		t.Fatalf("pinned child under xhigh parent = %q, want low", got)
	}
	if got := effectiveChildEffort(parentXHigh, effortAuto); got != effortAuto {
		t.Fatalf("auto child under xhigh parent = %q, want auto", got)
	}

	// Named agent defs stamp their concrete initial effort into AgentMeta.ReasoningEffort:
	agentReg := agents.NewRegistry([]agents.AgentDef{
		{Name: "inherited", Description: "inherits parent model"},
		{Name: "pinned-low", Description: "uses low-alias", Model: "low-alias"},
		{Name: "selected-plain", Description: "uses plain-alias", Model: "plain-alias"},
	})
	_, meta, closeFn := buildAgentSubagentEngines(context.Background(), cfg, parentXHigh, reg, providerOpenAI, "gpt-5", agentReg, skillIndex{}, hookexec.New(nil), nil, nil)
	if closeFn != nil {
		t.Cleanup(func() { _ = closeFn() })
	}
	gotMeta := make(map[string]string, len(meta))
	for _, m := range meta {
		gotMeta[m.Name] = m.ReasoningEffort
	}
	if gotMeta["inherited"] != effortXHigh || gotMeta["pinned-low"] != effortLow || gotMeta["selected-plain"] != effortAuto {
		t.Fatalf("AgentMeta.ReasoningEffort = %v, want inherited=xhigh pinned-low=low selected-plain=auto", gotMeta)
	}

	// Resuming under a different parent effort (parentLow):
	// - frozen "xhigh" child stays at xhigh
	// - frozen "auto" child stays at Auto ("")
	// - legacy "" child snapshot falls back to inheriting current parentLow
	if got := requestedOf(t, childEffortProvider(reg, parentLow, parentLow, providerOpenAI, effortXHigh)); got != effortXHigh {
		t.Fatalf("resumed frozen xhigh child under low parent = %q, want xhigh", got)
	}
	if got := requestedOf(t, childEffortProvider(reg, parentLow, parentLow, providerOpenAI, effortAuto)); got != "" {
		t.Fatalf("resumed frozen auto child under low parent = %q, want Auto", got)
	}
	if got := requestedOf(t, childEffortProvider(reg, parentLow, parentLow, providerOpenAI, "")); got != effortLow {
		t.Fatalf("resumed legacy empty-effort child under low parent = %q, want low", got)
	}
}
