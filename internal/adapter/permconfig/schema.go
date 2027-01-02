// Package permconfig is the file-based permission-config adapter (issue #13). It
// loads `.mecatl/settings.yaml`-style permission rules from disk and from
// Claude-Code-compatible `settings.json`, and resolves them PER SESSION against
// each session's workspace root via a permpolicy.RuleResolver.
//
// # What it produces
//
// Every loaded entry becomes a governance.Rule tagged with a config Scope
// (project vs user) and an Audience (issue #32): top-level allow/ask bind the
// MAIN engine only, the `subagent:` block binds child engines only, and
// top-level deny binds BOTH (a deny only tightens). The Resolver hands those
// rules to the policy on the SAME lowest-scope `extra` channel the learned-rule
// store rides — so a config rule never out-ranks a static/configured deny or
// ask, and a config Allow can only LOOSEN the built-in Ask floor
// (ScopeBuiltinDefault), never a deny.
//
// # The trust gate
//
// Project-level config is part of the repository the model is editing, so its
// ALLOW rules are gated behind a trust flag: an UNTRUSTED project's allows are
// dropped (the rule reverts to the built-in Ask/whatever a higher scope says),
// while its DENY and ASK rules are ALWAYS honoured (they only tighten). User-
// global config (under the user's XDG dir / home) is the operator's own and is
// always fully trusted. See Resolver.
//
// # Layering
//
// permconfig is an ADAPTER: it reads the filesystem (project files via the
// session tool.Workspace, user-global files via an injectable env), parses YAML/
// JSON, and emits domain governance.Rule values. It implements
// permpolicy.RuleResolver and is wired in internal/app. It imports no other
// adapter and is never imported by the domain/port/agent layers.
package permconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"

	"github.com/stacklok/mecatl/engine/learning"
)

// HarnessContextSection is the strict operator-owned harness source policy.
type HarnessContextSection struct {
	// EnabledSources is the unique allowlist of registered IDs. Each ID must be
	// used by at least one kind; unknown, unused, or unsupported references fail startup.
	EnabledSources []string `yaml:"enabled_sources"`
	// Kinds must include all five content kinds, each with an explicit mode.
	Kinds HarnessContextKinds `yaml:"kinds"`
	// ProjectInstructionMaxBytes bounds retained project instruction content in bytes
	// across selected sources; omitted uses 65536. A separate equal-sized budget
	// bounds discovered directory and scope metadata. Must be positive when set.
	ProjectInstructionMaxBytes *int `yaml:"project_instruction_max_bytes,omitempty"`
}

// HarnessContextKinds contains the five closed harness content kinds.
type HarnessContextKinds struct {
	Instructions HarnessContextKind `yaml:"instructions"`
	Commands     HarnessContextKind `yaml:"commands"`
	Rules        HarnessContextKind `yaml:"rules"`
	Skills       HarnessContextKind `yaml:"skills"`
	AgentDefs    HarnessContextKind `yaml:"agent_defs"`
}

// HarnessContextKind configures one content kind.
type HarnessContextKind struct {
	// Sources lists enabled, kind-compatible IDs in highest-precedence order.
	// Empty disables this kind without changing execution capabilities.
	Sources []string `yaml:"sources"`
	// Mode is required: combine concatenates instructions or unions named entries;
	// replace takes the complete first nonempty post-exclusion source contribution.
	Mode string `yaml:"mode"`
	// Exclude removes exact source/name candidates before resolution. Instructions
	// have no names and use source-only exclusions.
	Exclude []HarnessContextExclude `yaml:"exclude"`
	// Overrides changes exact-name collisions in combine mode only. Forbidden for
	// instructions and replace mode. Duplicate or structurally no-op declarations fail startup.
	Overrides []HarnessContextOverride `yaml:"overrides"`
}

// HarnessContextExclude removes one source contribution. Name is required for
// named kinds and forbidden for instructions.
type HarnessContextExclude struct {
	// Source must occur in this kind's sources list.
	Source string `yaml:"source"`
	// Name is an exact, case-sensitive logical name. Required for named kinds;
	// forbidden for instructions.
	Name string `yaml:"name"`
}

// HarnessContextOverride changes one exact-name collision.
type HarnessContextOverride struct {
	// Name is the exact, case-sensitive collision name.
	Name string `yaml:"name"`
	// Winner is a configured source ID. If it has no post-exclusion candidate,
	// normal ordered resolution applies without removing any replaced candidates.
	Winner string `yaml:"winner"`
	// Replaces is a nonempty unique list of configured source IDs, excluding Winner.
	// When Winner is present, remove these candidates, then choose the first remaining
	// candidate in original source order. An earlier non-replaced source still wins.
	Replaces []string `yaml:"replaces"`
}

// MaxContextWindowTokens is the sane upper bound for configured and live model
// context windows. It is deliberately shared with composition's live metadata
// validation so either source cannot disable compaction with an absurd value.
const MaxContextWindowTokens = 2_000_000

// Config is the on-disk `.mecatl/settings.yaml` (or user-global settings.yaml)
// schema for file-based permissions. It is intentionally a small mirror of the
// Claude-Code permissions shape so a user familiar with one can read the other.
//
// Each list entry is a RULE SPEC string of the form "Tool(pattern)" or bare
// "Tool" (tool-wide). For Shell the pattern is a command glob, e.g.
// "Shell(go test*)". See parseSpec / normalizeGlob for the exact grammar.
//
// The TOP level of Config stays LENIENT (other keys — trustedWorkspaces etc. —
// must keep parsing); strictness applies only INSIDE the permissions: subtree,
// where a typo'd key would silently disable a rule list (see the custom
// UnmarshalYAML on Permissions / SubagentPermissions).
type Config struct {
	// CredentialStore is the shared operator-owned OIDC credential-store configuration.
	CredentialStore *CredentialStoreSection `yaml:"credential_store"`
	// Providers holds strict, operator-tier custom LLM provider definitions. Project
	// values are ignored by Resolver with a value-free warning.
	Providers ProviderDefinitions `yaml:"providers"`
	// ProviderOverrides holds strict operator-tier endpoint overrides for eligible
	// built-in providers. It is never accepted from a project workspace.
	ProviderOverrides ProviderOverrides `yaml:"provider_overrides"`
	// HarnessContext is the strict operator-tier harness source policy.
	HarnessContext *HarnessContextSection `yaml:"harness_context"`
	// ImportClaudeUserConfig controls whether user-tier Claude Code sources
	// (~/.claude/settings.json, ~/.claude/skills, ~/.claude/agents, and
	// ~/.claude/rules) are imported alongside the active profile's config dir.
	// Operator-tier only; project-tier occurrences are ignored with a warning.
	// Default true when omitted; set false to isolate a profile from global
	// ~/.claude/* user-tier config while keeping workspace-local .claude/*
	// governed by workspace trust. Ignored with a warning when harness_context
	// is configured.
	ImportClaudeUserConfig *bool `yaml:"import_claude_user_config,omitempty"`
	// Permissions holds the allow/ask/deny rule-spec lists plus the child-scoped
	// `subagent:` block.
	Permissions Permissions `yaml:"permissions"`
	// Guardrails holds the OPERATOR-TIER LLM-content-checker config (issue #27). It
	// is parsed STRICTLY (unknown sub-keys = error, like permissions:) so a typo
	// cannot silently disable a guardrail. It is honoured ONLY from the user-global +
	// CLI tiers; a project-tier file's guardrails: block is IGNORED with a WARN (a
	// project repo weakening/disabling a checker is a security DOWNGRADE — the usual
	// tighten-only gate reverses here). The presence flag (whether the key appeared at
	// all) is tracked via GuardrailsPresent so the resolver can WARN about an ignored
	// project block. A nil Guardrails means the key was absent.
	Guardrails *GuardrailsSection `yaml:"guardrails"`
	// Posture is the OPERATOR-TIER posture-ladder scalar (the graduated trust/
	// automation tier: strict/trusted/auto/yolo). Like Guardrails it is honoured ONLY
	// from the user-global + CLI tiers; a project-tier file's posture: key is IGNORED
	// with a WARN (a project repo RAISING the automation posture — e.g. posture: yolo
	// — is a security DOWNGRADE the tighten-only project gate forbids, the fail-closed
	// core of this feature). Empty = absent (the resolver returns "" and composition
	// keeps the CLI/default). The composition layer parses the string; permconfig only
	// reads the scalar.
	Posture string `yaml:"posture"`
	// PermissionMode is the OPERATOR-TIER named permission-mode token
	// (plan/default/accept-edits/auto/yolo). It sets the mode new sessions start in
	// and the server ceiling (the most permissive mode a session may switch to)
	// together, and supersedes the deprecated posture: key. It never grants
	// workspace trust. Like Posture it is honoured ONLY from the
	// user-global + CLI tiers; a project-tier occurrence is IGNORED with a WARN.
	// Empty = absent. The composition layer parses the token.
	PermissionMode string `yaml:"permissionMode"`
	// Models holds operator-tier model bindings. Project-tier models: blocks are
	// ignored with a warning before nested schema decoding. The TOP `models:` mapping
	// is parsed STRICTLY (an unknown key like `slotz:` errors), the inner slots/aliases
	// maps stay free-form (composition validates the slot keys fail-soft). A nil Models
	// means the key was absent. The composition layer reads the maps; permconfig only
	// carries them.
	Models *ModelsSection `yaml:"models"`
	// ReasoningEffort is the DEPRECATED operator-tier reasoning-effort scalar
	// ("" / "auto" / "low" / "medium" / "high" / "xhigh" / "max"). Set effort on
	// the models.default alias instead. When configured, it logs a startup
	// deprecation warning and applies only as a fallback for models.default when
	// that alias sets no effort. Project-tier occurrences are ignored with a
	// warning.
	ReasoningEffort string `yaml:"reasoning-effort"`
	// PlanModeAutoApprove is the OPERATOR-TIER plan-mode-auto-approve flag (issue
	// #206). Like Posture/ReasoningEffort it is honoured ONLY
	// from the user-global + CLI tiers; a project-tier file's plan-mode-auto-approve:
	// key is IGNORED with a WARN (operator-tier only — a project repo enabling
	// autonomous plan approval is a security DOWNGRADE). false = absent (the resolver
	// returns false and composition keeps the default OFF). The composition layer
	// interprets the bool; permconfig only reads the scalar.
	PlanModeAutoApprove bool `yaml:"plan-mode-auto-approve"`
	// Learning configures optional completed-trajectory observation. The subtree is
	// strict; composition parses the closed off/review/auto mode vocabulary.
	Learning *LearningSection `yaml:"learning"`
	// Steer is the OPERATOR-TIER mid-run steer knob (steer-while-running, issue
	// #512): enable (default) or disable the mid-run steer inbox. Like
	// Posture/ReasoningEffort it is honoured ONLY from the user-global + CLI tiers;
	// a project-tier file's steer: key is IGNORED with a WARN (operator-tier only —
	// the harness's operator surface is not a project repo's to flip, in either
	// direction). It is a *bool so ABSENT is distinguishable from an explicit false:
	// nil = absent (the resolver reports not-present and composition keeps the
	// DEFAULT-ON); a non-nil value is honoured (composition maps steer: false onto
	// the opt-OUT DisableSteer).
	Steer *bool `yaml:"steer"`
	// OpenRouter holds the OPERATOR-TIER OpenRouter downstream-provider routing
	// config (issue #480): a per-model preferred DOWNSTREAM provider order, sent as
	// OpenRouter's `provider` request-body object. Like Guardrails/Posture it is
	// honoured ONLY from the user-global + CLI tiers; a project-tier file's
	// openrouter: block is IGNORED with a WARN (steering requests to a particular
	// downstream is a spend/compliance/capability decision the operator owns — the
	// same operator-only discipline as default_provider/allowlist/router). It is
	// parsed STRICTLY (unknown sub-keys = error, like guardrails:/router:) so a
	// typo cannot silently drop a routing preference. A nil OpenRouter means the
	// key was absent. The composition layer reads + validates the maps; permconfig
	// only carries them.
	OpenRouter *OpenRouterSection `yaml:"openrouter"`
	// Telemetry holds the OPERATOR-TIER `telemetry:` subtree (opt-out product/
	// adoption metrics). Like OpenRouter/Guardrails/Posture it is honoured ONLY
	// from the user-global + CLI tiers; a project-tier file's telemetry: block
	// is IGNORED with a WARN (a project repo cannot flip a user's own telemetry
	// choice in either direction). Parsed STRICTLY (unknown keys error). A nil
	// Telemetry means the key was absent — composition then falls through the
	// DO_NOT_TRACK env var and finally defaults to enabled.
	Telemetry *TelemetrySection `yaml:"telemetry"`
	// MCP holds named global Streamable HTTP MCP server profiles. It is strict and
	// OPERATOR-TIER ONLY: project files cannot choose endpoints, authentication,
	// credential references, or egress policy. Values are metadata only; parsing
	// never reads an environment variable, opens a credential store, or performs I/O.
	MCP *MCPSection `yaml:"mcp"`
	// WebSearch holds strict operator-only HTTP web-search settings. Project values
	// are ignored before nested decoding, so they cannot affect other project rules.
	WebSearch *WebSearchSection `yaml:"websearch"`
	// Retention is the strict, versioned operator-only automatic session cleanup policy.
	// Project-tier values are ignored; explicit CLI flags remain the highest precedence.
	Retention *RetentionSection `yaml:"retention"`
	// StorageManagement names the verified OIDC identities allowed to operate on
	// process-wide storage. It is strict and operator-tier only.
	StorageManagement *StorageManagementSection `yaml:"storage_management"`
	// SystemPrompt holds strict operator-only standard prompt settings. Project values
	// are ignored by Resolver with a value-free warning.
	SystemPrompt *SystemPromptSection `yaml:"system_prompt"`
	// CommandRunner configures the built-in command interpreter and its narrowly
	// inherited process-environment names. It is strict and operator-tier only.
	CommandRunner *CommandRunnerSection `yaml:"command_runner"`
	// Execution defines the strict OPERATOR-TIER execution-placement policy. Project-tier
	// values are ignored with a value-free warning. Omission selects host-local
	// placement with permissive MicroVM guest egress.
	Execution *ExecutionSection `yaml:"execution"`
	// TemporaryStorage controls managed command temporary storage. It is strict and
	// read exclusively from the user-global settings.yaml; project-tier and explicit
	// CLI configuration values are ignored by the Resolver.
	TemporaryStorage *TemporaryStorageSection `yaml:"temporary_storage"`
}

// WebSearchSection configures the operator-owned HTTP web-search adapter.
type WebSearchSection struct {
	// Enabled controls whether web search is available. Nil leaves the runtime default unchanged.
	Enabled *bool `yaml:"enabled"`
	// URL is the generic JSON search endpoint.
	URL string `yaml:"url"`
	// AuthHeader is the optional request header that carries the search credential.
	AuthHeader string `yaml:"auth_header"`
	// QueryParam is the query-string parameter that carries the search text.
	QueryParam string `yaml:"query_param"`
	// Searxng configures the optional SearXNG backend.
	Searxng *WebSearchSearxngSection `yaml:"searxng"`
}

// WebSearchSearxngSection configures the SearXNG backend.
type WebSearchSearxngSection struct {
	// URL is the SearXNG search endpoint.
	URL string `yaml:"url"`
}

// UnmarshalYAML strictly decodes SearXNG settings so misspelled keys cannot
// silently alter outbound-search configuration.
func (s *WebSearchSearxngSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "websearch.searxng", map[string]any{"url": &s.URL})
}

// UnmarshalYAML strictly decodes web-search settings so misspelled keys cannot
// silently alter outbound-search configuration.
func (s *WebSearchSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "websearch", s.strictFields())
}

func (s *WebSearchSection) strictFields() map[string]any {
	return map[string]any{
		"enabled":     newPermconfigNodePointer(&s.Enabled),
		"url":         &s.URL,
		"auth_header": &s.AuthHeader,
		"query_param": &s.QueryParam,
		"searxng":     newPermconfigNodePointer(&s.Searxng),
	}
}

// SystemPromptSection is the strict operator-only standard prompt policy. It
// intentionally exposes only typed options, never arbitrary prompt text.
type SystemPromptSection struct {
	// CommitCoauthor controls the standard commit co-author guidance. Nil preserves
	// the default enabled behavior; false opts out.
	CommitCoauthor *bool `yaml:"commit_coauthor"`
}

// UnmarshalYAML strictly decodes system-prompt policy so a misspelled key cannot
// silently change prompt behavior.
func (s *SystemPromptSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "system_prompt", map[string]any{"commit_coauthor": newPermconfigNodePointer(&s.CommitCoauthor)})
}

// CommandRunnerSection is the strict operator policy for built-in command runners.
type CommandRunnerSection struct {
	// Shell is the command interpreter path. An explicitly empty value disables Shell.
	Shell    string `yaml:"shell"`
	ShellSet bool   `yaml:"-"`
	// Environment controls named ambient environment inheritance for built-in main runners.
	Environment CommandRunnerEnvironment `yaml:"environment"`
}

// CommandRunnerEnvironment names external process variables that built-in main
// runners may retain after the default secret scrub.
type CommandRunnerEnvironment struct {
	// Inherit lists portable environment names to retain for built-in main runners.
	Inherit []string `yaml:"inherit"`
}

var portableEnvironmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// UnmarshalYAML strictly decodes command-runner policy and rejects ambiguous names.
func (s *CommandRunnerSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "command_runner", map[string]any{
		"shell": &s.Shell, "environment": &s.Environment,
	}); err != nil {
		return err
	}
	s.ShellSet = mappingHasKey(node, "shell")
	return nil
}

// UnmarshalYAML strictly decodes and validates environment inheritance names.
func (e *CommandRunnerEnvironment) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "command_runner.environment", map[string]any{"inherit": &e.Inherit}); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(e.Inherit))
	for i, name := range e.Inherit {
		if !portableEnvironmentName.MatchString(name) {
			return fmt.Errorf("command_runner.environment.inherit[%d]: invalid environment name", i)
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("command_runner.environment.inherit[%d]: duplicate environment name", i)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// ExecutionSection is the strict operator-owned placement policy.
type ExecutionSection struct {
	// The default_placement setting selects the server-owned default placement backend.
	DefaultPlacement string `yaml:"default_placement"`
	// The microvm block configures local MicroVM execution without creating a public profile.
	MicroVM *ExecutionMicroVMSection `yaml:"microvm"`
}

// ExecutionMicroVMSection configures the local MicroVM backend.
type ExecutionMicroVMSection struct {
	// The guest_egress block controls network destinations reachable from the guest.
	GuestEgress *ExecutionGuestEgressSection `yaml:"guest_egress"`
}

// ExecutionGuestEgressSection configures guest network destinations. Allow entries
// use the MicroVM manager's HOST:PORT/tcp|udp destination grammar.
type ExecutionGuestEgressSection struct {
	// mode accepts permissive, deny-all, or allowlist. Permissive is the default.
	Mode string `yaml:"mode"`
	// allow lists HOST:PORT/tcp|udp destinations and is valid only in allowlist mode.
	Allow []string `yaml:"allow"`
}

// UnmarshalYAML decodes and validates the strict operator-owned execution policy.
func (s *ExecutionSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "execution", s.strictFields()); err != nil {
		return err
	}
	if s.DefaultPlacement == "" {
		s.DefaultPlacement = "host-local"
	}
	if s.DefaultPlacement != "host-local" && s.DefaultPlacement != "microvm-local" {
		return fmt.Errorf("execution.default_placement: must be host-local or microvm-local")
	}
	return nil
}

func (s *ExecutionSection) strictFields() map[string]any {
	return map[string]any{
		"default_placement": &s.DefaultPlacement,
		"microvm":           newPermconfigNodePointer(&s.MicroVM),
	}
}

// UnmarshalYAML decodes the strict MicroVM execution policy.
func (s *ExecutionMicroVMSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "execution.microvm", s.strictFields())
}

func (s *ExecutionMicroVMSection) strictFields() map[string]any {
	return map[string]any{"guest_egress": newPermconfigNodePointer(&s.GuestEgress)}
}

// UnmarshalYAML decodes and validates the strict MicroVM guest egress policy.
func (s *ExecutionGuestEgressSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "execution.microvm.guest_egress", s.strictFields()); err != nil {
		return err
	}
	if s.Mode == "" {
		s.Mode = "permissive"
	}
	switch s.Mode {
	case "permissive", "deny-all":
		if len(s.Allow) != 0 {
			return fmt.Errorf("execution.microvm.guest_egress.allow: valid only in allowlist mode")
		}
	case "allowlist":
		if len(s.Allow) == 0 {
			return fmt.Errorf("execution.microvm.guest_egress.allow: requires at least one destination in allowlist mode")
		}
	default:
		return fmt.Errorf("execution.microvm.guest_egress.mode: must be permissive, deny-all, or allowlist")
	}
	return nil
}

func (s *ExecutionGuestEgressSection) strictFields() map[string]any {
	return map[string]any{"mode": &s.Mode, "allow": &s.Allow}
}

// TemporaryStorageSection is the strict operator policy for command temporary
// storage. Durations are parsed during decoding so invalid settings fail before
// composition can enable a runner.
type TemporaryStorageSection struct {
	Mode                string        `yaml:"mode"`
	ManagedRoot         string        `yaml:"managed_root"`
	SystemTempDir       string        `yaml:"system_temp_dir"`
	CommandReapAfter    time.Duration `yaml:"command_reap_after"`
	ReapInterval        time.Duration `yaml:"reap_interval"`
	ReapTimeout         time.Duration `yaml:"reap_timeout"`
	ShutdownReapTimeout time.Duration `yaml:"shutdown_reap_timeout"`
}

// UnmarshalYAML strictly decodes the temporary-storage policy and applies its
// defaults. Paths are lexically validated here; host ownership checks happen in
// composition where filesystem access belongs.
func (s *TemporaryStorageSection) UnmarshalYAML(node ast.Node) error {
	s.Mode, s.ManagedRoot = "managed", "mecatl"
	s.CommandReapAfter, s.ReapInterval = time.Hour, time.Hour
	s.ReapTimeout, s.ShutdownReapTimeout = 5*time.Minute, time.Minute
	var commandReapAfter, reapInterval, reapTimeout, shutdownReapTimeout permconfigNodeValue
	if err := decodeStrictMapping(node, "temporary_storage", map[string]any{
		"mode": &s.Mode, "managed_root": &s.ManagedRoot, "system_temp_dir": &s.SystemTempDir,
		"command_reap_after": &commandReapAfter, "reap_interval": &reapInterval,
		"reap_timeout": &reapTimeout, "shutdown_reap_timeout": &shutdownReapTimeout,
	}); err != nil {
		return err
	}
	s.Mode, s.ManagedRoot, s.SystemTempDir = strings.TrimSpace(s.Mode), strings.TrimSpace(s.ManagedRoot), strings.TrimSpace(s.SystemTempDir)
	if s.Mode != "managed" && s.Mode != "system" {
		return fmt.Errorf("temporary_storage.mode: must be managed or system")
	}
	for name, path := range map[string]string{"managed_root": s.ManagedRoot, "system_temp_dir": s.SystemTempDir} {
		if path != "" && !filepath.IsAbs(path) && (filepath.Clean(path) == ".." || strings.HasPrefix(filepath.Clean(path), ".."+string(filepath.Separator))) {
			return fmt.Errorf("temporary_storage.%s: relative path escapes system temporary directory", name)
		}
	}
	for _, value := range []struct {
		name string
		node permconfigNodeValue
		dst  *time.Duration
		min  time.Duration
		max  time.Duration
	}{
		{"command_reap_after", commandReapAfter, &s.CommandReapAfter, time.Minute, 30 * 24 * time.Hour},
		{"reap_interval", reapInterval, &s.ReapInterval, time.Minute, 24 * time.Hour},
		{"reap_timeout", reapTimeout, &s.ReapTimeout, time.Second, time.Hour},
		{"shutdown_reap_timeout", shutdownReapTimeout, &s.ShutdownReapTimeout, time.Second, 5 * time.Minute},
	} {
		if value.node.Node == nil {
			continue
		}
		d, err := durationScalar(value.node.Node, "temporary_storage."+value.name)
		if err != nil {
			return err
		}
		if d < value.min || d > value.max {
			return fmt.Errorf("temporary_storage.%s: must be between %s and %s", value.name, value.min, value.max)
		}
		*value.dst = d
	}
	return nil
}

// StorageManagementSection is the explicit operator authority for process-wide
// storage health and cleanup.
type StorageManagementSection struct {
	// Version is the required schema version; the only supported value is 1.
	Version int `yaml:"version"`
	// Principals lists exact verified OIDC issuer/subject pairs. Empty grants nobody.
	Principals []StorageManagementPrincipal `yaml:"principals"`
}

// StorageManagementPrincipal is one exact verified issuer/subject pair.
type StorageManagementPrincipal struct {
	// Issuer must equal the verified token issuer byte-for-byte.
	Issuer string `yaml:"issuer"`
	// Subject must equal the verified token subject byte-for-byte.
	Subject string `yaml:"subject"`
}

// UnmarshalYAML strictly validates storage-management authority. An empty list
// grants nobody; there is no wildcard or grant-type shortcut.
func (s *StorageManagementSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "storage_management", map[string]any{
		"version": &s.Version, "principals": &s.Principals,
	}); err != nil {
		return err
	}
	if s.Version != 1 {
		return fmt.Errorf("storage_management.version: want 1, got %d", s.Version)
	}
	seen := make(map[string]bool, len(s.Principals))
	for i := range s.Principals {
		p := &s.Principals[i]
		p.Issuer, p.Subject = strings.TrimSpace(p.Issuer), strings.TrimSpace(p.Subject)
		if p.Issuer == "" || p.Subject == "" {
			return fmt.Errorf("storage_management.principals[%d]: issuer and subject are required", i)
		}
		key := p.Issuer + "\x00" + p.Subject
		if seen[key] {
			return fmt.Errorf("storage_management.principals[%d]: duplicate issuer/subject", i)
		}
		seen[key] = true
	}
	return nil
}

// UnmarshalYAML keeps each principal mapping closed to prevent a misspelled
// identity field from silently removing the management boundary.
func (p *StorageManagementPrincipal) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "storage_management principal", map[string]any{
		"issuer": &p.Issuer, "subject": &p.Subject,
	})
}

// RetentionSection is the versioned operator automatic-cleanup policy.
type RetentionSection struct {
	// Version is the required schema version; the only supported value is 1.
	Version int `yaml:"version"`
	// Main controls top-level operator/service sessions.
	Main RetentionLimitSection `yaml:"main"`
	// Child controls subagent, parallel-branch, and team-member sessions.
	Child RetentionLimitSection `yaml:"child"`
	// Scheduled controls scheduled-fire sessions.
	Scheduled RetentionLimitSection `yaml:"scheduled"`
	// SweepCadence is the repeat interval; 0 disables repeats while retaining the compatibility startup sweep.
	SweepCadence string `yaml:"sweep_cadence"`
	// AcknowledgeMainDeletion explicitly consents to destructive main-session cleanup.
	AcknowledgeMainDeletion bool `yaml:"acknowledge_main_deletion"`
	SweepCadenceSet         bool `yaml:"-"`
}

// RetentionLimitSection controls one durable session-kind partition. Zero disables.
type RetentionLimitSection struct {
	// MaxAge deletes eligible rows older than this Go duration; 0 disables the age limit.
	MaxAge string `yaml:"max_age"`
	// MaxCount keeps the newest eligible rows up to this count; 0 disables the count limit.
	MaxCount               int  `yaml:"max_count"`
	MaxAgeSet, MaxCountSet bool `yaml:"-"`
}

// UnmarshalYAML strictly decodes and validates the versioned retention policy.
func (s *RetentionSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "retention", map[string]any{
		"version": &s.Version, "main": &s.Main, "child": &s.Child,
		"scheduled": &s.Scheduled, "sweep_cadence": &s.SweepCadence,
		"acknowledge_main_deletion": &s.AcknowledgeMainDeletion,
	}); err != nil {
		return err
	}
	if s.Version != 1 {
		return fmt.Errorf("retention.version: want 1, got %d", s.Version)
	}
	s.SweepCadenceSet = mappingHasKey(node, "sweep_cadence")
	for name, value := range map[string]RetentionLimitSection{"main": s.Main, "child": s.Child, "scheduled": s.Scheduled} {
		if value.MaxCount < 0 {
			return fmt.Errorf("retention.%s.max_count: must be non-negative", name)
		}
		if err := validateRetentionDuration(value.MaxAge); err != nil {
			return fmt.Errorf("retention.%s.max_age: %w", name, err)
		}
	}
	if err := validateRetentionDuration(s.SweepCadence); err != nil {
		return fmt.Errorf("retention.sweep_cadence: %w", err)
	}
	return nil
}

// UnmarshalYAML strictly decodes one retention partition.
func (s *RetentionLimitSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "retention limit", map[string]any{"max_age": &s.MaxAge, "max_count": &s.MaxCount}); err != nil {
		return err
	}
	s.MaxAgeSet, s.MaxCountSet = mappingHasKey(node, "max_age"), mappingHasKey(node, "max_count")
	return nil
}

func validateRetentionDuration(raw string) error {
	_, err := ParseRetentionDuration(raw)
	return err
}

// ParseRetentionDuration parses a retention/sweep-cadence duration string.
// An empty or "0" value means disabled (0, nil); anything else must be a
// valid, non-negative time.ParseDuration value.
func ParseRetentionDuration(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("must be non-negative")
	}
	return d, nil
}

// MCPSection is the strict operator-only mcp: subtree. Mode-specific
// requirements are applied once by the canonical authority resolver after the
// command root supplies its default.
type MCPSection struct {
	// Mode selects global or broker authority. Empty uses the command-root default.
	Mode string `yaml:"mode"`
	// Broker contains options meaningful only in broker mode.
	Broker MCPBrokerProfile `yaml:"broker"`
	// Servers is the ordered list of neutral Streamable HTTP route declarations.
	Servers []MCPServerProfile `yaml:"servers"`
}

// MCPBrokerProfile contains broker-only trusted configuration.
type MCPBrokerProfile struct {
	// CallbackURL is required exactly when broker mode contains an OAuth route. It must be an absolute HTTPS URL without userinfo, query, or fragment; an omitted path or / is normalized to /.
	CallbackURL string `yaml:"callback_url"`
	// SigningKeyFile is the absolute path of the PEM private key (RSA, or ECDSA on P-256, P-384, or P-521; PKCS #1, SEC 1, or PKCS #8) the embedded MCP gateway's authorization server signs its tokens with, so they survive a restart. mecak8s requires it with the identity broker on and an embedded gateway entry in the identity broker's configuration file, and refuses it otherwise; it must differ from every identity broker key. An Ed25519 key is refused: the gateway cannot verify the tokens it signs. It is read at startup, so a new key takes effect on restart.
	SigningKeyFile string `yaml:"signing_key_file"`
	// FallbackKeyFiles are absolute paths of earlier signing keys, PEM private keys of the same types as SigningKeyFile: tokens they signed still verify while they are listed, so the key can rotate. They require SigningKeyFile, and no key may be listed twice, SigningKeyFile included.
	FallbackKeyFiles []string `yaml:"fallback_key_files"`
}

// MCPServerProfile is one named Streamable HTTP endpoint and its explicit auth mode.
type MCPServerProfile struct {
	// Name is an ASCII [A-Za-z0-9_]+ identifier, unique case-insensitively.
	Name string `yaml:"name"`
	// URL is an absolute HTTP(S) endpoint without userinfo or a fragment.
	URL string `yaml:"url"`
	// Auth selects exactly one of none, static_bearer, or oauth.
	Auth MCPAuthProfile `yaml:"auth"`
}

// MCPAuthProfile is a closed tagged union. none has no payload; the other modes
// require exactly their matching payload and reject cross-variant fields.
type MCPAuthProfile struct {
	// Mode is exactly none, static_bearer, or oauth.
	Mode string `yaml:"mode"`
	// StaticBearer names exactly one bearer-token environment or auth-file reference.
	StaticBearer *MCPStaticBearerProfile `yaml:"static_bearer"`
	// OAuth declares the OAuth identity, client, credentials, scopes, and network policy.
	OAuth *MCPOAuthProfile `yaml:"oauth"`
}

// MCPStaticBearerProfile contains exactly one reference only, never a bearer-token value.
type MCPStaticBearerProfile struct {
	// TokenEnv is a deprecated exact MECATL_* environment variable selector.
	// Prefer TokenRef; the selectors are mutually exclusive.
	TokenEnv string `yaml:"token_env"`
	// TokenRef is a lowercase [a-z0-9_]+ logical MCP reference. Resolution uses
	// MECATL_MCP_TOKEN_ followed by the uppercase reference first, then the matching
	// mcp entry's api_key in auth.yaml.
	// It is mutually exclusive with TokenEnv.
	TokenRef string `yaml:"token_ref"`
}

// MCPOAuthProfile is the metadata-only OAuth configuration for one server.
type MCPOAuthProfile struct {
	// Profile is the required global-mode credential identity profile and is forbidden in broker mode.
	Profile string `yaml:"profile"`
	// Principal is the required global-mode credential identity principal and is forbidden in broker mode.
	Principal string `yaml:"principal"`
	// Issuer is the canonical exact origin used by OIDC discovery. It is forbidden
	// when Upstream explicitly selects generic OAuth2.
	Issuer string `yaml:"issuer"`
	// Upstream optionally selects OIDC discovery or explicit generic OAuth2.
	// Omitted defaults to OIDC.
	Upstream *MCPOAuthUpstreamProfile `yaml:"upstream"`
	// Client selects exactly one preregistered, CIMD, or DCR client declaration.
	Client MCPOAuthClientProfile `yaml:"client"`
	// Scopes is the non-empty OAuth scope allowlist, except direct/global DCR may omit it and uses exactly openid.
	Scopes []string `yaml:"scopes"`
	// RequestRefreshToken asks the authorization server for refresh capability; direct/global DCR defaults false and rejects true.
	RequestRefreshToken bool `yaml:"request_refresh_token"`
	// Credentials selects one global-mode local or environment credential source and is forbidden in broker mode.
	Credentials MCPOAuthCredentialProfile `yaml:"credentials"`
	// Network is required. Global profiles enforce its exact-origin egress policy;
	// broker OAuth accepts only an explicit empty mapping until ToolHive can enforce it equivalently.
	Network *MCPOAuthNetworkProfile `yaml:"network"`
	// Tools optionally declares this protected backend's tool catalogue
	// statically. Declarations are visible before connection; the first call
	// starts ToolHive's aggregate authorization for every protected backend.
	// The granted bundle unlocks the declared surface only. Omitted, the backend
	// remains discoverable only through pre-prompt workspace enrollment.
	Tools []MCPStaticToolProfile `yaml:"tools"`
	// Trust is broker-only and optional: the CA the embedded MCP gateway trusts for this server's OAuth provider and MCP backend, and whether it may reach the provider at a private address. Global mode refuses it.
	Trust *MCPOAuthTrustProfile `yaml:"trust"`
}

// MCPOAuthTrustProfile is the broker-only TLS and address trust for one protected server.
type MCPOAuthTrustProfile struct {
	// CAFile is the optional absolute path of a PEM CA bundle the embedded MCP gateway trusts, beside the system roots, for this server's OAuth provider (discovery, token, and dynamic client registration requests) and for its MCP backend URL. The gateway reads it at startup for the provider and on each connection to the backend.
	CAFile string `yaml:"ca_file"`
	// AllowPrivateAddresses lets the embedded MCP gateway's authorization server reach this server's OAuth provider, including its dynamic client registration endpoints, at a private, loopback, or link-local address, such as an in-cluster provider. Link-local includes cloud metadata addresses such as 169.254.169.254. HTTPS is still required. The MCP backend URL may be a private address without it.
	AllowPrivateAddresses bool `yaml:"allow_private_addresses"`
}

// MCPStaticToolProfile is one trusted protected-backend tool declaration.
type MCPStaticToolProfile struct {
	Name        string          `yaml:"name"`
	Description string          `yaml:"description"`
	InputSchema json.RawMessage `yaml:"input_schema"`
	ReadOnly    bool            `yaml:"read_only"`
}

// UnmarshalYAML strictly decodes one protected tool declaration.
func (t *MCPStaticToolProfile) UnmarshalYAML(node ast.Node) error {
	var schema any
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.tools[]", map[string]any{
		"name": &t.Name, "description": &t.Description, "input_schema": &schema, "read_only": &t.ReadOnly,
	}); err != nil {
		return err
	}
	if err := validateMCPSafeValue("mcp.servers[].auth.oauth.tools[].name", t.Name); err != nil {
		return err
	}
	if err := validateMCPSafeValue("mcp.servers[].auth.oauth.tools[].description", t.Description); err != nil {
		return err
	}
	if schema == nil {
		return errors.New("mcp.servers[].auth.oauth.tools[].input_schema is required")
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return fmt.Errorf("mcp.servers[].auth.oauth.tools[].input_schema: %w", err)
	}
	t.InputSchema = raw
	return nil
}

// MCPOAuthUpstreamProfile is a strict OIDC/OAuth2 tagged union. Omitted means OIDC.
type MCPOAuthUpstreamProfile struct {
	Mode   string                    `yaml:"mode"`
	OAuth2 *MCPOAuth2UpstreamProfile `yaml:"oauth2"`
}

// MCPOAuth2UpstreamProfile contains trusted explicit generic OAuth2 endpoints.
type MCPOAuth2UpstreamProfile struct {
	AuthorizationEndpoint string `yaml:"authorization_endpoint"`
	// TokenEndpoint is a canonical HTTPS URL with no query string or fragment:
	// the hardened runtime token client pins the exact origin and controls the
	// request query itself.
	TokenEndpoint string `yaml:"token_endpoint"`
}

// MCPOAuthClientProfile is a closed preregistered/CIMD/DCR tagged union.
type MCPOAuthClientProfile struct {
	// Mode is exactly preregistered, cimd, or dcr.
	Mode string `yaml:"mode"`
	// Preregistered declares a confidential client registered with the issuer.
	Preregistered *MCPPreregisteredClientProfile `yaml:"preregistered"`
	// CIMD declares an HTTPS client-id metadata document URL.
	CIMD *MCPCIMDClientProfile `yaml:"cimd"`
	// DCR selects dynamic registration: direct/global profiles require an empty payload, discover from issuer, and use omitted scopes as openid; broker profiles require discovery_url and nonempty scopes. Ready direct-DCR identity drift is reset-required and uses --reset-dcr-registration; pending identity drift is pending-identity-mismatch and cannot reset or retry until the matching profile, principal, canonical resource, and exact issuer are restored. Corrupt direct-DCR state is not resettable: preserve its records and configuration without editing, deleting, or renaming them, then contact the deployment operator or support team with only the server name and redacted command error—never credential contents, OAuth URLs, client IDs, tokens, keys, or a raw response.
	DCR *MCPDCRClientProfile `yaml:"dcr"`
}

// MCPPreregisteredClientProfile contains client identity metadata and a secret reference.
type MCPPreregisteredClientProfile struct {
	// ID is the required preregistered OAuth client identifier.
	ID string `yaml:"id"`
	// SecretEnv is a MECATL_* environment variable name containing the client secret; mutually exclusive with SecretFile.
	SecretEnv string `yaml:"secret_env"`
	// SecretFile is an absolute path to a regular file containing the client secret; mutually exclusive with SecretEnv.
	SecretFile string `yaml:"secret_file"`
}

// MCPCIMDClientProfile contains the HTTPS client-id metadata document URL.
type MCPCIMDClientProfile struct {
	// DocumentURL is the required HTTPS metadata-document URL.
	DocumentURL string `yaml:"document_url"`
}

// MCPDCRClientProfile carries broker-only RFC 8414 discovery metadata; direct/global DCR requires an empty payload.
type MCPDCRClientProfile struct {
	// DiscoveryURL is required for broker DCR and forbidden for direct/global DCR, which discovers from issuer instead.
	DiscoveryURL string `yaml:"discovery_url"`
}

// MCPOAuthCredentialProfile is a closed local/environment tagged union.
type MCPOAuthCredentialProfile struct {
	// Mode is exactly local or environment.
	Mode string `yaml:"mode"`
	// Local declares encrypted mutable credentials rooted at an absolute path.
	Local *MCPLocalCredentialProfile `yaml:"local"`
	// Environment declares one externally provisioned read-only credential record.
	Environment *MCPEnvironmentCredentialProfile `yaml:"environment"`
}

// MCPLocalCredentialProfile declares local encrypted credential persistence metadata.
type MCPLocalCredentialProfile struct {
	// Root is the required absolute credential-store root.
	Root string `yaml:"root"`
	// KeyEnv is the legacy MECATL_* environment variable containing the key.
	KeyEnv string `yaml:"key_env"`
	// Key selects root-pinned native custody for newly onboarded profiles.
	Key *MCPNativeCredentialKey `yaml:"key"`
}

// MCPNativeCredentialKey is a strict keyring/file custody union.
type MCPNativeCredentialKey struct {
	Mode string                `yaml:"mode"`
	File *MCPFileCredentialKey `yaml:"file"`
}

// MCPFileCredentialKey identifies the owner-only wrapping-key file.
type MCPFileCredentialKey struct {
	Path string `yaml:"path"`
}

// MCPEnvironmentCredentialProfile declares a read-only environment credential source.
type MCPEnvironmentCredentialProfile struct {
	// CredentialEnv is a MECATL_* environment variable containing the opaque credential record.
	CredentialEnv string `yaml:"credential_env"`
	// AllowProcessLocalRefresh permits refreshed credentials to live only in this process.
	AllowProcessLocalRefresh bool `yaml:"allow_process_local_refresh"`
}

// MCPOAuthNetworkProfile is the required immutable OAuth egress policy.
type MCPOAuthNetworkProfile struct {
	// AdditionalOrigins lists canonical exact origins additionally allowed for OAuth traffic.
	AdditionalOrigins []string `yaml:"additional_origins"`
	// PrivateOrigins lists allowed origins that may resolve only to RFC1918 IPv4 or ULA IPv6 addresses. Loopback, link-local, metadata, unspecified, multicast, mapped, public, and other special addresses remain denied.
	PrivateOrigins []string `yaml:"private_origins"`
	// MaxRedirects is the redirect bound, from zero through five.
	MaxRedirects int `yaml:"max_redirects"`
}

var (
	mcpProfileName        = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	mcpLogicalReference   = regexp.MustCompile(`^[a-z0-9_]+$`)
	mecatlSecretReference = regexp.MustCompile(`^MECATL_[A-Z0-9_]+$`)
)

// ValidateMCPServerName reports whether name is a legal mcp.servers[].name, so
// callers can reject it before side effects instead of at schema validation.
func ValidateMCPServerName(name string) error {
	if !mcpProfileName.MatchString(name) || strings.Contains(name, "__") {
		return errors.New("mcp.servers[].name must match [A-Za-z0-9_]+ and must not contain __")
	}
	return nil
}

const (
	modeKey           = "mode"
	modelKey          = "model"
	mcpOAuth2Mode     = "oauth2"
	mcpCredentialFile = "file"
)

func (s *MCPSection) strictFields() map[string]any {
	return map[string]any{modeKey: &s.Mode, "broker": &s.Broker, "servers": &s.Servers}
}

func (b *MCPBrokerProfile) strictFields() map[string]any {
	return map[string]any{"callback_url": &b.CallbackURL, "signing_key_file": &b.SigningKeyFile, "fallback_key_files": &b.FallbackKeyFiles}
}

// UnmarshalYAML strictly decodes broker-only metadata and checks the signing
// key paths. Selection-specific validation belongs to the canonical authority
// resolver.
func (b *MCPBrokerProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.broker", b.strictFields()); err != nil {
		return err
	}
	// An empty value is unset, as in the generated skeleton.
	if b.SigningKeyFile != "" {
		if err := validateMCPAbsolutePath("mcp.broker.signing_key_file", b.SigningKeyFile); err != nil {
			return err
		}
	}
	if len(b.FallbackKeyFiles) != 0 && b.SigningKeyFile == "" {
		return errors.New("mcp.broker.fallback_key_files requires mcp.broker.signing_key_file")
	}
	for i, path := range b.FallbackKeyFiles {
		if err := validateMCPAbsolutePath(fmt.Sprintf("mcp.broker.fallback_key_files[%d]", i), path); err != nil {
			return err
		}
	}
	return nil
}

// validateMCPAbsolutePath refuses an empty, relative, or control-character
// path.
func validateMCPAbsolutePath(field, path string) error {
	if err := validateMCPSafeValue(field, path); err != nil {
		return err
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be absolute", field)
	}
	return nil
}

// UnmarshalYAML strictly decodes and validates an MCP operator section.
func (s *MCPSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp", s.strictFields()); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(s.Servers))
	for i := range s.Servers {
		name := strings.ToLower(s.Servers[i].Name)
		if _, ok := seen[name]; ok {
			return fmt.Errorf("mcp.servers[%d].name: duplicate case-insensitive server name", i)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func (s *MCPServerProfile) strictFields() map[string]any {
	return map[string]any{"name": &s.Name, "url": &s.URL, "auth": &s.Auth}
}

// UnmarshalYAML strictly decodes and validates one MCP server profile.
func (s *MCPServerProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[]", s.strictFields()); err != nil {
		return err
	}
	if !mappingHasKey(node, "auth") {
		return errors.New("mcp.servers[].auth is required")
	}
	if err := ValidateMCPServerName(s.Name); err != nil {
		return err
	}
	u, err := validateMCPHTTPURL("mcp.servers[].url", s.URL, false)
	if err != nil {
		return err
	}
	if s.Auth.Mode != "none" && u.Scheme != providerHTTPS && !mcpLoopback(u.Hostname()) {
		return errors.New("mcp.servers[].url must use https for authenticated profiles except loopback http")
	}
	if s.Auth.OAuth != nil && s.Auth.OAuth.Network != nil {
		allowed := map[string]struct{}{mcpURLOrigin(u): {}}
		for _, origin := range s.Auth.OAuth.upstreamOrigins() {
			allowed[origin] = struct{}{}
		}
		for _, origin := range s.Auth.OAuth.Network.AdditionalOrigins {
			allowed[origin] = struct{}{}
		}
		if client := s.Auth.OAuth.Client.CIMD; client != nil {
			document, _ := url.Parse(client.DocumentURL)
			if _, ok := allowed[mcpURLOrigin(document)]; !ok {
				return errors.New("mcp.servers[].auth.oauth.client.cimd.document_url origin must match the issuer or resource origin, or appear in mcp.servers[].auth.oauth.network.additional_origins")
			}
		}
		if client := s.Auth.OAuth.Client.DCR; client != nil && client.DiscoveryURL != "" {
			discovery, _ := url.Parse(client.DiscoveryURL)
			if _, ok := allowed[mcpURLOrigin(discovery)]; !ok {
				return errors.New("mcp.servers[].auth.oauth.client.dcr.discovery_url origin must match the issuer or resource origin, or appear in mcp.servers[].auth.oauth.network.additional_origins")
			}
		}
		for _, origin := range s.Auth.OAuth.Network.PrivateOrigins {
			if _, ok := allowed[origin]; !ok {
				return errors.New("mcp.servers[].auth.oauth.network.private_origins[] must also be an issuer, resource, or additional origin")
			}
		}
	}
	return nil
}

func (a *MCPAuthProfile) strictFields() map[string]any {
	return map[string]any{modeKey: &a.Mode, "static_bearer": newPermconfigNodePointer(&a.StaticBearer), "oauth": newPermconfigNodePointer(&a.OAuth)}
}

// UnmarshalYAML strictly decodes the closed MCP authentication union.
func (a *MCPAuthProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth", a.strictFields()); err != nil {
		return err
	}
	switch a.Mode {
	case "none":
		if mappingHasKey(node, "static_bearer") || mappingHasKey(node, "oauth") {
			return errors.New("mcp.servers[].auth: none must not contain a variant payload")
		}
	case "static_bearer":
		if a.StaticBearer == nil || mappingHasKey(node, "oauth") {
			return errors.New("mcp.servers[].auth: static_bearer requires only static_bearer payload")
		}
	case "oauth":
		if a.OAuth == nil || mappingHasKey(node, "static_bearer") {
			return errors.New("mcp.servers[].auth: oauth requires only oauth payload")
		}
	default:
		return errors.New("mcp.servers[].auth.mode must be exactly none, static_bearer, or oauth")
	}
	return nil
}

func (s *MCPStaticBearerProfile) strictFields() map[string]any {
	return map[string]any{"token_env": &s.TokenEnv, "token_ref": &s.TokenRef}
}

// UnmarshalYAML strictly decodes a static bearer secret reference.
func (s *MCPStaticBearerProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.static_bearer", s.strictFields()); err != nil {
		return err
	}
	hasEnv := mappingHasKey(node, "token_env")
	hasRef := mappingHasKey(node, "token_ref")
	if hasEnv == hasRef {
		return errors.New("mcp.servers[].auth.static_bearer requires exactly one of token_env or token_ref")
	}
	if hasEnv {
		return validateMCPSecretRef("mcp.servers[].auth.static_bearer.token_env", s.TokenEnv)
	}
	if !mcpLogicalReference.MatchString(s.TokenRef) {
		return errors.New("mcp.servers[].auth.static_bearer.token_ref must match [a-z0-9_]+")
	}
	return nil
}

func (o *MCPOAuthProfile) strictFields() map[string]any {
	return map[string]any{"profile": &o.Profile, "principal": &o.Principal, "issuer": &o.Issuer, "upstream": newPermconfigNodePointer(&o.Upstream), "client": &o.Client, "scopes": &o.Scopes, "request_refresh_token": &o.RequestRefreshToken, "credentials": &o.Credentials, "network": newPermconfigNodePointer(&o.Network), "tools": &o.Tools, "trust": newPermconfigNodePointer(&o.Trust)}
}

// UnmarshalYAML strictly decodes lossless OAuth metadata. Authority-specific
// required/forbidden fields are validated after the root default is resolved.
func (o *MCPOAuthProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth", o.strictFields()); err != nil {
		return err
	}
	if !mappingHasKey(node, "client") {
		return errors.New("mcp.servers[].auth.oauth.client is required")
	}
	if o.Upstream != nil && o.Upstream.Mode == mcpOAuth2Mode && mappingHasKey(node, "issuer") {
		return errors.New("mcp.servers[].auth.oauth.issuer is forbidden for oauth2 upstream")
	}
	if len(o.Scopes) == 0 && o.Client.Mode != "dcr" {
		return errors.New("mcp.servers[].auth.oauth.scopes is required")
	}
	if o.Profile != "" {
		if err := validateMCPSafeValue("mcp.servers[].auth.oauth.profile", o.Profile); err != nil {
			return err
		}
	}
	if o.Principal != "" {
		if err := validateMCPSafeValue("mcp.servers[].auth.oauth.principal", o.Principal); err != nil {
			return err
		}
	}
	if o.Issuer != "" {
		if err := validateMCPOrigin("mcp.servers[].auth.oauth.issuer", o.Issuer); err != nil {
			return err
		}
	}
	for _, scope := range o.Scopes {
		if err := validateMCPSafeValue("mcp.servers[].auth.oauth.scopes[]", scope); err != nil {
			return err
		}
	}
	if o.Network == nil {
		return errors.New("mcp.servers[].auth.oauth.network is required")
	}
	return nil
}

func (o *MCPOAuthProfile) upstreamOrigins() []string {
	if o.Upstream != nil && o.Upstream.Mode == mcpOAuth2Mode && o.Upstream.OAuth2 != nil {
		authorize, _ := url.Parse(o.Upstream.OAuth2.AuthorizationEndpoint)
		token, _ := url.Parse(o.Upstream.OAuth2.TokenEndpoint)
		return []string{mcpURLOrigin(authorize), mcpURLOrigin(token)}
	}
	return []string{o.Issuer}
}

func (t *MCPOAuthTrustProfile) strictFields() map[string]any {
	return map[string]any{"ca_file": &t.CAFile, "allow_private_addresses": &t.AllowPrivateAddresses}
}

// UnmarshalYAML strictly decodes broker-only provider and backend trust.
// Authority-specific refusal in global mode happens after the root default is resolved.
func (t *MCPOAuthTrustProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.trust", t.strictFields()); err != nil {
		return err
	}
	if t.CAFile == "" {
		return nil
	}
	return validateMCPAbsolutePath("mcp.servers[].auth.oauth.trust.ca_file", t.CAFile)
}

func (u *MCPOAuthUpstreamProfile) strictFields() map[string]any {
	return map[string]any{modeKey: &u.Mode, "oauth2": newPermconfigNodePointer(&u.OAuth2)}
}

// UnmarshalYAML strictly decodes an optional upstream protocol selector.
func (u *MCPOAuthUpstreamProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.upstream", u.strictFields()); err != nil {
		return err
	}
	switch u.Mode {
	case providerAuthOIDC:
		if mappingHasKey(node, "oauth2") {
			return errors.New("mcp.servers[].auth.oauth.upstream: oidc must not contain an oauth2 payload")
		}
	case "oauth2":
		if u.OAuth2 == nil {
			return errors.New("mcp.servers[].auth.oauth.upstream: oauth2 requires only oauth2 payload")
		}
	default:
		return errors.New("mcp.servers[].auth.oauth.upstream.mode must be exactly oidc or oauth2")
	}
	return nil
}

func (u *MCPOAuth2UpstreamProfile) strictFields() map[string]any {
	return map[string]any{"authorization_endpoint": &u.AuthorizationEndpoint, "token_endpoint": &u.TokenEndpoint}
}

// UnmarshalYAML strictly decodes explicit generic OAuth2 endpoints.
func (u *MCPOAuth2UpstreamProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.upstream.oauth2", u.strictFields()); err != nil {
		return err
	}
	if _, err := validateMCPHTTPURL("mcp.servers[].auth.oauth.upstream.oauth2.authorization_endpoint", u.AuthorizationEndpoint, true); err != nil {
		return err
	}
	tokenEndpoint, err := validateMCPHTTPURL("mcp.servers[].auth.oauth.upstream.oauth2.token_endpoint", u.TokenEndpoint, true)
	if err != nil {
		return err
	}
	// RFC 6749 §3.2 permits a query component on the token endpoint, but the
	// hardened runtime token client (internal/adapter/mcp.NewHardenedOAuthTokenClient)
	// pins the exact origin and controls the request query itself, so it
	// rejects one outright. Reject here too for a clear config-time error
	// instead of an opaque runtime construction failure.
	if tokenEndpoint.RawQuery != "" {
		return errors.New("mcp.servers[].auth.oauth.upstream.oauth2.token_endpoint must not contain a query string")
	}
	return nil
}

func (c *MCPOAuthClientProfile) strictFields() map[string]any {
	return map[string]any{modeKey: &c.Mode, "preregistered": newPermconfigNodePointer(&c.Preregistered), "cimd": newPermconfigNodePointer(&c.CIMD), "dcr": newPermconfigNodePointer(&c.DCR)}
}

// UnmarshalYAML strictly decodes the closed preregistered/CIMD/DCR client union.
func (c *MCPOAuthClientProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.client", c.strictFields()); err != nil {
		return err
	}
	switch c.Mode {
	case "preregistered":
		if c.Preregistered == nil || mappingHasKey(node, "cimd") || mappingHasKey(node, "dcr") {
			return errors.New("mcp.servers[].auth.oauth.client: preregistered requires only preregistered payload")
		}
	case "cimd":
		if c.CIMD == nil || mappingHasKey(node, "preregistered") || mappingHasKey(node, "dcr") {
			return errors.New("mcp.servers[].auth.oauth.client: cimd requires only cimd payload")
		}
	case "dcr":
		if c.DCR == nil || mappingHasKey(node, "preregistered") || mappingHasKey(node, "cimd") {
			return errors.New("mcp.servers[].auth.oauth.client: dcr requires only dcr payload")
		}
	default:
		return errors.New("mcp.servers[].auth.oauth.client.mode must be exactly preregistered, cimd, or dcr")
	}
	return nil
}

func (c *MCPPreregisteredClientProfile) strictFields() map[string]any {
	return map[string]any{"id": &c.ID, "secret_env": &c.SecretEnv, "secret_file": &c.SecretFile}
}

// UnmarshalYAML strictly decodes preregistered client metadata.
func (c *MCPPreregisteredClientProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.client.preregistered", c.strictFields()); err != nil {
		return err
	}
	if err := validateMCPSafeValue("mcp.servers[].auth.oauth.client.preregistered.id", c.ID); err != nil {
		return err
	}
	if mappingHasKey(node, "secret_env") && mappingHasKey(node, "secret_file") {
		return errors.New("mcp.servers[].auth.oauth.client.preregistered: secret_env and secret_file are mutually exclusive")
	}
	if mappingHasKey(node, "secret_env") {
		return validateMCPSecretRef("mcp.servers[].auth.oauth.client.preregistered.secret_env", c.SecretEnv)
	}
	if err := validateMCPSafeValue("mcp.servers[].auth.oauth.client.preregistered.secret_file", c.SecretFile); err != nil {
		return err
	}
	if !filepath.IsAbs(c.SecretFile) {
		return errors.New("mcp.servers[].auth.oauth.client.preregistered.secret_file must be absolute")
	}
	return nil
}

func (c *MCPCIMDClientProfile) strictFields() map[string]any {
	return map[string]any{"document_url": &c.DocumentURL}
}

// UnmarshalYAML strictly decodes CIMD client metadata.
func (c *MCPCIMDClientProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.client.cimd", c.strictFields()); err != nil {
		return err
	}
	u, err := validateMCPHTTPURL("mcp.servers[].auth.oauth.client.cimd.document_url", c.DocumentURL, true)
	if err != nil {
		return err
	}
	if u.Path == "" || u.Path == "/" {
		return errors.New("mcp.servers[].auth.oauth.client.cimd.document_url must include a document path")
	}
	return nil
}

func (c *MCPDCRClientProfile) strictFields() map[string]any {
	return map[string]any{"discovery_url": &c.DiscoveryURL}
}

// UnmarshalYAML strictly decodes the shared DCR payload. Direct authority uses
// an empty mapping; broker authority requires and validates discovery_url later.
func (c *MCPDCRClientProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.client.dcr", c.strictFields()); err != nil {
		return err
	}
	if !mappingHasKey(node, "discovery_url") {
		return nil
	}
	u, err := validateMCPHTTPURL("mcp.servers[].auth.oauth.client.dcr.discovery_url", c.DiscoveryURL, true)
	if err != nil {
		return err
	}
	if u.Path == "" || u.Path == "/" {
		return errors.New("mcp.servers[].auth.oauth.client.dcr.discovery_url must include a discovery document path")
	}
	return nil
}

func (c *MCPOAuthCredentialProfile) strictFields() map[string]any {
	return map[string]any{modeKey: &c.Mode, "local": newPermconfigNodePointer(&c.Local), "environment": newPermconfigNodePointer(&c.Environment)}
}

// UnmarshalYAML strictly decodes the closed local/environment credential union.
func (c *MCPOAuthCredentialProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.credentials", c.strictFields()); err != nil {
		return err
	}
	switch c.Mode {
	case "local":
		if c.Local == nil || mappingHasKey(node, "environment") {
			return errors.New("mcp.servers[].auth.oauth.credentials: local requires only local payload")
		}
	case "environment":
		if c.Environment == nil || mappingHasKey(node, "local") {
			return errors.New("mcp.servers[].auth.oauth.credentials: environment requires only environment payload")
		}
	default:
		return errors.New("mcp.servers[].auth.oauth.credentials.mode must be exactly local or environment")
	}
	return nil
}

func (c *MCPLocalCredentialProfile) strictFields() map[string]any {
	return map[string]any{"root": &c.Root, "key_env": &c.KeyEnv, "key": newPermconfigNodePointer(&c.Key)}
}

// UnmarshalYAML strictly decodes local credential-store metadata.
func (c *MCPLocalCredentialProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.credentials.local", c.strictFields()); err != nil {
		return err
	}
	if c.Root == "" || !filepath.IsAbs(c.Root) {
		return errors.New("mcp.servers[].auth.oauth.credentials.local.root must be absolute")
	}
	if c.Key != nil {
		if c.KeyEnv != "" {
			return errors.New("local credentials cannot combine key and key_env")
		}
		if c.Key.Mode != "keyring" && c.Key.Mode != mcpCredentialFile {
			return errors.New("local credentials key.mode must be keyring or file")
		}
		if c.Key.Mode == "keyring" && c.Key.File != nil {
			return errors.New("keyring credentials cannot contain file settings")
		}
		if c.Key.Mode == mcpCredentialFile && (c.Key.File == nil || c.Key.File.Path == "" || !filepath.IsAbs(c.Key.File.Path)) {
			return errors.New("file credentials require an absolute key.path")
		}
		return nil
	}
	return validateMCPSecretRef("mcp.servers[].auth.oauth.credentials.local.key_env", c.KeyEnv)
}

func (c *MCPNativeCredentialKey) strictFields() map[string]any {
	return map[string]any{"mode": &c.Mode, mcpCredentialFile: newPermconfigNodePointer(&c.File)}
}

// UnmarshalYAML strictly decodes native credential-key metadata.
func (c *MCPNativeCredentialKey) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "mcp.servers[].auth.oauth.credentials.local.key", c.strictFields())
}
func (c *MCPFileCredentialKey) strictFields() map[string]any { return map[string]any{"path": &c.Path} }

// UnmarshalYAML strictly decodes file credential-key metadata.
func (c *MCPFileCredentialKey) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "mcp.servers[].auth.oauth.credentials.local.key.file", c.strictFields())
}

func (c *MCPEnvironmentCredentialProfile) strictFields() map[string]any {
	return map[string]any{"credential_env": &c.CredentialEnv, "allow_process_local_refresh": &c.AllowProcessLocalRefresh}
}

// UnmarshalYAML strictly decodes environment credential metadata.
func (c *MCPEnvironmentCredentialProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.credentials.environment", c.strictFields()); err != nil {
		return err
	}
	return validateMCPSecretRef("mcp.servers[].auth.oauth.credentials.environment.credential_env", c.CredentialEnv)
}

func (n *MCPOAuthNetworkProfile) strictFields() map[string]any {
	return map[string]any{"additional_origins": &n.AdditionalOrigins, "private_origins": &n.PrivateOrigins, "max_redirects": &n.MaxRedirects}
}

// UnmarshalYAML strictly decodes immutable OAuth network policy metadata.
func (n *MCPOAuthNetworkProfile) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "mcp.servers[].auth.oauth.network", n.strictFields()); err != nil {
		return err
	}
	if n.MaxRedirects < 0 || n.MaxRedirects > 5 {
		return errors.New("mcp.servers[].auth.oauth.network.max_redirects must be between 0 and 5")
	}
	for _, raw := range n.AdditionalOrigins {
		if err := validateMCPOrigin("mcp.servers[].auth.oauth.network.additional_origins[]", raw); err != nil {
			return err
		}
	}
	for _, raw := range n.PrivateOrigins {
		if err := validateMCPOrigin("mcp.servers[].auth.oauth.network.private_origins[]", raw); err != nil {
			return err
		}
	}
	return nil
}

func validateMCPSecretRef(field, value string) error {
	if !mecatlSecretReference.MatchString(value) {
		return fmt.Errorf("%s must name a MECATL_* environment variable", field)
	}
	return nil
}
func validateMCPSafeValue(field, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", field)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain control characters", field)
		}
	}
	return nil
}
func validateMCPHTTPURL(field, raw string, httpsOnly bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.Fragment != "" || !validMCPHostname(u.Hostname()) {
		return nil, fmt.Errorf("%s must be an absolute HTTP(S) URL without userinfo or fragment", field)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != providerHTTPS && (httpsOnly || u.Scheme != "http") {
		return nil, fmt.Errorf("%s has an unsupported scheme", field)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%s has an invalid port", field)
		}
	}
	return u, nil
}
func validateMCPOrigin(field, raw string) error {
	u, err := validateMCPHTTPURL(field, raw, false)
	if err != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return fmt.Errorf("%s must be a canonical exact origin", field)
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host = net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	canonical := u.Scheme + "://" + host
	if raw != canonical {
		return fmt.Errorf("%s must use canonical exact-origin form", field)
	}
	return nil
}
func validMCPHostname(host string) bool {
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return false
		}
	}
	return true
}
func mcpURLOrigin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host = net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return u.Scheme + "://" + host
}
func mcpLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// LearningSection is the strict learning: settings subtree.
type LearningSection struct {
	// Mode controls automatic completed-trajectory observation: off (default; no
	// automatic reflection), review (signal-gated reflection stages durable proposals
	// without memory writes), or auto (stage first, then conservatively promote only
	// eligible non-conflicting facts). Operator settings establish the ceiling;
	// project settings may only tighten it under off < review < auto and never raise
	// autonomy. It does not override separately configured maintenance schedules such
	// as --user-model-consolidate-interval.
	Mode string `yaml:"mode"`
	// AdmissionInterval admits every Nth eligible automatic reflection process-wide.
	// Nil uses the default of 1; zero and one both admit every eligible reflection.
	// This field is operator-owned; project values do not change admission cadence.
	AdmissionInterval *int `yaml:"admission_interval"`
	// Sensitivity controls weighted automatic admission. Empty means balanced.
	Sensitivity string `yaml:"sensitivity"`
	// Skills controls learned-skill lifecycle policy.
	Skills *LearningSkillsSection `yaml:"skills"`
	// Automatic is operator-only admission policy. Standard non-off composition
	// applies it through a durable ledger, making count/token windows, cooldown,
	// and deduplication deployment-wide across cooperating processes.
	Automatic *LearningAutomaticSection `yaml:"automatic"`
}

// LearningSkillsSection is the strict learned-skill policy subtree.
type LearningSkillsSection struct {
	// Activation is validated (default for Auto) or evaluated. Project settings
	// may only tighten validated to evaluated.
	Activation string `yaml:"activation"`
}

// UnmarshalYAML strictly decodes learning.skills.activation.
func (s *LearningSkillsSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "learning.skills", map[string]any{"activation": &s.Activation}); err != nil {
		return err
	}
	if s.Activation != "" {
		_, err := learning.ParseSkillActivationPolicy(s.Activation)
		return err
	}
	return nil
}

// LearningAutomaticSection is the strict automatic-admission budget. Standard
// composition enforces it through the selected durable ledger.
type LearningAutomaticSection struct {
	// Cooldown is the per-principal weighted-admission cooldown; zero disables it.
	Cooldown time.Duration `yaml:"cooldown"`
	// Window is the sliding count/token window, strictly 1m..24h.
	Window time.Duration `yaml:"window"`
	// MaxReflections is the global count cap; zero disables automatic reflection.
	MaxReflections int `yaml:"max_reflections"`
	// MaxTokens is the global reserved-token cap; zero disables automatic reflection.
	MaxTokens int `yaml:"max_tokens"`
	// MaxReflectionsPerPrincipal is the per-principal count cap; zero disables automatic reflection.
	MaxReflectionsPerPrincipal int `yaml:"max_reflections_per_principal"`
	// MaxTokensPerPrincipal is the per-principal reserved-token cap; zero disables automatic reflection.
	MaxTokensPerPrincipal int `yaml:"max_tokens_per_principal"`
}

func durationScalar(node ast.Node, name string) (time.Duration, error) {
	valueNode, ok := node.(*ast.StringNode)
	if !ok {
		return 0, fmt.Errorf("%s: must be a duration string", name)
	}
	value, err := time.ParseDuration(valueNode.Value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return value, nil
}

// UnmarshalYAML strictly decodes and bounds the automatic-admission policy.
func (s *LearningAutomaticSection) UnmarshalYAML(node ast.Node) error {
	s.Cooldown, s.Window = 10*time.Minute, time.Hour
	s.MaxReflections, s.MaxTokens = 8, 100000
	s.MaxReflectionsPerPrincipal, s.MaxTokensPerPrincipal = 4, 50000
	var cooldown, window permconfigNodeValue
	if err := decodeStrictMapping(node, "learning.automatic", map[string]any{
		"cooldown": &cooldown, "window": &window,
		"max_reflections": &s.MaxReflections, "max_tokens": &s.MaxTokens,
		"max_reflections_per_principal": &s.MaxReflectionsPerPrincipal,
		"max_tokens_per_principal":      &s.MaxTokensPerPrincipal,
	}); err != nil {
		return err
	}
	var err error
	if cooldown.Node != nil {
		if s.Cooldown, err = durationScalar(cooldown.Node, "learning.automatic.cooldown"); err != nil {
			return err
		}
		if s.Cooldown < 0 {
			return fmt.Errorf("learning.automatic.cooldown: must be nonnegative")
		}
	}
	if window.Node != nil {
		if s.Window, err = durationScalar(window.Node, "learning.automatic.window"); err != nil {
			return err
		}
		if s.Window < time.Minute || s.Window > 24*time.Hour {
			return fmt.Errorf("learning.automatic.window: must be between 1m and 24h")
		}
	}
	for name, value := range map[string]int{"max_reflections": s.MaxReflections, "max_tokens": s.MaxTokens, "max_reflections_per_principal": s.MaxReflectionsPerPrincipal, "max_tokens_per_principal": s.MaxTokensPerPrincipal} {
		if value < 0 || value > 1_000_000_000 {
			return fmt.Errorf("learning.automatic.%s: must be between 0 and 1000000000", name)
		}
	}
	return nil
}

// UnmarshalYAML strictly decodes learning.mode and validates its closed vocabulary.
func (s *LearningSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "learning", map[string]any{modeKey: &s.Mode, "admission_interval": newPermconfigNodePointer(&s.AdmissionInterval), "sensitivity": &s.Sensitivity, "skills": newPermconfigNodePointer(&s.Skills), "automatic": newPermconfigNodePointer(&s.Automatic)}); err != nil {
		return err
	}
	if s.AdmissionInterval != nil && *s.AdmissionInterval < 0 {
		return fmt.Errorf("learning.admission_interval: must be nonnegative")
	}
	if s.Mode != "" {
		if _, err := learning.ParseMode(s.Mode); err != nil {
			return err
		}
	}
	if s.Sensitivity != "" {
		if _, err := learning.ParseSensitivity(s.Sensitivity); err != nil {
			return err
		}
	}
	return nil
}

// OpenRouterSection is the `openrouter:` operator-tier YAML subtree (issue #480):
// per-model downstream-provider routing preferences. mecatl's "provider" stays
// the wire adapter — these are the DOWNSTREAM inference providers OpenRouter
// routes a model to (Anthropic, Amazon Bedrock, Google Vertex, …). The TOP
// mapping is parsed STRICTLY (unknown keys error); the per-model entries are
// also strict. Validated fail-soft in composition (invalid slugs WARN-dropped).
type OpenRouterSection struct {
	// Models maps a model id (or alias, resolved in composition) to its
	// downstream-provider routing preference.
	Models map[string]OpenRouterModelRoute `yaml:"models"`
}

// OpenRouterModelRoute is one model's downstream-provider routing preference
// (issue #480), the on-disk mirror of OpenRouter's `provider` request object
// (v1 surface: order + allow_fallbacks). Composition maps it to
// OpenRouterProviderPreferences.
type OpenRouterModelRoute struct {
	// Order lists downstream provider slugs (lowercase-kebab, e.g. "anthropic",
	// "google-vertex", "deepinfra/turbo") tried in order. Setting it disables
	// OpenRouter's default price load-balancing. Base-slug matching applies:
	// "google-vertex" matches all its regions/variants (service tiers excepted).
	Order []string `yaml:"order"`
	// AllowFallbacks, when explicitly false, pins the request to Order with no
	// fallback to other downstreams. Omit the key to keep OpenRouter's default
	// (true); set it to false to disable fallback.
	AllowFallbacks *bool `yaml:"allow_fallbacks"`
}

func (s *OpenRouterSection) strictFields() map[string]any {
	return map[string]any{
		"models": &s.Models,
	}
}

// UnmarshalYAML decodes the openrouter: mapping STRICTLY (issue #480): an
// unknown key inside the subtree is a parse error — a typo like `moddels:` must
// not silently drop the routing preferences. Same rationale as GuardrailsSection.
func (s *OpenRouterSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "openrouter", s.strictFields())
}

func (m *OpenRouterModelRoute) strictFields() map[string]any {
	return map[string]any{
		"order":           &m.Order,
		"allow_fallbacks": newPermconfigNodePointer(&m.AllowFallbacks),
	}
}

// TelemetrySection is the `telemetry:` operator-tier YAML subtree: the opt-out
// switch for community/adoption product metrics. Parsed STRICTLY (unknown
// keys error), mirroring OpenRouterSection/GuardrailsSection.
type TelemetrySection struct {
	// ProductMetrics is the opt-out product/adoption metrics config.
	ProductMetrics *ProductMetricsSection `yaml:"productMetrics"`
}

func (s *TelemetrySection) strictFields() map[string]any {
	return map[string]any{
		"productMetrics": newPermconfigNodePointer(&s.ProductMetrics),
	}
}

// UnmarshalYAML decodes the telemetry: mapping STRICTLY: an unknown key
// (e.g. a typo'd product-metrics:) is a parse error, same discipline as
// openrouter:/guardrails:.
func (s *TelemetrySection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "telemetry", s.strictFields())
}

// ProductMetricsSection is the `telemetry.productMetrics:` subtree.
type ProductMetricsSection struct {
	// Enabled is a *bool so ABSENT (nil) is distinguishable from an explicit
	// false: nil = absent (composition falls through to DO_NOT_TRACK then the
	// enabled-by-default posture); a non-nil value is honoured exactly.
	Enabled *bool `yaml:"enabled"`
}

func (s *ProductMetricsSection) strictFields() map[string]any {
	return map[string]any{
		"enabled": newPermconfigNodePointer(&s.Enabled),
	}
}

// UnmarshalYAML decodes the productMetrics: mapping STRICTLY.
func (s *ProductMetricsSection) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "telemetry.productMetrics", s.strictFields())
}

// UnmarshalYAML decodes an openrouter.models.<id> entry STRICTLY.
func (m *OpenRouterModelRoute) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "openrouter.models[]", m.strictFields())
}

// ModelSlotValue is one scalar slot selector, optionally carrying the operator-only
// explicit provider route supported by the guardrail slot.
type ModelSlotValue struct {
	Model            string
	Provider         string
	ExplicitProvider bool
}

// ModelSlots is the strict models.slots mapping.
type ModelSlots map[string]ModelSlotValue

// UnmarshalYAML preserves scalar slot compatibility and admits an object only for guardrail.
func (s *ModelSlots) UnmarshalYAML(node ast.Node) error {
	mapping, ok := permconfigMapping(node)
	if !ok {
		return fmt.Errorf("models.slots: must be a mapping")
	}
	out := make(ModelSlots, len(mapping.Values))
	for _, entry := range mapping.Values {
		name, stringKey := permconfigMappingKey(entry.Key)
		if !stringKey || strings.TrimSpace(name) == "" {
			return fmt.Errorf("models.slots: slot key must be a non-empty string")
		}
		if _, duplicate := out[name]; duplicate {
			return fmt.Errorf("models.slots.%s: duplicate slot key", name)
		}
		if fields, isMapping := permconfigMapping(entry.Value); isMapping {
			if name != "guardrail" {
				return fmt.Errorf("models.slots.%s: provider mapping is supported only for guardrail", name)
			}
			var value ModelSlotValue
			seen := map[string]bool{}
			for _, field := range fields.Values {
				key, isString := permconfigMappingKey(field.Key)
				if !isString || (key != "provider" && key != modelKey) {
					return fmt.Errorf("models.slots.guardrail: unknown key %q", key)
				}
				if seen[key] {
					return fmt.Errorf("models.slots.guardrail: duplicate key %q", key)
				}
				seen[key] = true
				var scalar string
				if err := yaml.NewDecoder(bytes.NewReader(nil)).DecodeFromNode(field.Value, &scalar); err != nil {
					return fmt.Errorf("models.slots.guardrail.%s: must be a string", key)
				}
				if key == "provider" {
					value.Provider = strings.TrimSpace(scalar)
				} else {
					value.Model = strings.TrimSpace(scalar)
				}
			}
			if value.Provider == "" || value.Model == "" {
				return fmt.Errorf("models.slots.guardrail: provider and model are both required and non-empty")
			}
			value.ExplicitProvider = true
			out[name] = value
			continue
		}
		var scalar string
		if err := yaml.NewDecoder(bytes.NewReader(nil)).DecodeFromNode(entry.Value, &scalar); err != nil {
			return fmt.Errorf("models.slots.%s: selector must be a string", name)
		}
		out[name] = ModelSlotValue{Model: scalar}
	}
	*s = out
	return nil
}

// ModelAliasTarget is one operator alias target. An empty Provider preserves the
// scalar, contextual-provider form; a non-empty Provider pins the provider.
// Effort is "" when omitted (inherit / fall through), "auto" when explicitly
// pinned to the provider default, or one of EffortLevelTokens.
type ModelAliasTarget struct {
	// Provider optionally names the exact configured provider for this alias.
	Provider string
	// Model is the opaque provider model ID and is always required.
	Model string
	// Effort optionally pins the target reasoning effort ("auto", "low",
	// "medium", "high", "xhigh", "max"). Empty means omitted.
	Effort string
}

// ModelAliases is the strict models.aliases mapping.
type ModelAliases map[string]ModelAliasTarget

func parseAliasEffort(path, raw string) (string, error) {
	token := strings.ToLower(strings.TrimSpace(raw))
	if token == "auto" || slices.Contains(EffortLevelTokens, token) {
		return token, nil
	}
	return "", fmt.Errorf("%s: unknown effort level; use auto, %s", path, strings.Join(EffortLevelTokens, ", "))
}

// UnmarshalYAML accepts scalar aliases and strict {model, provider?, effort?} objects.
func (a *ModelAliases) UnmarshalYAML(node ast.Node) error {
	mapping, ok := permconfigMapping(node)
	if !ok {
		return fmt.Errorf("models.aliases: must be a mapping")
	}
	out := make(ModelAliases, len(mapping.Values))
	for _, entry := range mapping.Values {
		name, stringKey := permconfigMappingKey(entry.Key)
		if !stringKey || strings.TrimSpace(name) == "" {
			return fmt.Errorf("models.aliases: alias key must be a non-empty string")
		}
		if _, duplicate := out[name]; duplicate {
			return fmt.Errorf("models.aliases.%s: duplicate alias key", name)
		}
		if _, isMapping := permconfigMapping(entry.Value); isMapping {
			var target ModelAliasTarget
			if err := decodeStrictMapping(entry.Value, "models.aliases."+name, map[string]any{
				"provider": &target.Provider,
				modelKey:   &target.Model,
				"effort":   &target.Effort,
			}); err != nil {
				return err
			}
			target.Provider = strings.TrimSpace(target.Provider)
			target.Model = strings.TrimSpace(target.Model)
			if target.Model == "" {
				return fmt.Errorf("models.aliases.%s: model is required and non-empty", name)
			}
			if mappingHasKey(entry.Value, "provider") && target.Provider == "" {
				return fmt.Errorf("models.aliases.%s.provider: must be non-empty when specified", name)
			}
			if mappingHasKey(entry.Value, "effort") {
				effort, err := parseAliasEffort("models.aliases."+name+".effort", target.Effort)
				if err != nil {
					return err
				}
				target.Effort = effort
			}
			out[name] = target
			continue
		}
		var scalar string
		if err := yaml.NewDecoder(bytes.NewReader(nil)).DecodeFromNode(entry.Value, &scalar); err != nil {
			return fmt.Errorf("models.aliases.%s: target must be a string or model object", name)
		}
		out[name] = ModelAliasTarget{Model: strings.TrimSpace(scalar)}
	}
	*a = out
	return nil
}

// ModelsSection holds operator-owned model aliases, slots, defaults, and router
// settings. Project-tier models blocks are ignored. Unknown top-level keys fail
// parsing; slots and aliases accept user-defined names.
type ModelsSection struct {
	// Slots binds a slot name to a model selector. Call slots include
	// "compaction", "ask-reviewer", and "guardrail"; tier slots include
	// "cheap", "fast", and "reasoning". The "plan" slot selects the session model
	// while the session is in plan mode. In default or accept-edits mode, the session
	// uses its default model. When "plan" is unset, it falls through to the "reasoning"
	// tier when configured. The guardrail slot alone also accepts an operator-only
	// explicit provider route.
	Slots ModelSlots `yaml:"slots"`
	// Aliases binds a short name to either a scalar model ID (bound to the
	// effective configured default provider when present, otherwise contextual)
	// or a strict object with required model and optional provider and effort
	// fields. Optional provider pins the provider; optional effort (auto, low,
	// medium, high, xhigh, max) sets the target reasoning effort (omitting
	// effort uses auto). CLI --model-alias replaces the whole lower-tier target
	// with a contextual scalar; --model-alias-provider and --model-alias-effort
	// supply its optional provider and effort.
	Aliases ModelAliases `yaml:"aliases"`
	// Default is the operator-tier session-default model selector (alias or concrete
	// id). A provider-aware alias selects the whole provider/model default; a
	// separately configured default_provider applies only to scalar selectors.
	// Empty = absent.
	Default string `yaml:"default"`
	// Subagent sets the default model for unpinned Subagent, Parallel, and Team
	// members. --subagent-model takes precedence. Invalid targets fail startup.
	Subagent string `yaml:"subagent"`
	// DefaultProvider sets the provider for scalar defaults, aliases, slots, and
	// delegation routes. A provider-aware default alias selects its own provider
	// for the main session; the configured default provider must still be available
	// for scalar bindings. Unknown or unavailable providers fail startup.
	DefaultProvider string `yaml:"default_provider"`
	// Allowlist is retained for compatibility, has no effect, and emits a warning when configured.
	Allowlist []string `yaml:"allowlist"`
	// Router selects models for unpinned delegated work by category. A non-empty
	// category list enables routing unless disabled here or by CLI. Project-tier
	// models blocks are ignored, including router settings.
	Router *RouterSection `yaml:"router"`
	// ContextWindows is the OPERATOR-TIER exact provider ID → exact final model ID
	// → total context token override map. It is intentionally not a selector map:
	// aliases and slots are resolved before this lookup, and project values are ignored.
	ContextWindows ContextWindows `yaml:"context_windows"`
	// EffortLevels is the OPERATOR-TIER exact provider ID → exact final model ID →
	// effort levels map, for models whose levels mecatl can't learn or learns
	// wrongly. Each list names the levels the model accepts, from low, medium,
	// high, xhigh and max; an empty list means the model takes no effort. An entry
	// takes precedence over the live model listing and the embedded catalog.
	// Aliases and slots are resolved before this lookup, and project values are ignored.
	EffortLevels EffortLevels `yaml:"effort_levels"`
}

// ContextWindows is the operator-owned exact provider → final model → token map.
// Its custom decoder keeps type/range failures attributable to the precise entry;
// yaml's generic nested-map error otherwise reports only a line number.
type ContextWindows map[string]map[string]int

// UnmarshalYAML decodes and validates each configured context window with its full path.
func (c *ContextWindows) UnmarshalYAML(node ast.Node) error {
	out, err := decodeProviderModelMap(node, "models.context_windows", "model-to-token", func(path string, value ast.Node) (int, error) {
		if _, integer := value.(*ast.IntegerNode); !integer {
			return 0, fmt.Errorf("%s: context window must be an integer", path)
		}
		var tokens int
		if err := yaml.NewDecoder(bytes.NewReader(nil)).DecodeFromNode(value, &tokens); err != nil {
			return 0, fmt.Errorf("%s: context window must be a runtime-representable integer: %w", path, err)
		}
		if tokens <= 0 || tokens > MaxContextWindowTokens {
			return 0, fmt.Errorf("%s: context window must be between 1 and %d tokens", path, MaxContextWindowTokens)
		}
		return tokens, nil
	})
	if err != nil {
		return err
	}
	*c = out
	return nil
}

// EffortLevelTokens are the effort levels models.effort_levels accepts, in order.
var EffortLevelTokens = []string{"low", "medium", "high", "xhigh", "max"}

// EffortLevels is the operator-owned exact provider → final model → effort levels
// map. An empty list declares that the model takes no effort.
type EffortLevels map[string]map[string][]string

// UnmarshalYAML decodes each configured list with its full path, rejecting a
// level outside EffortLevelTokens and a repeated level.
func (e *EffortLevels) UnmarshalYAML(node ast.Node) error {
	out, err := decodeProviderModelMap(node, "models.effort_levels", "model-to-levels", func(path string, value ast.Node) ([]string, error) {
		sequence, ok := value.(*ast.SequenceNode)
		if !ok {
			return nil, fmt.Errorf("%s: effort levels must be a list", path)
		}
		levels := make([]string, 0, len(sequence.Values))
		for _, item := range sequence.Values {
			level, ok := item.(*ast.StringNode)
			if !ok {
				return nil, fmt.Errorf("%s: effort level must be a string", path)
			}
			if !slices.Contains(EffortLevelTokens, level.Value) {
				return nil, fmt.Errorf("%s: unknown effort level; use %s", path, strings.Join(EffortLevelTokens, ", "))
			}
			if slices.Contains(levels, level.Value) {
				return nil, fmt.Errorf("%s: duplicate effort level", path)
			}
			levels = append(levels, level.Value)
		}
		return levels, nil
	})
	if err != nil {
		return err
	}
	*e = out
	return nil
}

// decodeProviderModelMap decodes an operator-tier provider ID → model ID map,
// rejecting non-string, empty and duplicate keys with the entry's full path.
// leafKind names the expected per-provider mapping in errors.
func decodeProviderModelMap[V any](node ast.Node, section, leafKind string, decodeLeaf func(path string, value ast.Node) (V, error)) (map[string]map[string]V, error) {
	mapping, ok := permconfigMapping(node)
	if !ok {
		return nil, fmt.Errorf("%s: must be a mapping", section)
	}
	out := make(map[string]map[string]V, len(mapping.Values))
	for _, providerEntry := range mapping.Values {
		provider, stringProvider := permconfigMappingKey(providerEntry.Key)
		if !stringProvider {
			return nil, fmt.Errorf("%s: provider key must be a string", section)
		}
		if strings.TrimSpace(provider) == "" {
			return nil, fmt.Errorf("%s: provider key must not be empty", section)
		}
		if _, duplicate := out[provider]; duplicate {
			return nil, fmt.Errorf("%s.%s: duplicate provider key", section, provider)
		}
		modelsNode, mappingModels := permconfigMapping(providerEntry.Value)
		if !mappingModels {
			return nil, fmt.Errorf("%s.%s: must be a %s mapping", section, provider, leafKind)
		}
		models := make(map[string]V, len(modelsNode.Values))
		for _, modelEntry := range modelsNode.Values {
			model, stringModel := permconfigMappingKey(modelEntry.Key)
			if !stringModel {
				return nil, fmt.Errorf("%s.%s: model key must be a string", section, provider)
			}
			path := fmt.Sprintf("%s.%s.%s", section, provider, model)
			if strings.TrimSpace(model) == "" {
				return nil, fmt.Errorf("%s: model key must not be empty", path)
			}
			if _, duplicate := models[model]; duplicate {
				return nil, fmt.Errorf("%s: duplicate model key", path)
			}
			value, err := decodeLeaf(path, modelEntry.Value)
			if err != nil {
				return nil, err
			}
			models[model] = value
		}
		out[provider] = models
	}
	return out, nil
}

// RouterSection is the `models.router:` operator-tier subtree:
// the semantic delegated-model taxonomy and its explicitly selected classifier backend.
// Composition maps the backend's exact category choice through the same local
// category-to-model alias machinery.
type RouterSection struct {
	// Backend selects llm or jev. Empty input defaults to llm.
	Backend string `yaml:"backend"`
	// Jev configures the explicitly selected Typesafe Jev backend. The block is
	// rejected with an active llm backend and ignored for active checks while routing
	// is disabled or has no categories.
	Jev                *JevRouterSection `yaml:"jev"`
	classifierSlotSet  bool
	defaultCategorySet bool
	// ClassifierSlot names the model slot the CLASSIFIER itself runs on (the tiny,
	// cheap one-turn classification call). Empty falls through to the `router` slot's
	// default tier (cheap) — the classifier is housekeeping, not the routed work.
	ClassifierSlot string `yaml:"classifier-slot"`
	// Categories are the routing choices. Each carries a Name (the classifier's verdict
	// key), a Description (the classifier's only signal — make them distinct), and a
	// Model selector (an alias / slot / concrete id, resolved through the operator-
	// merged alias map; operator taxonomy targets are UNCAPPED).
	Categories []RouterCategory `yaml:"categories"`
	// DefaultCategory is the category the classifier is told to choose when none clearly
	// fits (advisory to the classifier; the real safety net is the fail-soft inherit).
	DefaultCategory string `yaml:"default-category"`
	// Disabled is the YAML-level kill switch (mirroring
	// GuardrailsSection.Disabled): a non-empty taxonomy ENABLES the router,
	// so `disabled: true` is the "taxonomy defined but temporarily off" override. The
	// CLI kill-switch --subagent-model-router=false also sets it (the two OR together).
	// Default false ⇒ the router is enabled whenever categories are present.
	Disabled bool `yaml:"disabled"`
}

// RouterCategory is one routing category in the operator taxonomy: a name,
// a one-line description the classifier reads, and the model selector the category maps
// to. A category with an empty Name or Description is WARN-dropped fail-soft in
// composition (foldOperatorModelRouter) — a category the classifier cannot describe or
// name is useless.
type RouterCategory struct {
	// Name is the routing key the classifier echoes back as its verdict and the key
	// composition maps to Model.
	Name string `yaml:"name"`
	// Description is the one-line summary the classifier reads to choose this category.
	Description string `yaml:"description"`
	// Model is the model selector (alias / slot / concrete id) a task classified into
	// this category is minted on, resolved through the operator-merged alias map.
	// A scalar target uses the configured default provider when present.
	Model string `yaml:"model"`
}

// JevRouterSection is the strict configuration for the Jev classifier backend.
type JevRouterSection struct {
	// Model is the Typesafe service model. Empty input defaults to jev-1.13.0.
	Model string `yaml:"model"`
	// BaseURL optionally overrides the Typesafe endpoint. Active routing accepts HTTPS
	// or loopback HTTP; omission uses the pinned SDK endpoint.
	BaseURL string `yaml:"base-url"`
	// MinimumConfidence makes a valid lower-confidence answer an ordinary routing miss.
	// Zero disables filtering; values must be finite and in [0,1].
	MinimumConfidence float64 `yaml:"minimum-confidence"`
	// MaximumInputBytes bounds the complete rendered textual request before SDK marshalling.
	// Omission defaults to 16384; explicit values must be integers in [1,65536].
	MaximumInputBytes int `yaml:"maximum-input-bytes"`
}

// UnmarshalYAML applies Jev defaults and rejects unknown keys or invalid values.
func (j *JevRouterSection) UnmarshalYAML(node ast.Node) error {
	j.Model = "jev-1.13.0"
	j.MaximumInputBytes = 16384
	if mapping, ok := permconfigMapping(node); ok {
		for _, entry := range mapping.Values {
			key, stringKey := permconfigMappingKey(entry.Key)
			if stringKey && key == "maximum-input-bytes" {
				if _, integer := entry.Value.(*ast.IntegerNode); !integer {
					return fmt.Errorf("models.router.jev.maximum-input-bytes: must be an integer")
				}
			}
		}
	}
	if err := decodeStrictMapping(node, "models.router.jev", map[string]any{
		modelKey: &j.Model, "base-url": &j.BaseURL, "minimum-confidence": &j.MinimumConfidence,
		"maximum-input-bytes": &j.MaximumInputBytes,
	}); err != nil {
		return err
	}
	if math.IsNaN(j.MinimumConfidence) || math.IsInf(j.MinimumConfidence, 0) || j.MinimumConfidence < 0 || j.MinimumConfidence > 1 {
		return fmt.Errorf("models.router.jev.minimum-confidence: must be finite and between 0 and 1")
	}
	if j.MaximumInputBytes < 1 || j.MaximumInputBytes > 65536 {
		return fmt.Errorf("models.router.jev.maximum-input-bytes: must be between 1 and 65536")
	}
	return nil
}

// ClassifierSlotAuthored reports whether classifier-slot appeared in YAML.
func (r *RouterSection) ClassifierSlotAuthored() bool { return r.classifierSlotSet }

// DefaultCategoryAuthored reports whether default-category appeared in YAML.
func (r *RouterSection) DefaultCategoryAuthored() bool { return r.defaultCategorySet }

// strictFields is the single binding map for the models.router: subtree — the ONE
// authoritative key set both UnmarshalYAML (the parser) and the configgen drift guard
// (via the test-only KnownKeys accessor) read, so they cannot diverge.
func (r *RouterSection) strictFields() map[string]any {
	return map[string]any{
		"backend":          &r.Backend,
		"jev":              newPermconfigNodePointer(&r.Jev),
		"classifier-slot":  &r.ClassifierSlot,
		"categories":       &r.Categories,
		"default-category": &r.DefaultCategory,
		"disabled":         &r.Disabled,
	}
}

// UnmarshalYAML decodes the models.router: mapping STRICTLY: an unknown key
// inside the router subtree is a parse error (same rationale as ModelsSection).
func (r *RouterSection) UnmarshalYAML(node ast.Node) error {
	r.Backend = "llm"
	if err := decodeStrictMapping(node, "models.router", r.strictFields()); err != nil {
		return err
	}
	r.Backend = strings.TrimSpace(r.Backend)
	if r.Backend != "llm" && r.Backend != "jev" {
		return fmt.Errorf("models.router.backend: must be llm or jev")
	}
	r.classifierSlotSet = mappingHasKey(node, "classifier-slot")
	r.defaultCategorySet = mappingHasKey(node, "default-category")
	return nil
}

func (c *RouterCategory) strictFields() map[string]any {
	return map[string]any{
		"name":        &c.Name,
		"description": &c.Description,
		modelKey:      &c.Model,
	}
}

// UnmarshalYAML decodes a router category mapping STRICTLY.
func (c *RouterCategory) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "models.router.categories[]", c.strictFields()); err != nil {
		return err
	}
	if !utf8.ValidString(c.Description) || len(c.Description) > 512 {
		return errors.New("models.router.categories[].description: must be valid UTF-8 and at most 512 bytes")
	}
	for _, r := range c.Description {
		if r != '\n' && unicode.IsControl(r) {
			return errors.New("models.router.categories[].description: must not contain control characters other than newlines")
		}
	}
	return nil
}

func (m *ModelsSection) strictFields() map[string]any {
	return map[string]any{
		"slots":            &m.Slots,
		"aliases":          &m.Aliases,
		"default":          &m.Default,
		"subagent":         &m.Subagent,
		"default_provider": &m.DefaultProvider,
		"allowlist":        &m.Allowlist,
		"router":           newPermconfigNodePointer(&m.Router),
		"context_windows":  &m.ContextWindows,
		"effort_levels":    &m.EffortLevels,
	}
}

// UnmarshalYAML decodes the models: mapping STRICTLY: an unknown key
// inside the models subtree is a parse error — a typo like `slotz:` or `aliasez:`
// must not silently drop a whole binding map. Same rationale as GuardrailsSection.
func (m *ModelsSection) UnmarshalYAML(node ast.Node) error {
	if mapping, ok := permconfigMapping(node); ok {
		for _, entry := range mapping.Values {
			key, stringKey := permconfigMappingKey(entry.Key)
			if stringKey && key == "context_windows" && permconfigNull(entry.Value) {
				return fmt.Errorf("models.context_windows: must be a mapping")
			}
		}
	}
	return decodeStrictMapping(node, "models", m.strictFields())
}

// GuardrailsSection is the operator-tier `guardrails:` YAML subtree (issue #27): a
// checker model, a master-disable, and the rule list. It is parsed STRICTLY
// (unknown keys error).
type GuardrailsSection struct {
	// Model is the checker model id / alias. Empty leaves the CLI --guardrails-model
	// to supply it; a value here is overridden by the CLI flag when both are set.
	Model string `yaml:"model"`
	// Disabled is the YAML-level kill switch (the CLI --guardrails=off also sets it).
	Disabled bool `yaml:"disabled"`
	// OnCheckerDown sets the global posture when the checker model is unavailable
	// (error/timeout): "fail" (default, fail-closed) or explicit "warn"
	// (continue with an operational warning). Per-rule failClosed overrides:
	// failClosed:true tightens under warn; explicit false loosens under fail.
	// Empty = fail.
	OnCheckerDown string `yaml:"onCheckerDown"`
	// DefaultMode sets the enforcement mode for the built-in default rules when no
	// explicit rules are configured: "block" (default) or "advisory".
	// An explicit rules list replaces the defaults entirely (this key is ignored).
	DefaultMode string `yaml:"defaultMode"`
	// TaskWindow selects the last K explicitly authenticated root prompts (default 1, clamped 1..3).
	TaskWindow int `yaml:"taskWindow"`
	// Escape is the guardrail escape knob: when true AND a checker model is
	// configured, an out-of-root FS escape at posture auto routes through the
	// guardrail checker (an unsafe verdict denies; a checker error fails closed
	// to the write-escape Ask). Default false = the un-routed posture table.
	Escape bool `yaml:"escape"`
	// YoloAdvisory opts yolo-mode sessions in to advisory guardrail review. By
	// default a yolo-mode session calls no checker. When true, each matching
	// review runs in the background: the tool never waits for the verdict, is
	// never blocked or held, and a checker failure never fails closed. Findings
	// appear as advisory guardrail events. Other modes are unaffected.
	YoloAdvisory bool `yaml:"yoloAdvisory"`
	// Rules is the guardrail rule list.
	Rules []GuardrailRuleSpec `yaml:"rules"`
}

// GuardrailRuleSpec is one operator-tier guardrail rule as parsed from YAML. It is
// the on-disk mirror of app.GuardrailRule; composition maps the two. Parsed strictly.
type GuardrailRuleSpec struct {
	// Match is the tool-name matcher (exact / "prefix*" / "*").
	Match string `yaml:"match"`
	// Phases lists "pre"/"post"; empty = both.
	Phases []string `yaml:"phases"`
	// Mode is "block"/"advisory"; empty defaults to block.
	Mode string `yaml:"mode"`
	// Prompt adds operator task-risk context beneath the fixed harness safety,
	// provenance, evidence, and structured-output rubric; it cannot replace it.
	Prompt string `yaml:"prompt"`
	// FailClosed optionally overrides the fail-closed global default for this rule.
	FailClosed bool `yaml:"failClosed"`
	// FailClosedPresent reports whether the failClosed key was explicitly set in
	// the YAML — a bool can't distinguish "false" from "not set", so this lets the
	// global onCheckerDown toggle distinguish a per-rule explicit opt-out from an
	// unset rule that should inherit the global.
	FailClosedPresent bool `yaml:"-"`
}

// UnmarshalYAML decodes the guardrails: mapping STRICTLY (issue #27): an unknown key
// inside the guardrails subtree is a parse error — a typo like `moddel:` or `rulez:`
// must not silently disable a guardrail. Same rationale as Permissions.UnmarshalYAML.
func (g *GuardrailsSection) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "guardrails", g.strictFields()); err != nil {
		return err
	}
	if posture := strings.TrimSpace(g.OnCheckerDown); posture != "" && posture != "fail" && posture != "warn" {
		return fmt.Errorf("guardrails.onCheckerDown: must be fail or warn")
	}
	if mode := strings.TrimSpace(g.DefaultMode); mode != "" && mode != "block" && mode != "advisory" {
		return fmt.Errorf("guardrails.defaultMode: must be block or advisory")
	}
	return nil
}

func (g *GuardrailsSection) strictFields() map[string]any {
	return map[string]any{
		modelKey:        &g.Model,
		"disabled":      &g.Disabled,
		"onCheckerDown": &g.OnCheckerDown,
		"defaultMode":   &g.DefaultMode,
		"taskWindow":    &g.TaskWindow,
		"escape":        &g.Escape,
		"yoloAdvisory":  &g.YoloAdvisory,
		"rules":         &g.Rules,
	}
}

func (r *GuardrailRuleSpec) strictFields() map[string]any {
	return map[string]any{
		"match":      &r.Match,
		"phases":     &r.Phases,
		modeKey:      &r.Mode,
		"prompt":     &r.Prompt,
		"failClosed": &r.FailClosed,
	}
}

// UnmarshalYAML decodes a guardrails rule mapping STRICTLY.
func (r *GuardrailRuleSpec) UnmarshalYAML(node ast.Node) error {
	if err := decodeStrictMapping(node, "guardrails.rules[]", r.strictFields()); err != nil {
		return err
	}
	// Track whether failClosed was explicitly present so the global onCheckerDown
	// toggle can distinguish a per-rule opt-out from an unset rule.
	r.FailClosedPresent = mappingHasKey(node, "failClosed")
	if mode := strings.TrimSpace(r.Mode); mode != "" && mode != "block" && mode != "advisory" {
		return fmt.Errorf("guardrails.rules[].mode: must be block or advisory")
	}
	return nil
}

// Permissions is the three-bucket rule-spec set plus the child-scoped
// `subagent:` block (issue #32). Resolution is deny-dominant, so a spec
// appearing in Deny always wins over the same spec in Allow regardless of
// bucket order here. Audience semantics (applied by rulesFromConfig):
// Allow/Ask bind the MAIN engine only; Deny binds BOTH main and subagents
// (tighten-only); the Subagent block binds child engines only.
type Permissions struct {
	// Allow lists rule specs that GRANT a tool call (effect Allow) on the MAIN
	// engine. Under an untrusted project these are DROPPED by the trust gate
	// (see Resolver).
	Allow []string `yaml:"allow"`
	// Ask lists rule specs that REQUIRE approval (effect Ask) on the MAIN
	// engine. Always honoured.
	Ask []string `yaml:"ask"`
	// Deny lists rule specs that BLOCK a tool call (effect Deny) EVERYWHERE —
	// main engine and subagents (a deny only tightens). Always honoured.
	Deny []string `yaml:"deny"`
	// Subagent holds the child-scoped rule-spec lists (issue #32): rules that
	// bind ONLY subagent/member/branch engines, resolved through the child-ask
	// model (a subagent allow can clear a substitution-floored ask; a subagent
	// ask surfaces to the human or auto-denies; a subagent deny blocks).
	Subagent SubagentPermissions `yaml:"subagent"`
}

// SubagentPermissions is the child-scoped allow/ask/deny rule-spec set
// (issue #32). Same spec grammar as the top-level buckets; every parsed rule is
// tagged AudienceSubagent so it binds only child engines. Project-tier subagent
// ALLOWS are trust-gated exactly like top-level allows; ask/deny always hold.
type SubagentPermissions struct {
	// Allow lists child-scoped rule specs with effect Allow (trust-gated for
	// project tiers).
	Allow []string `yaml:"allow"`
	// Ask lists child-scoped rule specs with effect Ask (always honoured). A
	// configured subagent Ask is NEVER auto-approved by the isolation carve-out —
	// it surfaces to a human or auto-denies.
	Ask []string `yaml:"ask"`
	// Deny lists child-scoped rule specs with effect Deny (always honoured).
	Deny []string `yaml:"deny"`
}

// UnmarshalYAML decodes the permissions: mapping STRICTLY (issue #32): an
// unknown key inside the permissions subtree is a parse error — surfaced
// through the existing per-file fail-soft log-and-skip — rather than silently
// ignored config (a typo like `alow:` or `subagnet:` would otherwise disable a
// whole rule list without a trace). The top level of Config stays lenient.
func (p *Permissions) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "permissions", p.strictFields())
}

func (p *Permissions) strictFields() map[string]any {
	return map[string]any{
		"allow":    &p.Allow,
		"ask":      &p.Ask,
		"deny":     &p.Deny,
		"subagent": &p.Subagent,
	}
}

func (s *SubagentPermissions) strictFields() map[string]any {
	return map[string]any{
		"allow": &s.Allow,
		"ask":   &s.Ask,
		"deny":  &s.Deny,
	}
}

// UnmarshalYAML decodes the permissions.subagent: mapping STRICTLY — same
// rationale as Permissions.UnmarshalYAML.
func (s *SubagentPermissions) UnmarshalYAML(node ast.Node) error {
	return decodeStrictMapping(node, "permissions.subagent", s.strictFields())
}

func mappingHasKey(node ast.Node, key string) bool {
	mapping, ok := permconfigMapping(node)
	if !ok {
		return false
	}
	for _, entry := range mapping.Values {
		entryKey, ok := permconfigMappingKey(entry.Key)
		if ok && entryKey == key {
			return true
		}
	}
	return false
}

// decodeStrictMapping walks a YAML mapping node and decodes each known key's
// value into its target, erroring on any unknown key (with the key's line for
// the operator). A null/absent node (e.g. a bare `permissions:` line) decodes
// to the zero value. A non-mapping node is an error — the subtree's shape is
// part of the strict contract.
func decodeStrictMapping(node ast.Node, where string, known map[string]any) error {
	if node == nil || permconfigNull(node) {
		return nil
	}
	mapping, ok := permconfigMapping(node)
	if !ok {
		return fmt.Errorf("%s: expected a mapping (line %d)", where, permconfigNodeLocation(node).Line)
	}
	seen := make(map[string]struct{}, len(mapping.Values))
	for _, entry := range mapping.Values {
		key, stringKey := permconfigMappingKey(entry.Key)
		if !stringKey {
			return fmt.Errorf("%s: expected a string key (line %d)", where, permconfigMappingEntryLocation(entry).Line)
		}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("%s: duplicate key %q (line %d)", where, key, permconfigMappingEntryLocation(entry).Line)
		}
		seen[key] = struct{}{}
		target, ok := known[key]
		if !ok {
			return fmt.Errorf("%s: unknown key %q (line %d); known keys: %s",
				where, key, permconfigMappingEntryLocation(entry).Line, knownKeyList(known))
		}
		if err := yaml.NewDecoder(bytes.NewReader(nil)).DecodeFromNode(entry.Value, target); err != nil {
			return fmt.Errorf("%s.%s: %w", where, key, err)
		}
	}
	return nil
}

// knownKeyList renders the known-key set for the unknown-key error message in a
// stable (sorted) order, so a typo'd key names exactly the keys this mapping accepts.
func knownKeyList(known map[string]any) string {
	keys := make([]string, 0, len(known))
	for k := range known {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}
