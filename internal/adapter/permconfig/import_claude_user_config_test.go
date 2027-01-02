package permconfig

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

func envWithFiles(files map[string]string) xdgconfig.ResolveEnv {
	return xdgconfig.ResolveEnv{
		Getenv: func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return "/xdg"
			}
			return ""
		},
		UserHomeDir: func() (string, error) { return "/home/u", nil },
		ReadFile: func(p string) ([]byte, error) {
			if data, ok := files[filepath.ToSlash(p)]; ok {
				return []byte(data), nil
			}
			return nil, os.ErrNotExist
		},
	}
}

func hasRule(rules []governance.Rule, scope governance.Scope, effect governance.Effect, toolName, pattern string) bool {
	return slices.ContainsFunc(rules, func(r governance.Rule) bool {
		return r.Scope == scope && r.Effect == effect && r.Tool == toolName && r.Pattern == pattern
	})
}

func assertWarnLine(t *testing.T, log, wantSubstr string) {
	t.Helper()
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, wantSubstr) {
			if !strings.Contains(line, "level=WARN") {
				t.Fatalf("matched log line is not WARN: %s", line)
			}
			return
		}
	}
	t.Fatalf("expected level=WARN log line containing %q; got:\n%s", wantSubstr, log)
}

func TestImportClaudeUserConfigDefaultAndOptOut(t *testing.T) {
	const userClaudeJSON = `{"permissions":{"deny":["Bash(rm -rf /user-claude)"]}}`
	const projectClaudeJSON = `{"permissions":{"deny":["Bash(rm -rf /project-claude)"]}}`
	const profileYAML = "permissions:\n  deny:\n    - \"Shell(rm -rf /profile-yaml)\"\n"

	ws := &countingWS{Workspace: memfs.NewWorkspace("/repo")}
	ws.seed(t, projectFileClaude, projectClaudeJSON)

	t.Run("omitted defaults to importing ~/.claude/settings.json", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml":     profileYAML,
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{Conventional: true, ImportClaude: true, TrustProject: true}, env)
		if val, set := r.OperatorImportClaudeUserConfig(); val || set {
			t.Fatalf("OperatorImportClaudeUserConfig() = (%v, %v), want (false, false)", val, set)
		}
		if r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() = true when omitted, want false")
		}
		rules := r.Resolve(context.Background(), ws)
		if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("user ~/.claude/settings.json rule missing when omitted: %+v", rules)
		}
		if !hasRule(rules, governance.ScopeSharedProject, governance.Deny, "Shell", "rm -rf /project-claude") {
			t.Fatalf("project .claude/settings.json rule missing: %+v", rules)
		}
	})

	t.Run("false suppresses ~/.claude/settings.json while keeping profile and project rules", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml":     "import_claude_user_config: false\n" + profileYAML,
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{Conventional: true, ImportClaude: true, TrustProject: true}, env)
		if val, set := r.OperatorImportClaudeUserConfig(); val || !set {
			t.Fatalf("OperatorImportClaudeUserConfig() = (%v, %v), want (false, true)", val, set)
		}
		if !r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() = false, want true")
		}
		rules := r.Resolve(context.Background(), ws)
		if hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("user ~/.claude/settings.json leaked despite import_claude_user_config: false: %+v", rules)
		}
		if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /profile-yaml") {
			t.Fatalf("profile settings.yaml rule missing: %+v", rules)
		}
		if !hasRule(rules, governance.ScopeSharedProject, governance.Deny, "Shell", "rm -rf /project-claude") {
			t.Fatalf("project .claude/settings.json must stay active: %+v", rules)
		}
	})

	t.Run("true does not override ImportClaude=false", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml":     "import_claude_user_config: true\n",
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{Conventional: true, ImportClaude: false, TrustProject: true}, env)
		if r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() = true, want false")
		}
		rules := r.Resolve(context.Background(), ws)
		if hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("import_claude_user_config: true must not enable ~/.claude/settings.json when ImportClaude=false: %+v", rules)
		}
	})
}

func TestImportClaudeUserConfigCLIPrecedence(t *testing.T) {
	const userClaudeJSON = `{"permissions":{"deny":["Bash(rm -rf /user-claude)"]}}`

	t.Run("CLI true beats user false", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/etc/mecatl/cli.yaml":          "import_claude_user_config: true\n",
			"/xdg/mecatl/settings.yaml":     "import_claude_user_config: false\n",
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{
			Conventional:  true,
			ImportClaude:  true,
			ExplicitFiles: []string{"/etc/mecatl/cli.yaml"},
		}, env)
		if val, set := r.OperatorImportClaudeUserConfig(); !val || !set {
			t.Fatalf("CLI true must outrank user false: got (%v, %v)", val, set)
		}
		if r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() = true when CLI sets true")
		}
		rules := r.Resolve(context.Background(), nil)
		if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("expected user ~/.claude/settings.json rule when CLI sets true: %+v", rules)
		}
	})

	t.Run("CLI false beats user true", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/etc/mecatl/cli.yaml":          "import_claude_user_config: false\n",
			"/xdg/mecatl/settings.yaml":     "import_claude_user_config: true\n",
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{
			Conventional:  true,
			ImportClaude:  true,
			ExplicitFiles: []string{"/etc/mecatl/cli.yaml"},
		}, env)
		if !r.ExcludeClaudeUserTier() {
			t.Fatal("CLI false must outrank user true")
		}
		rules := r.Resolve(context.Background(), nil)
		if hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("user ~/.claude/settings.json leaked despite CLI false: %+v", rules)
		}
	})

	t.Run("CLI false with Conventional=false sets ExcludeClaudeUserTier", func(t *testing.T) {
		env := envWithFiles(map[string]string{
			"/etc/mecatl/cli.yaml": "import_claude_user_config: false\n",
		})
		r := newWithEnv(Options{
			Conventional:  false,
			ExplicitFiles: []string{"/etc/mecatl/cli.yaml"},
		}, env)
		if !r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() = false for standalone CLI false")
		}
	})
}

// A parse error in an operator file naming import_claude_user_config is recorded
// for app.Build to fail closed on; a standalone Resolver must neither drop nor
// guess: ~/.claude/settings.json deny rules stay active.
func TestImportClaudeUserConfigMalformedOperatorYAMLRecordsError(t *testing.T) {
	const userClaudeJSON = `{"permissions":{"deny":["Bash(rm -rf /user-claude)"]}}`

	for _, tc := range []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{
			name:    "invalid bool type on import_claude_user_config",
			yaml:    "import_claude_user_config: \"false\"\n",
			wantErr: true,
		},
		{
			name:    "unrelated type error alongside import_claude_user_config: true",
			yaml:    "import_claude_user_config: true\nposture: [invalid]\n",
			wantErr: true,
		},
		{
			name:    "unrelated schema error alongside import_claude_user_config: true",
			yaml:    "import_claude_user_config: true\nretention: \"bad\"\n",
			wantErr: true,
		},
		{
			name: "valid operator YAML has no error",
			yaml: "import_claude_user_config: true\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			diag := slogdiag.New(&buf, false, port.LevelDebug)
			env := envWithFiles(map[string]string{
				"/xdg/mecatl/settings.yaml":     tc.yaml,
				"/home/u/.claude/settings.json": userClaudeJSON,
			})
			r := newWithEnv(Options{Conventional: true, ImportClaude: true, Diagnostics: diag}, env)
			rules := r.Resolve(context.Background(), nil)
			if got := r.OperatorImportClaudeUserConfigErr() != nil; got != tc.wantErr {
				t.Fatalf("OperatorImportClaudeUserConfigErr() != nil = %v, want %v", got, tc.wantErr)
			}
			if r.ExcludeClaudeUserTier() {
				t.Fatal("ExcludeClaudeUserTier() = true; a parse error must not silently drop ~/.claude/settings.json rules")
			}
			if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
				t.Fatalf("user ~/.claude/settings.json deny rule dropped: %+v", rules)
			}
			if tc.wantErr {
				assertWarnLine(t, buf.String(), "permission config: user YAML invalid")
			}
		})
	}
}

func TestImportClaudeUserConfigIgnoredWhenHarnessContextSet(t *testing.T) {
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
	const userClaudeJSON = `{"permissions":{"deny":["Bash(rm -rf /user-claude)"]}}`

	t.Run("valid harness_context ignores import_claude_user_config with WARN", func(t *testing.T) {
		var buf bytes.Buffer
		diag := slogdiag.New(&buf, false, port.LevelDebug)
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml":     "import_claude_user_config: false\n" + validHarness,
			"/home/u/.claude/settings.json": userClaudeJSON,
		})
		r := newWithEnv(Options{Conventional: true, ImportClaude: true, Diagnostics: diag}, env)
		if r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() must be false when harness_context is configured")
		}
		rules := r.Resolve(context.Background(), nil)
		if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
			t.Fatalf("user ~/.claude/settings.json should not be suppressed when harness_context ignores import_claude_user_config: %+v", rules)
		}
		assertWarnLine(t, buf.String(), "import_claude_user_config: IGNORING import_claude_user_config because harness_context is configured")
	})

	t.Run("malformed harness_context also keeps ExcludeClaudeUserTier false with WARN", func(t *testing.T) {
		var buf bytes.Buffer
		diag := slogdiag.New(&buf, false, port.LevelDebug)
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml": "import_claude_user_config: false\nharness_context: invalid\n",
		})
		r := newWithEnv(Options{Conventional: true, ImportClaude: true, Diagnostics: diag}, env)
		if r.ExcludeClaudeUserTier() {
			t.Fatal("ExcludeClaudeUserTier() must be false when harness_context is present (even malformed)")
		}
		assertWarnLine(t, buf.String(), "import_claude_user_config: IGNORING import_claude_user_config because harness_context is configured")
	})

	t.Run("harness_context without import_claude_user_config emits no spurious WARN", func(t *testing.T) {
		var buf bytes.Buffer
		diag := slogdiag.New(&buf, false, port.LevelDebug)
		env := envWithFiles(map[string]string{
			"/xdg/mecatl/settings.yaml": validHarness,
		})
		_ = newWithEnv(Options{Conventional: true, ImportClaude: true, Diagnostics: diag}, env)
		if strings.Contains(buf.String(), "import_claude_user_config") {
			t.Fatalf("spurious import_claude_user_config warning when key was unset:\n%s", buf.String())
		}
	})
}

func TestProjectImportClaudeUserConfigIgnoredWithWarn(t *testing.T) {
	var buf bytes.Buffer
	diag := slogdiag.New(&buf, false, port.LevelDebug)

	ws := &countingWS{Workspace: memfs.NewWorkspace("/repo")}
	ws.seed(t, projectFileMecatl, "import_claude_user_config: false\n")

	env := envWithFiles(map[string]string{
		"/home/u/.claude/settings.json": `{"permissions":{"deny":["Bash(rm -rf /user-claude)"]}}`,
	})
	r := newWithEnv(Options{Conventional: true, ImportClaude: true, TrustProject: true, Diagnostics: diag}, env)
	rules := r.Resolve(context.Background(), ws)

	if r.ExcludeClaudeUserTier() {
		t.Fatal("project-tier import_claude_user_config must not flip ExcludeClaudeUserTier")
	}
	if !hasRule(rules, governance.ScopeUser, governance.Deny, "Shell", "rm -rf /user-claude") {
		t.Fatalf("project-tier import_claude_user_config must not suppress ~/.claude/settings.json: %+v", rules)
	}
	assertWarnLine(t, buf.String(), "import_claude_user_config: IGNORING a project-tier import_claude_user_config key")
}
