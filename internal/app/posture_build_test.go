package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
)

// writeOperatorPostureFile writes an operator-tier settings.yaml carrying `posture:
// <tier>` to a temp file and returns its path, for use as a Config.PermissionConfigs
// entry (the explicit CLI tier — an OPERATOR tier, so the posture: key is honoured).
func writeOperatorPostureFile(t *testing.T, tier string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "operator.yaml")
	if err := os.WriteFile(path, []byte("posture: "+tier+"\n"), 0o600); err != nil {
		t.Fatalf("write operator posture file: %v", err)
	}
	return path
}

// postureEchoFromBuild returns the server-wide posture from the canonical
// deployment compatibility descriptor.
func postureEchoFromBuild(t *testing.T, built *Built) string {
	t.Helper()
	return built.Service.CompatibilityInfo(context.Background()).GetCapabilities().GetPosture()
}

// TestBuildOperatorYAMLPostureSeam is the HEADLINE seam guard: it drives the REAL
// app.Build (offline mock provider) and proves the operator-tier settings.yaml
// `posture:` key flows all the way to the composed posture — the seam most likely to
// silently disconnect, and the input to the #1 security fix.
//
//	(a) operator-tier `posture: auto` → echoed posture "auto" AND the narrated
//	    composition fact reports trust_project= (the posture ladder set it in Build).
//	(b) a PROJECT-tier `posture: yolo` fixture is IGNORED → echoed posture stays "strict".
//	(c) user-global `posture: yolo` + a PRIVILEGED Config → Build REFUSES (the
//	    operator-YAML tier cannot escape the root/no-sandbox refusal).
func TestBuildOperatorYAMLPostureSeam(t *testing.T) {
	t.Run("operator auto flows to composed posture", func(t *testing.T) {
		diag := slogdiagBuffer(t)
		built, err := buildIsolated(t, context.Background(), withInertEnforcingChecker(Config{
			Workspace:         t.TempDir(),
			Model:             "mock",
			UseMock:           true,
			NoSoul:            true,
			PermissionConfigs: []string{writeOperatorPostureFile(t, "auto")},
			Diagnostics:       diag.diag,
		}))
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()

		if got := postureEchoFromBuild(t, built); got != "auto" {
			t.Fatalf("operator-tier posture: auto must compose to posture \"auto\"; echoed %q", got)
		}
		// applyPosture ran in Build and derived AllowAllTools: the narrated fact says so.
		fact := diag.lineContaining("operator posture")
		if fact == "" {
			t.Fatalf("expected the narratePosture composition fact; log:\n%s", diag.String())
		}
		if !strings.Contains(fact, "trust_project=") {
			t.Fatalf("auto posture must narrate trust_project in Build; fact: %q", fact)
		}
	})

	t.Run("injected user-global posture is discovered", func(t *testing.T) {
		env := trustSettingsEnv(t, t.TempDir(), []byte("posture: auto\n"))
		withTrustEnv(t, env)
		built, err := buildIsolated(t, context.Background(), withInertEnforcingChecker(Config{
			Workspace:               t.TempDir(),
			Model:                   "mock",
			UseMock:                 true,
			NoSoul:                  true,
			PermissionsConventional: true,
			permConfigEnv:           &env,
			Diagnostics:             port.NopDiagnostics{},
		}))
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()
		if got := postureEchoFromBuild(t, built); got != "auto" {
			t.Fatalf("injected user-global posture: echoed %q, want \"auto\"", got)
		}
	})

	// Headless variant: auto does not trust a HEADLESS root. The authoritative
	// narration and the shell consumer must both report the fail-safe result.
	t.Run("operator auto headless withholds ingestion (fail-safe)", func(t *testing.T) {
		diag := slogdiagBuffer(t)
		built, err := buildIsolated(t, context.Background(), withInertEnforcingChecker(Config{
			Workspace:         t.TempDir(),
			Model:             "mock",
			UseMock:           true,
			NoSoul:            true,
			Headless:          true,
			Shell:             "/bin/sh", // a configured shell so the UNTRUSTED cause (not the empty-shell cause) is operative for the shell-DISABLED fact
			PermissionConfigs: []string{writeOperatorPostureFile(t, "auto")},
			Diagnostics:       diag.diag,
		}))
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()

		fact := diag.lineContaining("operator posture")
		if fact == "" {
			t.Fatalf("expected the narratePosture composition fact; log:\n%s", diag.String())
		}
		if !strings.Contains(fact, "project_ingestion=false") {
			t.Fatalf("headless auto without trust must report project_ingestion=false; fact: %q", fact)
		}
		if !strings.Contains(fact, "trust_project=false") {
			t.Fatalf("headless auto without --trust-project must leave trust_project=false (the ladder is interactive-only; the shell gate reads it); fact: %q", fact)
		}
		// The scheduler's deterministic guard (issue #359 final correction): a HEADLESS
		// mecated at --posture auto with NO explicit --trust-project must NOT have the
		// read-only child shell (the deliberate fail-safe capability loss — the repo's
		// .git is not vouched, so the worktree-fork git checkout cannot run). The
		// build-once composition fact "shell DISABLED (untrusted workspace)" MUST fire
		// — its presence is the deterministic proof the shell builder is absent through
		// the real factory path. Pinned alongside the interactive counterpart above so
		// the two-cell truth (headless auto no-trust = no shell, interactive auto
		// no-trust = shell) cannot regress independently.
		if line := diag.lineContaining("subagent/team-member shell DISABLED"); line == "" {
			t.Fatalf("headless auto without --trust-project must NOT have the read-only child shell (the fail-safe default); the shell-DISABLED fact did not fire; log:\n%s", diag.String())
		}
	})

	// Interactive variant: auto raises the one TrustProject decision, admitting
	// both project steering and the read-only child shell.
	t.Run("operator auto interactive grants ingestion (dev default)", func(t *testing.T) {
		diag := slogdiagBuffer(t)
		built, err := buildIsolated(t, context.Background(), withInertEnforcingChecker(Config{
			Workspace:         t.TempDir(),
			Model:             "mock",
			UseMock:           true,
			NoSoul:            true,
			Headless:          false,
			Shell:             "/bin/sh", // a configured shell so the untrusted-shell-DISABLED fact would fire if the gate tripped (it must NOT here)
			PermissionConfigs: []string{writeOperatorPostureFile(t, "auto")},
			Diagnostics:       diag.diag,
		}))
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()

		fact := diag.lineContaining("operator posture")
		if fact == "" {
			t.Fatalf("expected the narratePosture composition fact; log:\n%s", diag.String())
		}
		if !strings.Contains(fact, "project_ingestion=true") {
			t.Fatalf("interactive auto must report project_ingestion=true; fact: %q", fact)
		}
		if !strings.Contains(fact, "trust_project=true") {
			t.Fatalf("interactive auto must derive trust_project=true (the ladder raises it on interactive roots; the shell gate reads it); fact: %q", fact)
		}
		// The scheduler's deterministic guard (issue #359 final correction): an INTERACTIVE
		// mecated at --posture auto with NO explicit --trust-project must keep the
		// read-only child shell. The shell gate (buildSandboxedCommandRunner) reads
		// cfg.TrustProject, which the ladder raised above; the build-once composition
		// fact "shell DISABLED (untrusted workspace)" must therefore NOT fire — its
		// absence is the deterministic, model-independent proof the shell builder is
		// present through the real factory path. The narrated trust_project=true is the
		// numeric half; this is the consumer half (the dirtyfork harness case).
		if line := diag.lineContaining("subagent/team-member shell DISABLED"); line != "" {
			t.Fatalf("interactive auto without --trust-project must KEEP the read-only child shell (the ladder raised TrustProject); the shell-DISABLED fact fired:\n%s", line)
		}
	})

	t.Run("project tier posture is ignored (stays strict)", func(t *testing.T) {
		// No explicit operator file is wired in this subtest, so the CONVENTIONAL
		// user-global settings.yaml is the only operator-tier posture source.
		// Isolate it so the developer's real config cannot leak in.
		permEnv := isolatedPermConfigEnv(t)
		withTrustEnv(t, *permEnv)
		ws := t.TempDir()
		mkdirProjectSettings(t, ws, "posture: yolo\n")
		built, err := buildIsolated(t, context.Background(), Config{
			Workspace:               ws,
			Model:                   "mock",
			UseMock:                 true,
			NoSoul:                  true,
			PermissionsConventional: true, // discover the project file (and ignore its posture:)
			permConfigEnv:           permEnv,
			Diagnostics:             port.NopDiagnostics{},
		})
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer built.Close()
		if got := postureEchoFromBuild(t, built); got != "strict" {
			t.Fatalf("a PROJECT-tier posture: yolo must be IGNORED; echoed %q, want \"strict\"", got)
		}
	})

	t.Run("operator yolo on a privileged Config is refused", func(t *testing.T) {
		built, err := buildIsolated(t, context.Background(), Config{
			Workspace:          t.TempDir(),
			Model:              "mock",
			UseMock:            true,
			NoSoul:             true,
			PermissionConfigs:  []string{writeOperatorPostureFile(t, "yolo")},
			GuardrailsDisabled: true,
			Privileged:         true, // root && !sandbox, as the cmd would compute
			Diagnostics:        port.NopDiagnostics{},
		})
		if err == nil {
			built.Close()
			t.Fatal("Build with operator-YAML posture: yolo on a privileged Config must REFUSE (the YAML-only tier must not escape the root/no-sandbox refusal)")
		}
		if !strings.Contains(err.Error(), "yolo") || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("refusal must name the posture and that it was refused; got: %v", err)
		}
	})
}

// mkdirProjectSettings writes <ws>/.mecatl/settings.yaml with the given content.
func mkdirProjectSettings(t *testing.T, ws, content string) {
	t.Helper()
	dir := filepath.Join(ws, ".mecatl")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir .mecatl: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600); err != nil {
		t.Fatalf("write project settings: %v", err)
	}
}

// slogdiagRecorder wraps a slogdiag sink over a concurrency-safe buffer so a
// test can assert on the FULL structured line (message + args), which
// capturingDiagnostics drops.
//
// It is concurrency-safe: the slog handler writes from the live-model-refresh
// background goroutine (and any other engine goroutine) while the test
// goroutine reads via String/lineContaining. The underlying bytes.Buffer is
// guarded by a mutex (slog writes through the lockedWriter; the reads take the
// same lock), because strings.Builder / bytes.Buffer are NOT safe for
// concurrent use.
type slogdiagRecorder struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	diag port.Diagnostics
}

// lockedWriter is the io.Writer the slog handler writes through; it serializes
// writes against the recorder's mutex.
type lockedWriter struct{ r *slogdiagRecorder }

func (w lockedWriter) Write(p []byte) (int, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	return w.r.buf.Write(p)
}

func slogdiagBuffer(t *testing.T) *slogdiagRecorder {
	t.Helper()
	r := &slogdiagRecorder{}
	r.diag = slogdiag.New(lockedWriter{r}, false, port.LevelDebug)
	return r
}

func (r *slogdiagRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func (r *slogdiagRecorder) lineContaining(substr string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range strings.Split(r.buf.String(), "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	return ""
}

// TestBuildEchoesProjectTrust pins that the capabilities echo carries the
// effective project-trust decision as its own axis: an explicit trust grant
// reports trusted at strict posture, a headless allow-all root without a trust
// source reports untrusted, and the echo is always set by a composed server.
func TestBuildEchoesProjectTrust(t *testing.T) {
	cases := []struct {
		name  string
		token string
		trust bool
		want  bool
	}{
		{"default untrusted", "default", false, false},
		{"default with --trust-project", "default", true, true},
		{"headless yolo without a trust source", "yolo", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.token == "yolo" {
				t.Setenv("MECATL_SANDBOX", "1")
			}
			cfg := permissionModeCfg(t, tc.token, port.NopDiagnostics{})
			cfg.TrustProject = tc.trust
			cfg.Headless = true
			cfg.GuardrailsDisabled = tc.token == "yolo"
			built, err := buildIsolated(t, context.Background(), cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()
			caps := built.Service.CompatibilityInfo(context.Background()).GetCapabilities()
			if caps.ProjectTrusted == nil {
				t.Fatal("project_trusted must be set by a composed server")
			}
			if got := caps.GetProjectTrusted(); got != tc.want {
				t.Fatalf("project_trusted = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBuildEchoesSubagentAskReviewer pins that the capabilities echo carries
// the reviewer state from the same reviewerStatus the startup line narrates.
func TestBuildEchoesSubagentAskReviewer(t *testing.T) {
	cases := []struct {
		name        string
		token       string
		interactive bool
		reviewer    string
		want        string
	}{
		{"headless default is off", "default", false, "", reviewerOff},
		{"headless yolo defaults on", "yolo", false, "", reviewerOn},
		{"interactive configured is inert", "default", true, "mock", reviewerInert},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.token == "yolo" {
				t.Setenv("MECATL_SANDBOX", "1")
			}
			cfg := permissionModeCfg(t, tc.token, port.NopDiagnostics{})
			cfg.Headless = !tc.interactive
			cfg.Interactive = tc.interactive
			cfg.SubagentAskReviewerModel = tc.reviewer
			cfg.GuardrailsDisabled = tc.token == "yolo"
			built, err := buildIsolated(t, context.Background(), cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()
			caps := built.Service.CompatibilityInfo(context.Background()).GetCapabilities()
			if caps.SubagentAskReviewer == nil {
				t.Fatal("subagent_ask_reviewer must be set by a composed server")
			}
			if got := caps.GetSubagentAskReviewer(); got != tc.want {
				t.Fatalf("subagent_ask_reviewer = %q, want %q", got, tc.want)
			}
		})
	}
}
