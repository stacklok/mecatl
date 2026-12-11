package app

import (
	"context"
	"encoding/json"
	"iter"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/memattempt"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memproposal"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/nofs"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/learning"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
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

type recordedEffortCall struct {
	providerID string
	model      string
	effort     string
}

type effortCallRecorder struct {
	mu    sync.Mutex
	calls []recordedEffortCall
	reply string
}

func (r *effortCallRecorder) providerFor(pid, effort string) port.LLMProvider {
	return &effortCallProvider{rec: r, providerID: pid, effort: effort}
}

func (r *effortCallRecorder) snapshot() []recordedEffortCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedEffortCall, len(r.calls))
	copy(out, r.calls)
	return out
}

func (r *effortCallRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

type effortCallProvider struct {
	rec        *effortCallRecorder
	providerID string
	effort     string
}

func (p *effortCallProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	p.rec.mu.Lock()
	p.rec.calls = append(p.rec.calls, recordedEffortCall{
		providerID: p.providerID,
		model:      req.Model,
		effort:     p.effort,
	})
	reply := p.rec.reply
	if reply == "" {
		reply = "ok"
	}
	p.rec.mu.Unlock()
	return mockllm.New(mockllm.TextTurn(reply)).Stream(ctx, req)
}

func (*effortCallProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

func recordingTwoProviderEffortRegistry(operatorEffort, reply string) (*providerRegistry, *effortCallRecorder) {
	rec := &effortCallRecorder{reply: reply}
	reg := &providerRegistry{entries: map[string]providerEntry{}, defaultID: providerOpenAI, meta: newMetadataFixture()}
	reg.meta.setMetadataFixture(map[string][]modelEntry{
		providerOpenAI: {
			{ID: "gpt-5", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})},
			{ID: "gpt-other", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh})},
		},
		providerAnthropic: {
			{ID: "claude-opus-4-7", Effort: knownEffortLevels([]string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax})},
		},
	})
	for _, pid := range []string{providerOpenAI, providerAnthropic} {
		defaultEff := ""
		if pid == providerOpenAI {
			defaultEff = operatorEffort
		}
		entry := providerEntry{
			id: pid, available: true, defaultEffort: defaultEff,
			remint: func(effort string, _ port.ProviderCapabilities) port.LLMProvider {
				return rec.providerFor(pid, effort)
			},
		}
		if pid == providerAnthropic {
			entry.protocol = protocolAnthropicMessages
		}
		entry.provider = reg.newEffortProvider(entry, "", defaultEff, newEffortAdapters(rec.providerFor(pid, ""), func(effort string) port.LLMProvider {
			return entry.remint(effort, port.ProviderCapabilities{})
		}))
		reg.entries[pid] = entry
	}
	return reg, rec
}

type noopChildForker struct{}

func (noopChildForker) Fork(_ context.Context, env tool.Environment, _ string) (tool.Environment, func() error, string, error) {
	return env, func() error { return nil }, "", nil
}

// Every newly created child freezes its concrete initial effort ("auto" or tier)
// via Engine.ReasoningEffort() across subagent (FS + no-FS), parallel, and team
// so resuming it after the parent changes /effort or leaves plan mode keeps the
// child's original effort, while legacy empty ("") snapshots remain backward-compatible.
func TestAliasEffortChildFrozenAtCreationAndLegacyResume(t *testing.T) {
	ctx := context.Background()
	reg, rec := recordingTwoProviderEffortRegistry("", "child done")
	parentXHigh := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortXHigh)
	parentAuto := sessionEffortProvider(reg, providerOpenAI, "gpt-5", "")
	parentLow := sessionEffortProvider(reg, providerOpenAI, "gpt-5", effortLow)

	cfg := isolateConfig(t, Config{
		Workspace: t.TempDir(),
		Model:     "gpt-5",
		NoShell:   true,
		ModelAliasTargets: ModelAliases{
			"low-alias":   {ProviderID: providerOpenAI, Model: "gpt-5", Effort: effortLow},
			"plain-alias": {ProviderID: providerOpenAI, Model: "gpt-5"},
			"cross-high":  {ProviderID: providerAnthropic, Model: "claude-opus-4-7", Effort: effortHigh},
		},
	})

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

	// Named agent defs carry their concrete initial effort on Engine.ReasoningEffort():
	agentReg := agents.NewRegistry([]agents.AgentDef{
		{Name: "inherited", Description: "inherits parent model"},
		{Name: "pinned-low", Description: "uses low-alias", Model: "low-alias"},
		{Name: "selected-plain", Description: "uses plain-alias", Model: "plain-alias"},
	})
	engines, _, closeFn := buildAgentSubagentEngines(ctx, cfg, parentXHigh, reg, providerOpenAI, "gpt-5", agentReg, skillIndex{}, hookexec.New(nil), nil, nil)
	if closeFn != nil {
		t.Cleanup(func() { _ = closeFn() })
	}
	if engines["inherited"].ReasoningEffort() != effortXHigh || engines["pinned-low"].ReasoningEffort() != effortLow || engines["selected-plain"].ReasoningEffort() != effortAuto {
		t.Fatalf("agent engines ReasoningEffort = inherited:%q pinned-low:%q selected-plain:%q, want xhigh/low/auto",
			engines["inherited"].ReasoningEffort(), engines["pinned-low"].ReasoningEffort(), engines["selected-plain"].ReasoningEffort())
	}

	// 1. FS Subagent: creation freezes effort on persisted child sessions, resume
	// under a different parent effort stays frozen, and legacy "" resume still
	// inherits the current parent effort.
	fsStore := memstore.New()
	fsToolRaw, fsClose := buildSubagentTool(ctx, cfg, reg, parentXHigh, providerOpenAI, "gpt-5", hookexec.New(nil), agentReg, nil, fsStore, skillIndex{}, catalogAssets{}, false)
	if fsClose != nil {
		t.Cleanup(func() { _ = fsClose() })
	}
	fsTool := fsToolRaw.(*agent.SubagentTool)
	fsEnv := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/ws", Revision: "test-v1"}, memfs.NewWorkspace("/ws"), memledger.New(), nil)

	runSubagent := func(st *agent.SubagentTool, env tool.Environment, callID, argsJSON string) session.SessionID {
		t.Helper()
		var childID session.SessionID
		res, err := st.ExecuteObserved(ctx, session.NewToolCall(session.ToolCallID(callID), "Subagent", json.RawMessage(argsJSON)), env, func(ev session.Event) {
			if ev.Type == session.EvSubagentStart && ev.Subagent != nil {
				childID = session.SessionID(ev.Subagent.ChildID)
			}
		})
		if err != nil || res.IsError || childID == "" {
			t.Fatalf("Subagent(%s) failed: res=%+v err=%v childID=%q", callID, res, err, childID)
		}
		return childID
	}

	inheritedID := runSubagent(fsTool, fsEnv, "fs-inherit", `{"prompt":"check"}`)
	pinnedID := runSubagent(fsTool, fsEnv, "fs-pinned", `{"prompt":"check","agent":"pinned-low"}`)
	plainID := runSubagent(fsTool, fsEnv, "fs-plain", `{"prompt":"check","agent":"selected-plain"}`)
	for _, tc := range []struct {
		name string
		id   session.SessionID
		want string
	}{
		{"fs-inherit", inheritedID, effortXHigh},
		{"fs-pinned", pinnedID, effortLow},
		{"fs-plain", plainID, effortAuto},
	} {
		persisted, err := fsStore.Load(ctx, tc.id)
		if err != nil {
			t.Fatalf("load %s: %v", tc.name, err)
		}
		if persisted.ReasoningEffort != tc.want {
			t.Fatalf("%s persisted ReasoningEffort = %q, want %q", tc.name, persisted.ReasoningEffort, tc.want)
		}
	}

	// Rebuild SubagentTool under parentLow (simulating parent /effort change) and resume:
	fsToolLowRaw, fsLowClose := buildSubagentTool(ctx, cfg, reg, parentLow, providerOpenAI, "gpt-5", hookexec.New(nil), agentReg, nil, fsStore, skillIndex{}, catalogAssets{}, false)
	if fsLowClose != nil {
		t.Cleanup(func() { _ = fsLowClose() })
	}
	fsToolLow := fsToolLowRaw.(*agent.SubagentTool)

	// Resuming the frozen xhigh child under parentLow must still send xhigh.
	rec.reset()
	resumeXHigh, _ := json.Marshal(map[string]string{"prompt": "again", "resume": string(inheritedID)})
	runSubagent(fsToolLow, fsEnv, "fs-resume-xhigh", string(resumeXHigh))
	if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != effortXHigh {
		t.Fatalf("resumed frozen xhigh child calls = %+v, want effort=xhigh", calls)
	}

	// Resuming the frozen auto child under parentLow must still send Auto ("").
	rec.reset()
	resumeAuto, _ := json.Marshal(map[string]string{"prompt": "again", "resume": string(plainID)})
	runSubagent(fsToolLow, fsEnv, "fs-resume-auto", string(resumeAuto))
	if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != "" {
		t.Fatalf("resumed frozen auto child calls = %+v, want effort=''", calls)
	}

	// Legacy pre-PR snapshot with ReasoningEffort == "" inherits current parentLow on resume.
	legacySess, err := fsStore.Load(ctx, inheritedID)
	if err != nil {
		t.Fatalf("load for legacy mutation: %v", err)
	}
	legacySess.ReasoningEffort = ""
	if err := fsStore.Save(ctx, legacySess); err != nil {
		t.Fatalf("save legacy snapshot: %v", err)
	}
	rec.reset()
	runSubagent(fsToolLow, fsEnv, "fs-resume-legacy", string(resumeXHigh))
	if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != effortLow {
		t.Fatalf("resumed legacy empty-effort child calls = %+v, want inherited effort=low", calls)
	}

	// 2. No-FS Subagent: creation freezes effort and resume under parentLow stays frozen.
	noFSStore := memstore.New()
	noFSTool := buildNoFSSubagentTool(ctx, cfg, reg, parentXHigh, providerOpenAI, "gpt-5", hookexec.New(nil), noFSStore, catalogAssets{}).(*agent.SubagentTool)
	noFSEnv := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "test-v1"}, nofs.New(), memledger.New(), nil)
	noFSID := runSubagent(noFSTool, noFSEnv, "nofs-inherit", `{"prompt":"check"}`)
	noFSPersisted, err := noFSStore.Load(ctx, noFSID)
	if err != nil {
		t.Fatalf("load no-FS child: %v", err)
	}
	if noFSPersisted.ReasoningEffort != effortXHigh {
		t.Fatalf("no-FS child persisted ReasoningEffort = %q, want %q", noFSPersisted.ReasoningEffort, effortXHigh)
	}
	noFSToolLow := buildNoFSSubagentTool(ctx, cfg, reg, parentLow, providerOpenAI, "gpt-5", hookexec.New(nil), noFSStore, catalogAssets{}).(*agent.SubagentTool)
	rec.reset()
	resumeNoFS, _ := json.Marshal(map[string]string{"prompt": "again", "resume": string(noFSID)})
	runSubagent(noFSToolLow, noFSEnv, "nofs-resume", string(resumeNoFS))
	if calls := rec.snapshot(); len(calls) != 1 || calls[0].effort != effortXHigh {
		t.Fatalf("resumed frozen no-FS child calls = %+v, want effort=xhigh", calls)
	}

	// 3. Parallel: both default branch (inherited xhigh) and explicit selector
	// branch (cross-high) persist their frozen ReasoningEffort from Engine.ReasoningEffort().
	parallelStore := memstore.New()
	parallelTool := agent.NewParallelTool(
		buildParallelChildEngine(cfg, reg, parentXHigh, providerOpenAI, "gpt-5", nil),
		noopChildForker{},
		agent.WithParallelStore(parallelStore),
		agent.WithParallelProvider(providerOpenAI),
		agent.WithParallelSelectorResolver(buildSubagentSelectorResolver(cfg, reg, providerOpenAI)),
		agent.WithParallelEngineFactory(buildParallelTargetEngineFactory(cfg, reg, parentXHigh, providerOpenAI, nil)),
	)
	for _, tc := range []struct {
		callID, args string
	}{
		{"par-default", `{"tasks":["default branch"]}`},
		{"par-selected", `{"tasks":["selected branch"],"model":"cross-high"}`},
	} {
		pRes, pErr := parallelTool.Execute(ctx, session.NewToolCall(session.ToolCallID(tc.callID), "Parallel", json.RawMessage(tc.args)), fsEnv)
		if pErr != nil || pRes.IsError {
			t.Fatalf("Parallel(%s) failed: res=%+v err=%v", tc.callID, pRes, pErr)
		}
	}
	listedBranches, err := parallelStore.List(ctx)
	if err != nil || len(listedBranches) != 2 {
		t.Fatalf("parallelStore.List = (%d, %v), want 2 branches", len(listedBranches), err)
	}
	branchEfforts := map[string]string{}
	for _, meta := range listedBranches {
		sess, loadErr := parallelStore.Load(ctx, meta.ID)
		if loadErr != nil {
			t.Fatalf("load parallel branch %s: %v", meta.ID, loadErr)
		}
		branchEfforts[sess.ProviderID+"/"+sess.ModelID] = sess.ReasoningEffort
	}
	if branchEfforts[providerOpenAI+"/gpt-5"] != effortXHigh || branchEfforts[providerAnthropic+"/claude-opus-4-7"] != effortHigh {
		t.Fatalf("parallel branch persisted efforts = %v, want openai/gpt-5=xhigh anthropic/claude-opus-4-7=high", branchEfforts)
	}

	// 4. Team: FS (inherited, agent-def pinned, explicit selector) and no-FS members
	// all carry Engine.ReasoningEffort() and persist it onto their member sessions.
	fsMemberFactory := buildMemberEngine(cfg, reg, parentXHigh, providerOpenAI, "gpt-5", hookexec.New(nil), agentReg, skillIndex{}, nil, nil, false, nil, catalogAssets{}, false)
	fsTeamStore := memstore.New()
	fsTeamTool := agent.NewTeamTool(agent.TeamMemberEngineFactory(fsMemberFactory),
		agent.WithTeamToolStore(fsTeamStore),
		agent.WithTeamToolReadLedgerFactory(func() tool.ReadLedger { return memledger.New() }),
		agent.WithTeamSelectorResolver(buildSubagentSelectorResolver(cfg, reg, providerOpenAI)),
	)
	teamArgs := `{"goal":"verify efforts","members":[{"name":"lead","role":"default"},{"name":"pin","role":"pinned","agent":"pinned-low"},{"name":"sel","role":"selected","model":"cross-high"}]}`
	tRes, err := fsTeamTool.Execute(ctx, session.NewToolCall("team-fs", "Team", json.RawMessage(teamArgs)), fsEnv)
	if err != nil || tRes.IsError {
		t.Fatalf("FS Team failed: res=%+v err=%v", tRes, err)
	}
	listedMembers, err := fsTeamStore.List(ctx)
	if err != nil || len(listedMembers) != 3 {
		t.Fatalf("fsTeamStore.List = (%d, %v), want 3 members", len(listedMembers), err)
	}
	gotTeamEfforts := map[string]string{}
	for _, meta := range listedMembers {
		sess, loadErr := fsTeamStore.Load(ctx, meta.ID)
		if loadErr != nil {
			t.Fatalf("load FS team member %s: %v", meta.ID, loadErr)
		}
		for _, memberName := range []string{"lead", "pin", "sel"} {
			if strings.HasSuffix(string(sess.ID), "-"+memberName) {
				gotTeamEfforts[memberName] = sess.ReasoningEffort
			}
		}
	}
	if gotTeamEfforts["lead"] != effortXHigh || gotTeamEfforts["pin"] != effortLow || gotTeamEfforts["sel"] != effortHigh {
		t.Fatalf("FS team member persisted efforts = %v, want lead=xhigh pin=low sel=high", gotTeamEfforts)
	}

	noFSMemberFactory := buildMemberEngine(cfg, reg, parentXHigh, providerOpenAI, "gpt-5", hookexec.New(nil), agentReg, skillIndex{}, nil, nil, false, nil, catalogAssets{}, true)
	noFSTeamBuild := noFSMemberFactory(team.New("t-nofs"), agent.MemberSpec{Name: "m1"}, "")
	if noFSTeamBuild.Close != nil {
		t.Cleanup(func() { _ = noFSTeamBuild.Close() })
	}
	if noFSTeamBuild.Engine == nil || noFSTeamBuild.Engine.ReasoningEffort() != effortXHigh {
		t.Fatalf("no-FS team member Engine.ReasoningEffort() = %q, want %q", noFSTeamBuild.Engine.ReasoningEffort(), effortXHigh)
	}
	noFSSelectedBuild := noFSMemberFactory(team.New("t-nofs-sel"), agent.MemberSpec{
		Name: "m2",
		Selector: &agent.ResolvedModelSelector{
			Target:         agent.ModelTarget{Provider: providerAnthropic, Model: "claude-opus-4-7", ReasoningEffort: effortLow},
			ActualProvider: providerAnthropic,
		},
	}, "")
	if noFSSelectedBuild.Close != nil {
		t.Cleanup(func() { _ = noFSSelectedBuild.Close() })
	}
	if noFSSelectedBuild.Engine == nil || noFSSelectedBuild.Engine.ReasoningEffort() != effortLow {
		t.Fatalf("no-FS selected team member Engine.ReasoningEffort() = %q, want %q", noFSSelectedBuild.Engine.ReasoningEffort(), effortLow)
	}
}

func TestDebugSessionEngineFactoryEffortHandling(t *testing.T) {
	ctx := context.Background()
	reg, rec := recordingTwoProviderEffortRegistry(effortHigh, "debug ok")
	store := memstore.New()
	target := session.New("target-sess", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "test-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := store.Save(ctx, target); err != nil {
		t.Fatalf("save target session: %v", err)
	}
	fp := session.DebugTargetFingerprint(target)

	cfg := Config{
		Model:              "gpt-5",
		defaultAliasEffort: effortHigh,
		ModelAliasTargets: ModelAliases{
			"plan-xhigh": {ProviderID: providerOpenAI, Model: "gpt-5", Effort: effortXHigh},
		},
		ModelSlots: map[string]string{
			slotPlan: "plan-xhigh",
		},
	}
	factory := debugSessionEngineFactory(cfg, reg, reg.entries[providerOpenAI].provider, store, nil, nil, nil, nil)
	env := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "test-v1"}, nofs.New(), memledger.New(), nil)

	for _, tc := range []struct {
		name           string
		sel            server.ProviderSelector
		mode           session.PermissionMode
		wantProvider   string
		wantModel      string
		wantEcho       string
		wantRequested  string
		wantSentEffort string
	}{
		{
			name:           "zero selector inherits models.default alias effort",
			sel:            server.ProviderSelector{},
			mode:           session.ModeDefault,
			wantProvider:   providerOpenAI,
			wantModel:      "gpt-5",
			wantEcho:       effortHigh,
			wantRequested:  effortHigh,
			wantSentEffort: effortHigh,
		},
		{
			name:           "zero selector in plan mode uses plan slot alias effort",
			sel:            server.ProviderSelector{},
			mode:           session.ModePlan,
			wantProvider:   providerOpenAI,
			wantModel:      "gpt-5",
			wantEcho:       effortXHigh,
			wantRequested:  effortXHigh,
			wantSentEffort: effortXHigh,
		},
		{
			name:           "explicit default pair with omitted effort resolves to auto",
			sel:            server.ProviderSelector{ProviderID: providerOpenAI, ModelID: "gpt-5"},
			mode:           session.ModeDefault,
			wantProvider:   providerOpenAI,
			wantModel:      "gpt-5",
			wantEcho:       "",
			wantRequested:  "",
			wantSentEffort: "",
		},
		{
			name:           "explicit cross-provider selector with explicit effort honors it",
			sel:            server.ProviderSelector{ProviderID: providerAnthropic, ModelID: "claude-opus-4-7", ReasoningEffort: effortLow},
			mode:           session.ModeDefault,
			wantProvider:   providerAnthropic,
			wantModel:      "claude-opus-4-7",
			wantEcho:       effortLow,
			wantRequested:  effortLow,
			wantSentEffort: effortLow,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec.reset()
			res, err := factory(ctx, tc.sel, server.ProfileNoFS, tc.mode, target.ID, fp, nil, nil, nil)
			if err != nil {
				t.Fatalf("debugSessionEngineFactory: %v", err)
			}
			if res.Close != nil {
				defer func() { _ = res.Close() }()
			}
			if res.ProviderID != tc.wantProvider || res.ModelID != tc.wantModel || res.ReasoningEffort != tc.wantEcho || res.RequestedReasoningEffort != tc.wantRequested {
				t.Fatalf("result = (prov=%q model=%q echo=%q req=%q), want (%q, %q, %q, %q)",
					res.ProviderID, res.ModelID, res.ReasoningEffort, res.RequestedReasoningEffort,
					tc.wantProvider, tc.wantModel, tc.wantEcho, tc.wantRequested)
			}
			sess := session.New(session.SessionID("dbg-"+tc.name), tc.mode, env.Ref(), session.Limits{}, time.Unix(2, 0))
			for range res.Engine.Run(ctx, sess, env, agent.RunRequest{Text: "inspect"}).Events() {
			}
			calls := rec.snapshot()
			if len(calls) != 1 || calls[0].providerID != tc.wantProvider || calls[0].model != tc.wantModel || calls[0].effort != tc.wantSentEffort {
				t.Fatalf("debug run calls = %+v, want provider=%q model=%q effort=%q", calls, tc.wantProvider, tc.wantModel, tc.wantSentEffort)
			}
		})
	}
}

func TestAttemptRecoveryRoutesThroughReflectionSlotEffort(t *testing.T) {
	const abstainReply = `{"kind":"abstained","candidates":[]}`
	for _, tc := range []struct {
		name         string
		slots        map[string]string
		wantProvider string
		wantModel    string
		wantEffort   string
	}{
		{
			name:         "reflection slot routes to slot provider, model, and alias effort",
			slots:        map[string]string{slotReflection: "refl-low"},
			wantProvider: providerAnthropic,
			wantModel:    "claude-opus-4-7",
			wantEffort:   effortLow,
		},
		{
			name:         "unset reflection slot runs at auto without inheriting models.default effort",
			slots:        nil,
			wantProvider: providerOpenAI,
			wantModel:    "gpt-5",
			wantEffort:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reg, rec := recordingTwoProviderEffortRegistry(effortXHigh, abstainReply)
			owner := &session.Principal{Issuer: "issuer", Subject: "owner", GrantType: session.GrantTypeUser}
			const runID = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa"
			const promptText = "Investigate the persisted workflow"
			workspace := "/workspace"

			sessions := memstore.New()
			source := session.New("recovery-source", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindMem, ID: workspace, Revision: "test-v1"}, session.Limits{}, time.Unix(1, 0))
			source.ProviderID = providerOpenAI
			source.ModelID = "gpt-5"
			if err := source.RestoreLabels(owner, session.Authority{}); err != nil {
				t.Fatal(err)
			}
			source.BeginRun(runID)
			if err := source.RecordUserPrompt(promptText, nil); err != nil {
				t.Fatal(err)
			}
			if err := source.BeginTurn(); err != nil {
				t.Fatal(err)
			}
			if err := source.RecordAssistant(session.NewAssistantMessage("persisted result", "", nil)); err != nil {
				t.Fatal(err)
			}
			if err := source.Complete(); err != nil {
				t.Fatal(err)
			}
			if err := sessions.Save(ctx, source); err != nil {
				t.Fatal(err)
			}

			events := memstore.NewEventLog()
			for _, ev := range []session.Event{
				{Type: session.EvUserPrompt, Seq: 1, RunID: runID, UserPrompt: &session.UserPromptPayload{Text: promptText}},
				{Type: session.EvTurnStart, Seq: 2, RunID: runID},
				{Type: session.EvMessageDelta, Seq: 3, RunID: runID, Text: "persisted result"},
				{Type: session.EvResult, Seq: 4, RunID: runID, Result: &session.ResultPayload{Stop: session.StopEndTurn}},
			} {
				if err := events.Append(ctx, source.ID, ev); err != nil {
					t.Fatal(err)
				}
			}

			trajectory := learning.NewTrajectory(source.ID, workspace, session.StopEndTurn, session.Usage{}, source.Conversation.Messages)
			trajectory.Principal = owner
			trajectory.RunID = runID
			trajectory.Kind = session.SessionKindMain
			trajectory.Counters = source.Counters
			trajectory.Current = learning.MessageSpan{Start: 0, End: len(trajectory.Messages)}

			attempts := memattempt.New(wallclock.Clock{})
			proposals := memproposal.New()
			observer := &reflectionObserver{
				reflector:   &projectionCapturingReflector{},
				attempts:    attempts,
				sourceStore: sessions,
				repository:  proposals,
				mode:        learning.Review,
				sensitivity: learning.Balanced,
			}
			receipt, err := observer.submit(ctx, trajectory, nil, true, false)
			if err != nil || receipt.Disposition != reflectionQueued {
				t.Fatalf("submit durable attempt: receipt=%+v err=%v", receipt, err)
			}
			partition, err := learning.DeriveAttemptPartition(reflectionPrincipal(owner))
			if err != nil {
				t.Fatal(err)
			}
			record, found, err := attempts.Get(ctx, partition, learning.AttemptID(receipt.ID))
			if err != nil || !found {
				t.Fatalf("get durable attempt: found=%v err=%v", found, err)
			}

			cfg := isolateConfig(t, Config{
				Workspace:          workspace,
				Model:              "gpt-5",
				defaultAliasEffort: effortXHigh,
				ModelAliasTargets: ModelAliases{
					"refl-low": {ProviderID: providerAnthropic, Model: "claude-opus-4-7", Effort: effortLow},
				},
				ModelSlots: tc.slots,
			})
			err = recoverAttempt(ctx, cfg, reg, sessions, events, attempts, proposals, catalogAssets{}, appTestPlacementProvider{root: workspace}, "legacy-local", learning.AttemptWork{
				Partition: partition,
				Record:    record,
			})
			if err != nil {
				t.Fatalf("recoverAttempt: %v", err)
			}
			calls := rec.snapshot()
			if len(calls) != 1 {
				t.Fatalf("reflection calls = %+v, want 1 call", calls)
			}
			if calls[0].providerID != tc.wantProvider || calls[0].model != tc.wantModel || calls[0].effort != tc.wantEffort {
				t.Fatalf("reflection call = %+v, want provider=%q model=%q effort=%q", calls[0], tc.wantProvider, tc.wantModel, tc.wantEffort)
			}
		})
	}
}

func TestWarnDeprecatedOperatorEffort(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		cfg      Config
		wantWarn bool
	}{
		{
			name:     "top-level YAML reasoning-effort warns deprecation",
			cfg:      Config{ReasoningEffort: effortHigh, ReasoningEffortFlagSet: false},
			wantWarn: true,
		},
		{
			name:     "CLI --reasoning-effort does not warn deprecation",
			cfg:      Config{ReasoningEffort: effortHigh, ReasoningEffortFlagSet: true},
			wantWarn: false,
		},
		{
			name:     "unset reasoning-effort does not warn",
			cfg:      Config{},
			wantWarn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diag := &recordingDiag{}
			tc.cfg.Diagnostics = diag
			warnDeprecatedOperatorEffort(ctx, tc.cfg)
			gotWarn := diag.has("deprecated")
			if gotWarn != tc.wantWarn {
				t.Fatalf("warnDeprecatedOperatorEffort deprecated warning = %t (msgs=%q), want %t", gotWarn, diag.msgs, tc.wantWarn)
			}
			if tc.wantWarn && !strings.Contains(strings.Join(diag.msgs, "\n"), "models.default") {
				t.Fatalf("deprecation warning should mention models.default: %q", diag.msgs)
			}
		})
	}
}
