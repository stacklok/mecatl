package app

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/skills"
	"github.com/stacklok/mecatl/serverkit/server"
)

// HarnessSourceID is a trusted composition registration identity.
type HarnessSourceID string

// HarnessSourceScope is the authoritative session identity and optional selected
// execution-workspace capability supplied to a principal-scoped binding.
type HarnessSourceScope struct {
	SessionID                 session.SessionID
	Principal                 *session.Principal
	Profile                   string
	AcquireExecutionWorkspace func(context.Context) (tool.Workspace, func() error, error)
}

// HarnessSourceScopeKind controls whether a registration is shared by the
// process or bound independently for each session principal.
type HarnessSourceScopeKind uint8

// Harness source scope kinds.
const (
	// HarnessSourceScopeProcess shares one caller-neutral, concurrency-safe binding.
	HarnessSourceScopeProcess HarnessSourceScopeKind = iota
	// HarnessSourceScopePrincipal creates an isolated binding for each session owner.
	HarnessSourceScopePrincipal
)

// HarnessProvenancePolicy constrains the admission tiers a source may produce.
// Exactly one mode is required. Fixed enforces one of project, user, explicit,
// or driver on every contribution (for instructions, Fixed sets the trust tier
// while preserving non-project content provenance and refusing project
// provenance on non-project tiers). PreserveAllowed retains only values from a
// nonempty subset of those tiers and is reserved for trusted compatibility
// adapters with mixed origins; rules cannot preserve or use explicit.
type HarnessProvenancePolicy struct {
	Fixed           string
	PreserveAllowed []string
}

// HarnessSourceRegistration describes one trusted kind-specific source.
type HarnessSourceRegistration[T any] struct {
	ID         HarnessSourceID
	Scope      HarnessSourceScopeKind
	Provenance HarnessProvenancePolicy
	// UsesExecutionWorkspace declares this source's workspace dependency; it neither enables it nor grants authority.
	UsesExecutionWorkspace bool
	Bind                   func(context.Context, HarnessSourceScope) (T, func() error, error)
}

const (
	harnessProjectTier  = prompt.InstructionProvenanceProject
	harnessUserTier     = "user"
	harnessExplicitTier = "explicit"
	harnessDriverTier   = "driver"
	harnessLocalSource  = "local"
	harnessModeCombine  = "combine"
	harnessModeReplace  = "replace"
)

var harnessSourceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

var harnessTiers = map[string]struct{}{
	harnessProjectTier: {}, harnessUserTier: {}, harnessExplicitTier: {}, harnessDriverTier: {},
}

func validateHarnessRegistration[T any](kind string, regs []HarnessSourceRegistration[T]) error {
	seen := make(map[HarnessSourceID]struct{}, len(regs))
	for _, reg := range regs {
		if !harnessSourceIDPattern.MatchString(string(reg.ID)) {
			return fmt.Errorf("harness context %s source has invalid id %q", kind, reg.ID)
		}
		if _, ok := seen[reg.ID]; ok {
			return fmt.Errorf("harness context %s source id %q is duplicated", kind, reg.ID)
		}
		seen[reg.ID] = struct{}{}
		if reg.Scope != HarnessSourceScopeProcess && reg.Scope != HarnessSourceScopePrincipal {
			return fmt.Errorf("harness context %s source %q has invalid scope", kind, reg.ID)
		}
		if reg.UsesExecutionWorkspace && (reg.Scope != HarnessSourceScopePrincipal || reg.Provenance.Fixed != harnessProjectTier) {
			return fmt.Errorf("harness context %s source %q execution files require principal scope and fixed project provenance", kind, reg.ID)
		}
		if reg.Bind == nil {
			return fmt.Errorf("harness context %s source %q has no binder", kind, reg.ID)
		}
		if err := validateHarnessProvenance(reg.Provenance); err != nil {
			return fmt.Errorf("harness context %s source %q: %w", kind, reg.ID, err)
		}
		if kind == "rules" && (reg.Provenance.Fixed == "explicit" || tierAllowed("explicit", reg.Provenance.PreserveAllowed)) {
			return fmt.Errorf("harness context rules do not have an explicit provenance tier")
		}
		if reg.ID == "driver" && reg.Provenance.Fixed != "driver" {
			return fmt.Errorf("harness context %s driver source must use fixed driver provenance", kind)
		}
	}
	return nil
}

func validateHarnessProvenance(policy HarnessProvenancePolicy) error {
	fixed := policy.Fixed != ""
	preserve := len(policy.PreserveAllowed) > 0
	if fixed == preserve {
		return fmt.Errorf("provenance must set exactly one of fixed or preserve_allowed")
	}
	values := policy.PreserveAllowed
	if fixed {
		values = []string{policy.Fixed}
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := harnessTiers[value]; !ok {
			return fmt.Errorf("unknown provenance tier %q", value)
		}
		if _, ok := seen[value]; ok {
			return fmt.Errorf("duplicate provenance tier %q", value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

type harnessKindPolicy struct {
	sources   []HarnessSourceID
	mode      string
	exclude   map[string]map[HarnessSourceID]struct{}
	overrides map[string]harnessOverride
}

type harnessOverride struct {
	winner   HarnessSourceID
	replaces map[HarnessSourceID]struct{}
}

// compileHarnessKind validates the closed per-kind policy as one fail-fast unit.
//
//nolint:gocyclo // Validation intentionally reports each malformed declaration precisely.
func compileHarnessKind(name string, cfg permconfig.HarnessContextKind, enabled map[HarnessSourceID]struct{}, registered map[HarnessSourceID]struct{}, named bool) (harnessKindPolicy, error) {
	p := harnessKindPolicy{mode: cfg.Mode, exclude: make(map[string]map[HarnessSourceID]struct{}), overrides: make(map[string]harnessOverride)}
	if p.mode != harnessModeCombine && p.mode != harnessModeReplace {
		return p, fmt.Errorf("harness_context.kinds.%s.mode must be combine or replace", name)
	}
	seen := make(map[HarnessSourceID]struct{}, len(cfg.Sources))
	for _, raw := range cfg.Sources {
		id := HarnessSourceID(raw)
		if _, ok := seen[id]; ok {
			return p, fmt.Errorf("harness_context.kinds.%s has duplicate source %q", name, id)
		}
		if _, ok := enabled[id]; !ok {
			return p, fmt.Errorf("harness_context.kinds.%s source %q is not enabled; add it to harness_context.enabled_sources", name, id)
		}
		if _, ok := registered[id]; !ok {
			return p, fmt.Errorf("harness_context.kinds.%s source %q is not registered; the deployment must register a compatible source ID before Build", name, id)
		}
		seen[id] = struct{}{}
		p.sources = append(p.sources, id)
	}
	for _, ex := range cfg.Exclude {
		id := HarnessSourceID(ex.Source)
		if _, ok := seen[id]; !ok {
			return p, fmt.Errorf("harness_context.kinds.%s exclusion source %q is not ordered", name, id)
		}
		if named == (ex.Name == "") {
			return p, fmt.Errorf("harness_context.kinds.%s exclusion has invalid name", name)
		}
		key := ex.Name
		if p.exclude[key] == nil {
			p.exclude[key] = make(map[HarnessSourceID]struct{})
		}
		if _, duplicate := p.exclude[key][id]; duplicate {
			return p, fmt.Errorf("harness_context.kinds.%s has duplicate exclusion", name)
		}
		p.exclude[key][id] = struct{}{}
	}
	if !named && len(cfg.Overrides) > 0 || p.mode == harnessModeReplace && len(cfg.Overrides) > 0 {
		return p, fmt.Errorf("harness_context.kinds.%s does not permit overrides", name)
	}
	for _, configured := range cfg.Overrides {
		if configured.Name == "" {
			return p, fmt.Errorf("harness_context.kinds.%s override name is empty", name)
		}
		if _, duplicate := p.overrides[configured.Name]; duplicate {
			return p, fmt.Errorf("harness_context.kinds.%s has duplicate override %q", name, configured.Name)
		}
		winner := HarnessSourceID(configured.Winner)
		winnerPos, ok := harnessSourcePosition(p.sources, winner)
		if !ok {
			return p, fmt.Errorf("harness_context.kinds.%s override winner %q is not ordered", name, winner)
		}
		if len(configured.Replaces) == 0 {
			return p, fmt.Errorf("harness_context.kinds.%s override %q replaces nothing", name, configured.Name)
		}
		replaces := make(map[HarnessSourceID]struct{}, len(configured.Replaces))
		allAfterWinner := true
		for _, raw := range configured.Replaces {
			id := HarnessSourceID(raw)
			pos, exists := harnessSourcePosition(p.sources, id)
			if !exists || id == winner {
				return p, fmt.Errorf("harness_context.kinds.%s override %q has invalid replacement %q", name, configured.Name, id)
			}
			if _, duplicate := replaces[id]; duplicate {
				return p, fmt.Errorf("harness_context.kinds.%s override %q duplicates replacement %q", name, configured.Name, id)
			}
			if pos < winnerPos {
				allAfterWinner = false
			}
			replaces[id] = struct{}{}
		}
		if allAfterWinner {
			return p, fmt.Errorf("harness_context.kinds.%s override %q is a no-op", name, configured.Name)
		}
		if _, excluded := p.exclude[configured.Name][winner]; excluded {
			return p, fmt.Errorf("harness_context.kinds.%s override %q excludes its winner", name, configured.Name)
		}
		allExcluded := true
		for id := range replaces {
			if _, excluded := p.exclude[configured.Name][id]; !excluded {
				allExcluded = false
			}
		}
		if allExcluded {
			return p, fmt.Errorf("harness_context.kinds.%s override %q excludes every replacement", name, configured.Name)
		}
		p.overrides[configured.Name] = harnessOverride{winner: winner, replaces: replaces}
	}
	return p, nil
}

func harnessSourcePosition(order []HarnessSourceID, target HarnessSourceID) (int, bool) {
	for i, id := range order {
		if id == target {
			return i, true
		}
	}
	return 0, false
}

func chooseHarnessWinner(name string, present map[HarnessSourceID]bool, policy harnessKindPolicy) (HarnessSourceID, bool) {
	override, hasOverride := policy.overrides[name]
	winnerPresent := present[override.winner]
	for _, id := range policy.sources {
		if !present[id] {
			continue
		}
		if excluded := policy.exclude[name]; excluded != nil {
			if _, ok := excluded[id]; ok {
				continue
			}
		}
		if hasOverride && winnerPresent {
			if _, replaced := override.replaces[id]; replaced {
				continue
			}
		}
		return id, true
	}
	return "", false
}

type boundRulesSource struct {
	id         HarnessSourceID
	source     prompt.RulesSource
	provenance HarnessProvenancePolicy
}

type resolvedRulesSource struct {
	policy          harnessKindPolicy
	sources         []boundRulesSource
	projectAdmitted bool
}

func (s *resolvedRulesSource) ListRules(ctx context.Context) ([]prompt.Rule, error) {
	candidates := make(map[HarnessSourceID]map[string]prompt.Rule)
	names := make(map[string]struct{})
	for _, source := range s.sources {
		rules, err := source.source.ListRules(ctx)
		if err != nil {
			return nil, fmt.Errorf("list rules source %q: %w", source.id, err)
		}
		entries := make(map[string]prompt.Rule, len(rules))
		for _, rule := range rules {
			if source.provenance.Fixed != "" {
				rule.Origin = prompt.RuleOrigin(source.provenance.Fixed)
			} else if !tierAllowed(string(rule.Origin), source.provenance.PreserveAllowed) {
				return nil, fmt.Errorf("rule %q has disallowed provenance %q", rule.Name, rule.Origin)
			}
			if rule.Origin == prompt.RuleOriginProject && !s.projectAdmitted {
				continue
			}
			if s.policy.excludes(source.id, rule.Name) {
				continue
			}
			entries[rule.Name] = rule
			names[rule.Name] = struct{}{}
		}
		candidates[source.id] = entries
		if s.policy.mode == harnessModeReplace && len(entries) > 0 {
			break
		}
	}
	out := make([]prompt.Rule, 0, len(names))
	for name := range names {
		present := make(map[HarnessSourceID]bool)
		for id, entries := range candidates {
			_, present[id] = entries[name]
		}
		if winner, ok := chooseHarnessWinner(name, present, s.policy); ok {
			out = append(out, candidates[winner][name])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

type resolvedSkillSource struct {
	metas   []tool.SkillMeta
	winners map[string]tool.SkillSource
}

func (s *resolvedSkillSource) ListSkills(context.Context) ([]tool.SkillMeta, error) {
	return append([]tool.SkillMeta(nil), s.metas...), nil
}
func (s *resolvedSkillSource) SkillBody(ctx context.Context, name string) (string, error) {
	if s.winners[name] == nil {
		return "", tool.ErrSkillNotFound
	}
	return s.winners[name].SkillBody(ctx, name)
}
func (s *resolvedSkillSource) ListSkillAssets(ctx context.Context, name string) ([]tool.SkillAsset, error) {
	if s.winners[name] == nil {
		return nil, tool.ErrSkillNotFound
	}
	return s.winners[name].ListSkillAssets(ctx, name)
}
func (s *resolvedSkillSource) ReadSkillAsset(ctx context.Context, skill, asset string) ([]byte, error) {
	if s.winners[skill] == nil {
		return nil, tool.ErrSkillAssetNotFound
	}
	return s.winners[skill].ReadSkillAsset(ctx, skill, asset)
}

type resolvedAgentSource struct{ defs []tool.AgentDef }

func (s *resolvedAgentSource) ListAgentDefs(context.Context) ([]tool.AgentDef, error) {
	return append([]tool.AgentDef(nil), s.defs...), nil
}

// allowsNonProjectTier reports whether the policy may emit any trust tier
// other than project.
func (p HarnessProvenancePolicy) allowsNonProjectTier() bool {
	if p.Fixed != "" {
		return p.Fixed != harnessProjectTier
	}
	for _, tier := range p.PreserveAllowed {
		if tier != harnessProjectTier {
			return true
		}
	}
	return false
}

// isKnownNonProjectInstructionProvenance reports whether p is a recognized
// non-project content provenance.
func isKnownNonProjectInstructionProvenance(p string) bool {
	switch p {
	case prompt.InstructionProvenanceRules, prompt.InstructionProvenanceSoul, prompt.InstructionProvenanceMemory,
		prompt.InstructionProvenanceUserModel, prompt.InstructionProvenanceCustom:
		return true
	}
	return false
}

func tierAllowed(value string, allowed []string) bool {
	for _, candidate := range allowed {
		if candidate == value {
			return true
		}
	}
	return false
}

//nolint:gocyclo // Binding five distinct typed source families keeps their contracts explicit.
func resolveProcessHarnessSnapshots(ctx context.Context, cfg *Config) error {
	resolver, ok := cfg.permResolver.(*permconfig.Resolver)
	if !ok || resolver.OperatorHarnessContext() == nil {
		return nil
	}
	section := resolver.OperatorHarnessContext()
	enabled := make(map[HarnessSourceID]struct{}, len(section.EnabledSources))
	for _, raw := range section.EnabledSources {
		enabled[HarnessSourceID(raw)] = struct{}{}
	}
	var cleanups []func() error
	addCleanup := func(cleanup func() error) {
		if cleanup != nil {
			cleanups = append(cleanups, cleanup)
		}
	}

	rulesPolicy, err := compileHarnessKind("rules", section.Kinds.Rules, enabled, harnessRegistrationIDs(cfg.HarnessRulesSources), true)
	if err != nil {
		return err
	}
	rulesRegs := make(map[HarnessSourceID]HarnessSourceRegistration[prompt.RulesSource])
	for _, reg := range cfg.HarnessRulesSources {
		rulesRegs[reg.ID] = reg
	}
	var boundRules []boundRulesSource
	for _, id := range rulesPolicy.sources {
		reg := rulesRegs[id]
		if reg.Provenance.Fixed == harnessProjectTier && !projectIngestionAdmitted(*cfg) {
			continue
		}
		if reg.Scope == HarnessSourceScopePrincipal && cfg.harnessScope == nil {
			if rulesPolicy.mode == harnessModeReplace {
				break
			}
			continue
		}
		source, cleanup, bindErr := reg.Bind(ctx, harnessBindingScope(*cfg, reg.UsesExecutionWorkspace))
		if bindErr != nil || source == nil {
			if cleanup != nil {
				_ = cleanup()
			}
			closeHarnessCleanups(cleanups)
			if bindErr == nil {
				bindErr = fmt.Errorf("source returned nil")
			}
			return fmt.Errorf("bind rules source %q: %w", id, bindErr)
		}
		addCleanup(cleanup)
		bound := boundRulesSource{id: id, source: source, provenance: reg.Provenance}
		// Rules are snapshots. Resolve each source as it is bound so replace mode
		// can stop before consulting a lower source at all.
		resolved, listErr := (&resolvedRulesSource{policy: harnessKindPolicy{sources: []HarnessSourceID{id}, mode: harnessModeCombine, exclude: rulesPolicy.exclude}, sources: []boundRulesSource{bound}, projectAdmitted: projectIngestionAdmitted(*cfg)}).ListRules(ctx)
		if listErr != nil {
			closeHarnessCleanups(cleanups)
			return listErr
		}
		boundRules = append(boundRules, boundRulesSource{id: id, source: frozenHarnessRules{rules: resolved}, provenance: reg.Provenance})
		if rulesPolicy.mode == harnessModeReplace && len(resolved) > 0 {
			break
		}
	}
	rulesSnapshot, rulesErr := (&resolvedRulesSource{policy: rulesPolicy, sources: boundRules, projectAdmitted: projectIngestionAdmitted(*cfg)}).ListRules(ctx)
	cfg.harnessRules = frozenHarnessRules{rules: rulesSnapshot, err: rulesErr}

	skillsPolicy, err := compileHarnessKind("skills", section.Kinds.Skills, enabled, harnessRegistrationIDs(cfg.HarnessSkillSources), true)
	if err != nil {
		closeHarnessCleanups(cleanups)
		return err
	}
	skillRegs := make(map[HarnessSourceID]HarnessSourceRegistration[tool.SkillSource])
	for _, reg := range cfg.HarnessSkillSources {
		skillRegs[reg.ID] = reg
	}
	skillEntries := make(map[HarnessSourceID]map[string]tool.SkillMeta)
	skillSources := make(map[HarnessSourceID]tool.SkillSource)
	allSkills := make(map[string]struct{})
	for _, id := range skillsPolicy.sources {
		reg := skillRegs[id]
		if reg.Provenance.Fixed == harnessProjectTier && !projectIngestionAdmitted(*cfg) {
			continue
		}
		if reg.Scope == HarnessSourceScopePrincipal && cfg.harnessScope == nil {
			if skillsPolicy.mode == harnessModeReplace {
				break
			}
			continue
		}
		source, cleanup, bindErr := reg.Bind(ctx, harnessBindingScope(*cfg, reg.UsesExecutionWorkspace))
		if bindErr != nil || source == nil {
			if cleanup != nil {
				_ = cleanup()
			}
			closeHarnessCleanups(cleanups)
			if bindErr == nil {
				bindErr = fmt.Errorf("source returned nil")
			}
			return fmt.Errorf("bind skill source %q: %w", id, bindErr)
		}
		metas, listErr := source.ListSkills(ctx)
		if listErr != nil {
			if cleanup != nil {
				_ = cleanup()
			}
			closeHarnessCleanups(cleanups)
			return fmt.Errorf("list skill source %q: %w", id, listErr)
		}
		addCleanup(cleanup)
		entries := make(map[string]tool.SkillMeta, len(metas))
		for _, meta := range metas {
			if reg.Provenance.Fixed != "" {
				meta.Origin = tool.SkillOrigin(reg.Provenance.Fixed)
			} else if !tierAllowed(string(meta.Origin), reg.Provenance.PreserveAllowed) {
				closeHarnessCleanups(cleanups)
				return fmt.Errorf("skill %q has disallowed provenance %q", meta.Name, meta.Origin)
			}
			if meta.Origin == tool.SkillOriginProject && !projectIngestionAdmitted(*cfg) {
				continue
			}
			if skillsPolicy.excludes(id, meta.Name) {
				continue
			}
			entries[meta.Name] = meta
			allSkills[meta.Name] = struct{}{}
		}
		skillEntries[id] = entries
		skillSources[id] = source
		if skillsPolicy.mode == harnessModeReplace && len(entries) > 0 {
			break
		}
	}
	resolvedSkills := &resolvedSkillSource{winners: make(map[string]tool.SkillSource)}
	for name := range allSkills {
		present := make(map[HarnessSourceID]bool)
		for id, entries := range skillEntries {
			_, present[id] = entries[name]
		}
		if winner, found := chooseHarnessWinner(name, present, skillsPolicy); found {
			resolvedSkills.metas = append(resolvedSkills.metas, skillEntries[winner][name])
			resolvedSkills.winners[name] = skillSources[winner]
		}
	}
	sort.Slice(resolvedSkills.metas, func(i, j int) bool { return resolvedSkills.metas[i].Name < resolvedSkills.metas[j].Name })
	cfg.harnessSkills = resolvedSkills

	agentPolicy, err := compileHarnessKind("agent_defs", section.Kinds.AgentDefs, enabled, harnessRegistrationIDs(cfg.HarnessAgentDefSources), true)
	if err != nil {
		closeHarnessCleanups(cleanups)
		return err
	}
	agentRegs := make(map[HarnessSourceID]HarnessSourceRegistration[tool.AgentDefSource])
	for _, reg := range cfg.HarnessAgentDefSources {
		agentRegs[reg.ID] = reg
	}
	agentEntries := make(map[HarnessSourceID]map[string]tool.AgentDef)
	allAgents := make(map[string]struct{})
	for _, id := range agentPolicy.sources {
		reg := agentRegs[id]
		if reg.Provenance.Fixed == harnessProjectTier && !projectIngestionAdmitted(*cfg) {
			continue
		}
		if reg.Scope == HarnessSourceScopePrincipal && cfg.harnessScope == nil {
			if agentPolicy.mode == harnessModeReplace {
				break
			}
			continue
		}
		source, cleanup, bindErr := reg.Bind(ctx, harnessBindingScope(*cfg, reg.UsesExecutionWorkspace))
		if bindErr != nil || source == nil {
			if cleanup != nil {
				_ = cleanup()
			}
			closeHarnessCleanups(cleanups)
			if bindErr == nil {
				bindErr = fmt.Errorf("source returned nil")
			}
			return fmt.Errorf("bind agent source %q: %w", id, bindErr)
		}
		defs, listErr := source.ListAgentDefs(ctx)
		if listErr != nil {
			if cleanup != nil {
				_ = cleanup()
			}
			closeHarnessCleanups(cleanups)
			return fmt.Errorf("list agent source %q: %w", id, listErr)
		}
		addCleanup(cleanup)
		entries := make(map[string]tool.AgentDef, len(defs))
		for _, def := range defs {
			if reg.Provenance.Fixed != "" {
				def.Origin = tool.AgentOrigin(reg.Provenance.Fixed)
			} else if !tierAllowed(string(def.Origin), reg.Provenance.PreserveAllowed) {
				closeHarnessCleanups(cleanups)
				return fmt.Errorf("agent %q has disallowed provenance %q", def.Name, def.Origin)
			}
			if def.Origin == tool.AgentOriginProject && !projectIngestionAdmitted(*cfg) {
				continue
			}
			if agentPolicy.excludes(id, def.Name) {
				continue
			}
			entries[def.Name] = def
			allAgents[def.Name] = struct{}{}
		}
		agentEntries[id] = entries
		if agentPolicy.mode == harnessModeReplace && len(entries) > 0 {
			break
		}
	}
	resolvedAgents := &resolvedAgentSource{}
	for name := range allAgents {
		present := make(map[HarnessSourceID]bool)
		for id, entries := range agentEntries {
			_, present[id] = entries[name]
		}
		if winner, found := chooseHarnessWinner(name, present, agentPolicy); found {
			resolvedAgents.defs = append(resolvedAgents.defs, agentEntries[winner][name])
		}
	}
	sort.Slice(resolvedAgents.defs, func(i, j int) bool { return resolvedAgents.defs[i].Name < resolvedAgents.defs[j].Name })
	cfg.harnessAgentDefs = resolvedAgents
	previousClose := cfg.harnessContextClose
	cfg.harnessContextClose = func() {
		closeHarnessCleanups(cleanups)
		if previousClose != nil {
			previousClose()
		}
	}
	return nil
}

type boundCommandSource struct {
	id      HarnessSourceID
	binding server.CommandSourceBinding
}

type resolvedCommandBinding struct {
	generation harnessGeneration
	context    *Config
	policy     harnessKindPolicy
	sources    []boundCommandSource
}

type harnessCommandChoice struct {
	command prompt.Command
	sources []boundCommandSource
}

func (b *resolvedCommandBinding) observe(ctx context.Context) (map[string]harnessCommandChoice, error) {
	listed := make(map[HarnessSourceID]map[string]prompt.Command, len(b.sources))
	bindings := make(map[HarnessSourceID]server.CommandSourceBinding, len(b.sources))
	allNames := make(map[string]struct{})
	for _, source := range b.sources {
		commands, err := source.binding.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("list command source %q: %w", source.id, err)
		}
		entries := make(map[string]prompt.Command, len(commands))
		for _, command := range commands {
			if !prompt.ValidCommandName(command.Name) || b.policy.excludes(source.id, command.Name) {
				continue
			}
			entries[command.Name] = command
			allNames[command.Name] = struct{}{}
		}
		listed[source.id], bindings[source.id] = entries, source.binding
		if b.policy.mode == harnessModeReplace && len(entries) > 0 {
			break
		}
	}
	out := make(map[string]harnessCommandChoice, len(allNames))
	for name := range allNames {
		present := make(map[HarnessSourceID]bool, len(listed))
		for id, entries := range listed {
			_, present[id] = entries[name]
		}
		var choice harnessCommandChoice
		for {
			winner, ok := chooseHarnessWinner(name, present, b.policy)
			if !ok {
				break
			}
			if len(choice.sources) == 0 {
				choice.command = listed[winner][name]
			}
			choice.sources = append(choice.sources, boundCommandSource{id: winner, binding: bindings[winner]})
			delete(present, winner)
		}
		if len(choice.sources) > 0 {
			out[name] = choice
		}
	}
	return out, nil
}

func (b *resolvedCommandBinding) List(ctx context.Context) ([]prompt.Command, error) {
	observed, err := b.observe(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]prompt.Command, 0, len(observed))
	for _, choice := range observed {
		out = append(out, choice.command)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *resolvedCommandBinding) Expand(ctx context.Context, input string) (string, bool, error) {
	name := commandInvocationName(input)
	if name == "" {
		return input, false, nil
	}
	observed, err := b.observe(ctx)
	if err != nil {
		return input, false, err
	}
	choice, ok := observed[name]
	if !ok {
		return input, false, nil
	}
	for _, source := range choice.sources {
		out, expanded, expandErr := source.binding.Expand(ctx, input)
		if expandErr != nil {
			return input, false, fmt.Errorf("expand command source %q: %w", source.id, expandErr)
		}
		if expanded {
			return out, true, nil
		}
	}
	return input, false, nil
}

func commandInvocationName(input string) string {
	s := strings.TrimLeft(input, " \t")
	if !strings.HasPrefix(s, "/") {
		return ""
	}
	s = s[1:]
	for i, r := range s {
		if !prompt.ValidCommandName(string(r)) {
			return s[:i]
		}
	}
	return s
}

func (p harnessKindPolicy) excludes(source HarnessSourceID, name string) bool {
	_, excluded := p.exclude[name][source]
	return excluded
}

type commandBindingEntry struct {
	principal *session.Principal
	profile   string
	binding   server.CommandSourceBinding
	cleanup   []func() error
	revision  uint64
	id        session.SessionID
	refs      int
	retired   bool
}

type commandBindingReservation struct {
	principal *session.Principal
	profile   string
	revision  uint64
	done      chan struct{}
}

type lazyProcessCommandBinding struct {
	mu      sync.Mutex
	reg     HarnessSourceRegistration[server.CommandSourceBinding]
	binding server.CommandSourceBinding
	cleanup func() error
	ready   chan struct{}
	closed  bool
}

func (b *lazyProcessCommandBinding) Bind(ctx context.Context) (server.CommandSourceBinding, error) {
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, fmt.Errorf("process command source %q is closed", b.reg.ID)
		}
		if b.binding != nil {
			binding := b.binding
			b.mu.Unlock()
			return binding, nil
		}
		if b.ready != nil {
			ready := b.ready
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ready:
				continue
			}
		}
		ready := make(chan struct{})
		b.ready = ready
		b.mu.Unlock()

		binding, cleanup, err := b.reg.Bind(ctx, HarnessSourceScope{})
		if err == nil && binding == nil {
			err = fmt.Errorf("source returned nil binding")
		}
		b.mu.Lock()
		if err == nil {
			err = ctx.Err()
		}
		b.ready = nil
		closed := b.closed
		if err == nil && !closed {
			b.binding, b.cleanup = binding, cleanup
		}
		close(ready)
		b.mu.Unlock()
		if err != nil || closed {
			if cleanup != nil {
				_ = cleanup()
			}
			if err != nil {
				return nil, fmt.Errorf("bind process command source %q: %w", b.reg.ID, err)
			}
			return nil, fmt.Errorf("process command source %q is closed", b.reg.ID)
		}
		return binding, nil
	}
}

func (b *lazyProcessCommandBinding) Close() {
	b.mu.Lock()
	b.closed = true
	cleanup := b.cleanup
	b.cleanup, b.binding = nil, nil
	b.mu.Unlock()
	if cleanup != nil {
		_ = cleanup()
	}
}

type lazyCommandBinding struct {
	mu      sync.Mutex
	bind    func(context.Context) (server.CommandSourceBinding, func() error, error)
	binding server.CommandSourceBinding
	cleanup func() error
	ready   chan struct{}
	closed  bool
}

func (b *lazyCommandBinding) get(ctx context.Context) (server.CommandSourceBinding, error) {
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, fmt.Errorf("command source binding is closed")
		}
		if b.binding != nil {
			binding := b.binding
			b.mu.Unlock()
			return binding, nil
		}
		if b.ready != nil {
			ready := b.ready
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ready:
				continue
			}
		}
		ready := make(chan struct{})
		b.ready = ready
		b.mu.Unlock()

		binding, cleanup, err := b.bind(ctx)
		if err == nil && binding == nil {
			err = fmt.Errorf("source returned nil binding")
		}
		b.mu.Lock()
		if err == nil {
			err = ctx.Err()
		}
		b.ready = nil
		closed := b.closed
		if err == nil && !closed {
			b.binding, b.cleanup = binding, cleanup
		}
		close(ready)
		b.mu.Unlock()
		if err != nil || closed {
			if cleanup != nil {
				_ = cleanup()
			}
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("command source binding is closed")
		}
		return binding, nil
	}
}

func (b *lazyCommandBinding) List(ctx context.Context) ([]prompt.Command, error) {
	binding, err := b.get(ctx)
	if err != nil {
		return nil, err
	}
	return binding.List(ctx)
}

func (b *lazyCommandBinding) Expand(ctx context.Context, input string) (string, bool, error) {
	binding, err := b.get(ctx)
	if err != nil {
		return input, false, err
	}
	return binding.Expand(ctx, input)
}

func (b *lazyCommandBinding) Close() error {
	b.mu.Lock()
	b.closed = true
	cleanup := b.cleanup
	b.cleanup, b.binding = nil, nil
	b.mu.Unlock()
	if cleanup != nil {
		return cleanup()
	}
	return nil
}

type harnessCommandResolver struct {
	mu           sync.Mutex
	sourceConfig *Config
	policy       harnessKindPolicy
	regs         map[HarnessSourceID]HarnessSourceRegistration[server.CommandSourceBinding]
	process      map[HarnessSourceID]boundCommandSource
	processLazy  map[HarnessSourceID]*lazyProcessCommandBinding
	close        []func() error
	entries      map[session.SessionID]*commandBindingEntry
	generations  map[*commandBindingEntry]struct{}
	retired      map[session.SessionID]struct{}
	revisions    map[session.SessionID]uint64
	creating     map[session.SessionID]*commandBindingReservation
	closed       bool
}

func newHarnessCommandResolver(ctx context.Context, policy harnessKindPolicy, regs []HarnessSourceRegistration[server.CommandSourceBinding]) (*harnessCommandResolver, error) {
	return initializeHarnessCommandResolver(ctx, policy, regs, &harnessCommandResolver{})
}

func initializeHarnessCommandResolver(ctx context.Context, policy harnessKindPolicy, regs []HarnessSourceRegistration[server.CommandSourceBinding], r *harnessCommandResolver) (*harnessCommandResolver, error) {
	r.policy = policy
	r.regs = make(map[HarnessSourceID]HarnessSourceRegistration[server.CommandSourceBinding])
	r.process = make(map[HarnessSourceID]boundCommandSource)
	r.processLazy = make(map[HarnessSourceID]*lazyProcessCommandBinding)
	r.entries = make(map[session.SessionID]*commandBindingEntry)
	r.retired = make(map[session.SessionID]struct{})
	r.revisions = make(map[session.SessionID]uint64)
	r.creating = make(map[session.SessionID]*commandBindingReservation)
	r.generations = make(map[*commandBindingEntry]struct{})
	for _, reg := range regs {
		if _, selected := harnessSourcePosition(policy.sources, reg.ID); !selected {
			continue
		}
		r.regs[reg.ID] = reg
		if reg.Scope == HarnessSourceScopeProcess {
			holder := &lazyProcessCommandBinding{reg: reg}
			r.processLazy[reg.ID] = holder
			r.close = append(r.close, func() error { holder.Close(); return nil })
		}
	}
	principalMayWin := false
	for _, id := range policy.sources {
		reg := r.regs[id]
		if reg.Scope == HarnessSourceScopePrincipal {
			principalMayWin = true
			continue
		}
		if policy.mode == harnessModeReplace && principalMayWin {
			continue
		}
		binding, err := r.processLazy[id].Bind(ctx)
		if err != nil {
			r.closeProcess()
			return nil, err
		}
		source := boundCommandSource{id: id, binding: binding}
		r.process[id] = source
		if policy.mode == harnessModeReplace {
			commands, listErr := source.binding.List(ctx)
			if listErr != nil {
				r.closeProcess()
				return nil, fmt.Errorf("list command source %q: %w", id, listErr)
			}
			for _, command := range commands {
				if prompt.ValidCommandName(command.Name) && !policy.excludes(id, command.Name) {
					return r, nil
				}
			}
		}
	}
	return r, nil
}

func (r *harnessCommandResolver) Activate(ctx context.Context, id session.SessionID, principal *session.Principal, profile string) error {
	return r.ActivateWithExecutionWorkspace(ctx, id, principal, profile, nil)
}

func (r *harnessCommandResolver) ActivateWithExecutionWorkspace(ctx context.Context, id session.SessionID, principal *session.Principal, profile string, acquire server.ExecutionWorkspaceAcquirer) error {
	_, release, err := r.borrow(ctx, id, principal, profile, acquire, true)
	if err == nil {
		release()
	}
	return err
}

func (r *harnessCommandResolver) Borrow(ctx context.Context, id session.SessionID, principal *session.Principal, profile string) (server.CommandSourceBinding, func(), error) {
	return r.BorrowWithExecutionWorkspace(ctx, id, principal, profile, nil)
}

func (r *harnessCommandResolver) BorrowWithExecutionWorkspace(ctx context.Context, id session.SessionID, principal *session.Principal, profile string, acquire server.ExecutionWorkspaceAcquirer) (server.CommandSourceBinding, func(), error) {
	return r.borrow(ctx, id, principal, profile, acquire, false)
}

//nolint:gocyclo // Reservation, cancellation, retirement, and atomic publication are one lifecycle state transition.
func (r *harnessCommandResolver) borrow(ctx context.Context, id session.SessionID, principal *session.Principal, profile string, acquire server.ExecutionWorkspaceAcquirer, activate bool) (server.CommandSourceBinding, func(), error) {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, nil, fmt.Errorf("harness command resolver is closed")
		}
		if _, retired := r.retired[id]; retired && !activate {
			r.mu.Unlock()
			return nil, nil, server.ErrCommandBindingRetired
		}
		if entry := r.entries[id]; entry != nil {
			if !sameHarnessPrincipal(entry.principal, principal) || entry.profile != profile {
				r.mu.Unlock()
				return nil, nil, fmt.Errorf("harness command binding identity mismatch")
			}
			if !entry.retired {
				entry.refs++
				release, binding := r.release(entry), entry.binding
				r.mu.Unlock()
				return binding, release, nil
			}
		}
		if pending := r.creating[id]; pending != nil {
			if !sameHarnessPrincipal(pending.principal, principal) || pending.profile != profile {
				r.mu.Unlock()
				return nil, nil, fmt.Errorf("harness command binding identity mismatch")
			}
			done := pending.done
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-done:
				continue
			}
		}
		reservation := &commandBindingReservation{principal: principal.Clone(), profile: profile, revision: r.revisions[id], done: make(chan struct{})}
		r.creating[id] = reservation
		r.mu.Unlock()

		entry, err := r.buildEntry(ctx, HarnessSourceScope{
			SessionID:                 id,
			Principal:                 principal.Clone(),
			Profile:                   profile,
			AcquireExecutionWorkspace: acquire,
		})

		r.mu.Lock()
		ctxErr := ctx.Err()
		publish := err == nil && ctxErr == nil && !r.closed && r.revisions[id] == reservation.revision
		if _, retired := r.retired[id]; retired && !activate {
			publish = false
		}
		if publish {
			entry.revision = reservation.revision
			delete(r.creating, id)
			close(reservation.done)
			r.entries[id] = entry
			r.generations[entry] = struct{}{}
			delete(r.retired, id)
			release, binding := r.release(entry), entry.binding
			r.mu.Unlock()
			return binding, release, nil
		}
		r.mu.Unlock()
		if entry != nil {
			closeHarnessCleanups(entry.cleanup)
		}
		r.mu.Lock()
		delete(r.creating, id)
		close(reservation.done)
		processCleanup := r.takeProcessCleanupLocked()
		r.mu.Unlock()
		closeHarnessCleanups(processCleanup)
		if err != nil {
			return nil, nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, nil, fmt.Errorf("harness command binding creation was retired")
	}
}

func (r *harnessCommandResolver) buildEntry(ctx context.Context, scope HarnessSourceScope) (*commandBindingEntry, error) {
	principal, profile := scope.Principal, scope.Profile
	sources := make([]boundCommandSource, 0, len(r.policy.sources))
	cleanups := make([]func() error, 0)
	scopeConfig, scopeCleanup, scopeErr := r.bindSessionSources(ctx, scope)
	if scopeErr != nil {
		return nil, scopeErr
	}
	if scopeCleanup != nil {
		cleanups = append(cleanups, scopeCleanup)
	}
	winnerSeen := false
	for _, sourceID := range r.policy.sources {
		var source boundCommandSource
		var lazy *lazyCommandBinding
		if sourceID == "skills" && scopeConfig != nil {
			metas, err := scopeConfig.harnessSkills.ListSkills(ctx)
			if err != nil {
				closeHarnessCleanups(cleanups)
				return nil, fmt.Errorf("list skill command source %q: %w", sourceID, err)
			}
			source = boundCommandSource{id: sourceID, binding: prompt.NewSourceExpander(skills.NewSkillCommandSource(metas, scopeConfig.harnessSkills))}
		} else if process, ok := r.process[sourceID]; ok {
			source = process
		} else {
			lazy = &lazyCommandBinding{}
			if process := r.processLazy[sourceID]; process != nil {
				lazy.bind = func(bindCtx context.Context) (server.CommandSourceBinding, func() error, error) {
					binding, err := process.Bind(bindCtx)
					return binding, nil, err
				}
			} else {
				reg := r.regs[sourceID]
				registrationScope := scope
				registrationScope.Principal = principal.Clone()
				if !reg.UsesExecutionWorkspace {
					registrationScope.AcquireExecutionWorkspace = nil
				}
				lazy.bind = func(bindCtx context.Context) (server.CommandSourceBinding, func() error, error) {
					binding, cleanup, err := reg.Bind(bindCtx, registrationScope)
					if err != nil {
						return nil, cleanup, fmt.Errorf("bind command source %q: %w", sourceID, err)
					}
					return binding, cleanup, nil
				}
			}
			cleanups = append(cleanups, lazy.Close)
			source = boundCommandSource{id: sourceID, binding: lazy}
		}
		sources = append(sources, source)
		if r.policy.mode == harnessModeCombine && lazy != nil {
			if _, err := lazy.get(ctx); err != nil {
				closeHarnessCleanups(cleanups)
				return nil, fmt.Errorf("bind command source %q: %w", sourceID, err)
			}
		}
		if r.policy.mode == harnessModeReplace && !winnerSeen {
			commands, err := source.binding.List(ctx)
			if err != nil {
				closeHarnessCleanups(cleanups)
				return nil, fmt.Errorf("list command source %q: %w", sourceID, err)
			}
			for _, command := range commands {
				if prompt.ValidCommandName(command.Name) && !r.policy.excludes(sourceID, command.Name) {
					winnerSeen = true
					break
				}
			}
		}
	}
	entry := &commandBindingEntry{principal: principal.Clone(), profile: profile, cleanup: cleanups, id: scope.SessionID, refs: 1}
	entry.binding = &resolvedCommandBinding{context: scopeConfig, policy: r.policy, sources: sources, generation: harnessGeneration{resolver: r, entry: entry}}
	return entry, nil
}

func (r *harnessCommandResolver) release(target *commandBindingEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if target.refs > 0 {
				target.refs--
			}
			var cleanup []func() error
			if target.retired && target.refs == 0 {
				delete(r.generations, target)
				cleanup = target.cleanup
				target.cleanup = nil
				target.binding = nil
			}
			processCleanup := r.takeProcessCleanupLocked()
			r.mu.Unlock()
			closeHarnessCleanups(cleanup)
			closeHarnessCleanups(processCleanup)
		})
	}
}

func (r *harnessCommandResolver) Retire(id session.SessionID) {
	r.mu.Lock()
	r.retired[id] = struct{}{}
	r.revisions[id]++
	entry := r.entries[id]
	if entry == nil || entry.retired {
		r.mu.Unlock()
		return
	}
	entry.retired = true
	var cleanup []func() error
	if entry.refs == 0 {
		delete(r.generations, entry)
		cleanup = entry.cleanup
		entry.cleanup = nil
		entry.binding = nil
	}
	r.mu.Unlock()
	closeHarnessCleanups(cleanup)
}

// Release drops the session's command binding and runs its cleanups once no
// borrower holds it, without marking the session retired: a later rehydration
// here borrows and rebuilds the binding. Retire is for sessions that ended.
func (r *harnessCommandResolver) Release(id session.SessionID) {
	r.mu.Lock()
	entry := r.entries[id]
	if entry == nil {
		r.mu.Unlock()
		return
	}
	delete(r.entries, id)
	if entry.retired {
		r.mu.Unlock()
		return
	}
	entry.retired = true
	var cleanup []func() error
	if entry.refs == 0 {
		delete(r.generations, entry)
		cleanup = entry.cleanup
		entry.cleanup = nil
		entry.binding = nil
	}
	r.mu.Unlock()
	closeHarnessCleanups(cleanup)
}

func (r *harnessCommandResolver) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	var cleanup [][]func() error
	for entry := range r.generations {
		entry.retired = true
		if entry.refs == 0 {
			delete(r.generations, entry)
			cleanup = append(cleanup, entry.cleanup)
			entry.cleanup = nil
			entry.binding = nil
		}
	}
	processCleanup := r.takeProcessCleanupLocked()
	r.mu.Unlock()
	for _, funcs := range cleanup {
		closeHarnessCleanups(funcs)
	}
	closeHarnessCleanups(processCleanup)
}

func (r *harnessCommandResolver) takeProcessCleanupLocked() []func() error {
	if !r.closed || len(r.generations) != 0 || len(r.creating) != 0 {
		return nil
	}
	cleanup := r.close
	r.close = nil
	return cleanup
}

func (r *harnessCommandResolver) closeProcess() {
	closeHarnessCleanups(r.close)
	r.close = nil
}

type staticCommandResolver struct {
	binding server.CommandSourceBinding
}

func (r staticCommandResolver) Borrow(context.Context, session.SessionID, *session.Principal, string) (server.CommandSourceBinding, func(), error) {
	return r.binding, func() {}, nil
}
func (staticCommandResolver) Activate(context.Context, session.SessionID, *session.Principal, string) error {
	return nil
}
func (staticCommandResolver) Retire(session.SessionID) {}

type fixedInstructionAssembler struct {
	id              HarnessSourceID
	inner           prompt.InstructionAssembler
	provenance      HarnessProvenancePolicy
	projectAdmitted bool
}

// projectTierBlocked reports whether every scope this source could discover is
// project guidance that project admission currently excludes.
func (a fixedInstructionAssembler) projectTierBlocked() bool {
	return !a.projectAdmitted && (a.provenance.Fixed == harnessProjectTier || scopedProjectRootsOnly(a.inner))
}

// scopedProjectRootsOnly reports whether a's scoped discovery comes only from
// RootAssembler contributors, which emit project provenance exclusively.
func scopedProjectRootsOnly(a prompt.InstructionAssembler) bool {
	switch v := a.(type) {
	case prompt.RootAssembler, *prompt.RootAssembler:
		return true
	case *prompt.MultiAssembler:
		return v != nil && scopedProjectRootsOnly(*v)
	case prompt.MultiAssembler:
		for _, child := range v.Assemblers {
			if prompt.HasScopedDiscovery(child) && !scopedProjectRootsOnly(child) {
				return false
			}
		}
		return true
	}
	return false
}

func (a fixedInstructionAssembler) TargetScoped() bool {
	return !a.projectTierBlocked() && prompt.HasScopedDiscovery(a.inner)
}

func (a fixedInstructionAssembler) BindRun() prompt.InstructionAssembler {
	a.inner = prompt.BindRun(a.inner)
	return a
}

// AdmitsInstruction claims persisted metadata of the inner source's roots.
// This source's own root (".") guidance survives excluded project admission
// only when the source may emit a non-project tier and the guidance is not
// project provenance. Other persisted deliveries are project-tier by
// construction, so excluded project admission revokes them regardless of what
// the inner source claims; nested scopes additionally require current scoped
// discovery, while root (".") guidance does not.
func (a fixedInstructionAssembler) AdmitsInstruction(meta session.InstructionMeta) bool {
	if meta.SourceID == a.itemSourceID() {
		return meta.Scope == "." && (a.projectAdmitted || (a.provenance.allowsNonProjectTier() && meta.Provenance != prompt.InstructionProvenanceProject))
	}
	if !a.projectAdmitted || (meta.Scope != "." && !a.TargetScoped()) {
		return false
	}
	return prompt.AdmitInstructionSource(a.inner, meta)
}

// itemSourceID is the SourceID stamped on this source's turn-0 guidance that
// carries none of its own (such as a custom assembler's), so run-start
// admission and the replace-mode winner can attribute it to this source.
func (a fixedInstructionAssembler) itemSourceID() string {
	return "harness:" + string(a.id)
}

func (a fixedInstructionAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	if a.projectTierBlocked() {
		state = nil
	}
	return a.admit(prompt.AssembleItems(ctx, a.inner, state, maxContentBytes))
}

func (a fixedInstructionAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	return a.admit(prompt.DiscoverScopeItems(ctx, a.inner, directories, state, maxContentBytes))
}

// admit validates the inner source's provenance, drops project guidance that
// project admission excludes, and stamps each item's trust tier: project for
// project provenance, user for everything else and for tier-less harness
// notices. A fixed project tier forces project provenance; a fixed non-project
// tier keeps the item's content provenance (never the harness tier name) and
// refuses project provenance rather than relabelling it. Preserved provenance
// must be a known content provenance whose trust tier the policy allows.
// Unkeyed root guidance is keyed to this source.
func (a fixedInstructionAssembler) admit(items []prompt.InstructionItem, err error) ([]prompt.InstructionItem, error) {
	var out []prompt.InstructionItem
	for _, item := range items {
		prov, keep, provErr := a.admitProvenance(item.Meta.Provenance)
		if provErr != nil {
			return nil, provErr
		}
		if !keep {
			continue
		}
		item.Meta.Provenance = prov
		if !item.Meta.IsNotice() && item.Meta.SourceID == "" && item.Meta.Directory == "" && (item.Meta.Scope == "" || item.Meta.Scope == ".") {
			item.Meta.SourceID, item.Meta.Directory, item.Meta.Scope = a.itemSourceID(), ".", "."
		}
		switch {
		case item.Meta.IsNotice() && item.TrustTier != "":
		case prov == prompt.InstructionProvenanceProject && !item.Meta.IsNotice():
			item.TrustTier = session.InstructionTrustTierProject
		default:
			item.TrustTier = session.InstructionTrustTierUser
		}
		out = append(out, item)
	}
	return out, err
}

func (a fixedInstructionAssembler) admitProvenance(prov string) (string, bool, error) {
	switch {
	case a.provenance.Fixed == harnessProjectTier:
		if !a.projectAdmitted {
			return "", false, nil
		}
		return prompt.InstructionProvenanceProject, true, nil
	case a.provenance.Fixed != "":
		if prov == prompt.InstructionProvenanceProject {
			return "", false, fmt.Errorf("root instruction provenance must remain project")
		}
		if prov == "" {
			return prompt.InstructionProvenanceCustom, true, nil
		}
		return session.NormalizeInstructionProvenance(prov), true, nil
	case prov == prompt.InstructionProvenanceProject:
		if !tierAllowed(harnessProjectTier, a.provenance.PreserveAllowed) {
			return "", false, fmt.Errorf("instruction source emitted disallowed provenance")
		}
		return prov, a.projectAdmitted, nil
	case isKnownNonProjectInstructionProvenance(prov):
		if !a.provenance.allowsNonProjectTier() {
			return "", false, fmt.Errorf("instruction source emitted disallowed provenance")
		}
		return prov, true, nil
	default:
		return "", false, fmt.Errorf("instruction source emitted disallowed provenance")
	}
}

type policyInstructionAssembler struct {
	mode    string
	sources []prompt.InstructionAssembler
	// runState holds the replace-mode winner for one run; BindRun allocates it.
	runState *policyInstructionRunState
}

type policyInstructionRunState struct {
	mu        sync.Mutex
	hasWinner bool
	winner    int
}

func (s *policyInstructionRunState) get() (int, bool) {
	if s == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.winner, s.hasWinner
}

func (s *policyInstructionRunState) pin(winner int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.winner, s.hasWinner = winner, true
}

const replacementIncompleteNotice = "Project instructions: replacement guidance incomplete; lower-priority sources were not loaded."

func (a policyInstructionAssembler) BindRun() prompt.InstructionAssembler {
	sources := make([]prompt.InstructionAssembler, len(a.sources))
	for i, source := range a.sources {
		sources[i] = prompt.BindRun(source)
	}
	a.sources, a.runState = sources, &policyInstructionRunState{}
	return a
}

func (a policyInstructionAssembler) TargetScoped() bool {
	for _, source := range a.sources {
		if prompt.HasScopedDiscovery(source) {
			return true
		}
	}
	return false
}

func (a policyInstructionAssembler) AdmitsInstruction(meta session.InstructionMeta) bool {
	for _, source := range a.sources {
		if prompt.AdmitInstructionSource(source, meta) {
			return true
		}
	}
	return false
}

// Assemble renders turn-0 guidance. In replace mode the session-sticky winner
// recorded in state.ReplaceWinner is the only source consulted, so a
// higher-priority source gaining guidance later never displaces it; without
// one, the first source with guidance wins and is recorded. Either way the
// winner is pinned for the run's later scoped discovery.
func (a policyInstructionAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	if a.mode == harnessModeReplace {
		if winner, ok := a.stickyWinner(state); ok {
			a.runState.pin(winner)
			items, err := prompt.AssembleItems(ctx, a.sources[winner], state, maxContentBytes)
			if err == nil && winner+1 < len(a.sources) && incompleteInstructionGuidance(items) {
				items = append(items, replacementNotice())
			}
			return items, err
		}
	}
	var out []prompt.InstructionItem
	for i, source := range a.sources {
		items, err := prompt.AssembleItems(ctx, source, state, maxContentBytes)
		out = append(out, items...)
		if err != nil {
			return out, err
		}
		if a.mode == harnessModeReplace && hasInstructionGuidance(items) {
			a.pinWinner(state, i, items)
			if i+1 < len(a.sources) && incompleteInstructionGuidance(items) {
				out = append(out, replacementNotice())
			}
			break
		}
	}
	return out, nil
}

// DiscoverScopes delivers newly discovered nested guidance. Combine mode asks
// every source; replace mode asks only the pinned winner. A run whose turn-0
// context was reused without Assemble pins the session-sticky winner (or, for
// a legacy snapshot without one, the source owning persisted guidance), and
// otherwise the first source with guidance is pinned and recorded.
func (a policyInstructionAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	var out []prompt.InstructionItem
	if a.mode != harnessModeReplace {
		for _, source := range a.sources {
			items, err := prompt.DiscoverScopeItems(ctx, source, directories, state, maxContentBytes)
			out = append(out, items...)
			if err != nil {
				return out, err
			}
		}
		return out, nil
	}
	winner, pinned := a.runState.get()
	if !pinned {
		if sticky, ok := a.stickyWinner(state); ok {
			winner, pinned = sticky, true
		} else if state == nil || state.ReplaceWinner == "" {
			var sourceID string
			if winner, sourceID, pinned = a.persistedWinner(state); pinned {
				a.recordWinner(state, winner, sourceID)
			}
		}
		if pinned {
			a.runState.pin(winner)
		}
	}
	if pinned {
		items, err := prompt.DiscoverScopeItems(ctx, a.sources[winner], directories, state, maxContentBytes)
		if err == nil && winner+1 < len(a.sources) && incompleteInstructionGuidance(items) {
			items = append(items, replacementNotice())
		}
		return items, err
	}
	for i, source := range a.sources {
		items, err := prompt.DiscoverScopeItems(ctx, source, directories, state, maxContentBytes)
		out = append(out, items...)
		if err != nil {
			return out, err
		}
		if hasInstructionGuidance(items) {
			a.pinWinner(state, i, items)
			if i+1 < len(a.sources) && incompleteInstructionGuidance(items) {
				out = append(out, replacementNotice())
			}
			break
		}
	}
	return out, nil
}

// stickyWinner resolves state.ReplaceWinner to the index of the current source
// that claims it, if any.
func (a policyInstructionAssembler) stickyWinner(state *session.InstructionSnapshot) (int, bool) {
	if state == nil || state.ReplaceWinner == "" {
		return 0, false
	}
	meta := rootInstructionMeta(state.ReplaceWinner)
	for i, source := range a.sources {
		if prompt.AdmitInstructionSource(source, meta) {
			return i, true
		}
	}
	return 0, false
}

// pinWinner pins source i for this run and records the SourceID of its
// delivered guidance as the session-sticky winner.
func (a policyInstructionAssembler) pinWinner(state *session.InstructionSnapshot, i int, items []prompt.InstructionItem) {
	a.runState.pin(i)
	for _, item := range items {
		if !item.Meta.IsNotice() && item.HasGuidance && item.Meta.SourceID != "" {
			a.recordWinner(state, i, item.Meta.SourceID)
			return
		}
	}
}

// recordWinner stores sourceID as the session-sticky winner when source i
// claims it as root guidance, so a later run can resolve it again.
func (a policyInstructionAssembler) recordWinner(state *session.InstructionSnapshot, i int, sourceID string) {
	if state != nil && sourceID != "" && prompt.AdmitInstructionSource(a.sources[i], rootInstructionMeta(sourceID)) {
		state.ReplaceWinner = sourceID
	}
}

func rootInstructionMeta(sourceID string) session.InstructionMeta {
	return session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: sourceID, Scope: "."}}
}

// persistedWinner finds the highest-priority source owning guidance already
// delivered in an earlier run of a legacy snapshot that predates
// ReplaceWinner, so a resumed or cold-restarted run keeps that run's
// replacement winner deterministically.
func (a policyInstructionAssembler) persistedWinner(state *session.InstructionSnapshot) (int, string, bool) {
	if state == nil {
		return 0, "", false
	}
	for i, source := range a.sources {
		for key, entry := range state.Entries {
			if entry.File == "" && entry.ContentBytes() == 0 && !entry.Omitted {
				continue
			}
			if prompt.AdmitInstructionSource(source, session.InstructionMeta{InstructionKey: key}) {
				return i, key.SourceID, true
			}
		}
	}
	return 0, "", false
}

func replacementNotice() prompt.InstructionItem {
	return prompt.InstructionItem{
		TrustTier: session.InstructionTrustTierUser,
		Body:      replacementIncompleteNotice,
		Meta:      session.InstructionMeta{NoticeKind: session.InstructionNoticeReplacementIncomplete, Provenance: prompt.InstructionProvenanceProject},
	}
}

func incompleteInstructionGuidance(items []prompt.InstructionItem) bool {
	for _, item := range items {
		if item.Meta.Partial || item.Meta.Omitted {
			return true
		}
	}
	return false
}

func hasInstructionGuidance(items []prompt.InstructionItem) bool {
	for _, item := range items {
		if item.HasGuidance {
			return true
		}
	}
	return false
}

func resolveProcessHarnessInstructions(ctx context.Context, cfg *Config) error {
	resolver, ok := cfg.permResolver.(*permconfig.Resolver)
	if !ok || resolver.OperatorHarnessContext() == nil {
		return nil
	}
	section := resolver.OperatorHarnessContext()
	enabled := make(map[HarnessSourceID]struct{}, len(section.EnabledSources))
	for _, raw := range section.EnabledSources {
		enabled[HarnessSourceID(raw)] = struct{}{}
	}
	policy, err := compileHarnessKind("instructions", section.Kinds.Instructions, enabled, harnessRegistrationIDs(cfg.HarnessInstructionSources), false)
	if err != nil {
		return err
	}
	regs := make(map[HarnessSourceID]HarnessSourceRegistration[prompt.InstructionAssembler], len(cfg.HarnessInstructionSources))
	for _, reg := range cfg.HarnessInstructionSources {
		regs[reg.ID] = reg
	}
	var sources []prompt.InstructionAssembler
	var cleanups []func() error
	for _, id := range policy.sources {
		if _, excluded := policy.exclude[""][id]; excluded {
			continue
		}
		bound, cleanup, skip, bindErr := bindProcessHarnessInstructionSource(ctx, *cfg, regs[id], policy.mode)
		if bindErr != nil {
			closeHarnessCleanups(cleanups)
			return fmt.Errorf("bind instruction source %q: %w", id, bindErr)
		}
		if skip {
			continue
		}
		if cleanup != nil {
			cleanups = append(cleanups, cleanup)
		}
		sources = append(sources, bound...)
	}
	cfg.harnessInstructions = policyInstructionAssembler{mode: policy.mode, sources: sources}
	previousClose := cfg.harnessContextClose
	cfg.harnessContextClose = func() {
		closeHarnessCleanups(cleanups)
		if previousClose != nil {
			previousClose()
		}
	}
	return nil
}

func bindProcessHarnessInstructionSource(ctx context.Context, cfg Config, reg HarnessSourceRegistration[prompt.InstructionAssembler], mode string) ([]prompt.InstructionAssembler, func() error, bool, error) {
	if reg.Provenance.Fixed == harnessProjectTier && !projectIngestionAdmitted(cfg) {
		return nil, nil, true, nil
	}
	if reg.Scope == HarnessSourceScopePrincipal && cfg.harnessScope == nil {
		return nil, nil, true, nil
	}
	assembler, cleanup, err := reg.Bind(ctx, harnessBindingScope(cfg, reg.UsesExecutionWorkspace))
	if err != nil || assembler == nil {
		if cleanup != nil {
			_ = cleanup()
		}
		if err == nil {
			err = fmt.Errorf("source returned nil assembler")
		}
		return nil, nil, false, err
	}
	fixed := fixedInstructionAssembler{id: reg.ID, inner: assembler, provenance: reg.Provenance, projectAdmitted: projectIngestionAdmitted(cfg)}
	if mode != harnessModeCombine {
		return []prompt.InstructionAssembler{fixed}, cleanup, false, nil
	}
	if multi, ok := assembler.(*prompt.MultiAssembler); ok && multi != nil {
		assembler = *multi
	}
	multi, ok := assembler.(prompt.MultiAssembler)
	if !ok {
		return []prompt.InstructionAssembler{fixed}, cleanup, false, nil
	}
	sources := make([]prompt.InstructionAssembler, 0, len(multi.Assemblers))
	for _, child := range multi.Assemblers {
		leaf := fixed
		leaf.inner = child
		sources = append(sources, leaf)
	}
	return sources, cleanup, false, nil
}

func buildConfiguredCommandResolver(ctx context.Context, cfg Config, mcpProvider mcp.Provider) (server.CommandSourceResolver, error) {
	section, err := validateHarnessPolicy(cfg)
	if err != nil {
		return nil, err
	}
	if section == nil {
		return buildCommandLister(cfg, mcpProvider), nil
	}
	enabled := make(map[HarnessSourceID]struct{}, len(section.EnabledSources))
	for _, id := range section.EnabledSources {
		enabled[HarnessSourceID(id)] = struct{}{}
	}
	commands, err := compileHarnessKind("commands", section.Kinds.Commands, enabled, harnessRegistrationIDs(cfg.HarnessCommandSources), true)
	if err != nil {
		return nil, err
	}
	regs := append([]HarnessSourceRegistration[server.CommandSourceBinding](nil), cfg.HarnessCommandSources...)
	if !projectIngestionAdmitted(cfg) {
		for i := range regs {
			if regs[i].Provenance.Fixed != harnessProjectTier {
				continue
			}
			regs[i].Bind = func(context.Context, HarnessSourceScope) (server.CommandSourceBinding, func() error, error) {
				return prompt.NoopExpander{}, nil, nil
			}
		}
	}
	target := cfg.harnessResolver
	if target == nil {
		target = &harnessCommandResolver{}
	}
	resolver, err := initializeHarnessCommandResolver(ctx, commands, regs, target)
	if err != nil {
		return nil, err
	}
	resolver.sourceConfig = &cfg
	if cfg.harnessContextClose != nil {
		resolver.close = append(resolver.close, func() error { cfg.harnessContextClose(); return nil })
	}
	return resolver, nil
}

func validateHarnessPolicy(cfg Config) (*permconfig.HarnessContextSection, error) {
	if err := validateHarnessRegistrations(cfg); err != nil {
		return nil, err
	}
	resolver, ok := cfg.permResolver.(*permconfig.Resolver)
	if !ok {
		return nil, nil
	}
	if err := resolver.HarnessContextError(); err != nil {
		return nil, err
	}
	if resolver.OperatorHarnessContext() == nil {
		return nil, nil
	}
	section := resolver.OperatorHarnessContext()
	enabled := make(map[HarnessSourceID]struct{}, len(section.EnabledSources))
	for _, raw := range section.EnabledSources {
		id := HarnessSourceID(raw)
		if !harnessSourceIDPattern.MatchString(raw) {
			return nil, fmt.Errorf("harness_context enabled source has invalid id %q", raw)
		}
		if _, duplicate := enabled[id]; duplicate {
			return nil, fmt.Errorf("harness_context enabled source %q is duplicated", id)
		}
		enabled[id] = struct{}{}
	}
	instructions, err := compileHarnessKind("instructions", section.Kinds.Instructions, enabled, harnessRegistrationIDs(cfg.HarnessInstructionSources), false)
	if err != nil {
		return nil, err
	}
	commands, err := compileHarnessKind("commands", section.Kinds.Commands, enabled, harnessRegistrationIDs(cfg.HarnessCommandSources), true)
	if err != nil {
		return nil, err
	}
	rules, err := compileHarnessKind("rules", section.Kinds.Rules, enabled, harnessRegistrationIDs(cfg.HarnessRulesSources), true)
	if err != nil {
		return nil, err
	}
	skillPolicy, err := compileHarnessKind("skills", section.Kinds.Skills, enabled, harnessRegistrationIDs(cfg.HarnessSkillSources), true)
	if err != nil {
		return nil, err
	}
	agents, err := compileHarnessKind("agent_defs", section.Kinds.AgentDefs, enabled, harnessRegistrationIDs(cfg.HarnessAgentDefSources), true)
	if err != nil {
		return nil, err
	}
	used := make(map[HarnessSourceID]struct{})
	for _, policy := range []harnessKindPolicy{instructions, commands, rules, skillPolicy, agents} {
		for _, id := range policy.sources {
			used[id] = struct{}{}
		}
	}
	for id := range enabled {
		if _, ok := used[id]; !ok {
			return nil, fmt.Errorf("harness_context enabled source %q is unused", id)
		}
	}
	return section, nil
}

func validateHarnessRegistrations(cfg Config) error {
	if err := validateHarnessRegistration("instructions", cfg.HarnessInstructionSources); err != nil {
		return err
	}
	if err := validateHarnessRegistration("commands", cfg.HarnessCommandSources); err != nil {
		return err
	}
	if err := validateHarnessRegistration("rules", cfg.HarnessRulesSources); err != nil {
		return err
	}
	if err := validateHarnessRegistration("skills", cfg.HarnessSkillSources); err != nil {
		return err
	}
	return validateHarnessRegistration("agent_defs", cfg.HarnessAgentDefSources)
}

func harnessRegistrationIDs[T any](regs []HarnessSourceRegistration[T]) map[HarnessSourceID]struct{} {
	ids := make(map[HarnessSourceID]struct{}, len(regs))
	for _, reg := range regs {
		ids[reg.ID] = struct{}{}
	}
	return ids
}

func sameHarnessPrincipal(a, b *session.Principal) bool {
	return a == nil && b == nil || a != nil && a.SameIdentity(b)
}

func closeHarnessCleanups(cleanups []func() error) {
	for i := len(cleanups) - 1; i >= 0; i-- {
		_ = cleanups[i]()
	}
}
