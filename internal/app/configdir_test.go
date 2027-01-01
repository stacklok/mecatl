package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

// seedUserConfig plants a full user-config surface under dir (a mecatl config
// directory): settings.yaml, soul.md, skills/, agents/, rules/, and
// agents-memory/. label distinguishes the planted names and bodies.
func seedUserConfig(t *testing.T, dir, label, settings string) {
	t.Helper()
	writeFile := func(rel, body string) {
		t.Helper()
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("settings.yaml", settings)
	writeFile("soul.md", label+" soul persona")
	writeSkill(t, filepath.Join(dir, "skills"), label+"-skill", label+" skill", "BODY")
	writeAgentDef(t, filepath.Join(dir, "agents"), label+"-agent", label+" agent", "BODY")
	writeFile(filepath.Join("rules", label+"-rule.md"), "# "+label+" rule\nbody")
	writeFile(filepath.Join(agentMemoryDirName, "spec", "MEMORY.md"), label+"-MEMORY")
}

// poisonAmbientUserConfig points $XDG_CONFIG_HOME at a directory carrying a
// "poison" user-config surface (and $HOME at an empty one), so any resolution
// that ignores Config.ConfigDir observably picks up poison.
func poisonAmbientUserConfig(t *testing.T, settings string) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", t.TempDir())
	seedUserConfig(t, filepath.Join(xdg, "mecatl"), "poison", settings)
	return xdg
}

func TestConfigResolveEnvLayersConfigDir(t *testing.T) {
	injected := isolatedPermConfigEnv(t)
	base := xdgconfig.MecatlConfigDir(*injected)
	if got := xdgconfig.MecatlConfigDir(configResolveEnv(Config{permConfigEnv: injected})); got != base {
		t.Fatalf("injected env without ConfigDir = %q, want %q", got, base)
	}
	profile := t.TempDir()
	if got := xdgconfig.MecatlConfigDir(configResolveEnv(Config{permConfigEnv: injected, ConfigDir: profile})); got != profile {
		t.Fatalf("ConfigDir over injected env = %q, want %q", got, profile)
	}
	if got := configResolveEnv(Config{ConfigDir: profile}); got.ConfigDir != profile || got.Getenv == nil {
		t.Fatalf("ConfigDir over OSEnv = %+v, want OSEnv with ConfigDir %q", got, profile)
	}
}

// TestConfigDirResolvesUserConfigSurfaces proves every composition-side
// user-config consumer resolves from Config.ConfigDir and never from a poisoned
// $XDG_CONFIG_HOME.
func TestConfigDirResolvesUserConfigSurfaces(t *testing.T) {
	ws := realWS(t)
	poisonAmbientUserConfig(t, "trustedWorkspaces:\n  - "+ws+"\n")
	profile := filepath.Join(t.TempDir(), "profile")
	seedUserConfig(t, profile, "profile", "{}\n")
	cfg := Config{Workspace: ws, ConfigDir: profile, SkillsConventional: true, AgentsConventional: true}
	ctx := context.Background()

	if got, want := resolveUserModelDir(cfg), filepath.Join(profile, userModelSubdir); got != want {
		t.Errorf("resolveUserModelDir = %q, want %q", got, want)
	}

	head, ok := resolveAgentMemoryHead(cfg, agents.AgentDef{Name: "spec", Description: "d", Memory: "user"}, "")
	if !ok || !strings.Contains(head, "profile-MEMORY") || strings.Contains(head, "poison") {
		t.Errorf("user agent memory = %q (ok=%v), want the profile MEMORY.md only", head, ok)
	}

	reg := resolveAgentRegistry(ctx, cfg)
	if _, ok := reg.Get("profile-agent"); !ok {
		t.Error("profile agents/ def not registered")
	}
	if _, ok := reg.Get("poison-agent"); ok {
		t.Error("ambient XDG agents/ def leaked past ConfigDir")
	}

	disc := resolveSkillsForTest(t, cfg)
	if !skillsContain(disc, "profile-skill") || skillsContain(disc, "poison-skill") {
		t.Errorf("skills = %v, want profile-skill and no poison-skill", disc)
	}

	rulesSrc := resolveRulesSeam(ctx, cfg)
	if rulesSrc == nil {
		t.Fatal("profile rules/ not discovered")
	}
	rs, err := rulesSrc.ListRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if names := ruleNames(rs); !slices.Equal(names, []string{"profile-rule"}) {
		t.Errorf("rules = %v, want [profile-rule]", names)
	}

	src, meta := selectSoulSource(cfg, newFakeIO().io(), nil)
	if src == nil || !meta.Present {
		t.Fatalf("profile soul.md not selected: meta=%+v", meta)
	}
	if body, _ := src.Load(ctx); !strings.Contains(body, "profile soul") || strings.Contains(body, "poison") {
		t.Errorf("soul body = %q, want the profile soul.md", body)
	}

	// Negative control: only the poisoned settings.yaml declares ws.
	if d := resolveTrust(cfg); d.Trusted {
		t.Fatalf("ambient XDG trustedWorkspaces leaked past ConfigDir: %+v", d)
	}
	if err := os.WriteFile(filepath.Join(profile, "settings.yaml"), []byte("trustedWorkspaces:\n  - "+ws+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := resolveTrust(cfg); !d.Trusted || d.Source != TrustDeclared {
		t.Fatalf("profile trustedWorkspaces = %+v, want declared trust", d)
	}
}

// TestConfigDirRememberTrustCreatesProfile proves RememberTrust writes
// trust.yaml under a not-yet-existing ConfigDir, the remembered grant feeds
// resolveTrust only for that ConfigDir, and no ambient XDG file is written.
func TestConfigDirRememberTrustCreatesProfile(t *testing.T) {
	ws := realWSWithSoul(t)
	xdg := poisonAmbientUserConfig(t, "{}\n")
	profile := filepath.Join(t.TempDir(), "profiles", "work")
	cfg := Config{Workspace: ws, ConfigDir: profile}

	if !HasProjectAuthority(cfg) {
		t.Fatal("workspace with a project soul must report authority")
	}
	if err := RememberTrust(cfg, time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("RememberTrust: %v", err)
	}
	info, err := os.Stat(filepath.Join(profile, "trust.yaml"))
	if err != nil {
		t.Fatalf("trust.yaml not written under ConfigDir: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("trust.yaml mode = %v, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(xdg, "mecatl", "trust.yaml")); !os.IsNotExist(err) {
		t.Fatalf("ambient XDG trust.yaml was written (err=%v)", err)
	}
	if d := resolveTrust(cfg); !d.Trusted || d.Source != TrustRemembered {
		t.Fatalf("remembered profile trust = %+v, want remembered", d)
	}
	if d := resolveTrust(Config{Workspace: ws}); d.Trusted {
		t.Fatalf("profile trust.yaml leaked into the ambient config: %+v", d)
	}
}

// TestBuildConfigDirResolvesUserConfig drives the real Build: settings.yaml,
// the user-tier skills, and the user-model store all come from ConfigDir while
// the poisoned $XDG_CONFIG_HOME (which declares the workspace trusted and sets
// plan mode) contributes nothing.
func TestBuildConfigDirResolvesUserConfig(t *testing.T) {
	ws := realWS(t)
	xdg := poisonAmbientUserConfig(t, "permissionMode: plan\ntrustedWorkspaces:\n  - "+ws+"\n")
	profile := t.TempDir()
	seedUserConfig(t, profile, "profile", "permissionMode: accept-edits\n")
	rec := slogdiagBuffer(t)

	built, err := Build(context.Background(), Config{
		Workspace:               ws,
		ConfigDir:               profile,
		Model:                   "mock",
		UseMock:                 true,
		PermissionsConventional: true,
		SkillsConventional:      true,
		Diagnostics:             rec.diag,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()

	if got := builtDefaultSessionMode(t, built); got != session.ModeAccept {
		t.Errorf("session mode %q, want acceptEdits from the profile settings.yaml", got)
	}
	if line := rec.lineContaining(`msg="workspace trust"`); !strings.Contains(line, "trusted=false") {
		t.Errorf("ambient XDG trustedWorkspaces leaked past ConfigDir; line: %q", line)
	}
	listed := built.Service.ListSkills(t.Context())
	if !hasCompositionSkill(listed, "profile-skill") || hasCompositionSkill(listed, "poison-skill") {
		t.Errorf("skills must come from ConfigDir only; got %v", listed)
	}
	if _, err := os.Stat(filepath.Join(profile, userModelSubdir)); err != nil {
		t.Errorf("user-model store not created under ConfigDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(xdg, "mecatl", userModelSubdir)); !os.IsNotExist(err) {
		t.Errorf("user-model store created under ambient XDG (err=%v)", err)
	}
}
