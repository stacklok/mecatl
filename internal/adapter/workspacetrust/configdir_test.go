package workspacetrust

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

func TestReadersResolveThroughMecatlConfigDir(t *testing.T) {
	base := t.TempDir()
	ws := realDir(t, base, "repo")
	poison := t.TempDir()
	poisonDir := filepath.Join(poison, "mecatl")
	if err := os.MkdirAll(poisonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poisonDir, settingsFileName), []byte("trustedWorkspaces:\n  - "+ws+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(t.TempDir(), "profiles", "work")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	env := realConfigEnv(poison)

	// Negative control: the ambient XDG settings.yaml declares the workspace, but
	// an explicit profile directory must not read it.
	if !NewWithEnv(env).IsDeclared(ws) {
		t.Fatal("default env did not read <xdg>/mecatl/settings.yaml (exact path preserved)")
	}
	env.ConfigDir = profile
	r := NewWithEnv(env)
	if r.IsDeclared(ws) {
		t.Fatal("profile env read the poisoned XDG settings.yaml")
	}
	// Positive control: the profile's own settings.yaml is honoured.
	if err := os.WriteFile(filepath.Join(profile, settingsFileName), []byte("trustedWorkspaces:\n  - "+ws+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !r.IsDeclared(ws) {
		t.Fatal("profile settings.yaml not read")
	}

	// The registry follows the same directory.
	if err := r.Remember(ws, "anchor", time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profile, TrustFileName)); err != nil {
		t.Fatalf("registry not written under ConfigDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(poisonDir, TrustFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registry leaked into the poisoned XDG dir: %v", err)
	}
	if remembered, drifted := r.Remembered(ws, "anchor"); !remembered || drifted {
		t.Fatalf("Remembered = (%v, %v), want (true, false)", remembered, drifted)
	}
}

func TestReadersFailSafeWithoutMecatlConfigDir(t *testing.T) {
	ws := realDir(t, t.TempDir(), "repo")
	var reads, writes []string
	env := xdgconfig.ResolveEnv{
		Getenv:      func(string) string { return "" },
		UserHomeDir: func() (string, error) { return "", errors.New("no home") },
		ReadFile: func(path string) ([]byte, error) {
			reads = append(reads, path)
			return nil, errors.New("not found")
		},
	}
	r := NewWithEnvIO(env, func(path string, _ []byte) error {
		writes = append(writes, path)
		return nil
	})
	if r.IsDeclared(ws) {
		t.Error("IsDeclared without a config dir")
	}
	if remembered, _ := r.Remembered(ws, "anchor"); remembered {
		t.Error("Remembered without a config dir")
	}
	if err := r.Remember(ws, "anchor", time.Now()); err == nil {
		t.Error("Remember without a config dir succeeded")
	}
	if len(reads) != 0 || len(writes) != 0 {
		t.Errorf("touched files without a config dir: reads=%v writes=%v", reads, writes)
	}
}
