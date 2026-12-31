package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/ui"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/microvmmanager"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/cliconfig"
	"github.com/stacklok/mecatl/internal/testutil/testhome"
)

// TestMain dispatches to the subprocess harnesses when their environment variables
// are set. Otherwise it runs the normal isolated test suite.
func TestMain(m *testing.M) {
	credentialbackend.MaybeRunHelper(os.Args)
	// Run before testhome modifies the child's environment: this helper verifies
	// the actual allowlisted environment supplied by the workspace adapter.
	runWorkspaceSnapshotProcessHelper()
	if os.Getenv("MECATUI_TEST_HANDOFF_COMPOSITION") != "" {
		os.Exit(runMecatuiTest(m))
	}
	os.Exit(testhome.Run("mecatui", func() int { return runMecatuiTest(m) }))
}

// TestMainRegistersCredentialBackendHelperFirst pins the Secret Service
// detection helper hook as the first statement of the production main, so
// the re-executed helper never runs any other startup code.
func TestMainRegistersCredentialBackendHelperFirst(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	imported := false
	for _, spec := range file.Imports {
		if spec.Path.Value == `"github.com/stacklok/mecatl/internal/adapter/credentialbackend"` {
			imported = spec.Name == nil
		}
	}
	if !imported {
		t.Fatal("main.go does not import credentialbackend under its package name")
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "main" {
			continue
		}
		if fn.Body == nil || len(fn.Body.List) == 0 {
			t.Fatal("func main has no statements")
		}
		stmt, ok := fn.Body.List[0].(*ast.ExprStmt)
		var call *ast.CallExpr
		if ok {
			call, ok = stmt.X.(*ast.CallExpr)
		}
		if !ok || !isSelector(call.Fun, "credentialbackend", "MaybeRunHelper") ||
			len(call.Args) != 1 || !isSelector(call.Args[0], "os", "Args") {
			t.Fatal("first statement of main is not credentialbackend.MaybeRunHelper(os.Args)")
		}
		return
	}
	t.Fatal("func main not found")
}

func isSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

func runMecatuiTest(m *testing.M) int {
	if os.Getenv("MECATUI_TEST_EXIT_HANDOFF_SCENARIO") != "" {
		runExitHandoffScenarioHarness()
		return 0
	}
	if id, ok := os.LookupEnv("MECATUI_TEST_EXIT_HANDOFF_ID"); ok {
		runExitHandoffProcessHarness(id)
		return 0
	}
	if os.Getenv("MECATUI_TEST_SIGNAL_HANDLER") != "" {
		run([]string{})
		return 0
	}
	return m.Run()
}

type inertMicroVMReadyManager struct{}

func (inertMicroVMReadyManager) EnsureReady(context.Context, microvmmanager.ReadyRequest) (string, error) {
	return "unused", nil
}

func writeIsolatedExecutionSettings(t *testing.T, placement string) {
	t.Helper()
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	settingsDir := filepath.Join(configHome, "mecatl")
	if err := os.MkdirAll(settingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "execution:\n  default_placement: " + placement + "\n"
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWarnEmbeddedPostureYolo(t *testing.T) {
	const warning = "mecatui: WARNING: YOLO skips default approvals. Commands can delete files or expose data.\nUse an isolated, disposable environment. Explicit permission rules still apply.\n"

	if got := captureStderr(t, func() {
		warnEmbeddedPosture(config{transportMode: modeLocal, posture: "yolo", postureFlagSet: true})
	}); got != warning {
		t.Errorf("embedded yolo warning = %q, want %q", got, warning)
	}
	if got := captureStderr(t, func() {
		warnEmbeddedPosture(config{transportMode: modeConnect, posture: "yolo", postureFlagSet: true})
	}); got != "" {
		t.Errorf("remote yolo warning = %q, want none", got)
	}
	if got := captureStderr(t, func() {
		warnEmbeddedPosture(config{transportMode: modeLocal, posture: "auto", postureFlagSet: true})
	}); strings.Contains(got, "YOLO skips default approvals") {
		t.Errorf("auto posture included yolo warning: %q", got)
	}
}

func TestEmbeddedGuardrailsAdvisoryWarning(t *testing.T) {
	const warning = "mecatui: WARNING: AI safety checks are advisory only.\n"

	for _, tc := range []struct {
		name       string
		settings   string
		wantNotice bool
		wantFact   string
	}{
		{
			name:       "enabled yolo from operator settings",
			settings:   "execution:\n  default_placement: host-local\nposture: yolo\nguardrails:\n  model: checker\n",
			wantNotice: true,
			wantFact:   "guardrails: ON",
		},
		{
			name:     "disabled yolo from operator settings",
			settings: "execution:\n  default_placement: host-local\nposture: yolo\nguardrails:\n  model: checker\n  disabled: true\n",
			wantFact: "guardrails: OFF",
		},
		{
			// yolo with no checker refuses to start unless the kill switch declares
			// the choice; with it, no checker runs and nothing is advisory.
			name:     "no checker yolo from operator settings",
			settings: "execution:\n  default_placement: host-local\nposture: yolo\nguardrails:\n  disabled: true\n",
			wantFact: "guardrails: OFF",
		},
		{
			name:     "enabled strict from operator settings",
			settings: "execution:\n  default_placement: host-local\nposture: strict\nguardrails:\n  model: checker\n",
			wantFact: "guardrails: ON",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configHome)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			writeSettings(t, "mecatl", tc.settings)

			workspace := t.TempDir()
			diagnosticsLog := filepath.Join(t.TempDir(), "mecatui.log")
			cfg, err := parseFlags([]string{"--mock", "--toolhive-llm=false", "--product-metrics=false", "--no-store", "--no-memory", "--no-soul", "--workspace", workspace, "--user-model-dir", t.TempDir(), "--diagnostics-log", diagnosticsLog})
			if err != nil {
				t.Fatal(err)
			}

			got := captureStderr(t, func() {
				_, _, cleanup, err := resolveTransportWithHook(t.Context(), cfg, nil)
				if err != nil {
					t.Fatalf("resolve embedded transport: %v", err)
				}
				cleanup()
			})
			if tc.wantNotice {
				if got != warning {
					t.Fatalf("stderr = %q, want %q", got, warning)
				}
			} else if got != "" {
				t.Fatalf("stderr = %q, want none", got)
			}
			diagnostics, err := os.ReadFile(diagnosticsLog)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(diagnostics), tc.wantFact) {
				t.Fatalf("diagnostics missing %q: %q", tc.wantFact, diagnostics)
			}
		})
	}

	t.Run("remote does not start embed or report local advisory", func(t *testing.T) {
		cfg := config{transportMode: modeConnect, connectAddress: "127.0.0.1:8080", anonymous: true}
		started := false
		got := captureStderr(t, func() {
			_, _, cleanup, err := resolveTransportWithHook(t.Context(), cfg, func(app.Config) error {
				started = true
				return nil
			})
			if err != nil {
				t.Fatalf("resolve remote transport: %v", err)
			}
			cleanup()
		})
		if started {
			t.Fatal("remote transport started an embedded server")
		}
		if got != "" {
			t.Fatalf("remote stderr = %q, want no local advisory", got)
		}
	})
}

func TestBareEmbeddedRunDiscoversConventionalMicroVMPlacement(t *testing.T) {
	writeIsolatedExecutionSettings(t, app.PlacementMicroVMLocal)
	stop := errors.New("configuration inspected")
	workspace := t.TempDir()
	err := runWithOptions([]string{"mecatui", "--mock", "--quiet", "--workspace=" + workspace}, runOptions{
		beforeEmbeddedStart: func(cfg app.Config) error {
			if len(cfg.PermissionConfigs) != 0 {
				t.Fatalf("PermissionConfigs = %v, want conventional discovery only", cfg.PermissionConfigs)
			}
			cfg.MicroVMManagerFactory = func() (app.MicroVMReadyManager, string, error) {
				return inertMicroVMReadyManager{}, "unix:///unused", nil
			}
			resolved, err := app.ConfigureExecution(cfg)
			if err != nil {
				t.Fatalf("ConfigureExecution: %v", err)
			}
			if resolved.PlacementProvider == nil {
				t.Fatal("bare embedded startup did not select the microvm-local placement provider")
			}
			return stop
		},
	})
	if !errors.Is(err, stop) {
		t.Fatalf("runWithOptions error = %v, want inspection stop", err)
	}
}

func TestEmbeddedReadinessCallbacksReachFirstSessionModel(t *testing.T) {
	writeIsolatedExecutionSettings(t, app.PlacementHostLocal)
	workspace := t.TempDir()
	var composition app.Config
	err := runWithOptions([]string{"mecatui", "--mock", "--quiet", "--no-store", "--no-memory", "--no-user-model", "--no-soul", "--no-skills", "--no-commands", "--workspace=" + workspace}, runOptions{
		beforeEmbeddedStart: func(cfg app.Config) error {
			composition = cfg
			return nil
		},
		runProgram: func(_ context.Context, model ui.Model) (tea.Model, error) {
			const progress = "Preparing microVM first session"
			composition.MicroVMReadinessObserver(microvmmanager.StagePrepare, progress)
			batch, ok := model.Init()().(tea.BatchMsg)
			if !ok {
				t.Fatalf("Init message = %T, want tea.BatchMsg", model.Init()())
			}
			seen := false
			for _, cmd := range batch {
				msg := cmd()
				updated, _ := model.Update(msg)
				model = updated.(ui.Model)
				if strings.Contains(model.View().Content, progress) {
					seen = true
					break
				}
			}
			if !seen {
				t.Fatalf("app readiness progress did not reach UI model:\n%s", model.View().Content)
			}

			composition.MicroVMReadinessFailed(microvmmanager.StagePrepare)
			updated, _ := model.Update(client.ConnectErrMsg{Err: errors.New("placement unavailable: private detail")})
			model = updated.(ui.Model)
			view := model.View().Content
			if !strings.Contains(view, "mecated microvm doctor") || strings.Contains(view, "private detail") {
				t.Fatalf("app readiness failure did not reach redacted UI remediation:\n%s", view)
			}
			return model, nil
		},
	})
	if err != nil {
		t.Fatalf("runWithOptions: %v", err)
	}
}

// TestResolveThemeAutoDetect pins the light/dark auto-detect gate:
// armed only when no explicit theme was given AND stdout is a real terminal —
// every other combination (explicit theme, redirected stdout, or both) must
// leave it disarmed, since an explicit --theme/MECATUI_THEME always wins and a
// non-TTY stdout must never see the OSC background-colour query escape.
func TestResolveThemeAutoDetect(t *testing.T) {
	cases := []struct {
		name        string
		theme       string
		stdoutIsTTY bool
		want        bool
	}{
		{name: "no explicit theme, real TTY", theme: "", stdoutIsTTY: true, want: true},
		{name: "no explicit theme, redirected stdout", theme: "", stdoutIsTTY: false, want: false},
		{name: "explicit theme, real TTY", theme: "solar", stdoutIsTTY: true, want: false},
		{name: "explicit theme, redirected stdout", theme: "solar", stdoutIsTTY: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{theme: tc.theme}
			if got := resolveThemeAutoDetect(cfg, tc.stdoutIsTTY); got != tc.want {
				t.Errorf("resolveThemeAutoDetect(theme=%q, stdoutIsTTY=%v) = %v, want %v",
					tc.theme, tc.stdoutIsTTY, got, tc.want)
			}
		})
	}
}

// TestResolveKeyboardProbe pins the keyboard-capability deadline's gate: armed
// only when stdout is a real terminal. The deadline exists to interpret silence
// as "a modified Enter is unconfirmed", and redirected output is silent for a
// reason that has nothing to do with the terminal — arming it there would
// downgrade the newline hint for every piped or captured run.
func TestResolveKeyboardProbe(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stdoutIsTTY bool
		want        bool
	}{
		{name: "real TTY arms the deadline", stdoutIsTTY: true, want: true},
		{name: "redirected stdout leaves it disarmed", stdoutIsTTY: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveKeyboardProbe(tc.stdoutIsTTY); got != tc.want {
				t.Errorf("resolveKeyboardProbe(stdoutIsTTY=%v) = %v, want %v", tc.stdoutIsTTY, got, tc.want)
			}
		})
	}
}

// TestEmbeddedConfigWiresMCPProfileLoader pins the fix for the silent-ignore of
// operator-tier mcp.servers by mecatui's embedded server: embeddedConfig MUST set
// a non-nil MCPProfileLoader so app.Build loads the operator profiles instead of
// dropping them. The test uses parseFlags(nil), the same cmd test seam the other
// bare-mode config tests in this package use.
func TestEmbeddedConfigWiresMCPProfileLoader(t *testing.T) {
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil): %v", err)
	}
	ac := embeddedConfig(cfg, nil)
	if ac.MCPProfileLoader == nil {
		t.Fatal("app.Config.MCPProfileLoader is nil; operator profiles would be ignored")
	}
	if _, ok := ac.MCPProfileLoader.(*cliconfig.MCPProfileResolver); !ok {
		t.Fatalf("MCPProfileLoader = %T, want *cliconfig.MCPProfileResolver", ac.MCPProfileLoader)
	}
	if ac.MCPAuthorityLoader == nil {
		t.Fatal("app.Config.MCPAuthorityLoader is nil; broker mode would not use canonical authority resolution")
	}
	if _, ok := ac.MCPAuthorityLoader.(*cliconfig.MCPProfileResolver); !ok {
		t.Fatalf("MCPAuthorityLoader = %T, want *cliconfig.MCPProfileResolver", ac.MCPAuthorityLoader)
	}
	if ac.MCPAuthorityDefault != mcpauthority.Global {
		t.Errorf("MCPAuthorityDefault = %q, want %q", ac.MCPAuthorityDefault, mcpauthority.Global)
	}
	if !ac.MCPBrokerSupported {
		t.Error("MCPBrokerSupported = false, want true")
	}
}

func TestEmbeddedConfigBuildAcceptsBrokerAuthority(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(settings, []byte("mcp:\n  mode: broker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ac := embeddedConfig(config{workspace: t.TempDir(), mock: true}, nil)
	ac.MockProvider = mockllm.New()
	ac.PermissionConfigs = []string{settings}
	ac.StoreDir = ""
	ac.MemoryDir = t.TempDir()
	ac.UserModelDir = t.TempDir()
	ac.ToolHiveEnabled = false
	built, err := buildIsolated(t, context.Background(), ac)
	if err != nil {
		t.Fatalf("embedded broker authority Build: %v", err)
	}
	t.Cleanup(built.Close)
}

func TestEmbeddedCredentialStartup(t *testing.T) {
	tests := []struct {
		name       string
		provider   string
		configKey  func(app.Config) string
		diagnostic string
	}{
		{
			name:       "Exa",
			provider:   "exa",
			configKey:  func(cfg app.Config) string { return cfg.ExaAPIKey },
			diagnostic: "WebSearch ENABLED with Exa backend",
		},
		{
			name:       "Brave",
			provider:   "brave",
			configKey:  func(cfg app.Config) string { return cfg.BraveAPIKey },
			diagnostic: "WebSearch ENABLED with Brave backend",
		},
		{
			name:       "generic web search",
			provider:   "websearch",
			configKey:  func(cfg app.Config) string { return cfg.WebSearchAPIKey },
			diagnostic: "WebSearch ENABLED with Exa backend",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeIsolatedExecutionSettings(t, app.PlacementHostLocal)
			const key = "embedded-search-key"
			authPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "mecatl", "auth.yaml")
			if err := os.WriteFile(authPath, []byte("search:\n  "+tt.provider+":\n    api_key: "+key+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EXA_API_KEY", "")
			t.Setenv("BRAVE_API_KEY", "")
			t.Setenv("WEBSEARCH_API_KEY", "")
			started := false
			logPath := filepath.Join(t.TempDir(), "mecatui.log")
			err := runWithOptions([]string{"mecatui", "--mock", "--diagnostics-log=" + logPath, "--no-store", "--no-memory", "--no-soul", "--no-skills", "--no-commands", "--user-model-dir=" + t.TempDir(), "--workspace=" + t.TempDir()}, runOptions{
				beforeEmbeddedStart: func(cfg app.Config) error {
					if got := tt.configKey(cfg); got != key {
						t.Fatalf("embedded %s key = %q, want auth-file key", tt.provider, got)
					}
					return nil
				},
				runProgram: func(_ context.Context, model ui.Model) (tea.Model, error) {
					started = true
					return model, nil
				},
			})
			if err != nil || !started {
				t.Fatalf("embedded startup: started=%v err=%v", started, err)
			}
			log, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(log, []byte(tt.diagnostic)) || bytes.Contains(log, []byte(key)) {
				t.Fatalf("embedded %s diagnostic missing or leaked secret", tt.provider)
			}
		})
	}
}

func TestConventionalAuthFileIsIsolated(t *testing.T) {
	authPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "mecatl", "auth.yaml")
	if _, err := os.Stat(authPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated conventional auth path must not exist: %v", err)
	}
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil): %v", err)
	}
	if cfg.providerKeys.HasOpenAICodex() {
		t.Fatal("ordinary mecatui tests retained a conventional Codex credential")
	}
}

// syncBuffer is a bytes.Buffer guarded by a mutex, safe for concurrent writes
// from a drain goroutine and reads from the test goroutine (the plain
// bytes.Buffer shared across those two was the -race report).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startSignalChild launches the test binary as a child with the given
// MECATUI_TEST_SIGNAL_HANDLER mode and blocks until the child prints its
// "signal-handler ready" handshake (installed AFTER signal.Notify), so the
// parent's signals always land on an installed handler — never raced by -race
// startup latency. It returns the running cmd, a synchronized buffer that
// accumulates the child's merged output from the handshake onward, and a channel
// closed once that output has been fully drained.
func startSignalChild(t *testing.T, mode string) (*exec.Cmd, *syncBuffer, <-chan struct{}) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(exe, "-test.run", "TestSignalChildHarness$")
	cmd.Env = append(os.Environ(), "MECATUI_TEST_SIGNAL_HANDLER="+mode)

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Parent reads the handshake from the pipe; the child holds the write end.
	_ = pw.Close()

	out := &syncBuffer{}
	// Read until the ready line appears (bounded so a wedged child fails fast).
	deadline := time.Now().Add(15 * time.Second)
	tmp := make([]byte, 4096)
	for !strings.Contains(out.String(), "signal-handler ready") {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("child never signalled readiness; output so far: %q", out.String())
		}
		n, rerr := pr.Read(tmp)
		if n > 0 {
			_, _ = out.Write(tmp[:n])
		}
		if rerr != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("reading child handshake: %v (output: %q)", rerr, out.String())
		}
	}
	// Keep draining the pipe into out for the rest of the child's life.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(out, pr)
	}()
	return cmd, out, drained
}

// TestSignalChildHarness is a no-op in the parent; TestMain routes the child
// (MECATUI_TEST_SIGNAL_HANDLER set) into testSignalHandler before any test runs,
// so this body never executes in the child. It exists only to give the child's
// -test.run a valid target.
func TestSignalChildHarness(*testing.T) {}

// TestDoubleCtrlCForceExit spawns a child process with
// MECATUI_TEST_SIGNAL_HANDLER=second, sends two SIGINTs, and asserts exit code 130.
func TestDoubleCtrlCForceExit(t *testing.T) {
	cmd, out, drained := startSignalChild(t, "second")

	// First SIGINT — the child goroutine prints the graceful-shutdown line.
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("first signal: %v", err)
	}
	// Wait for the first signal to be handled before sending the second.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "shutting down gracefully") {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("child never handled first signal; output: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Second SIGINT — the child goroutine fires os.Exit(130).
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("second signal: %v", err)
	}

	err := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 130 {
		t.Fatalf("expected exit code 130, got %v (output: %q)", err, out.String())
	}
	<-drained
}

// TestSingleSignalGracefulExit spawns a child with
// MECATUI_TEST_SIGNAL_HANDLER=first, sends one SIGINT, and asserts exit 0 with the
// graceful-shutdown message on stderr.
func TestSingleSignalGracefulExit(t *testing.T) {
	cmd, out, drained := startSignalChild(t, "first")

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signal: %v", err)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("expected exit 0, got %v (output: %q)", err, out.String())
	}

	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatalf("child output did not drain after exit: %q", out.String())
	}

	if !strings.Contains(out.String(), "shutting down gracefully") {
		t.Errorf("expected output to mention 'shutting down gracefully', got %q", out.String())
	}
}
