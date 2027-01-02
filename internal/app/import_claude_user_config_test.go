package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/internal/adapter/osfs"
)

func seedClaudeTier(t *testing.T, root, prefix string) {
	t.Helper()
	writeFile := func(rel, body string) {
		t.Helper()
		path := filepath.Join(root, ".claude", rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("settings.json", `{"permissions":{"deny":["Bash(echo `+prefix+`-denied)"]}}`)
	writeSkill(t, filepath.Join(root, ".claude", "skills"), prefix+"-skill", prefix+" skill", "BODY")
	writeAgentDef(t, filepath.Join(root, ".claude", "agents"), prefix+"-agent", prefix+" agent", "BODY")
	writeFile(filepath.Join("rules", prefix+"-rule.md"), "# "+prefix+" rule\nbody")
}

func hasShellDeny(rules []governance.Rule, pattern string) bool {
	return slices.ContainsFunc(rules, func(r governance.Rule) bool {
		return r.Effect == governance.Deny && r.Tool == "Shell" && r.Pattern == pattern
	})
}

func osWSForTest(t *testing.T, root string) *osfs.Workspace {
	t.Helper()
	ws, err := osfs.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// TestBuildImportClaudeUserConfigControlsAllFourUserSources verifies that a
// single composition decision derived from operator-tier
// import_claude_user_config controls ~/.claude/{settings.json,skills,agents,rules}
// together while preserving profile config and trusted workspace .claude/* sources.
func TestBuildImportClaudeUserConfigControlsAllFourUserSources(t *testing.T) {
	for _, tc := range []struct {
		name               string
		profileSettings    string
		projectSettings    string
		wantClaudeUser     bool
		wantWarnSubstrings []string
	}{
		{
			name:            "omitted keeps ~/.claude/* user sources",
			profileSettings: "{}\n",
			wantClaudeUser:  true,
		},
		{
			name:            "true keeps ~/.claude/* user sources",
			profileSettings: "import_claude_user_config: true\n",
			wantClaudeUser:  true,
		},
		{
			name:            "false suppresses all four ~/.claude/* user sources",
			profileSettings: "import_claude_user_config: false\n",
			wantClaudeUser:  false,
		},
		{
			name:               "project-tier false is WARN-ignored and keeps ~/.claude/* user sources",
			profileSettings:    "{}\n",
			projectSettings:    "import_claude_user_config: false\n",
			wantClaudeUser:     true,
			wantWarnSubstrings: []string{"import_claude_user_config: IGNORING a project-tier"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			xdg := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", xdg)

			ws := realWS(t)
			seedClaudeTier(t, home, "claude-user")
			seedClaudeTier(t, ws, "claude-proj")

			if tc.projectSettings != "" {
				p := filepath.Join(ws, ".mecatl", "settings.yaml")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(tc.projectSettings), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			profile := t.TempDir()
			seedUserConfig(t, profile, "profile", tc.profileSettings)
			rec := slogdiagBuffer(t)

			cfg := Config{
				Workspace:               ws,
				ConfigDir:               profile,
				UserModelDir:            t.TempDir(),
				Model:                   "mock",
				UseMock:                 true,
				TrustProject:            true,
				PermissionsConventional: true,
				ImportClaudePermissions: true,
				SkillsConventional:      true,
				AgentsConventional:      true,
				Diagnostics:             rec.diag,
			}
			built, err := Build(context.Background(), cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()

			// Check 1: skills (profile + trusted project always present; user .claude gated).
			skills := built.Service.ListSkills(context.Background())
			if !hasCompositionSkill(skills, "profile-skill") || !hasCompositionSkill(skills, "claude-proj-skill") {
				t.Fatalf("profile/project skills missing: %v", skills)
			}
			if got := hasCompositionSkill(skills, "claude-user-skill"); got != tc.wantClaudeUser {
				t.Fatalf("claude-user-skill present = %v, want %v (skills=%v)", got, tc.wantClaudeUser, skills)
			}

			// Check 2: agents via Built service.
			agentsList := built.Service.ListAgents(context.Background())
			hasAgent := func(name string) bool {
				return slices.ContainsFunc(agentsList, func(a *mecatlv1.AgentInfo) bool { return a.Name == name })
			}
			if !hasAgent("profile-agent") || !hasAgent("claude-proj-agent") {
				t.Fatalf("profile/project agents missing: %v", agentsList)
			}
			if got := hasAgent("claude-user-agent"); got != tc.wantClaudeUser {
				t.Fatalf("claude-user-agent present = %v, want %v (agents=%v)", got, tc.wantClaudeUser, agentsList)
			}

			// Check 3: rules via resolveRulesSeam using the folded resolver decision.
			cfg.permResolver = buildPermResolver(cfg)
			cfg, err = foldOperatorImportClaudeUserConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			rulesSrc := resolveRulesSeam(context.Background(), cfg)
			if rulesSrc == nil {
				t.Fatal("resolveRulesSeam returned nil")
			}
			rs, err := rulesSrc.ListRules(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			rNames := ruleNames(rs)
			if !slices.Contains(rNames, "profile-rule") || !slices.Contains(rNames, "claude-proj-rule") {
				t.Fatalf("profile/project rules missing: %v", rNames)
			}
			if got := slices.Contains(rNames, "claude-user-rule"); got != tc.wantClaudeUser {
				t.Fatalf("claude-user-rule present = %v, want %v (rules=%v)", got, tc.wantClaudeUser, rNames)
			}

			// Check 4: ~/.claude/settings.json vs <ws>/.claude/settings.json permission rules.
			resolvedRules := cfg.permResolver.Resolve(context.Background(), osWSForTest(t, ws))
			if !hasShellDeny(resolvedRules, "echo claude-proj-denied") {
				t.Fatalf("project .claude/settings.json deny rule missing: %+v", resolvedRules)
			}
			if got := hasShellDeny(resolvedRules, "echo claude-user-denied"); got != tc.wantClaudeUser {
				t.Fatalf("user ~/.claude/settings.json deny rule present = %v, want %v (rules=%+v)", got, tc.wantClaudeUser, resolvedRules)
			}

			for _, wantWarn := range tc.wantWarnSubstrings {
				line := rec.lineContaining(wantWarn)
				if !strings.Contains(line, "level=WARN") {
					t.Errorf("expected level=WARN line containing %q; matched=%q", wantWarn, line)
				}
			}
		})
	}
}

// TestBuildImportClaudeUserConfigFailsClosedOnParseError proves a settings.yaml
// that names import_claude_user_config but fails to parse aborts startup instead
// of silently dropping or silently keeping ~/.claude/* user sources.
func TestBuildImportClaudeUserConfigFailsClosedOnParseError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
	}{
		{"invalid bool type", "import_claude_user_config: \"false\"\n"},
		{"unrelated schema error alongside true", "import_claude_user_config: true\nretention: \"bad\"\n"},
		{"unrelated schema error alongside false", "import_claude_user_config: false\nposture: [invalid]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			profile := t.TempDir()
			seedUserConfig(t, profile, "profile", tc.settings)

			built, err := Build(context.Background(), Config{
				Workspace:               realWS(t),
				ConfigDir:               profile,
				UserModelDir:            t.TempDir(),
				Model:                   "mock",
				UseMock:                 true,
				PermissionsConventional: true,
				ImportClaudePermissions: true,
				SkillsConventional:      true,
				AgentsConventional:      true,
				Diagnostics:             slogdiagBuffer(t).diag,
			})
			if err == nil {
				built.Close()
				t.Fatal("Build succeeded, want fail-closed error")
			}
			if !strings.Contains(err.Error(), "import_claude_user_config") {
				t.Fatalf("Build error = %v, want it to name import_claude_user_config", err)
			}
		})
	}

	t.Run("valid explicit harness_context ignores broken user-global import_claude_user_config", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		profile := t.TempDir()
		seedUserConfig(t, profile, "profile", "import_claude_user_config: \"false\"\n")
		cliPath := filepath.Join(t.TempDir(), "cli.yaml")
		const validHarness = `
harness_context:
  enabled_sources: []
  kinds:
    instructions: {sources: [], mode: combine}
    commands: {sources: [], mode: combine}
    rules: {sources: [], mode: combine}
    skills: {sources: [], mode: combine}
    agent_defs: {sources: [], mode: combine}
`
		if err := os.WriteFile(cliPath, []byte(validHarness), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := slogdiagBuffer(t)
		built, err := Build(context.Background(), Config{
			Workspace:               realWS(t),
			ConfigDir:               profile,
			UserModelDir:            t.TempDir(),
			Model:                   "mock",
			UseMock:                 true,
			PermissionsConventional: true,
			PermissionConfigs:       []string{cliPath},
			ImportClaudePermissions: true,
			SkillsConventional:      true,
			AgentsConventional:      true,
			Diagnostics:             rec.diag,
		})
		if err != nil {
			t.Fatalf("Build with valid explicit harness_context failed: %v", err)
		}
		defer built.Close()
		warnLine := rec.lineContaining("import_claude_user_config: IGNORING import_claude_user_config because harness_context is configured")
		if !strings.Contains(warnLine, "level=WARN") {
			t.Fatalf("expected harness_context precedence level=WARN; matched=%q", warnLine)
		}
	})

	t.Run("malformed harness_context alongside import_claude_user_config reports harness_context error", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		profile := t.TempDir()
		seedUserConfig(t, profile, "profile", "import_claude_user_config: false\nharness_context: invalid\n")
		built, err := Build(context.Background(), Config{
			Workspace:               realWS(t),
			ConfigDir:               profile,
			UserModelDir:            t.TempDir(),
			Model:                   "mock",
			UseMock:                 true,
			PermissionsConventional: true,
			ImportClaudePermissions: true,
			SkillsConventional:      true,
			AgentsConventional:      true,
			Diagnostics:             slogdiagBuffer(t).diag,
		})
		if err == nil {
			built.Close()
			t.Fatal("Build succeeded, want harness_context error")
		}
		if !strings.Contains(err.Error(), "harness_context") || strings.Contains(err.Error(), "import_claude_user_config") {
			t.Fatalf("Build error = %v, want harness_context error (not import_claude_user_config)", err)
		}
	})
}

func TestBuildImportClaudeUserConfigIgnoredWithHarnessContext(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	seedClaudeTier(t, home, "claude-user")

	ws := realWS(t)
	profile := t.TempDir()
	const settings = `
import_claude_user_config: false
harness_context:
  enabled_sources: []
  kinds:
    instructions: {sources: [], mode: combine}
    commands: {sources: [], mode: combine}
    rules: {sources: [], mode: combine}
    skills: {sources: [], mode: combine}
    agent_defs: {sources: [], mode: combine}
`
	seedUserConfig(t, profile, "profile", settings)
	rec := slogdiagBuffer(t)

	cfg := Config{
		Workspace:               ws,
		ConfigDir:               profile,
		UserModelDir:            t.TempDir(),
		Model:                   "mock",
		UseMock:                 true,
		PermissionsConventional: true,
		ImportClaudePermissions: true,
		SkillsConventional:      true,
		AgentsConventional:      true,
		Diagnostics:             rec.diag,
	}
	built, err := Build(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()

	warnLine := rec.lineContaining("import_claude_user_config: IGNORING import_claude_user_config because harness_context is configured")
	if !strings.Contains(warnLine, "level=WARN") {
		t.Fatalf("expected harness_context precedence level=WARN; matched=%q", warnLine)
	}

	// Verify ~/.claude/settings.json was NOT suppressed and excludeClaudeUserTier
	// stayed false because harness_context takes precedence and ignores
	// import_claude_user_config.
	cfg.permResolver = buildPermResolver(cfg)
	cfg, err = foldOperatorImportClaudeUserConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.excludeClaudeUserTier {
		t.Fatal("cfg.excludeClaudeUserTier = true when harness_context is set, want false")
	}
	resolvedRules := cfg.permResolver.Resolve(context.Background(), osWSForTest(t, ws))
	if !hasShellDeny(resolvedRules, "echo claude-user-denied") {
		t.Fatalf("expected ~/.claude/settings.json deny rule to stay active when harness_context ignores import_claude_user_config; got %+v", resolvedRules)
	}
}
