package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
)

func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"OPENAI_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENCODE_API_KEY"} {
		t.Setenv(name, "")
	}
}

func TestMecatedThreadsChatGPTRootIntoAppConfig(t *testing.T) {
	clearProviderEnv(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	root := filepath.Join(xdg, "mecatl", "chatgpt")
	chatgpttest.PlantRegistration(t, root)

	cfg, err := parseFlags([]string{"--workspace", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.providerCredentials.Any() {
		t.Fatal("a saved ChatGPT registration counted as an API-key credential")
	}
	ac := appConfig(cfg, nil, nil, nil, nil, nil)
	if ac.ChatGPTRoot != root || !app.ChatGPTAvailable(ac) {
		t.Fatalf("app.Config.ChatGPTRoot = %q (available=%v), want %q", ac.ChatGPTRoot, app.ChatGPTAvailable(ac), root)
	}
}

// TestMecatedRelativeConfigBaseDisablesChatGPTRoot proves a relative XDG_CONFIG_HOME
// (or relative HOME fallback) leaves ChatGPT unconfigured and never breaks a
// non-ChatGPT Build.
func TestMecatedRelativeConfigBaseDisablesChatGPTRoot(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"relative XDG":  {"XDG_CONFIG_HOME": "rel", "HOME": t.TempDir()},
		"relative HOME": {"XDG_CONFIG_HOME": "", "HOME": "relhome"},
	} {
		t.Run(name, func(t *testing.T) {
			clearProviderEnv(t)
			t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
			for key, value := range env {
				t.Setenv(key, value)
			}
			cfg, err := parseFlags([]string{"--workspace", t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			ac := appConfig(cfg, nil, nil, nil, nil, nil)
			if ac.ChatGPTRoot != "" {
				t.Fatalf("app.Config.ChatGPTRoot = %q, want empty for a relative config base", ac.ChatGPTRoot)
			}
			built, err := buildIsolated(t, context.Background(), ac)
			if err != nil {
				t.Fatalf("non-ChatGPT Build with relative config base: %v", err)
			}
			built.Close()
		})
	}
}
