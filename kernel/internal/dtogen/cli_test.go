package dtogen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	cliOnce   sync.Once
	cliDir    string
	cliBinary string
	cliErr    error
)

// TestMain removes the shared CLI build directory, which t.TempDir cannot own
// because the binary outlives the test that first requests it.
func TestMain(m *testing.M) {
	code := m.Run()
	if cliDir != "" {
		_ = os.RemoveAll(cliDir)
	}
	os.Exit(code)
}

// buildCLI returns the shared dtogen binary, built once per test binary.
func buildCLI(t *testing.T) string {
	t.Helper()
	cliOnce.Do(func() {
		cliDir, cliErr = os.MkdirTemp("", "dtogen-cli-*")
		if cliErr != nil {
			return
		}
		binary := filepath.Join(cliDir, "dtogen")
		build := exec.Command("go", "build", "-o", binary, "./cmd/dtogen")
		build.Env = isolatedTestEnv()
		if out, err := build.CombinedOutput(); err != nil {
			cliErr = fmt.Errorf("%s %w", out, err)
			return
		}
		cliBinary = binary
	})
	if cliErr != nil {
		t.Fatalf("build CLI: %v", cliErr)
	}
	return cliBinary
}

func TestCLIGenericAliasChainReason(t *testing.T) {
	t.Parallel()
	binary := buildCLI(t)
	cfg := moduleFixture(t, "type Generic[T any] = []T;type Plain = Generic[bool];type Record struct { V Plain `cbor:\"v\"` }")
	cmd := exec.Command(binary, "-emit", "cbor,clone,equal", "-dir", cfg.Dir, "-types", "Record", "-out", cfg.Output)
	cmd.Dir = t.TempDir()
	cmd.Env = isolatedTestEnv()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "generic types unsupported") {
		t.Fatalf("CLI got %q, %v; want generic types unsupported", out, err)
	}
}

func TestCLINonCBORSelection(t *testing.T) {
	t.Parallel()
	binary := buildCLI(t)
	cfg := moduleFixture(t, "type Record struct { private []byte }")
	for _, selection := range []string{"", "unknown", "clone,equal"} {
		args := []string{"-dir", cfg.Dir, "-types", "Record", "-out", cfg.Output}
		if selection != "" {
			args = append(args, "-emit", selection)
		}
		cmd := exec.Command(binary, args...)
		cmd.Dir = t.TempDir()
		cmd.Env = isolatedTestEnv()
		out, err := cmd.CombinedOutput()
		if selection == "clone,equal" {
			if err != nil {
				t.Fatalf("non-CBOR CLI: %s %v", out, err)
			}
		} else if err == nil || !strings.Contains(string(out), "-emit requires explicit") {
			t.Fatalf("invalid selection %q: %s %v", selection, out, err)
		}
	}
	runOwner(t, cfg, "")
}

func TestCLIRegenerationAndProtection(t *testing.T) {
	t.Parallel()
	binary := buildCLI(t)
	cfg := executableFixture(t, callers)
	path := filepath.Join(cfg.Dir, cfg.Output)
	run := func(want string) {
		t.Helper()
		cmd := exec.Command(binary, "-emit", "cbor,clone,equal", "-dir", cfg.Dir, "-types", "Record", "-out", cfg.Output)
		cmd.Dir = t.TempDir()
		cmd.Env = isolatedTestEnv()
		out, err := cmd.CombinedOutput()
		if want == "" {
			if err != nil {
				t.Fatalf("CLI: %s %v", out, err)
			}
		} else if err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("CLI got %q, %v; want %s", out, err, want)
		}
	}
	run("")
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	run("")
	second, err := os.ReadFile(path)
	if err != nil || string(first) != string(second) {
		t.Fatal("CLI nondeterminism", err)
	}
	for _, prior := range []string{GeneratedMarker + "\nbroken syntax", GeneratedMarker + "\npackage owner\nvar stale Undefined"} {
		writeFixture(t, path, prior)
		run("")
	}
	writeFixture(t, filepath.Join(cfg.Dir, "bad.go"), "package owner\nvar handwritten UndefinedHandwritten\n")
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	run("UndefinedHandwritten")
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(prior) {
		t.Fatal("CLI changed output on failure", err)
	}
	if err := os.Remove(filepath.Join(cfg.Dir, "bad.go")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, "package owner\n// handwritten\n")
	run("unmarked output")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.go")
	writeFixture(t, target, string(first))
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	run("not a symlink")
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(first) {
		t.Fatal("CLI wrote symlink target", err)
	}
}
