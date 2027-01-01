package xdgconfig

import (
	"errors"
	"path/filepath"
	"testing"
)

func fakeEnv(vars map[string]string, home string, homeErr error) ResolveEnv {
	return ResolveEnv{
		Getenv:      func(k string) string { return vars[k] },
		UserHomeDir: func() (string, error) { return home, homeErr },
	}
}

// TestUserConfigDir pins the three branches the four migrated adapters relied on:
// XDG_CONFIG_HOME set wins; unset falls back to ~/.config; neither yields "".
func TestUserConfigDir(t *testing.T) {
	t.Run("XDG set wins", func(t *testing.T) {
		got := UserConfigDir(ResolveEnv{
			Getenv:      func(k string) string { return map[string]string{"XDG_CONFIG_HOME": "/xdg"}[k] },
			UserHomeDir: func() (string, error) { return "/home/u", nil },
		})
		if got != "/xdg" {
			t.Errorf("XDG_CONFIG_HOME not honoured: got %q, want /xdg", got)
		}
	})

	t.Run("XDG unset falls back to ~/.config", func(t *testing.T) {
		got := UserConfigDir(ResolveEnv{
			Getenv:      func(string) string { return "" },
			UserHomeDir: func() (string, error) { return "/home/u", nil },
		})
		if want := filepath.Join("/home/u", ".config"); got != want {
			t.Errorf("~/.config fallback wrong: got %q, want %q", got, want)
		}
	})

	t.Run("neither resolves to empty", func(t *testing.T) {
		got := UserConfigDir(ResolveEnv{
			Getenv:      func(string) string { return "" },
			UserHomeDir: func() (string, error) { return "", errors.New("no home") },
		})
		if got != "" {
			t.Errorf("no XDG and no home should yield \"\", got %q", got)
		}
	})
}

func TestMecatlConfigDir(t *testing.T) {
	noHome := errors.New("no home")
	t.Run("override wins over a poisoned XDG base and is cleaned", func(t *testing.T) {
		env := fakeEnv(map[string]string{"XDG_CONFIG_HOME": "/poison"}, "/poison-home", nil)
		env.ConfigDir = "/cfg/mecatl/profiles/work/../work/"
		if got, want := MecatlConfigDir(env), filepath.Clean("/cfg/mecatl/profiles/work"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("override resolves even when no XDG base or home exists", func(t *testing.T) {
		env := fakeEnv(nil, "", noHome)
		env.ConfigDir = "/cfg/profile"
		if got := MecatlConfigDir(env); got != "/cfg/profile" {
			t.Errorf("got %q, want /cfg/profile", got)
		}
	})
	t.Run("XDG base joins mecatl", func(t *testing.T) {
		env := fakeEnv(map[string]string{"XDG_CONFIG_HOME": "/xdg"}, "/home/u", nil)
		if got, want := MecatlConfigDir(env), filepath.Join("/xdg", "mecatl"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("home fallback joins .config/mecatl", func(t *testing.T) {
		env := fakeEnv(nil, "/home/u", nil)
		if got, want := MecatlConfigDir(env), filepath.Join("/home/u", ".config", "mecatl"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("nothing resolvable yields empty", func(t *testing.T) {
		if got := MecatlConfigDir(fakeEnv(nil, "", noHome)); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}

func TestUserDataDir(t *testing.T) {
	t.Run("XDG_DATA_HOME wins", func(t *testing.T) {
		env := fakeEnv(map[string]string{"XDG_DATA_HOME": "/data"}, "/home/u", nil)
		if got := UserDataDir(env); got != "/data" {
			t.Errorf("got %q, want /data", got)
		}
	})
	t.Run("fallback is ~/.local/share", func(t *testing.T) {
		if got, want := UserDataDir(fakeEnv(nil, "/home/u", nil)), filepath.Join("/home/u", ".local", "share"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("neither resolves to empty", func(t *testing.T) {
		if got := UserDataDir(fakeEnv(nil, "", errors.New("no home"))); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}
