package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
)

// chatGPTHome isolates HOME/XDG and profile selectors with no API keys and no
// auth.yaml. It plants a ChatGPT registration at the conventional root only
// when enroll is set, returning the default mecatl config directory.
func chatGPTHome(t *testing.T, enroll bool) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, name := range []string{envProfile, envConfigDir, envStateDir, envDataDir} {
		t.Setenv(name, "")
	}
	settings, _ := followupHome(t, "{}\n", "")
	configDir := filepath.Dir(settings)
	if enroll {
		chatgpttest.PlantRegistration(t, filepath.Join(configDir, "chatgpt"))
	}
	return configDir
}

func TestChatGPTOnlyUserStartsEmbeddedMecatui(t *testing.T) {
	chatGPTHome(t, true)
	cfg, err := parseFlags([]string{"--workspace", "/abs"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.providerKeys.Any() {
		t.Fatal("a ChatGPT registration counted as an API-key credential")
	}
	if cfg.providerKeys.AuthFileWarning != "" {
		t.Fatalf("spurious missing auth.yaml warning for a ChatGPT-only user: %q", cfg.providerKeys.AuthFileWarning)
	}
	if err := validateEmbeddedProvider(cfg); err != nil {
		t.Fatalf("validateEmbeddedProvider: %v", err)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	embedded := embeddedConfig(cfg, port.NopDiagnostics{})
	if embedded.ChatGPTRoot == "" || !app.ChatGPTAvailable(embedded) {
		t.Fatalf("embeddedConfig ChatGPTRoot = %q (available=%v), want enrolled ChatGPT root", embedded.ChatGPTRoot, app.ChatGPTAvailable(embedded))
	}
}

func TestUnenrolledChatGPTDoesNotSatisfyEmbeddedProvider(t *testing.T) {
	chatGPTHome(t, false)
	cfg, err := parseFlags([]string{"--workspace", "/abs"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !strings.Contains(cfg.providerKeys.AuthFileWarning, "file not found and no provider credentials") {
		t.Fatalf("missing auth.yaml warning was suppressed without a registration: %q", cfg.providerKeys.AuthFileWarning)
	}
	if err := validateEmbeddedProvider(cfg); err == nil || !strings.Contains(err.Error(), "no LLM provider configured") {
		t.Fatalf("validateEmbeddedProvider = %v, want no-provider error", err)
	}
}

func TestProvidersSetDefaultResolvesChatGPT(t *testing.T) {
	chatGPTHome(t, true)
	provider, model, err := resolveProviderDefaultWithContext(context.Background(), defaultOSProfilePaths(), "chatgpt", "gpt-5.4")
	if err != nil || provider != "chatgpt" || model != "gpt-5.4" {
		t.Fatalf("resolveProviderDefaultWithContext = %q, %q, %v", provider, model, err)
	}

	chatGPTHome(t, false)
	if _, _, err := resolveProviderDefaultWithContext(context.Background(), defaultOSProfilePaths(), "chatgpt", "gpt-5.4"); err == nil {
		t.Fatal("chatgpt resolved as a deployment default without a registration")
	}
}

func TestChatGPTProfileIsolation(t *testing.T) {
	// Poison the default profile with an active ChatGPT registration (no API keys,
	// no auth.yaml, no custom providers).
	defaultConfigDir := chatGPTHome(t, true)
	ws := canonicalTempDir(t)

	// Positive control: the default profile sees its ChatGPT registration.
	defCfg := profileRunConfig(t, "--workspace", ws)
	if err := defCfg.validate(); err != nil {
		t.Fatalf("default profile validate: %v", err)
	}
	defEmbedded := embeddedConfig(defCfg, port.NopDiagnostics{})
	if want := filepath.Join(defaultConfigDir, "chatgpt"); defEmbedded.ChatGPTRoot != want || !app.ChatGPTAvailable(defEmbedded) {
		t.Fatalf("default embedded ChatGPTRoot = %q (available=%v), want %q", defEmbedded.ChatGPTRoot, app.ChatGPTAvailable(defEmbedded), want)
	}

	work := mustProfilePaths(t, workSelection())
	customBase := filepath.Join(canonicalTempDir(t), "custom")
	customSel := profileSelection{
		ConfigDir: filepath.Join(customBase, "config"), ConfigDirSet: true,
		StateDir: filepath.Join(customBase, "state"), StateDirSet: true,
		DataDir: filepath.Join(customBase, "data"), DataDirSet: true,
	}
	custom := mustProfilePaths(t, customSel)

	for _, tc := range []struct {
		name      string
		paths     profilePaths
		argv      []string
		setupHint string
	}{
		{
			name:      "named profile",
			paths:     work,
			argv:      []string{"--profile", "work", "--workspace", ws},
			setupHint: "`mecatui --profile work providers setup`",
		},
		{
			name:      "custom dir triple",
			paths:     custom,
			argv:      []string{"--config-dir", custom.ConfigDir, "--state-dir", custom.StateDir, "--data-dir", custom.DataDir, "--workspace", ws},
			setupHint: "`" + custom.ProvidersCommand("setup") + "`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantRoot := filepath.Join(tc.paths.ConfigDir, "chatgpt")

			// Before enrolling in this profile, the default profile's ChatGPT
			// registration must not leak across, and passive checks create nothing.
			cfg := profileRunConfig(t, tc.argv...)
			if !strings.Contains(cfg.providerKeys.AuthFileWarning, tc.paths.AuthPath()) {
				t.Fatalf("AuthFileWarning = %q, want warning naming %q", cfg.providerKeys.AuthFileWarning, tc.paths.AuthPath())
			}
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), tc.setupHint) {
				t.Fatalf("unenrolled validate = %v, want profile-scoped setup hint %s", err, tc.setupHint)
			}
			if embedded := embeddedConfig(cfg, port.NopDiagnostics{}); embedded.ChatGPTRoot != wantRoot || app.ChatGPTAvailable(embedded) {
				t.Fatalf("unenrolled embedded ChatGPTRoot = %q (available=%v), want unavailable %q", embedded.ChatGPTRoot, app.ChatGPTAvailable(embedded), wantRoot)
			}
			if _, _, err := resolveProviderDefaultWithContext(context.Background(), tc.paths, "chatgpt", "gpt-5.4"); err == nil {
				t.Fatal("unenrolled profile resolved chatgpt default from poisoned default profile")
			}
			assertNotExist(t, tc.paths.ConfigDir)

			// Once enrolled inside this profile's ConfigDir, startup and set-default
			// succeed using the profile's own ChatGPTRoot.
			chatgpttest.PlantRegistration(t, wantRoot)
			cfg = profileRunConfig(t, tc.argv...)
			if cfg.providerKeys.AuthFileWarning != "" {
				t.Fatalf("spurious auth.yaml warning for enrolled profile: %q", cfg.providerKeys.AuthFileWarning)
			}
			if err := cfg.validate(); err != nil {
				t.Fatalf("enrolled profile validate: %v", err)
			}
			embedded := embeddedConfig(cfg, port.NopDiagnostics{})
			if embedded.ConfigDir != tc.paths.ConfigDir || embedded.ChatGPTRoot != wantRoot || !app.ChatGPTAvailable(embedded) {
				t.Fatalf("enrolled embedded ConfigDir=%q ChatGPTRoot=%q (available=%v), want %q / %q",
					embedded.ConfigDir, embedded.ChatGPTRoot, app.ChatGPTAvailable(embedded), tc.paths.ConfigDir, wantRoot)
			}
			provider, model, err := resolveProviderDefaultWithContext(context.Background(), tc.paths, "chatgpt", "gpt-5.4")
			if err != nil || provider != "chatgpt" || model != "gpt-5.4" {
				t.Fatalf("enrolled resolveProviderDefaultWithContext = %q, %q, %v", provider, model, err)
			}
		})
	}
}
