package authfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

// poisonedEnv models an ambient environment whose XDG base and home must never be
// consulted once an explicit ConfigDir is set.
func poisonedEnv(poison string) xdgconfig.ResolveEnv {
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

func noConfigEnv() xdgconfig.ResolveEnv {
	return xdgconfig.ResolveEnv{
		Getenv:      func(string) string { return "" },
		UserHomeDir: func() (string, error) { return "", errors.New("no home") },
		ReadFile:    os.ReadFile,
	}
}

func TestDefaultPathResolvesThroughMecatlConfigDir(t *testing.T) {
	poison := t.TempDir()
	env := poisonedEnv(poison)
	if got, want := DefaultPath(env), filepath.Join(poison, "xdg", "mecatl", "auth.yaml"); got != want {
		t.Errorf("default DefaultPath = %q, want %q", got, want)
	}
	profile := filepath.Join(t.TempDir(), "mecatl", "profiles", "work")
	env.ConfigDir = profile
	if got, want := DefaultPath(env), filepath.Join(profile, AuthFileName); got != want {
		t.Errorf("override DefaultPath = %q, want %q", got, want)
	}
	if got := DefaultPath(noConfigEnv()); got != "" {
		t.Errorf("unresolvable DefaultPath = %q, want empty", got)
	}
}

func TestLoadReadsProfileAuthFileIgnoringPoisonedXDG(t *testing.T) {
	poison := t.TempDir()
	env := poisonedEnv(poison)
	poisonDir := filepath.Join(poison, "xdg", "mecatl")
	if err := os.MkdirAll(poisonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, poisonDir, "providers:\n  openai:\n    api_key: poisoned\n", 0o600)
	profile := t.TempDir()
	writeFile(t, profile, "providers:\n  openai:\n    api_key: profile\n", 0o600)
	env.ConfigDir = profile

	file, warning := Load(DefaultPath(env), false, env, testKnownProviders)
	if warning != "" || file.APIKey("openai") != "profile" {
		t.Fatalf("Load(profile) = %q, warning %q", file.APIKey("openai"), warning)
	}
	env.ConfigDir = ""
	file, warning = Load(DefaultPath(env), false, env, testKnownProviders)
	if warning != "" || file.APIKey("openai") != "poisoned" {
		t.Fatalf("Load(default) = %q, warning %q; want the conventional XDG file", file.APIKey("openai"), warning)
	}
}

func TestUpdateAPIKeyWithEnvCreatesFreshProfileDirectory(t *testing.T) {
	if !UpdateSupported() {
		t.Skip("auth-file updates are unsupported on this platform")
	}
	poison, base := t.TempDir(), t.TempDir()
	env := poisonedEnv(poison)
	profile := filepath.Join(base, "mecatl", "profiles", "fresh")
	env.ConfigDir = profile
	path := DefaultPath(env)
	key := "sk-fresh"

	state, err := UpdateAPIKeyWithEnv(context.Background(), env, path, APIKeyUpdate{Provider: "openai", APIKey: &key})
	if state != CommitDurable || err != nil {
		t.Fatalf("UpdateAPIKeyWithEnv = %s, %v", state, err)
	}
	for _, dir := range []string{filepath.Join(base, "mecatl"), filepath.Join(base, "mecatl", "profiles"), profile} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want 0700", dir, info, err)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("auth.yaml: %v, %v; want 0600", info, err)
	}
	if entries, err := os.ReadDir(poison); err != nil || len(entries) != 0 {
		t.Errorf("poisoned XDG/home touched: %v %v", entries, err)
	}
	if file, warning := Load(path, false, env, testKnownProviders); warning != "" || file.APIKey("openai") != key {
		t.Errorf("round trip = %q, %q", file.APIKey("openai"), warning)
	}
}

func TestUpdateAPIKeyWithEnvFailsClosedWithoutConfigDir(t *testing.T) {
	if !UpdateSupported() {
		t.Skip("auth-file updates are unsupported on this platform")
	}
	cwd := t.TempDir()
	t.Chdir(cwd)
	key := "sk-relative"
	for _, path := range []string{filepath.Join("mecatl", "auth.yaml"), filepath.Join(t.TempDir(), "auth.yaml")} {
		state, err := UpdateAPIKeyWithEnv(context.Background(), noConfigEnv(), path, APIKeyUpdate{Provider: "openai", APIKey: &key})
		if state != CommitNotApplied || err == nil {
			t.Fatalf("UpdateAPIKeyWithEnv(%q) = %s, %v; want failure", path, state, err)
		}
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("relative path was written: %v %v", entries, err)
	}
}

func TestUpdateAPIKeyWithEnvRejectsSymlinkedProfileComponents(t *testing.T) {
	if !UpdateSupported() {
		t.Skip("auth-file updates are unsupported on this platform")
	}
	key := "sk-link"
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"mecatl/profiles", "mecatl/profiles/fresh"} {
		for name, target := range map[string]string{"dangling": filepath.Join(outside, "gone"), "existing": outside} {
			if link == "mecatl/profiles" && name == "existing" {
				continue // an existing ancestor alias is resolved, like a home alias
			}
			t.Run(link+" "+name, func(t *testing.T) {
				base := t.TempDir()
				if err := os.MkdirAll(filepath.Join(base, filepath.Dir(link)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
					t.Fatal(err)
				}
				env := noConfigEnv()
				env.ConfigDir = filepath.Join(base, "mecatl", "profiles", "fresh")
				state, err := UpdateAPIKeyWithEnv(context.Background(), env, DefaultPath(env), APIKeyUpdate{Provider: "openai", APIKey: &key})
				if state != CommitNotApplied || err == nil {
					t.Fatalf("update through symlink = %s, %v", state, err)
				}
				if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
					t.Fatalf("write escaped: %v %v", entries, err)
				}
			})
		}
	}

	t.Run("symlinked auth.yaml", func(t *testing.T) {
		env := noConfigEnv()
		env.ConfigDir = filepath.Join(t.TempDir(), "mecatl", "profiles", "fresh")
		path := DefaultPath(env)
		if _, err := UpdateAPIKeyWithEnv(context.Background(), env, path, APIKeyUpdate{Provider: "openai", APIKey: &key}); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(env.ConfigDir, "real.yaml")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		other := "sk-other"
		if state, err := UpdateAPIKeyWithEnv(context.Background(), env, path, APIKeyUpdate{Provider: "openai", APIKey: &other}); state != CommitNotApplied || err == nil {
			t.Fatalf("update through symlinked leaf = %s, %v", state, err)
		}
	})
}
