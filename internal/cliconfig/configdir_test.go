package cliconfig

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
	"github.com/stacklok/mecatl/internal/app"
)

const poisonProviderSettings = `
command_runner:
  shell: /poison/sh
providers:
  poison-gateway:
    base_url: https://poison.example
    default_model: poison-model
    api_flavor: openai-responses
`

func writeConfigFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// profileEnv poisons the ambient $XDG_CONFIG_HOME/mecatl (auth.yaml and
// settings.yaml) and returns an OSEnv-backed environment whose ConfigDir
// selects a separate profile directory, plus the ambient poisoned dir.
func profileEnv(t *testing.T, auth, settings string) (env xdgconfig.ResolveEnv, profile, poisoned string) {
	t.Helper()
	clearProviderEnv(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	poisoned = filepath.Join(xdg, "mecatl")
	writeConfigFile(t, poisoned, "auth.yaml", "providers:\n  anthropic:\n    api_key: sk-ant-poison\n")
	writeConfigFile(t, poisoned, "settings.yaml", poisonProviderSettings)

	profile = filepath.Join(t.TempDir(), "profile")
	writeConfigFile(t, profile, "auth.yaml", auth)
	writeConfigFile(t, profile, "settings.yaml", settings)
	env = xdgconfig.OSEnv
	env.ConfigDir = profile
	return env, profile, poisoned
}

func TestProviderFlagsSetEnvRoutesAuthFileToConfigDir(t *testing.T) {
	env, profile, poisoned := profileEnv(t, "providers:\n  anthropic:\n    api_key: sk-ant-profile\n", "{}\n")
	newFlags := func() *ProviderFlags {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		pf := RegisterProviderFlags(fs, ProviderFlagHelp{})
		if err := fs.Parse(nil); err != nil {
			t.Fatal(err)
		}
		return pf
	}

	// Control: without SetEnv the ambient auth.yaml is the conventional file.
	if path, explicit := newFlags().AuthFilePath(); path != filepath.Join(poisoned, "auth.yaml") || explicit {
		t.Fatalf("unbound AuthFilePath = %q (explicit=%v), want the ambient auth.yaml", path, explicit)
	}

	pf := newFlags()
	pf.SetEnv(env)
	want := filepath.Join(profile, "auth.yaml")
	if path, explicit := pf.AuthFilePath(); path != want || explicit {
		t.Errorf("AuthFilePath = %q (explicit=%v), want %q", path, explicit, want)
	}
	if path, explicit := NewCredentialSource(pf, ResolvedCredentials{}).AuthFilePath(); path != want || explicit {
		t.Errorf("NewCredentialSource path = %q (explicit=%v), want %q", path, explicit, want)
	}
	keys := pf.Resolve()
	if keys.Anthropic != "sk-ant-profile" || keys.AuthFileWarning != "" {
		t.Errorf("Resolve read the wrong auth.yaml (warning=%q)", keys.AuthFileWarning)
	}
	if path, _ := keys.source.AuthFilePath(); path != want {
		t.Errorf("resolved credential source path = %q, want %q", path, want)
	}
	var cfg app.Config
	pf.Apply(&cfg)
	if cfg.AnthropicKey != "sk-ant-profile" {
		t.Error("Apply did not project the profile auth.yaml credential")
	}
}

func TestHasOperatorProviderDefinitionsWithEnvUsesConfigDir(t *testing.T) {
	env, _, _ := profileEnv(t, "{}\n", "{}\n")
	if has, err := HasOperatorProviderDefinitions(true, false, nil); err != nil || !has {
		t.Fatalf("control: ambient settings must declare a provider; has=%v err=%v", has, err)
	}
	if has, err := HasOperatorProviderDefinitionsWithEnv(env, true, false, nil); err != nil || has {
		t.Fatalf("ambient providers leaked past ConfigDir; has=%v err=%v", has, err)
	}
}

func TestResolveCommandRunnerConfigWithEnvUsesConfigDir(t *testing.T) {
	env, _, _ := profileEnv(t, "{}\n", "command_runner:\n  shell: /profile/sh\n")
	if got, err := ResolveCommandRunnerConfig("/bin/sh", false, true, nil); err != nil || got != "/poison/sh" {
		t.Fatalf("control: ambient shell = %q, %v; want /poison/sh", got, err)
	}
	if got, err := ResolveCommandRunnerConfigWithEnv(env, "/bin/sh", false, true, nil); err != nil || got != "/profile/sh" {
		t.Fatalf("shell = %q, %v; want /profile/sh from ConfigDir", got, err)
	}
}
