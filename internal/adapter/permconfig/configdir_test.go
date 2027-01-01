package permconfig

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/privatefile"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

func poisonedXDGEnv(poison string) xdgconfig.ResolveEnv {
	return xdgconfig.ResolveEnv{
		Getenv: func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return filepath.Join(poison, "xdg")
			}
			return ""
		},
		UserHomeDir: func() (string, error) { return filepath.Join(poison, "home"), nil },
		ReadFile:    os.ReadFile,
	}
}

func TestUserSettingsRelPathIsBuiltFromLeafConstant(t *testing.T) {
	if want := "mecatl/" + SettingsFileName; UserSettingsRelPath != want {
		t.Errorf("UserSettingsRelPath = %q, want %q", UserSettingsRelPath, want)
	}
}

func TestResolverReadsSettingsThroughMecatlConfigDir(t *testing.T) {
	poison := t.TempDir()
	poisonDir := filepath.Join(poison, "xdg", "mecatl")
	if err := os.MkdirAll(poisonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poisonDir, SettingsFileName), []byte("posture: yolo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := t.TempDir()
	if err := os.WriteFile(filepath.Join(profile, SettingsFileName), []byte("posture: strict\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Conventional: true}

	env := poisonedXDGEnv(poison)
	if got := newWithEnv(opts, env).OperatorPosture(); got != "yolo" {
		t.Errorf("default posture = %q, want yolo from <xdg>/mecatl/settings.yaml (exact path preserved)", got)
	}
	env.ConfigDir = profile
	if got := newWithEnv(opts, env).OperatorPosture(); got != "strict" {
		t.Errorf("profile posture = %q, want strict from <ConfigDir>/settings.yaml (poisoned XDG ignored)", got)
	}
}

func TestResolverSkipsUserSettingsWithoutMecatlConfigDir(t *testing.T) {
	var reads []string
	env := fakeEnv()
	env.ReadFile = func(path string) ([]byte, error) {
		reads = append(reads, path)
		return []byte("posture: yolo\n"), nil
	}
	if got := newWithEnv(Options{Conventional: true}, env).OperatorPosture(); got != "" {
		t.Errorf("posture = %q, want none", got)
	}
	if len(reads) != 0 {
		t.Errorf("read user files without a config dir: %v", reads)
	}
}

func settingsUpdaters(env xdgconfig.ResolveEnv) map[string]func(path string) (privatefile.CommitState, error) {
	definition := ProviderDefinition{BaseURL: "https://custom.example/v1", DefaultModel: "m", APIFlavor: "openai-responses", Auth: ProviderAuth{Method: "none"}}
	return map[string]func(string) (privatefile.CommitState, error){
		"UpdateDefaults": func(path string) (privatefile.CommitState, error) {
			return UpdateDefaultsWithEnv(context.Background(), env, path, DefaultUpdate{Provider: "openai", Model: "gpt"})
		},
		"UpdateProviderMap": func(path string) (privatefile.CommitState, error) {
			return UpdateProviderMapWithEnv(context.Background(), env, path, ProviderMapUpdate{Provider: "custom", Definition: &definition})
		},
	}
}

func TestSettingsUpdatersCreateFreshProfileDirectory(t *testing.T) {
	if !privatefile.Supported() {
		t.Skip("private-file updates are unsupported on this platform")
	}
	for name := range settingsUpdaters(xdgconfig.ResolveEnv{}) {
		t.Run(name, func(t *testing.T) {
			poison, base := t.TempDir(), t.TempDir()
			env := poisonedXDGEnv(poison)
			profile := filepath.Join(base, "mecatl", "profiles", "fresh")
			env.ConfigDir = profile
			path := filepath.Join(profile, SettingsFileName)

			state, err := settingsUpdaters(env)[name](path)
			if state != privatefile.CommitDurable || err != nil {
				t.Fatalf("%s = %s, %v", name, state, err)
			}
			for _, dir := range []string{filepath.Join(base, "mecatl"), filepath.Join(base, "mecatl", "profiles"), profile} {
				if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
					t.Errorf("%s: %v, %v; want 0700", dir, info, err)
				}
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("settings.yaml: %v, %v; want 0600", info, err)
			}
			if entries, err := os.ReadDir(poison); err != nil || len(entries) != 0 {
				t.Errorf("poisoned XDG/home touched: %v %v", entries, err)
			}
		})
	}
}

func TestSettingsUpdatersFailClosedWithoutConfigDir(t *testing.T) {
	if !privatefile.Supported() {
		t.Skip("private-file updates are unsupported on this platform")
	}
	env := fakeEnv()
	cwd := t.TempDir()
	t.Chdir(cwd)
	for name, update := range settingsUpdaters(env) {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{filepath.Join("mecatl", SettingsFileName), filepath.Join(t.TempDir(), SettingsFileName)} {
				if state, err := update(path); state != privatefile.CommitNotApplied || !errors.Is(err, errConfigDirUnavailable) {
					t.Fatalf("%s(%q) = %s, %v; want errConfigDirUnavailable", name, path, state, err)
				}
			}
		})
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("relative path was written: %v %v", entries, err)
	}
}

func TestSettingsUpdatersRejectSymlinkedProfileComponents(t *testing.T) {
	if !privatefile.Supported() {
		t.Skip("private-file updates are unsupported on this platform")
	}
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, link, target string }{
		{"dangling intermediate level", "mecatl/profiles", filepath.Join(outside, "gone")},
		{"dangling profile directory", "mecatl/profiles/fresh", filepath.Join(outside, "gone")},
		{"profile directory aliasing a private directory", "mecatl/profiles/fresh", outside},
	}
	for name := range settingsUpdaters(xdgconfig.ResolveEnv{}) {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				base := t.TempDir()
				if err := os.MkdirAll(filepath.Join(base, filepath.Dir(tc.link)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(tc.target, filepath.Join(base, tc.link)); err != nil {
					t.Fatal(err)
				}
				env := fakeEnv()
				env.ConfigDir = filepath.Join(base, "mecatl", "profiles", "fresh")
				if state, err := settingsUpdaters(env)[name](filepath.Join(env.ConfigDir, SettingsFileName)); state != privatefile.CommitNotApplied || err == nil {
					t.Fatalf("update through symlink = %s, %v", state, err)
				}
				if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
					t.Fatalf("write escaped: %v %v", entries, err)
				}
			})
		}
	}

	t.Run("symlinked settings.yaml", func(t *testing.T) {
		env := fakeEnv()
		env.ConfigDir = filepath.Join(t.TempDir(), "mecatl", "profiles", "fresh")
		path := filepath.Join(env.ConfigDir, SettingsFileName)
		if _, err := settingsUpdaters(env)["UpdateDefaults"](path); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(env.ConfigDir, "real.yaml")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		for name, update := range settingsUpdaters(env) {
			if state, err := update(path); state != privatefile.CommitNotApplied || err == nil {
				t.Errorf("%s through symlinked leaf = %s, %v", name, state, err)
			}
		}
	})
}
