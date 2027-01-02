package configgen

import (
	"reflect"
	"strings"

	"github.com/stacklok/mecatl/internal/adapter/permconfig"
)

// Docs maps "StructName.FieldName" to a field's doc-comment text. The generator
// harvests it via go/ast (the ONLY go/ast user); BuildModel attaches it to the
// reflected fields. Tests can pass an empty Docs (the structure is still exercised).
type Docs map[string]string

const (
	configDurationType = "duration"
	configAbsent       = "(absent)"
	configRequired     = "(required)"
	configFalse        = "false"
)

// BuildModel constructs the settings.yaml Model by REFLECTING over the permconfig
// *Section structs (yaml tags + types, in declaration order) and attaching the
// harvested doc-comments, the hand-pinned tier map, and the enable notes / examples.
// It uses reflect ONLY (no go/ast), so it is safe to compile anywhere and is the ONE
// place the surface's shape, semantics, and provenance come together — both the
// generator and the configgen tests call it, so neither can build a different model.
func BuildModel(docs Docs) *Model {
	return &Model{Subtrees: []*Subtree{
		permissionsSubtree(docs),
		guardrailsSubtree(docs),
		permissionModeSubtree(docs),
		postureSubtree(docs),
		reasoningEffortSubtree(docs),
		planModeAutoApproveSubtree(docs),
		providersSubtree(docs),
		credentialStoreSubtree(docs),
		providerOverridesSubtree(docs),
		harnessContextSubtree(docs),
		importClaudeUserConfigSubtree(docs),
		learningSubtree(docs),
		retentionSubtree(docs),
		systemPromptSubtree(docs),
		commandRunnerSubtree(docs),
		temporaryStorageSubtree(docs),
		storageManagementSubtree(docs),
		executionSubtree(docs),
		steerSubtree(docs),
		modelsSubtree(docs),
		openRouterSubtree(docs),
		telemetrySubtree(docs),
		mcpSubtree(docs),
		webSearchSubtree(docs),
	}}
}

// fieldsOf reflects a struct's fields in declaration order, returning each yaml key +
// rendered type + doc-comment + the rendered zero/default value. Fields with no yaml
// tag (or `yaml:"-"`) are skipped.
func fieldsOf(structName string, v any, docs Docs) []*Field {
	t := reflect.TypeOf(v)
	var out []*Field
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		tag := sf.Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		key := strings.Split(tag, ",")[0]
		out = append(out, &Field{
			Key:     key,
			Type:    renderType(sf.Type),
			Doc:     docs[structName+"."+sf.Name],
			Default: zeroDefault(sf.Type),
		})
	}
	return out
}

// zeroDefault renders a field's zero value as the operator-meaningful DEFAULT — the
// value the harness uses when the key is ABSENT. A string zero is `(empty)`, a bool
// `false`, an int `0`, a nil map/slice/pointer / zero nested struct `(absent)` (the key
// was never set). It is the real default, DISTINCT from the skeleton's illustrative
// example values.
func zeroDefault(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "(empty)"
	case reflect.Bool:
		return configFalse
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "0"
	default:
		// nil map/slice/pointer and a zero nested struct all mean "not configured".
		return configAbsent
	}
}

// renderType maps a reflect.Type to the short type string the reference shows.
func renderType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Pointer:
		return renderType(t.Elem())
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Struct {
			return "[]" + strings.ToLower(t.Elem().Name())
		}
		return "[]" + renderType(t.Elem())
	case reflect.Map:
		return "map[" + renderType(t.Key()) + "]" + renderType(t.Elem())
	case reflect.Struct:
		return strings.ToLower(t.Name())
	default:
		return t.Kind().String()
	}
}

func harnessContextSubtree(docs Docs) *Subtree {
	fields := fieldsOf("HarnessContextSection", permconfig.HarnessContextSection{}, docs)
	kindFields := fieldsOf("HarnessContextKind", permconfig.HarnessContextKind{}, docs)
	for _, field := range kindFields {
		switch field.Key {
		case "mode":
			field.ExampleValue = "combine"
		case "exclude":
			field.Nested = fieldsOf("HarnessContextExclude", permconfig.HarnessContextExclude{}, docs)
			field.SkeletonCollapse = true
			field.ExampleValue = "[]"
		case "overrides":
			field.Nested = fieldsOf("HarnessContextOverride", permconfig.HarnessContextOverride{}, docs)
			field.SkeletonCollapse = true
			field.ExampleValue = "[]"
		}
	}
	for _, field := range fields {
		if field.Key == "project_instruction_max_bytes" {
			field.ExampleValue = "65536"
		}
		if field.Key != "kinds" {
			continue
		}
		for _, key := range []string{"instructions", "commands", "rules", "skills", "agent_defs"} {
			field.Nested = append(field.Nested, &Field{Key: key, Type: "HarnessContextKind", Default: "(absent)", Nested: kindFields})
		}
	}
	return &Subtree{
		Key: "harness_context", Tier: TierOperator, CommentedOut: true,
		Doc:    "Selects trusted deployment-registered instruction and customization source IDs independently from execution placement. Unknown configured IDs fail startup; registration support is deployment-specific.",
		Fields: fields,
		Example: []string{
			"enabled_sources: [local]",
			"kinds:",
			"  instructions: {sources: [local], mode: combine}",
			"  commands: {sources: [local], mode: combine}",
			"  rules: {sources: [local], mode: combine}",
			"  skills: {sources: [local], mode: combine}",
			"  agent_defs: {sources: [local], mode: combine}",
		},
	}
}

func permissionsSubtree(docs Docs) *Subtree {
	fields := fieldsOf("Permissions", permconfig.Permissions{}, docs)
	for _, f := range fields {
		if f.Key == "subagent" {
			f.Nested = fieldsOf("SubagentPermissions", permconfig.SubagentPermissions{}, docs)
		}
	}
	return &Subtree{
		Key:  "permissions",
		Tier: TierProject,
		Doc: "Allow/ask/deny rule-spec lists. Each entry is \"Tool(pattern)\" or a bare " +
			"\"Tool\". Deny is deny-dominant and binds children too; allow/ask bind the main " +
			"engine; the subagent block binds child engines. A project allow is trust-gated.",
		CommentedOut: true,
		Fields:       fields,
		Example: []string{
			"permissions:",
			"  allow:",
			`    - "Shell(go test*)"`,
			"  ask:",
			`    - "Shell(git push*)"`,
			"  deny:",
			`    - "Read(./.git/**)"`,
		},
	}
}

func guardrailsSubtree(docs Docs) *Subtree {
	fields := fieldsOf("GuardrailsSection", permconfig.GuardrailsSection{}, docs)
	for _, f := range fields {
		switch f.Key {
		case "model":
			f.EnableNote = "Setting a model here ENABLES contextual guardrails. " +
				"A configured model with no rules runs the default BLOCK set across Shell, local file mutations and results, web, MCP, and delegation, with the same applicable rules on workers; downgrade via defaultMode: advisory. " +
				"Leave empty (and pass no --guardrails-model) to keep guardrails OFF."
			f.ExampleValue = "claude-haiku-4-6"
		case "taskWindow":
			f.Default, f.ExampleValue = "1", "1"
		case "rules":
			f.Nested = fieldsOf("GuardrailRuleSpec", permconfig.GuardrailRuleSpec{}, docs)
		}
	}
	return &Subtree{
		Key:  "guardrails",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER LLM content-checker (issue #27). Parsed strictly. A project-tier " +
			"guardrails: block is IGNORED with a WARN (a project cannot weaken a security checker).",
		EnableNote: "Configuring `model:` ENABLES guardrails; `disabled: true` is the kill-switch " +
			"(the CLI --guardrails=off also sets it).",
		CommentedOut: true,
		Fields:       fields,
	}
}

const configStringType = "string"

func providersSubtree(_ Docs) *Subtree {
	trust := func(key string) *Field {
		return &Field{Key: key, Type: "nativetrust", Default: configRequired, Nested: []*Field{
			{Key: "policy", Type: configStringType, Default: configRequired, ExampleValue: "public"},
			{Key: "ca_bundle", Type: configStringType, Default: "(forbidden for public)"},
		}}
	}
	oidc := &Field{Key: "oidc", Type: "provideroidc", Default: "(required only for oidc)", Nested: []*Field{
		{Key: "issuer", Type: configStringType, Default: configRequired, ExampleValue: "https://issuer.example"},
		{Key: "client_id", Type: configStringType, Default: configRequired, ExampleValue: "mecatl"},
		{Key: "scopes", Type: "[]string", Default: configRequired, ExampleValue: "[openid, offline_access]"},
		{Key: "resource_audience", Type: configStringType, Default: "(optional)", Doc: "Optional OAuth audience parameter and access-token audience binding. Empty omits both."},
		trust("issuer_trust"), trust("gateway_trust"),
	}}
	return &Subtree{Key: "providers", Tier: TierOperator, CommentedOut: true,
		Doc: "Strict operator-defined LLM providers. Project-tier definitions are ignored. Provider URLs must be HTTPS without userinfo, query, or fragment; credentials belong only in auth.yaml or the shared OIDC credential store.",
		Fields: []*Field{{Key: "team-gateway", Type: "providerdefinition", Default: configAbsent, ExampleMapKey: "team-gateway", Nested: []*Field{
			{Key: "base_url", Type: configStringType, Default: configRequired, ExampleValue: "https://gateway.example/v1"},
			{Key: "default_model", Type: configStringType, Default: configRequired, ExampleValue: "team-chat"},
			{Key: "api_flavor", Type: configStringType, Default: configRequired, ExampleValue: "openai-responses"},
			{Key: "auth", Type: "providerauth", Default: configRequired, Nested: []*Field{{Key: "method", Type: configStringType, Default: configRequired, ExampleValue: "oidc"}, oidc}},
		}}},
	}
}

func credentialStoreSubtree(_ Docs) *Subtree {
	return &Subtree{Key: "credential_store", Tier: TierOperator, CommentedOut: true, Doc: "API-key file input and shared protected credential home for OIDC providers. OIDC records always remain encrypted; changing key custody does not automatically migrate them or fall back to another source.", Fields: []*Field{
		{Key: "api_key", Type: "apikeycredentialstore", Default: configAbsent, Nested: []*Field{{Key: "file", Type: configStringType, Default: "$XDG_CONFIG_HOME/mecatl/auth.yaml", ExampleValue: "/home/operator/.config/mecatl/auth.yaml"}}},
		{Key: "oidc", Type: "oidccredentialstore", Default: configAbsent, Nested: []*Field{
			{Key: "home", Type: configStringType, Default: configRequired, Doc: "Shared protected home for all OIDC provider credentials.", ExampleValue: "/var/lib/mecatl/provider-oidc"},
			{Key: "key", Type: "nativecredentialkey", Default: "(optional; default keyring)", Doc: "Shared encryption-key source for the OIDC credential home; omission uses the OS-keyring default, and changing it does not migrate existing records.", Nested: []*Field{
				{Key: "source", Type: configStringType, Default: configRequired, Doc: "Closed choice: keyring or environment. Omitting the whole key mapping uses the OS-keyring default.", ExampleValue: "environment"},
				{Key: "key_env", Type: configStringType, Default: "(required for environment; forbidden for keyring)", Doc: "MECATL_* environment reference containing canonical padded base64 that decodes to exactly 32 bytes. Only the reference belongs in settings, never the key value.", ExampleValue: "MECATL_NATIVE_LLM_CREDENTIAL_KEY"},
			}},
		}},
	}}
}

func providerOverridesSubtree(_ Docs) *Subtree {
	return &Subtree{
		Key:          "provider_overrides",
		Tier:         TierOperator,
		CommentedOut: true,
		Doc:          "Strict endpoint overrides for built-in openai, openrouter, anthropic, and opencode only. Codex and ToolHive policies cannot be overridden here.",
		Fields: []*Field{{
			Key: "openai", Type: "provideroverride", Default: configAbsent, ExampleMapKey: "openai",
			Nested: []*Field{{Key: "base_url", Type: configStringType, Default: configRequired, ExampleValue: "https://proxy.example/v1"}},
		}},
	}
}

func retentionSubtree(docs Docs) *Subtree {
	fields := fieldsOf("RetentionSection", permconfig.RetentionSection{}, docs)
	limits := fieldsOf("RetentionLimitSection", permconfig.RetentionLimitSection{}, docs)
	for _, f := range fields {
		switch f.Key {
		case "main", "child", "scheduled":
			f.Nested = limits
		case "version":
			f.Default, f.ExampleValue = "1", "1"
		case "sweep_cadence":
			f.Type, f.Default, f.ExampleValue = configDurationType, "1h", "1h"
		}
	}
	return &Subtree{Key: "retention", Tier: TierOperator, CommentedOut: true,
		Doc: "Versioned automatic session cleanup policy. Operator-tier only; project values are ignored. Zero disables each limit. Explicit compatibility flags outrank these values.", Fields: fields}
}

func systemPromptSubtree(docs Docs) *Subtree {
	fields := fieldsOf("SystemPromptSection", permconfig.SystemPromptSection{}, docs)
	fields[0].Default, fields[0].ExampleValue = "true", configFalse
	return &Subtree{
		Key:          "system_prompt",
		Tier:         TierOperator,
		CommentedOut: true,
		Doc:          "Strict standard prompt policy. Operator-tier only; project values are ignored.",
		Fields:       fields,
	}
}

func commandRunnerSubtree(docs Docs) *Subtree {
	fields := fieldsOf("CommandRunnerSection", permconfig.CommandRunnerSection{}, docs)
	environment := fieldsOf("CommandRunnerEnvironment", permconfig.CommandRunnerEnvironment{}, docs)
	for _, field := range fields {
		switch field.Key {
		case "shell":
			field.Default, field.ExampleValue = "/bin/sh (command default)", "/bin/sh"
		case "environment":
			field.Nested = environment
		}
	}
	for _, field := range environment {
		if field.Key == "inherit" {
			field.Default = "[]"
			field.ExampleValue = "[GH_TOKEN]"
		}
	}
	return &Subtree{Key: "command_runner", Tier: TierOperator, CommentedOut: true,
		Doc: "Built-in command interpreter and main-runner environment policy. Operator-tier only; project values are ignored. Explicit --shell overrides shell, and --no-shell disables Shell.", Fields: fields}
}

func temporaryStorageSubtree(docs Docs) *Subtree {
	fields := fieldsOf("TemporaryStorageSection", permconfig.TemporaryStorageSection{}, docs)
	for _, field := range fields {
		switch field.Key {
		case "mode":
			field.Default, field.ExampleValue = "managed", "managed"
		case "managed_root":
			field.Default, field.ExampleValue = "mecatl", "mecatl"
		case "system_temp_dir":
			field.Default, field.ExampleValue = "inherited", ""
		case "command_reap_after", "reap_interval":
			field.Type, field.Default, field.ExampleValue = configDurationType, "1h", "1h"
		case "reap_timeout":
			field.Type, field.Default, field.ExampleValue = configDurationType, "5m", "5m"
		case "shutdown_reap_timeout":
			field.Type, field.Default, field.ExampleValue = configDurationType, "1m", "1m"
		}
	}
	return &Subtree{Key: "temporary_storage", Tier: TierOperator, CommentedOut: true,
		Doc: "Managed command temporary-storage policy. Read only from user-global settings.yaml; project and explicit CLI config values are ignored. Managed mode is Linux-only; system preserves inherited temporary-directory behavior.", Fields: fields}
}

func executionSubtree(docs Docs) *Subtree {
	fields := fieldsOf("ExecutionSection", permconfig.ExecutionSection{}, docs)
	microVM := fieldsOf("ExecutionMicroVMSection", permconfig.ExecutionMicroVMSection{}, docs)
	guestEgress := fieldsOf("ExecutionGuestEgressSection", permconfig.ExecutionGuestEgressSection{}, docs)
	fields[0].Default, fields[0].ExampleValue = "host-local", "host-local"
	fields[1].Nested = microVM
	microVM[0].Nested = guestEgress
	guestEgress[0].Default, guestEgress[0].ExampleValue = "permissive", "permissive"
	return &Subtree{
		Key: "execution", Tier: TierOperator, CommentedOut: true,
		Doc:    "Server-owned execution placement and MicroVM guest-egress policy. Operator-tier only; project values are ignored. Bare mecatui and mecated resolve the same settings.",
		Fields: fields,
	}
}

func storageManagementSubtree(docs Docs) *Subtree {
	fields := fieldsOf("StorageManagementSection", permconfig.StorageManagementSection{}, docs)
	principals := fieldsOf("StorageManagementPrincipal", permconfig.StorageManagementPrincipal{}, docs)
	for _, field := range fields {
		switch field.Key {
		case "version":
			field.Default, field.ExampleValue = "1", "1"
		case "principals":
			field.Nested = principals
			principals[0].ExampleValue = "https://idp.example/realms/operators"
			principals[1].ExampleValue = "storage-admin"
		}
	}
	return &Subtree{
		Key: "storage_management", Tier: TierOperator, CommentedOut: true,
		Doc:    "Exact verified OIDC issuer/subject pairs authorized for process-wide storage health and cleanup. Empty grants nobody; project values are ignored.",
		Fields: fields,
	}
}

func learningSubtree(docs Docs) *Subtree {
	fields := fieldsOf("LearningSection", permconfig.LearningSection{}, docs)
	fields[0].ExampleValue = "off"
	fields[0].Default = "off"
	fields[1].ExampleValue = "10"
	fields[1].Default = "1"
	fields[2].ExampleValue = "balanced"
	fields[2].Default = "balanced"
	skills := fieldsOf("LearningSkillsSection", permconfig.LearningSkillsSection{}, docs)
	skills[0].ExampleValue = "validated"
	skills[0].Default = "validated when mode is explicitly auto; evaluated otherwise"
	fields[3].Nested = skills
	automatic := fieldsOf("LearningAutomaticSection", permconfig.LearningAutomaticSection{}, docs)
	automatic[0].Type, automatic[1].Type = configDurationType, configDurationType
	defaults := []string{"10m", "1h", "8", "100000", "4", "50000"}
	for i := range automatic {
		automatic[i].ExampleValue, automatic[i].Default = defaults[i], defaults[i]
	}
	fields[4].Nested = automatic
	return &Subtree{
		Key: "learning", Tier: TierProject,
		Doc:          "Optional completed-trajectory observation policy. Off means no automatic completed-trajectory reflection or review; project settings may only tighten the operator ceiling off < review < auto. Separately configured consolidation schedules are independent.",
		CommentedOut: true,
		Fields:       fields,
	}
}

func permissionModeSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "permissionMode",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER named permission mode: plan, default, accept-edits, auto, or yolo. " +
			"Each token sets two things: the mode new sessions start in, and the server ceiling, " +
			"fixed at startup, which is the most permissive mode a session may switch to " +
			"(accept-edits for plan, default, and accept-edits). auto refuses to start without an " +
			"enforcing guardrails checker; yolo needs none. A mode never grants workspace trust. " +
			"An explicit --permission-mode out-ranks this key, and it out-ranks the deprecated posture: " +
			"key. A project-tier permissionMode: is IGNORED with a WARN. Empty = keep the CLI/default.",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "permissionMode",
			Type:         "string",
			Default:      "(empty)",
			Doc:          docFor(docs, "Config.PermissionMode", "the named permission-mode token"),
			ExampleValue: "accept-edits",
		}},
	}
}

func postureSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "posture",
		Tier: TierOperator,
		Doc: "DEPRECATED: use permissionMode: instead; still honoured with a WARN for one release. " +
			"OPERATOR-TIER posture-ladder scalar: strict < trusted < auto < yolo (the graduated " +
			"trust/automation tier). A project-tier posture: is IGNORED with a WARN (a project " +
			"cannot raise the automation posture). Empty = keep the CLI/default.",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "posture",
			Type:         "string",
			Default:      "(empty)",
			Doc:          docFor(docs, "Config.Posture", "the posture-ladder tier (strict/trusted/auto/yolo)"),
			ExampleValue: "trusted",
		}},
	}
}

func reasoningEffortSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "reasoning-effort",
		Tier: TierOperator,
		Doc: "DEPRECATED OPERATOR-TIER reasoning-effort scalar: \"\" / \"auto\" (unset — " +
			"the provider default) / \"low\" / \"medium\" / \"high\" / \"xhigh\" / \"max\". " +
			"Prefer setting effort on the models.default alias under models.aliases. When set, " +
			"startup logs a deprecation warning and this value acts only as a fallback for " +
			"models.default when that alias sets no effort. A per-session CreateSession.reasoning_effort " +
			"or CLI --reasoning-effort out-ranks it. A project-tier reasoning-effort: is IGNORED with a WARN.",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "reasoning-effort",
			Type:         "string",
			Default:      "(empty)",
			Doc:          docFor(docs, "Config.ReasoningEffort", "the reasoning-effort tier (auto/low/medium/high/xhigh/max)"),
			ExampleValue: "high",
		}},
	}
}

func planModeAutoApproveSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "plan-mode-auto-approve",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER plan-mode auto-approve flag (issue #206): when true, a plan-mode " +
			"session that parks awaiting a plan-approval ask is auto-approved (flip to default " +
			"mode and execute) WITHOUT a human reviewing the plan. DEFAULT OFF. A project-tier " +
			"plan-mode-auto-approve: is IGNORED with a WARN (a project cannot grant an autonomous " +
			"approval capability).",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "plan-mode-auto-approve",
			Type:         "bool",
			Default:      "false",
			Doc:          docFor(docs, "Config.PlanModeAutoApprove", "auto-approve a presented plan with NO HUMAN REVIEW (default off)"),
			ExampleValue: "true",
		}},
	}
}

func steerSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "steer",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER mid-run steer knob (steer-while-running, issue #512): when true " +
			"(the DEFAULT), a client may inject an operator instruction into an in-flight run, " +
			"drained at the next turn boundary. Set false to disable the steer inbox (the " +
			"capability echo then reads false and a steer frame reports too_late). A " +
			"project-tier steer: is IGNORED with a WARN (the harness's operator surface is not " +
			"a project repo's to flip). Omit = keep the CLI/default (steer ON).",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "steer",
			Type:         "bool",
			Default:      "true",
			Doc:          docFor(docs, "Config.Steer", "enable the mid-run steer inbox (default on)"),
			ExampleValue: "false",
		}},
	}
}

func importClaudeUserConfigSubtree(docs Docs) *Subtree {
	return &Subtree{
		Key:  "import_claude_user_config",
		Tier: TierOperator,
		Doc: "Operator-tier knob controlling whether user-tier Claude Code sources " +
			"(`~/.claude/settings.json`, `~/.claude/skills`, `~/.claude/agents`, and " +
			"`~/.claude/rules`) are loaded alongside the active profile's config directory. " +
			"Default `true`. Set `false` to isolate a profile from global `~/.claude/*` " +
			"user-tier config while keeping workspace-local `.claude/*` governed by workspace " +
			"trust. Ignored with a warning when `harness_context` is configured or when " +
			"placed in a project `.mecatl/settings.yaml`.",
		CommentedOut: true,
		Scalar:       true,
		Fields: []*Field{{
			Key:          "import_claude_user_config",
			Type:         "bool",
			Default:      "true",
			Doc:          docFor(docs, "Config.ImportClaudeUserConfig", "import user-tier ~/.claude/* config sources (default true)"),
			ExampleValue: "false",
		}},
	}
}

func modelsSubtree(docs Docs) *Subtree {
	fields := fieldsOf("ModelsSection", permconfig.ModelsSection{}, docs)
	for _, f := range fields {
		switch f.Key {
		case "default":
			f.ExampleValue = "sonnet"
		case "subagent":
			f.ExampleValue = "coder"
		case "router":
			f.EnableNote = "A non-empty `categories` list ENABLES the router (taxonomy-presence " +
				"enable — NOT a CLI enable-flag); `disabled: true` (or " +
				"--subagent-model-router=false) is the kill-switch. Operator-tier only."
			rf := fieldsOf("RouterSection", permconfig.RouterSection{}, docs)
			for _, nf := range rf {
				switch nf.Key {
				case "backend":
					nf.Default = "llm"
					nf.ExampleValue = "jev"
				case "jev":
					nf.Nested = fieldsOf("JevRouterSection", permconfig.JevRouterSection{}, docs)
					for _, jf := range nf.Nested {
						switch jf.Key {
						case "model":
							jf.Default = "jev-1.13.0"
							jf.ExampleValue = "jev-1.13.0"
						case "base-url":
							jf.ExampleValue = "https://api.typesafe.ai"
						case "minimum-confidence":
							jf.Default = "0"
							jf.ExampleValue = "0.5"
						case "maximum-input-bytes":
							jf.Default = "16384"
							jf.ExampleValue = "16384"
						}
					}
				case "categories":
					nf.Nested = fieldsOf("RouterCategory", permconfig.RouterCategory{}, docs)
					for _, cf := range nf.Nested {
						switch cf.Key {
						case "name":
							cf.ExampleValue = "refactor"
						case "description":
							cf.ExampleValue = `"large multi-file refactors"`
						case "model":
							cf.ExampleValue = "reasoning"
						}
					}
				}
			}
			f.Nested = rf
		}
	}
	return &Subtree{
		Key:  "models",
		Tier: TierOperator,
		Doc: "Provider/model aliases, slots, defaults, and delegated router taxonomy. Every effective " +
			"binding is operator-owned. A project-tier models block is ignored in full with one warning, " +
			"regardless of trust. The legacy operator allowlist key remains parseable but has no effect and warns.",
		CommentedOut: true,
		Fields:       fields,
	}
}

func telemetrySubtree(docs Docs) *Subtree {
	fields := fieldsOf("TelemetrySection", permconfig.TelemetrySection{}, docs)
	for _, f := range fields {
		if f.Key == "productMetrics" {
			f.Nested = fieldsOf("ProductMetricsSection", permconfig.ProductMetricsSection{}, docs)
		}
	}
	return &Subtree{
		Key:  "telemetry",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER opt-out product/adoption metrics (telemetry.productMetrics). " +
			"Honoured ONLY from the user-global + CLI tiers; a project-tier telemetry: block " +
			"is IGNORED with a WARN (a project repo cannot flip a user's own telemetry choice " +
			"in either direction). Omit entirely to fall through to the DO_NOT_TRACK env var " +
			"and finally the enabled-by-default posture.",
		CommentedOut: true,
		Fields:       fields,
		Example: []string{
			"telemetry:",
			"  productMetrics:",
			"    enabled: false",
		},
	}
}

func webSearchSubtree(docs Docs) *Subtree {
	fields := fieldsOf("WebSearchSection", permconfig.WebSearchSection{}, docs)
	for _, f := range fields {
		if f.Key == "searxng" {
			f.Nested = fieldsOf("WebSearchSearxngSection", permconfig.WebSearchSearxngSection{}, docs)
		}
	}
	return &Subtree{
		Key:          "websearch",
		Tier:         TierOperator,
		CommentedOut: true,
		Doc:          "HTTP web-search adapter settings. Operator-tier only; project values are ignored.",
		Fields:       fields,
	}
}

// docFor returns the harvested doc for key, or a fallback when absent.
func docFor(docs Docs, key, fallback string) string {
	if d := docs[key]; d != "" {
		return d
	}
	return fallback
}

func mcpSubtree(docs Docs) *Subtree {
	fields := fieldsOf("MCPSection", permconfig.MCPSection{}, docs)
	var servers *Field
	for _, field := range fields {
		switch field.Key {
		case "servers":
			servers = field
		case "broker":
			field.Nested = fieldsOf("MCPBrokerProfile", permconfig.MCPBrokerProfile{}, docs)
		}
	}
	if servers != nil {
		servers.SkeletonCollapse = true
		servers.Nested = fieldsOf("MCPServerProfile", permconfig.MCPServerProfile{}, docs)
		for _, serverField := range servers.Nested {
			if serverField.Key != "auth" {
				continue
			}
			serverField.Nested = fieldsOf("MCPAuthProfile", permconfig.MCPAuthProfile{}, docs)
			for _, authField := range serverField.Nested {
				switch authField.Key {
				case "static_bearer":
					authField.Nested = fieldsOf("MCPStaticBearerProfile", permconfig.MCPStaticBearerProfile{}, docs)
				case "oauth":
					authField.Nested = mcpOAuthFields(docs)
				}
			}
		}
	}
	return &Subtree{
		Key:          "mcp",
		Tier:         TierOperator,
		Doc:          "Strict OPERATOR-TIER Streamable HTTP MCP authority configuration. Mode selects one mutually exclusive global or session-broker authority; broker mode carries its callback configuration and neutral route declarations. Authentication is a closed none/static_bearer/oauth union. Broker OAuth may use trusted explicit OAuth2 endpoints; preregistered clients take the client secret from secret_file (an absolute path) or secret_env (a MECATL_* environment variable name), in either mode; never put secret values in YAML. Keep secret files outside the workspace (mode 0400 recommended): agent shell commands run as the same user and can read a known file path. Other secret-shaped values are MECATL_* environment references. Project mcp blocks are ignored with a value-free warning.",
		CommentedOut: true,
		Fields:       fields,
		Example: []string{
			"mcp:",
			"  mode: broker",
			"  broker:",
			"    callback_url: https://agent.example/v1/mcp/authorization/callback",
			"  servers:",
			"    - name: docs",
			"      url: https://modelcontextprotocol.io/mcp",
			"      auth:",
			"        mode: none",
			"    - name: github",
			"      url: https://api.githubcopilot.com/mcp/",
			"      auth:",
			"        mode: oauth",
			"        oauth:",
			"          upstream:",
			"            mode: oauth2",
			"            oauth2:",
			"              authorization_endpoint: https://github.com/login/oauth/authorize",
			"              token_endpoint: https://github.com/login/oauth/access_token",
			"          client:",
			"            mode: preregistered",
			"            preregistered:",
			"              id: mecatl-github-mcp",
			"              secret_file: /var/run/secrets/mecatl/github-mcp-client-secret",
			"              # or: secret_env: MECATL_GITHUB_MCP_CLIENT_SECRET",
			"          scopes: [repo]",
			"          request_refresh_token: true",
			"          network: {}",
			"          tools:",
			"            - name: get_issue",
			"              description: Read GitHub issue details",
			"              input_schema:",
			"                type: object",
			"                properties:",
			"                  number:",
			"                    type: integer",
			"                required: [number]",
			"              read_only: true",
			"          # Broker-only: trust a private CA, and a private provider address:",
			"          # trust:",
			"          #   ca_file: /etc/mecatl/github-mcp-ca/ca.crt",
			"          #   allow_private_addresses: true",
			"  # Global mode additionally supports static_bearer and OIDC identity profiles:",
			"  # static_bearer:",
			"  #   # MECATL_MCP_TOKEN_GITHUB wins over auth.yaml mcp.github.api_key:",
			"  #   token_ref: github",
			"  #   # Deprecated alternative (use exactly one selector):",
			"  #   # token_env: MECATL_MCP_STATIC_TOKEN",
			"  # profile: work",
			"  # principal: alice@example.com",
			"  # issuer: https://id.example.com",
			"  # client:",
			"  #   cimd:",
			"  #     document_url: https://client.example.com/mecatl.json",
			"  # DCR is broker-only and requires the explicit oauth2 upstream above:",
			"  # client:",
			"  #   mode: dcr",
			"  #   dcr:",
			"  #     discovery_url: https://auth.example.com/.well-known/oauth-authorization-server",
			"  # credentials:",
			"  #   mode: local",
			"  #   local:",
			"  #     root: /home/operator/.local/state/mecatl/credentials",
			"  #     key_env: MECATL_MCP_CREDENTIAL_KEY",
			"  #   environment:",
			"  #     credential_env: MECATL_MCP_CREDENTIAL_RECORD",
			"  #     allow_process_local_refresh: false",
			"  # network:",
			"  #   additional_origins: []",
			"  #   private_origins: []",
			"  #   max_redirects: 0",
		},
	}
}

func mcpOAuthFields(docs Docs) []*Field {
	fields := fieldsOf("MCPOAuthProfile", permconfig.MCPOAuthProfile{}, docs)
	for _, field := range fields {
		switch field.Key {
		case "upstream":
			field.Nested = fieldsOf("MCPOAuthUpstreamProfile", permconfig.MCPOAuthUpstreamProfile{}, docs)
			for _, variant := range field.Nested {
				if variant.Key == "oauth2" {
					variant.Nested = fieldsOf("MCPOAuth2UpstreamProfile", permconfig.MCPOAuth2UpstreamProfile{}, docs)
				}
			}
		case "client":
			field.Nested = fieldsOf("MCPOAuthClientProfile", permconfig.MCPOAuthClientProfile{}, docs)
			for _, variant := range field.Nested {
				switch variant.Key {
				case "preregistered":
					variant.Nested = fieldsOf("MCPPreregisteredClientProfile", permconfig.MCPPreregisteredClientProfile{}, docs)
				case "cimd":
					variant.Nested = fieldsOf("MCPCIMDClientProfile", permconfig.MCPCIMDClientProfile{}, docs)
				case "dcr":
					variant.Nested = fieldsOf("MCPDCRClientProfile", permconfig.MCPDCRClientProfile{}, docs)
				}
			}
		case "credentials":
			field.Nested = fieldsOf("MCPOAuthCredentialProfile", permconfig.MCPOAuthCredentialProfile{}, docs)
			for _, variant := range field.Nested {
				switch variant.Key {
				case "local":
					variant.Nested = fieldsOf("MCPLocalCredentialProfile", permconfig.MCPLocalCredentialProfile{}, docs)
				case "environment":
					variant.Nested = fieldsOf("MCPEnvironmentCredentialProfile", permconfig.MCPEnvironmentCredentialProfile{}, docs)
				}
			}
		case "network":
			field.Nested = fieldsOf("MCPOAuthNetworkProfile", permconfig.MCPOAuthNetworkProfile{}, docs)
		case "tools":
			field.Nested = fieldsOf("MCPStaticToolProfile", permconfig.MCPStaticToolProfile{}, docs)
		case "trust":
			field.Nested = fieldsOf("MCPOAuthTrustProfile", permconfig.MCPOAuthTrustProfile{}, docs)
		}
	}
	return fields
}

func openRouterSubtree(docs Docs) *Subtree {
	fields := fieldsOf("OpenRouterSection", permconfig.OpenRouterSection{}, docs)
	for _, f := range fields {
		if f.Key == "models" {
			// The per-model routing entries (order + allow_fallbacks). The map value
			// type is OpenRouterModelRoute; render its keys as the nested shape under an
			// illustrative model-id key so the skeleton round-trips the schema.
			f.ExampleMapKey = `"anthropic/claude-sonnet-4-6"`
			rf := fieldsOf("OpenRouterModelRoute", permconfig.OpenRouterModelRoute{}, docs)
			for _, nf := range rf {
				if nf.Key == "order" {
					nf.ExampleValue = `["anthropic", "google-vertex"]`
				}
			}
			f.Nested = rf
		}
	}
	return &Subtree{
		Key:  "openrouter",
		Tier: TierOperator,
		Doc: "OPERATOR-TIER OpenRouter downstream-provider routing (issue #480): a per-model " +
			"preferred DOWNSTREAM provider order, sent as OpenRouter's `provider` request-body " +
			"object. Setting an order disables OpenRouter's default price load-balancing; " +
			"allow_fallbacks: false pins hard to the order. A project-tier openrouter: block is " +
			"IGNORED with a WARN (a project cannot pick the downstream provider).",
		CommentedOut: true,
		Fields:       fields,
		Example: []string{
			"openrouter:",
			"  models:",
			`    "anthropic/claude-sonnet-4-6":`,
			`      order: ["anthropic", "google-vertex"]`,
			"      allow_fallbacks: false",
		},
	}
}
