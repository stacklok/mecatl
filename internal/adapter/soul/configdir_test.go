package soul

import (
	"context"
	"path/filepath"
	"testing"
)

func TestResolvePathUsesMecatlConfigDir(t *testing.T) {
	poisoned := filepath.Join("/poison-xdg", "mecatl", "soul.md")
	profile := filepath.Join("/profiles", "work")
	files := map[string]string{
		poisoned:                                   "poisoned persona",
		filepath.Join(profile, SoulFileName):       "profile persona",
		filepath.Join("/xdg", "mecatl", "soul.md"): "xdg persona",
	}

	t.Run("override ignores poisoned XDG", func(t *testing.T) {
		env := envWith("/poison-xdg", "/poison-home")
		env.ConfigDir = profile
		read, _ := boundedReader(files)
		s := newWith(Options{}, env, read)
		if got, want := s.ResolvedPath(), filepath.Join(profile, "soul.md"); got != want {
			t.Fatalf("ResolvedPath = %q, want %q", got, want)
		}
		if got, err := s.Load(context.Background()); err != nil || got != "profile persona" {
			t.Fatalf("Load = %q, %v", got, err)
		}
	})

	t.Run("no override keeps the exact conventional path", func(t *testing.T) {
		s, _ := newStore(Options{}, "/xdg", "/home/u", files)
		if got, want := s.ResolvedPath(), filepath.Join("/xdg", "mecatl", "soul.md"); got != want {
			t.Fatalf("ResolvedPath = %q, want %q", got, want)
		}
	})

	t.Run("unresolvable config dir loads nothing", func(t *testing.T) {
		s, _ := newStore(Options{}, "", "", files)
		if got := s.ResolvedPath(); got != "" {
			t.Fatalf("ResolvedPath = %q, want empty", got)
		}
		if got, err := s.Load(context.Background()); err != nil || got != "" {
			t.Fatalf("Load = %q, %v; want fail-soft empty", got, err)
		}
	})
}
