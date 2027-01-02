package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/adrg/xdg"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/customization"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
	"github.com/stacklok/mecatl/cmd/mecatui/ui"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/clientauth"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

// The profile-wiring tests prove that a selected profile reads and writes only
// its own tree. Every test plants poisoned state in each default-profile
// location; a positive control shows the poison is live for the default profile
// (so a profile run that ignores it is meaningful), and a byte snapshot shows a
// profile run never mutates it. They mutate HOME/XDG and adrg/xdg, so they must
// not run in parallel.

const (
	poisonSettings = "command_runner:\n  shell: /poison/sh\n" +
		"posture: auto\n" +
		"telemetry:\n  productMetrics:\n    enabled: false\n" +
		"providers:\n  poison:\n    base_url: https://poison.example\n    api_flavor: openai-responses\n    default_model: poison-model\n    auth:\n      method: none\n"
	poisonAuth   = "providers:\n  openai:\n    api_key: poison-key\n"
	poisonModels = "version: 1\ndefault:\n  providerId: poison\n  modelId: poison-model\n"
)

type profileWiringEnv struct {
	root, config, state, data string
	snapshot                  map[string]string
}

func newProfileWiringEnv(t *testing.T) *profileWiringEnv {
	t.Helper()
	root := canonicalTempDir(t)
	e := &profileWiringEnv{
		root:   root,
		config: filepath.Join(root, "config"),
		state:  filepath.Join(root, "state"),
		data:   filepath.Join(root, "data"),
	}
	// Registered before every Setenv: cleanups run LIFO, so the environment is
	// restored first and xdg.Reload then re-reads the restored values.
	t.Cleanup(xdg.Reload)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", e.config)
	t.Setenv("XDG_STATE_HOME", e.state)
	t.Setenv("XDG_DATA_HOME", e.data)
	for _, name := range []string{
		envProfile, envConfigDir, envStateDir, envDataDir,
		"OPENAI_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENCODE_API_KEY",
		"MECATL_PRODUCT_METRICS", "DO_NOT_TRACK", "MECATL_API_KEY_FILE",
	} {
		t.Setenv(name, "")
	}
	xdg.Reload()

	writeProfileTestFile(t, filepath.Join(e.config, "mecatl", "settings.yaml"), poisonSettings)
	writeProfileTestFile(t, filepath.Join(e.config, "mecatl", "auth.yaml"), poisonAuth)
	writeProfileTestFile(t, filepath.Join(e.config, "mecatui", "settings.yaml"), "hook_notices:\n  show_benign: true\n")
	writeProfileTestFile(t, filepath.Join(e.state, "mecatui", "models.yaml"), poisonModels)
	writeProfileTestFile(t, filepath.Join(e.state, "mecatui", "sessions", "poison", "marker"), "poison\n")
	writeProfileTestFile(t, filepath.Join(e.state, "mecatl", "mecatui.log"), "poison\n")
	writeProfileTestFile(t, filepath.Join(e.data, "mecatui", "memory", "poison", "marker"), "poison\n")
	e.takeSnapshot(t)
	return e
}

func writeProfileTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// poisonTree records every default-profile entry except the profiles/ subtrees
// and the deliberately install-global product-metrics markers.
func (e *profileWiringEnv) poisonTree(t *testing.T) map[string]string {
	t.Helper()
	tree := map[string]string{}
	for _, base := range []string{
		filepath.Join(e.config, "mecatl"), filepath.Join(e.state, "mecatui"),
		filepath.Join(e.state, "mecatl"), filepath.Join(e.data, "mecatui"),
	} {
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch {
			case d.IsDir() && d.Name() == "profiles":
				return filepath.SkipDir
			case d.Name() == "telemetry-id" || d.Name() == "first-value-recorded":
				return nil
			case d.IsDir():
				tree[path] = "dir"
				return nil
			}
			body, err := os.ReadFile(path)
			tree[path] = string(body)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

func (e *profileWiringEnv) takeSnapshot(t *testing.T) { e.snapshot = e.poisonTree(t) }

func (e *profileWiringEnv) assertPoisonUntouched(t *testing.T) {
	t.Helper()
	if got := e.poisonTree(t); !maps.Equal(got, e.snapshot) {
		t.Fatalf("default-profile state changed:\n got %v\nwant %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(e.snapshot)))
	}
}

func assertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (err=%v); a passive command must not create it", path, err)
	}
}

func assertPrivateDir(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("%s mode = %v, want an owner-only directory", path, info.Mode())
	}
}

func profileRunConfig(t *testing.T, argv ...string) config {
	t.Helper()
	res := resolveInvocation(append([]string{"mecatui"}, argv...))
	if res.err != nil {
		t.Fatal(res.err)
	}
	cfg, err := parseRunConfig(res)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func workSelection() profileSelection { return profileSelection{Profile: "work", ProfileSet: true} }

func mustProfilePaths(t *testing.T, sel profileSelection) profilePaths {
	t.Helper()
	paths, err := resolveOSProfilePaths(sel)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestProfileWiringStartupReadsOnlyProfileConfig(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := canonicalTempDir(t)

	// Positive control: the default profile sees every poisoned value.
	def := profileRunConfig(t, "--workspace", ws)
	if def.shell != "/poison/sh" || def.openAIKey != "poison-key" || embeddedAuthoritativePosture(def) != app.PostureAuto {
		t.Fatalf("default profile did not read its settings: shell=%q posture=%v", def.shell, embeddedAuthoritativePosture(def))
	}

	work := mustProfilePaths(t, workSelection())
	writeProfileTestFile(t, work.SettingsPath(), "command_runner:\n  shell: /profile/sh\nposture: trusted\n")
	writeProfileTestFile(t, work.AuthPath(), "providers:\n  openai:\n    api_key: profile-key\n")
	custom := filepath.Join(e.root, "custom")
	writeProfileTestFile(t, filepath.Join(custom, "config", "settings.yaml"), "command_runner:\n  shell: /custom/sh\n")
	writeProfileTestFile(t, filepath.Join(custom, "config", "auth.yaml"), "providers:\n  openai:\n    api_key: custom-key\n")

	for _, tc := range []struct {
		name               string
		argv               []string
		shell, key, config string
		posture            app.Posture
	}{
		{"leading profile", []string{"--profile", "work", "--workspace", ws}, "/profile/sh", "profile-key", work.ConfigDir, app.PostureTrusted},
		{"trailing profile", []string{"--workspace", ws, "--profile=work"}, "/profile/sh", "profile-key", work.ConfigDir, app.PostureTrusted},
		{"dir triple", []string{"--config-dir", filepath.Join(custom, "config"), "--state-dir", filepath.Join(custom, "state"), "--data-dir", filepath.Join(custom, "data"), "--workspace", ws}, "/custom/sh", "custom-key", filepath.Join(custom, "config"), app.PostureStrict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := profileRunConfig(t, tc.argv...)
			if cfg.shell != tc.shell {
				t.Errorf("command_runner shell = %q, want %q", cfg.shell, tc.shell)
			}
			if cfg.openAIKey != tc.key {
				t.Errorf("auth.yaml key was not read from the profile")
			}
			if path, explicit := cfg.providerFlags.AuthFilePath(); explicit || path != filepath.Join(tc.config, "auth.yaml") {
				t.Errorf("AuthFilePath = %q, %v", path, explicit)
			}
			if got := embeddedAuthoritativePosture(cfg); got != tc.posture {
				t.Errorf("posture = %v, want %v", got, tc.posture)
			}
			if got := embeddedConfig(cfg, nil).ConfigDir; got != tc.config {
				t.Errorf("embeddedConfig ConfigDir = %q, want %q", got, tc.config)
			}
			if err := cfg.validate(); err != nil {
				t.Errorf("validate: %v", err)
			}
		})
	}
	e.assertPoisonUntouched(t)
}

func TestProfileWiringMissingProviderNamesTheProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := canonicalTempDir(t)
	// Positive control: the poisoned custom provider satisfies the default profile.
	if err := validateEmbeddedProvider(config{workspace: ws, transportMode: modeLocal}); err != nil {
		t.Fatalf("default profile ignored its operator providers: %v", err)
	}
	work := mustProfilePaths(t, workSelection())
	cfg := profileRunConfig(t, "--profile", "work", "--workspace", ws)
	err := cfg.validate()
	if err == nil || !strings.Contains(err.Error(), "`mecatui --profile work providers setup`") {
		t.Fatalf("validate = %v, want the profile-aware setup hint", err)
	}
	dirs := filepath.Join(e.root, "c d")
	cfg = profileRunConfig(t, "--config-dir", dirs, "--state-dir", "/s", "--data-dir", "/d", "--workspace", ws)
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "`mecatui --config-dir '"+dirs+"' --state-dir /s --data-dir /d providers setup`") {
		t.Fatalf("validate = %v, want the dir-triple setup hint", err)
	}
	assertNotExist(t, work.ConfigDir)
	assertNotExist(t, dirs)
	e.assertPoisonUntouched(t)
}

func TestProfileWiringStateAndDataStayInProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := canonicalTempDir(t)
	work := mustProfilePaths(t, workSelection())
	cfg := profileRunConfig(t, "--profile", "work", "--workspace", ws)
	slug := strings.ReplaceAll(ws, string(filepath.Separator), "-")

	// Positive control: the default profile's selection store sees the poison.
	if got := newSelectionStore(defaultOSProfilePaths()).Load(ws); got.ProviderID != "poison" {
		t.Fatalf("default models.yaml not read: %+v", got)
	}
	store := newSelectionStore(cfg.paths())
	if store.path != filepath.Join(work.StateDir, "models.yaml") {
		t.Fatalf("models.yaml = %q", store.path)
	}
	if got := store.Load(ws); got != (client.ModelSelection{}) {
		t.Fatalf("profile loaded the default selection: %+v", got)
	}
	if err := store.Save(ws, client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}); err != nil {
		t.Fatal(err)
	}

	composition := embeddedConfig(cfg, nil)
	if want := filepath.Join(work.StateDir, "sessions", slug); composition.StoreDir != want {
		t.Errorf("StoreDir = %q, want %q", composition.StoreDir, want)
	}
	if want := filepath.Join(work.DataDir, "memory", slug); composition.MemoryDir != want {
		t.Errorf("MemoryDir = %q, want %q", composition.MemoryDir, want)
	}

	logPath := cfg.paths().DiagLogPath()
	if logPath != filepath.Join(work.StateDir, "mecatui.log") {
		t.Fatalf("diagnostics log = %q", logPath)
	}
	sink := openDiagLogWriter(stateEnv(e.state), false, logPath)
	if sink.Path != logPath {
		t.Fatalf("diagnostics sink opened %q, want %q", sink.Path, logPath)
	}
	_ = sink.Closer.Close()

	// /learning writes the profile's settings.yaml, creating the nested
	// profile config directory owner-only.
	learning := learningSettingsForConfig(cfg)
	if learning == nil || learning.path != work.SettingsPath() {
		t.Fatalf("learning settings = %#v", learning)
	}
	if _, _, _, err := learning.Advance(); err != nil {
		t.Fatal(err)
	}
	assertPrivateDir(t, work.ConfigDir)
	if body, err := os.ReadFile(work.SettingsPath()); err != nil || !strings.Contains(string(body), "mode: review") {
		t.Fatalf("profile settings = %q, %v", body, err)
	}
	e.assertPoisonUntouched(t)
}

func TestProfileWiringProductMetricsOptOut(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := canonicalTempDir(t)
	quiet := mustProfilePaths(t, profileSelection{Profile: "quiet", ProfileSet: true})
	writeProfileTestFile(t, quiet.SettingsPath(), "telemetry:\n  productMetrics:\n    enabled: false\n")

	enabled := func(argv ...string) bool {
		cfg := profileRunConfig(t, append(argv, "--workspace", ws, "--product-metrics-dry-run")...)
		pm, cancel := setupProductMetrics(t.Context(), cfg, port.NopDiagnostics{})
		cancel()
		shutdownProductMetrics(pm)
		return pm.Sink != nil
	}
	if enabled() {
		t.Fatal("default profile ignored its telemetry opt-out (positive control)")
	}
	if !enabled("--profile", "work") {
		t.Fatal("profile without an opt-out inherited the default profile's opt-out")
	}
	if enabled("--profile", "quiet") {
		t.Fatal("profile telemetry opt-out was not honoured")
	}
	e.assertPoisonUntouched(t)
}

func TestProfileWiringTrustStaysInProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := filepath.Join(canonicalTempDir(t), "repo")
	writeProfileTestFile(t, filepath.Join(ws, ".mecatl", "soul.md"), "project persona")
	// Poison: the default profile has already trusted this workspace.
	if err := app.RememberTrust(app.Config{Workspace: ws}, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.takeSnapshot(t)
	if !prodTrustSeam(embeddedConfig(config{workspace: ws}, nil)).resolve().Trusted {
		t.Fatal("default trust.yaml not read (positive control)")
	}

	work := mustProfilePaths(t, workSelection())
	cfg := profileRunConfig(t, "--profile", "work", "--workspace", ws)
	seam := prodTrustSeam(embeddedConfig(cfg, nil))
	snapshotter := workspaceSnapshotterForConfig(cfg, nil, nil)
	if seam.resolve().Trusted || snapshotter.trusted(t.Context(), "", ws) {
		t.Fatal("profile inherited the default profile's trust grant")
	}
	if err := seam.remember(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work.ConfigDir, "trust.yaml")); err != nil {
		t.Fatalf("profile trust.yaml: %v", err)
	}
	if !seam.resolve().Trusted || !snapshotter.trusted(t.Context(), "", ws) {
		t.Fatal("profile trust grant is not honoured by the trust prompt and workspace status")
	}
	e.assertPoisonUntouched(t)
}

func TestProfileWiringProviderCommands(t *testing.T) {
	e := newProfileWiringEnv(t)
	ctx := context.Background()

	// Positive control: default status sees the poisoned custom provider.
	var out bytes.Buffer
	if err := newProviderCommands(defaultOSProfilePaths()).runStatus(ctx, invocationResolution{}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "poison") {
		t.Fatalf("default status = %q, %v", out.String(), err)
	}

	work := mustProfilePaths(t, workSelection())
	commands := newProviderCommands(work)
	commands.backend.toolHiveAvailable = func() bool { return false }

	t.Run("passive status and remove create nothing", func(t *testing.T) {
		var out bytes.Buffer
		if err := commands.runStatus(ctx, invocationResolution{}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "No local providers are configured") || strings.Contains(out.String(), "poison") {
			t.Fatalf("profile status = %q", out.String())
		}
		if err := commands.runRemove(ctx, invocationResolution{providerName: "poison"}, io.Discard, io.Discard); err == nil {
			t.Fatal("remove found the default profile's provider")
		}
		assertNotExist(t, filepath.Join(e.config, "mecatl", "profiles"))
		assertNotExist(t, filepath.Join(e.state, "mecatl", "profiles"))
	})

	t.Run("setup writes a brand-new profile", func(t *testing.T) {
		commands.terminal.readField = providerInput(t, "yes", "yes", "gpt-5")
		commands.terminal.readAPIKey = func(context.Context, string) (string, error) { return "profile-key", nil }
		if err := commands.runSetup(ctx, invocationResolution{providerName: "openai"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		assertPrivateDir(t, work.ConfigDir)
		if body, err := os.ReadFile(work.AuthPath()); err != nil || !strings.Contains(string(body), "profile-key") {
			t.Fatalf("profile auth.yaml: %v", err)
		}
		if body, err := os.ReadFile(work.SettingsPath()); err != nil || !strings.Contains(string(body), "default_provider: 'openai'") {
			t.Fatalf("profile settings.yaml = %q, %v", body, err)
		}
		cfg := profileRunConfig(t, "--profile", "work", "--workspace", canonicalTempDir(t))
		if cfg.openAIKey != "profile-key" || cfg.validate() != nil {
			t.Fatal("embedded startup does not use the key saved by profile setup")
		}
	})

	t.Run("add writes a nested custom profile", func(t *testing.T) {
		base := filepath.Join(e.root, "custom", "nested")
		custom := mustProfilePaths(t, profileSelection{
			ConfigDir: filepath.Join(base, "config"), StateDir: filepath.Join(base, "state"), DataDir: filepath.Join(base, "data"),
			ConfigDirSet: true, StateDirSet: true, DataDirSet: true,
		})
		add := newProviderCommands(custom)
		add.terminal.readField = providerInput(t, "https://gateway.example", "1", "gateway-model", "3")
		if err := add.runAdd(ctx, invocationResolution{providerName: "gateway"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		assertPrivateDir(t, custom.ConfigDir)
		if body, err := os.ReadFile(custom.SettingsPath()); err != nil || !strings.Contains(string(body), "'gateway':") {
			t.Fatalf("custom settings.yaml = %q, %v", body, err)
		}
	})
	e.assertPoisonUntouched(t)
}

func TestProfileWiringProviderHelpSkipsProfileResolution(t *testing.T) {
	t.Setenv(envProfile, "Not A Valid Name")
	if handled, err := runProviderMode(resolveInvocation([]string{"mecatui", "providers", "status", "--help"})); !handled || !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("providers help = %v, %v", handled, err)
	}
	if handled, err := runProviderMode(resolveInvocation([]string{"mecatui", "providers", "status"})); !handled || err == nil || !strings.Contains(err.Error(), "invalid profile name") {
		t.Fatalf("providers status with a bad profile = %v, %v", handled, err)
	}
}

func TestProfileWiringClientAuth(t *testing.T) {
	e := newProfileWiringEnv(t)
	work := mustProfilePaths(t, workSelection())
	other := profileSelection{Profile: "other", ProfileSet: true}
	otherPaths := mustProfilePaths(t, other)

	t.Run("passive logout and connect create nothing", func(t *testing.T) {
		if err := runRemoteLogout(other, "example.test:443", nil); err != nil {
			t.Fatal(err)
		}
		cfg := profileRunConfig(t, "--profile", "other", "connect", "example.test:443")
		if _, dial, _, err := resolveRemoteTransport(t.Context(), cfg, func() {}); err != nil || dial.TokenSource != nil {
			t.Fatalf("connect = %+v, %v", dial, err)
		}
		if targets, err := (savedConnectController{root: cfg.paths().ClientAuthDir()}).ListConnectTargets(t.Context()); err != nil || len(targets) != 0 {
			t.Fatalf("saved targets = %v, %v", targets, err)
		}
		assertNotExist(t, otherPaths.ConfigDir)
	})

	t.Run("login creates the profile clientauth root", func(t *testing.T) {
		oldRuntime := newRemoteLoginRuntime
		t.Cleanup(func() { newRemoteLoginRuntime = oldRuntime })
		stop := errors.New("stop before OAuth")
		newRemoteLoginRuntime = func(oauthlogin.Options) (*oauthlogin.Runtime, error) {
			if _, err := os.Stat(filepath.Join(work.ConfigDir, "clientauth-credential-backend.json")); err != nil {
				t.Errorf("credential backend pin not in the profile: %v", err)
			}
			return nil, stop
		}
		err := runRemoteLogin(workSelection(), "example.test:443", []string{"--credential-store=file", "--issuer=https://issuer.test", "--client-id=client", "--audience=api", "--no-browser"})
		if !errors.Is(err, stop) {
			t.Fatalf("login = %v", err)
		}
		assertPrivateDir(t, work.ConfigDir)
		if _, err := savedConnection(work, "example.test:443"); err == nil || !strings.Contains(err.Error(), "mecatui --profile work login example.test:443") {
			t.Fatalf("saved connection = %v", err)
		}
	})

	t.Run("saved targets and logout stay in their profile", func(t *testing.T) {
		const defaultTarget, workTarget = "default-only.example:443", "work-only.example:443"
		defaultPaths := defaultOSProfilePaths()
		defaultRoot := defaultPaths.ClientAuthDir()
		plantSavedTarget(t, defaultRoot, defaultTarget)
		plantSavedTarget(t, work.ClientAuthDir(), workTarget)
		e.takeSnapshot(t)

		// Positive control: each registry lists its own target.
		if got := savedTargetNames(t, defaultRoot); !slices.Equal(got, []string{defaultTarget}) {
			t.Fatalf("default targets = %v", got)
		}
		if got := savedTargetNames(t, work.ClientAuthDir()); !slices.Equal(got, []string{workTarget}) {
			t.Fatalf("work targets = %v, want only %s", got, workTarget)
		}
		if _, err := savedConnection(defaultPaths, defaultTarget); err != nil {
			t.Fatalf("default registry lost its own target: %v", err)
		}
		if _, err := savedConnection(work, workTarget); err != nil {
			t.Fatalf("work registry lost its own target: %v", err)
		}
		if _, err := savedConnection(work, defaultTarget); err == nil || !strings.Contains(err.Error(), "mecatui --profile work login "+defaultTarget) {
			t.Fatalf("work profile resolved the default profile's target: %v", err)
		}

		// A fresh profile's logout must create nothing and leave the default registry alone.
		fresh := profileSelection{Profile: "fresh", ProfileSet: true}
		if err := runRemoteLogout(fresh, defaultTarget, nil); err != nil {
			t.Fatal(err)
		}
		assertNotExist(t, mustProfilePaths(t, fresh).ConfigDir)

		if err := runRemoteLogout(workSelection(), workTarget, nil); err != nil {
			t.Fatal(err)
		}
		if got := savedTargetNames(t, work.ClientAuthDir()); len(got) != 0 {
			t.Fatalf("work targets after logout = %v", got)
		}
		if got := savedTargetNames(t, defaultRoot); !slices.Equal(got, []string{defaultTarget}) {
			t.Fatalf("logout under --profile work changed the default registry: %v", got)
		}
		e.assertPoisonUntouched(t)
	})

	t.Run("trailing profile selectors on login and logout", func(t *testing.T) {
		trailing := mustProfilePaths(t, profileSelection{Profile: "trailing", ProfileSet: true})
		const target = "trailing.example:443"
		sel, err := clientauth.ResolveCredentialStore(t.Context(), trailing.ClientAuthDir(), credentialbackend.ModeFile)
		if err != nil {
			t.Fatal(err)
		}
		store, err := clientauth.OpenCredentialStore(t.Context(), trailing.ClientAuthDir(), sel.Backend)
		if err != nil {
			t.Fatal(err)
		}
		_ = store.Close()
		plantSavedTarget(t, trailing.ClientAuthDir(), target)

		// Trailing --profile on login routes to the profile root, and a value-taking
		// flag (--client-id --profile) is parsed as the flag's value, not a selector.
		oldExec := executeRemoteLogin
		t.Cleanup(func() { executeRemoteLogin = oldExec })
		stop := errors.New("stop before OAuth")
		var gotRoot, gotClientID string
		executeRemoteLogin = func(_ context.Context, root string, conn clientauth.Connection, _ bool, _ credentialbackend.Mode) error {
			gotRoot, gotClientID = root, conn.Identity.ClientID
			return stop
		}
		err = runRemoteLogin(profileSelection{}, target, []string{"--credential-store=file", "--issuer=https://issuer.test", "--client-id", "--profile", "--audience=api", "--no-browser", "--profile", "trailing"})
		if !errors.Is(err, stop) || gotRoot != trailing.ClientAuthDir() || gotClientID != "--profile" {
			t.Fatalf("login trailing = %v, root = %q (want %q), clientID = %q", err, gotRoot, trailing.ClientAuthDir(), gotClientID)
		}

		// Leading + trailing duplicate --profile fails cleanly on both login and logout.
		if err := runRemoteLogin(workSelection(), target, []string{"--profile", "trailing"}); err == nil || !strings.Contains(err.Error(), "--profile") {
			t.Fatalf("login duplicate = %v", err)
		}
		if err := runRemoteLogout(workSelection(), target, []string{"--profile", "trailing"}); err == nil || !strings.Contains(err.Error(), "--profile") {
			t.Fatalf("logout duplicate = %v", err)
		}

		// Trailing --profile on logout removes only the trailing profile's target.
		if err := runRemoteLogout(profileSelection{}, target, []string{"--profile", "trailing"}); err != nil {
			t.Fatalf("logout trailing = %v", err)
		}
		if got := savedTargetNames(t, trailing.ClientAuthDir()); len(got) != 0 {
			t.Fatalf("trailing targets after logout = %v", got)
		}
		e.assertPoisonUntouched(t)
	})
	e.assertPoisonUntouched(t)
}

func plantSavedTarget(t *testing.T, root, target string) {
	t.Helper()
	registry, err := clientauth.OpenRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = registry.Upsert(clientauth.Connection{Identity: clientauth.Identity{
		Target: target, Issuer: "https://issuer.example", ClientID: "client", Audience: "audience",
		RedirectURI: "http://127.0.0.1:19876/oauth/callback", Scopes: []string{"openid"},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func savedTargetNames(t *testing.T, root string) []string {
	t.Helper()
	targets, err := (savedConnectController{root: root}).ListConnectTargets(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, target := range targets {
		names = append(names, target.Target)
	}
	return names
}

func TestProfileWiringClientSettingsAndThemesStayGlobal(t *testing.T) {
	e := newProfileWiringEnv(t)
	cfg := profileRunConfig(t, "--profile", "work", "--workspace", canonicalTempDir(t))
	settings, err := readClientSettings()
	if err != nil || !settings.HookNotices.ShowBenign {
		t.Fatalf("global client settings = %+v, %v", settings, err)
	}
	if dirs := themeDirs(cfg.workspace, ""); len(dirs) == 0 || dirs[0] != filepath.Join(e.config, "mecatui", "themes") {
		t.Fatalf("theme dirs = %q", dirs)
	}
}

func TestProfileWiringRestartKeepsProfile(t *testing.T) {
	cfg := profileRunConfig(t, "--workspace", canonicalTempDir(t), "--profile", "work")
	base := append([]string{"mecatui"}, cfg.profile.args()...)
	var got [][]string
	var gotOpts []runOptions
	run := func(argv []string, opts runOptions) error {
		got = append(got, argv)
		gotOpts = append(gotOpts, opts)
		return nil
	}
	ops := defaultConnectRestartOps(cfg.paths())
	ops.run = run
	if err := restartFromConnectIntentWith(base, ui.ConnectRestartIntent{Target: "h.example:443", Action: ui.ConnectSaved}, restartTransport{}, ops); err != nil {
		t.Fatal(err)
	}
	if err := restartFromConnectIntentWith(base, ui.ConnectRestartIntent{Action: ui.AddTarget}, restartTransport{}, ops); err != nil {
		t.Fatal(err)
	}
	for _, argv := range got {
		if res := resolveInvocation(argv); res.err != nil || res.profile != workSelection() {
			t.Fatalf("restart argv %q lost the profile: %+v", argv, res)
		}
	}
	if want := []string{"mecatui", "--profile=work", "connect", "h.example:443", "--tls"}; !slices.Equal(got[0], want) {
		t.Fatalf("restart argv = %q, want %q", got[0], want)
	}
	if want := "Add a target with mecatui --profile work login ADDRESS, then select it here."; gotOpts[1].connectError != want {
		t.Fatalf("AddTarget hint = %q, want %q", gotOpts[1].connectError, want)
	}
	// Remote dial config also carries the profile's login command prefix.
	remoteCfg := profileRunConfig(t, "--profile", "work", "connect", "remote.example:443", "--anonymous", "--tls")
	_, dial, cleanup, err := resolveRemoteTransport(t.Context(), remoteCfg, func() {})
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if want := "mecatui --profile work login"; dial.LoginCommand != want {
		t.Fatalf("dial.LoginCommand = %q, want %q", dial.LoginCommand, want)
	}
}

func TestProfileWiringMainUIAndDisconnectedRecovery(t *testing.T) {
	t.Run("runWithOptions wires --profile into ui.Deps", func(t *testing.T) {
		isolatedEmbeddedTestStorage(t)
		service := &startupCompatibilityServer{major: 2}
		target := startStartupCompatibilityServer(t, service)

		ran := false
		var rendered string
		err := runWithOptions([]string{"mecatui", "--profile", "work", "connect", target, "--anonymous"}, runOptions{
			runProgram: func(_ context.Context, model ui.Model) (tea.Model, error) {
				ran = true
				batch, ok := model.Init()().(tea.BatchMsg)
				if !ok || len(batch) < 3 {
					t.Fatalf("Init = %T (len %d), want batch with status-line listener", batch, len(batch))
				}
				updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
				m := updated.(ui.Model)
				// Last leaf of Init() is statusLineWaitCmd; WindowSizeMsg submitted
				// the initial Input so it returns immediately with the rendered header.
				msg := batch[len(batch)-1]()
				updated, _ = m.Update(msg)
				m = updated.(ui.Model)
				rendered = m.View().Content
				return m, nil
			},
		})
		if err != nil || !ran {
			t.Fatalf("runWithOptions err=%v ran=%v", err, ran)
		}
		if !strings.Contains(rendered, "mecatui [work]") {
			t.Fatalf("rendered UI missing profile badge %q:\n%s", "mecatui [work]", rendered)
		}
	})

	t.Run("runDisconnectedRecovery wires profile into ui.Deps", func(t *testing.T) {
		paths, err := resolveForTest(selOf(t, "profile", "work"), nil)
		if err != nil {
			t.Fatal(err)
		}
		renderer, err := customization.NewTitleRenderer(customization.DefaultTitleTemplate())
		if err != nil {
			t.Fatal(err)
		}
		var titleBuf bytes.Buffer
		title := newTerminalTitleController(&titleBuf, true, renderer)

		ran := false
		err = runDisconnectedRecovery(
			context.Background(),
			[]string{"mecatui", "--profile", "work"},
			paths,
			theme.New("aztec", theme.AztecPalette()),
			false,
			title,
			runOptions{
				runProgram: func(_ context.Context, model ui.Model) (tea.Model, error) {
					ran = true
					_ = model.View()
					if _, werr := title.Write([]byte("frame")); werr != nil {
						return model, werr
					}
					return model, nil
				},
			},
		)
		if err != nil || !ran {
			t.Fatalf("runDisconnectedRecovery err=%v ran=%v", err, ran)
		}
		if !strings.Contains(titleBuf.String(), "mecatui [work]") {
			t.Fatalf("disconnected recovery terminal title = %q, want %q", titleBuf.String(), "mecatui [work]")
		}
	})
}

// rootTree records every file and directory under the fake root except the
// profiles/ subtrees and the deliberately host-global state (product-metrics
// markers, the ToolHive connection, and the microVM manager under
// <data>/mecatl), so a run that strays anywhere outside its own profile
// (config, state, data, or HOME) is visible.
func (e *profileWiringEnv) rootTree(t *testing.T) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(e.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir() && (d.Name() == "profiles" || d.Name() == "toolhive" || path == filepath.Join(e.data, "mecatl")):
			return filepath.SkipDir
		case d.Name() == "telemetry-id" || d.Name() == "first-value-recorded":
			return nil
		case d.IsDir():
			tree[path] = "dir"
			return nil
		}
		body, err := os.ReadFile(path)
		tree[path] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestProfileWiringRunWithOptionsUsesOnlyProfileTree(t *testing.T) {
	e := newProfileWiringEnv(t)
	shortEmbeddedRuntimeDir(t)
	work := mustProfilePaths(t, workSelection())
	const defaultTarget, workTarget = "default-only.example:443", "work-only.example:443"
	plantSavedTarget(t, defaultOSProfilePaths().ClientAuthDir(), defaultTarget)
	plantSavedTarget(t, work.ClientAuthDir(), workTarget)
	e.takeSnapshot(t)
	before := e.rootTree(t)

	var deps ui.Deps
	var ran bool
	err := runWithOptions(
		[]string{"mecatui", "--profile", "work", "--mock", "--workspace", canonicalTempDir(t), "--toolhive-llm=false", "--product-metrics=false"},
		runOptions{
			uiDepsReady: func(d ui.Deps) { deps = d },
			runProgram: func(_ context.Context, m ui.Model) (tea.Model, error) {
				ran = true
				return m, nil
			},
		})
	if err != nil || !ran {
		t.Fatalf("runWithOptions = %v (program ran: %v)", err, ran)
	}

	// The non-quiet diagnostics log lives in the profile's state dir.
	if body, err := os.ReadFile(filepath.Join(work.StateDir, "mecatui.log")); err != nil || len(body) == 0 {
		t.Fatalf("profile mecatui.log = %d bytes, %v; want non-empty", len(body), err)
	}
	if body, err := os.ReadFile(filepath.Join(e.state, "mecatl", "mecatui.log")); err != nil || string(body) != "poison\n" {
		t.Fatalf("default mecatui.log = %q, %v", body, err)
	}

	// The model selection store is the profile's models.yaml.
	sel := client.ModelSelection{ProviderID: "openai", ModelID: "gpt-5"}
	store, ok := deps.SelectionStore.(*selectionStore)
	if !ok || store.path != filepath.Join(work.StateDir, "models.yaml") {
		t.Fatalf("selection store = %#v, want models.yaml in %q", deps.SelectionStore, work.StateDir)
	}
	if got := store.Load(deps.Workspace); got != (client.ModelSelection{}) {
		t.Fatalf("selection store loaded the default profile's selection: %+v", got)
	}
	if err := deps.SelectionStore.Save(deps.Workspace, sel); err != nil {
		t.Fatal(err)
	}
	if got := store.Load(deps.Workspace); got != sel {
		t.Fatalf("selection round trip = %+v", got)
	}
	if body, err := os.ReadFile(filepath.Join(work.StateDir, "models.yaml")); err != nil || !strings.Contains(string(body), "gpt-5") {
		t.Fatalf("profile models.yaml = %q, %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(e.state, "mecatui", "models.yaml")); err != nil || string(body) != poisonModels {
		t.Fatalf("default models.yaml = %q, %v", body, err)
	}

	// The /connect controller lists the profile's saved targets only.
	connect, ok := deps.Connect.(savedConnectController)
	if !ok || connect.root != work.ClientAuthDir() {
		t.Fatalf("connect controller = %#v, want root %q", deps.Connect, work.ClientAuthDir())
	}
	if want := "mecatui --profile work login"; deps.ConnectLoginCommand != want {
		t.Fatalf("deps.ConnectLoginCommand = %q, want %q", deps.ConnectLoginCommand, want)
	}
	if got := savedTargetNames(t, connect.root); !slices.Equal(got, []string{workTarget}) {
		t.Fatalf("connect targets = %v, want only %s", got, workTarget)
	}

	e.assertPoisonUntouched(t)
	// Only the profile tree may differ from the pre-run whole-root snapshot.
	after := e.rootTree(t)
	for path, body := range before {
		if got, ok := after[path]; !ok || got != body {
			t.Errorf("%s changed or was removed by a --profile run", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s was created outside the profile tree", path)
		}
	}
}

// oidcProviderInput answers `providers add` for a gateway with OIDC auth and
// public trust on both sides.
func oidcProviderInput(t *testing.T) func(context.Context, string) (string, error) {
	return providerInput(t, "https://gateway.example", "1", "gateway-model", "2",
		"https://issuer.example", "client-id", "openid", "", "1", "1")
}

func addOIDCProvider(t *testing.T, paths profilePaths) string {
	t.Helper()
	commands := newProviderCommands(paths)
	commands.terminal.readField = oidcProviderInput(t)
	res := invocationResolution{mode: modeProviderAdd, providerName: "gateway", remaining: []string{"--no-login"}}
	if err := commands.runAdd(context.Background(), res, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(paths.SettingsPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestProfileWiringProviderOIDCStateDir(t *testing.T) {
	e := newProfileWiringEnv(t)

	t.Run("named profile", func(t *testing.T) {
		work := mustProfilePaths(t, workSelection())
		settings := addOIDCProvider(t, work)
		if want := filepath.Join(work.StateDir, "provider-oidc"); !strings.Contains(settings, want) {
			t.Fatalf("settings.yaml lacks the profile provider-oidc dir %q:\n%s", want, settings)
		}
		if strings.Contains(settings, filepath.Join(e.state, "mecatl", "provider-oidc")) {
			t.Fatalf("settings.yaml persisted the default provider-oidc dir:\n%s", settings)
		}
	})

	t.Run("symlinked and real state dirs persist one canonical path", func(t *testing.T) {
		base := canonicalTempDir(t)
		realDir := filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// Two profiles (distinct config dirs) share one state dir spelled two ways;
		// the state dir does not exist yet, so only its ancestor is a symlink.
		triple := func(name, stateSpelling string) profilePaths {
			return mustProfilePaths(t, profileSelection{
				ConfigDir: filepath.Join(base, name, "config"), StateDir: filepath.Join(stateSpelling, "shared", "state"), DataDir: filepath.Join(base, name, "data"),
				ConfigDirSet: true, StateDirSet: true, DataDirSet: true,
			})
		}
		viaLink, viaReal := triple("a", link), triple("b", realDir)
		want := filepath.Join(realDir, "shared", "state", "provider-oidc")
		if viaLink.StateDir != viaReal.StateDir || viaLink.ProviderOIDCDir() != want {
			t.Fatalf("state dir spellings differ: %q vs %q (want provider-oidc %q)", viaLink.StateDir, viaReal.StateDir, want)
		}
		for name, paths := range map[string]profilePaths{"symlinked": viaLink, "real": viaReal} {
			settings := addOIDCProvider(t, paths)
			if !strings.Contains(settings, want) || strings.Contains(settings, link) {
				t.Errorf("%s spelling did not persist the canonical path %q:\n%s", name, want, settings)
			}
		}
	})
	e.assertPoisonUntouched(t)
}

func TestProfileWiringHelpIgnoresInvalidProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	before := e.rootTree(t)
	for _, argv := range [][]string{
		{"--help"}, {"--help-all"}, {"--help-flags"},
		{"sessions", "--help"},
		{"connect", "--help"}, {"connect", "h.example:443", "--help"},
		{"login", "--help"}, {"login", "h.example:443", "--help"},
		{"logout", "--help"}, {"logout", "h.example:443", "--help"},
		{"providers", "setup", "--help"}, {"providers", "status", "--help"},
	} {
		for _, spelling := range []string{"env", "leading flag"} {
			t.Run(spelling+"/"+strings.Join(argv, " "), func(t *testing.T) {
				args := append([]string{"mecatui"}, argv...)
				if spelling == "env" {
					t.Setenv(envProfile, "Bad")
				} else {
					args = append([]string{"mecatui", "--profile", "Bad"}, argv...)
				}
				if err := runWithOptions(args, runOptions{}); !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("runWithOptions(%q) = %v, want flag.ErrHelp without a profile error", args, err)
				}
				if after := e.rootTree(t); !maps.Equal(after, before) {
					t.Fatalf("help touched the fake XDG tree: %v", slices.Sorted(maps.Keys(after)))
				}
			})
		}
	}
	// Positive control: the same invalid profile is rejected once a command runs.
	t.Setenv(envProfile, "Bad")
	if err := runWithOptions([]string{"mecatui", "providers", "status"}, runOptions{}); err == nil || !strings.Contains(err.Error(), "invalid profile name") {
		t.Fatalf("providers status with a bad profile = %v", err)
	}
}

func TestProfileWiringEnvOnlyProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	ws := canonicalTempDir(t)
	work := mustProfilePaths(t, workSelection())
	writeProfileTestFile(t, work.SettingsPath(), "command_runner:\n  shell: /profile/sh\nposture: trusted\n")
	writeProfileTestFile(t, work.AuthPath(), "providers:\n  openai:\n    api_key: profile-key\n")

	// Positive control without the env: the default profile reads the poison.
	if def := profileRunConfig(t, "--workspace", ws); def.shell != "/poison/sh" || def.openAIKey != "poison-key" {
		t.Fatalf("default profile shell=%q key=%q", def.shell, def.openAIKey)
	}

	t.Setenv(envProfile, "work")
	res := resolveInvocation([]string{"mecatui", "--workspace", ws})
	if res.err != nil || res.profile.any() {
		t.Fatalf("resolution = %+v; the env-only seam must not appear as a CLI selector", res)
	}
	cfg, err := parseRunConfig(res)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateRunConfig(cfg); err != nil {
		t.Fatalf("validateRunConfig: %v", err)
	}
	if cfg.shell != "/profile/sh" || cfg.openAIKey != "profile-key" || embeddedAuthoritativePosture(cfg) != app.PostureTrusted {
		t.Fatalf("env-only profile read the wrong tree: shell=%q key=%q posture=%v", cfg.shell, cfg.openAIKey, embeddedAuthoritativePosture(cfg))
	}
	composition := embeddedConfig(cfg, nil)
	slug := strings.ReplaceAll(ws, string(filepath.Separator), "-")
	if composition.ConfigDir != work.ConfigDir ||
		composition.StoreDir != filepath.Join(work.StateDir, "sessions", slug) ||
		composition.MemoryDir != filepath.Join(work.DataDir, "memory", slug) {
		t.Fatalf("embedded config = ConfigDir %q StoreDir %q MemoryDir %q", composition.ConfigDir, composition.StoreDir, composition.MemoryDir)
	}
	if cfg.paths().DiagLogPath() != filepath.Join(work.StateDir, "mecatui.log") {
		t.Fatalf("diagnostics log = %q", cfg.paths().DiagLogPath())
	}
	e.assertPoisonUntouched(t)
}
