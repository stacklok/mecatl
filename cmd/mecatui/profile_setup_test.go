package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/llmendpoint"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/cliconfig"
)

// The guided-setup roll-in tests drive runWithOptions with every terminal seam
// injected. Each plants the poisoned default profile (newProfileWiringEnv): the
// default profile satisfies provider validation, so a run that silently fell back
// to it would pass, while the selected fresh profile has nothing configured.

var errGuidedSetupStop = errors.New("startup validation passed")

type guidedSetupHarness struct {
	t           *testing.T
	env         *profileWiringEnv
	prompts     strings.Builder
	setupCalls  int
	startedWith *app.Config
}

func newGuidedSetupHarness(t *testing.T) *guidedSetupHarness {
	t.Helper()
	return &guidedSetupHarness{t: t, env: newProfileWiringEnv(t)}
}

// run launches mecatui and returns runWithOptions' error. Reaching the embedded
// start hook is the proof startup validation passed; it stops there.
func (h *guidedSetupHarness) run(interactive bool, answer string, setup func(context.Context, profilePaths) error, args ...string) error {
	h.t.Helper()
	argv := append([]string{"mecatui"}, args...)
	argv = append(argv, "--workspace", canonicalTempDir(h.t), "--quiet", "--product-metrics=false", "--toolhive-llm=false")
	return runWithOptions(argv, runOptions{
		beforeEmbeddedStart: func(cfg app.Config) error {
			h.startedWith = &cfg
			return errGuidedSetupStop
		},
		guidedSetup: guidedSetup{
			interactive: func() bool { return interactive },
			in:          strings.NewReader(answer),
			out:         &h.prompts,
			run: func(ctx context.Context, paths profilePaths) error {
				h.setupCalls++
				if setup == nil {
					h.t.Fatal("guided setup ran unexpectedly")
				}
				return setup(ctx, paths)
			},
		},
	})
}

// provisionOpenAI is the real `providers setup openai` flow bound to the
// profile, answering its prompts as an operator who saves a key and sets no default.
func provisionOpenAI(t *testing.T) func(context.Context, profilePaths) error {
	return func(ctx context.Context, paths profilePaths) error {
		commands := newProviderCommands(paths)
		commands.backend.prepareOIDCRoot = nil
		commands.backend.toolHiveAvailable = func() bool { return false }
		commands.terminal.readField = providerInput(t, "yes", "no")
		commands.terminal.readAPIKey = func(context.Context, string) (string, error) { return "sk-fresh-profile", nil }
		return commands.runSetup(ctx, invocationResolution{mode: modeProviderSetup, providerName: "openai"}, io.Discard, io.Discard)
	}
}

func setEmbeddedPrivileged(t *testing.T, privileged bool) {
	t.Helper()
	old := embeddedPrivileged
	embeddedPrivileged = func() bool { return privileged }
	t.Cleanup(func() { embeddedPrivileged = old })
}

func freshProfileHint(err error) bool {
	return err != nil && errors.Is(err, errNoProviderConfigured) && strings.Contains(err.Error(), "`mecatui --profile fresh providers setup`")
}

func TestGuidedSetupAcceptOnFreshNamedProfile(t *testing.T) {
	h := newGuidedSetupHarness(t)
	fresh := mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})
	if !strings.HasSuffix(fresh.ConfigDir, filepath.Join("mecatl", "profiles", "fresh")) {
		t.Fatalf("fresh config dir = %q", fresh.ConfigDir)
	}
	assertNotExist(t, fresh.ConfigDir)

	err := h.run(true, "\n", provisionOpenAI(t), "--profile", "fresh")
	if !errors.Is(err, errGuidedSetupStop) {
		t.Fatalf("run = %v, want startup to proceed after setup", err)
	}
	want := `Profile "fresh" has no LLM provider configured (` + fresh.ConfigDir + `, directory does not exist yet). Run guided provider setup now? [Y/n] `
	if got := h.prompts.String(); got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
	if h.setupCalls != 1 {
		t.Errorf("setup ran %d times, want 1", h.setupCalls)
	}
	auth, readErr := os.ReadFile(fresh.AuthPath())
	if readErr != nil || !strings.Contains(string(auth), "sk-fresh-profile") {
		t.Fatalf("profile auth.yaml = %q, %v", auth, readErr)
	}
	if h.startedWith == nil || h.startedWith.ConfigDir != fresh.ConfigDir {
		t.Fatalf("embedded start config = %+v, want ConfigDir %q", h.startedWith, fresh.ConfigDir)
	}
	// rollIn must hand embeddedConfig the re-resolved configuration carrying the
	// key setup just saved, not the stale pre-setup one (which had no key; the
	// poisoned default profile's key is "poison-key").
	if h.startedWith.OpenAIKey != "sk-fresh-profile" {
		t.Errorf("embedded start OpenAIKey = %q, want the key saved by setup", h.startedWith.OpenAIKey)
	}
	h.env.assertPoisonUntouched(t)
}

func TestGuidedSetupAcceptedAnswers(t *testing.T) {
	for _, answer := range []string{"\n", "y\n", "YES\n", " Yes \n", "y"} {
		t.Run(fmt.Sprintf("%q", answer), func(t *testing.T) {
			h := newGuidedSetupHarness(t)
			err := h.run(true, answer, provisionOpenAI(t), "--profile", "fresh")
			if !errors.Is(err, errGuidedSetupStop) || h.setupCalls != 1 {
				t.Fatalf("run = %v, setup calls = %d", err, h.setupCalls)
			}
		})
	}
}

func TestGuidedSetupPostureRefusalRunsAfterSetup(t *testing.T) {
	writeProfile := func(paths profilePaths) {
		writeProfileTestFile(t, paths.AuthPath(), "providers:\n  openai:\n    api_key: profile-key\n")
		// A YAML-only allow-all tier written (or already present) in the profile.
		writeProfileTestFile(t, paths.SettingsPath(), "posture: auto\n")
	}
	t.Run("refused as privileged root", func(t *testing.T) {
		h := newGuidedSetupHarness(t)
		setEmbeddedPrivileged(t, true)
		err := h.run(true, "\n", func(_ context.Context, paths profilePaths) error {
			writeProfile(paths)
			return nil
		}, "--profile", "fresh")
		if err == nil || !strings.Contains(err.Error(), `posture "auto" refused`) {
			t.Fatalf("run = %v, want the posture refusal after setup", err)
		}
		if h.startedWith != nil {
			t.Fatal("embedded start ran despite the posture refusal")
		}
	})
	t.Run("positive control when unprivileged", func(t *testing.T) {
		h := newGuidedSetupHarness(t)
		setEmbeddedPrivileged(t, false)
		err := h.run(true, "\n", func(_ context.Context, paths profilePaths) error {
			writeProfile(paths)
			return nil
		}, "--profile", "fresh")
		if !errors.Is(err, errGuidedSetupStop) {
			t.Fatalf("run = %v, want startup to proceed", err)
		}
	})
}

func TestGuidedSetupFailureAndCancellationStopCleanly(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"cancelled", errProviderCredentialCancelled},
		{"failed", errors.New("providers setup: boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGuidedSetupHarness(t)
			err := h.run(true, "\n", func(context.Context, profilePaths) error { return tc.err }, "--profile", "fresh")
			if !errors.Is(err, tc.err) {
				t.Fatalf("run = %v, want %v", err, tc.err)
			}
			if h.setupCalls != 1 || h.startedWith != nil {
				t.Fatalf("setup calls = %d, started = %v; want one setup call and no startup", h.setupCalls, h.startedWith != nil)
			}
		})
	}
}

func TestGuidedSetupWithoutConfiguredProviderFailsOnceWithoutLooping(t *testing.T) {
	h := newGuidedSetupHarness(t)
	err := h.run(true, "\n\n\n", func(context.Context, profilePaths) error { return nil }, "--profile", "fresh")
	if !freshProfileHint(err) {
		t.Fatalf("run = %v, want the missing-provider error with the profile hint", err)
	}
	if h.setupCalls != 1 || strings.Count(h.prompts.String(), "[Y/n]") != 1 {
		t.Fatalf("setup calls = %d, prompts = %q; want exactly one offer", h.setupCalls, h.prompts.String())
	}
	if h.startedWith != nil {
		t.Fatal("embedded start ran without a provider")
	}
}

func TestGuidedSetupDeclineOnDefaultProfileCreatesNothing(t *testing.T) {
	h := newGuidedSetupHarness(t)
	// The poisoned default profile would satisfy validation; point the default
	// config home at an empty directory so the default profile has no provider.
	empty := filepath.Join(h.env.root, "empty-config")
	t.Setenv("XDG_CONFIG_HOME", empty)
	err := h.run(true, "n\n", nil)
	if err == nil || !errors.Is(err, errNoProviderConfigured) {
		t.Fatalf("run = %v, want the missing-provider error", err)
	}
	if !strings.Contains(err.Error(), "`mecatui providers setup`") || strings.Contains(err.Error(), "--profile") {
		t.Fatalf("default profile hint = %v, want the plain `mecatui providers setup` command", err)
	}
	if want := "No LLM provider configured (" + filepath.Join(empty, "mecatl") + ", directory does not exist yet). Run guided provider setup now? [Y/n] "; h.prompts.String() != want {
		t.Errorf("prompt = %q, want %q", h.prompts.String(), want)
	}
	if h.setupCalls != 0 || h.startedWith != nil {
		t.Fatalf("setup calls = %d, started = %v", h.setupCalls, h.startedWith != nil)
	}
	assertNotExist(t, empty)
}

func TestGuidedSetupDeclineCreatesNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "no\n", "NO\n", "", "maybe\n"} {
		t.Run(fmt.Sprintf("%q", answer), func(t *testing.T) {
			h := newGuidedSetupHarness(t)
			fresh := mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})
			err := h.run(true, answer, nil, "--profile", "fresh")
			if !freshProfileHint(err) {
				t.Fatalf("run = %v, want the missing-provider error with the profile hint", err)
			}
			if h.setupCalls != 0 || h.startedWith != nil {
				t.Fatalf("setup calls = %d, started = %v", h.setupCalls, h.startedWith != nil)
			}
			assertNotExist(t, fresh.ConfigDir)
			assertNotExist(t, fresh.StateDir)
			assertNotExist(t, fresh.DataDir)
			h.env.assertPoisonUntouched(t)
		})
	}
}

func TestGuidedSetupNeverPromptsOffTheInteractiveHappyPath(t *testing.T) {
	prompt := filepath.Join(canonicalTempDir(t), "prompt.txt")
	writeProfileTestFile(t, prompt, "hello\n")
	for _, tc := range []struct {
		name        string
		interactive bool
		args        []string
	}{
		{"non-terminal", false, []string{"--profile", "fresh"}},
		{"prompt flag", true, []string{"--profile", "fresh", "--prompt", "hello"}},
		{"prompt file flag", true, []string{"--profile", "fresh", "--prompt-file", prompt}},
		{"sessions browse", true, []string{"--profile", "fresh", "sessions"}},
		{"debug session", true, []string{"--profile", "fresh", "debug", "sess-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGuidedSetupHarness(t)
			fresh := mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})
			argv := append([]string{"mecatui"}, tc.args...)
			argv = append(argv, "--workspace", canonicalTempDir(t), "--quiet", "--product-metrics=false", "--toolhive-llm=false")
			err := runWithOptions(argv, runOptions{guidedSetup: guidedSetup{
				interactive: func() bool { return tc.interactive },
				in:          failingReader{t},
				out:         &h.prompts,
				run:         func(context.Context, profilePaths) error { t.Fatal("setup ran"); return nil },
			}})
			if !freshProfileHint(err) {
				t.Fatalf("run = %v, want the missing-provider error with the profile hint", err)
			}
			if h.prompts.Len() != 0 {
				t.Fatalf("prompted: %q", h.prompts.String())
			}
			assertNotExist(t, fresh.ConfigDir)
		})
	}
}

type failingReader struct{ t *testing.T }

func (r failingReader) Read([]byte) (int, error) {
	r.t.Helper()
	r.t.Fatal("stdin was read")
	return 0, io.EOF
}

func TestGuidedSetupDoesNotOfferForOtherValidationFailures(t *testing.T) {
	h := newGuidedSetupHarness(t)
	fresh := mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})
	writeProfileTestFile(t, fresh.SettingsPath(), "providers: 5\n")
	err := h.run(true, "\n", nil, "--profile", "fresh")
	if err == nil || errors.Is(err, errNoProviderConfigured) {
		t.Fatalf("run = %v, want a non-sentinel configuration error", err)
	}
	if h.prompts.Len() != 0 || h.setupCalls != 0 {
		t.Fatalf("offered setup for an unrelated failure: prompts=%q calls=%d", h.prompts.String(), h.setupCalls)
	}
}

func TestGuidedSetupEligibility(t *testing.T) {
	newProfileWiringEnv(t)
	noProvider := validateEmbeddedProvider(config{transportMode: modeLocal, profilePaths: mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})})
	if !errors.Is(noProvider, errNoProviderConfigured) {
		t.Fatalf("validateEmbeddedProvider = %v, want the sentinel", noProvider)
	}
	g := guidedSetup{interactive: func() bool { return true }}
	local := config{transportMode: modeLocal, profilePaths: mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})}
	if !g.eligible(local, false, noProvider) {
		t.Fatal("baseline interactive local launch must be eligible")
	}
	connect, mock := local, local
	connect.transportMode = modeConnect
	mock.mock = true
	// `mecatui --profile fresh sessions` is a local embedded launch whose only
	// disqualifier is the sessions browse.
	browse := profileRunConfig(t, "--profile", "fresh", "sessions", "--workspace", canonicalTempDir(t))
	if !browse.browseSessions || browse.transportMode != modeLocal {
		t.Fatalf("sessions config: browseSessions=%v mode=%v", browse.browseSessions, browse.transportMode)
	}
	browse.browseSessions = false
	if !g.eligible(browse, false, noProvider) {
		t.Fatal("control: the same launch without the sessions browse must be eligible")
	}
	browse.browseSessions = true
	debugCfg := profileRunConfig(t, "--profile", "fresh", "debug", "sess-1", "--workspace", canonicalTempDir(t))
	if debugCfg.debugTarget != "sess-1" || debugCfg.transportMode != modeLocal {
		t.Fatalf("debug config: debugTarget=%q mode=%v", debugCfg.debugTarget, debugCfg.transportMode)
	}
	debugCfg.debugTarget = ""
	if !g.eligible(debugCfg, false, noProvider) {
		t.Fatal("control: the same launch without debugTarget must be eligible")
	}
	debugCfg.debugTarget = "sess-1"
	for name, tc := range map[string]struct {
		cfg          config
		recoveryOnly bool
		err          error
	}{
		"recovery only": {local, true, noProvider},
		"connect":       {connect, false, noProvider},
		"mock":          {mock, false, noProvider},
		"sessions":      {browse, false, noProvider},
		"debug":         {debugCfg, false, noProvider},
		"other error":   {local, false, errors.New("resolve operator provider configuration: bad yaml")},
	} {
		if g.eligible(tc.cfg, tc.recoveryOnly, tc.err) {
			t.Errorf("%s must not be eligible", name)
		}
	}
}

func TestGuidedSetupPromptNamesTheTarget(t *testing.T) {
	e := newProfileWiringEnv(t)
	custom := filepath.Join(e.root, "custom")
	customSel := profileSelection{ConfigDir: filepath.Join(custom, "config"), StateDir: filepath.Join(custom, "state"), DataDir: filepath.Join(custom, "data"), ConfigDirSet: true, StateDirSet: true, DataDirSet: true}
	named := mustProfilePaths(t, profileSelection{Profile: "wrk", ProfileSet: true})
	def := mustProfilePaths(t, profileSelection{})
	const ask = " Run guided provider setup now? [Y/n] "

	// Missing directories: a typo such as --profile wrk is visible before anything is created.
	customPaths := mustProfilePaths(t, customSel)
	for _, tc := range []struct {
		name  string
		paths profilePaths
		want  string
	}{
		{"named missing", named, `Profile "wrk" has no LLM provider configured (` + named.ConfigDir + `, directory does not exist yet).` + ask},
		{"custom missing", customPaths, "Config directory " + customPaths.ConfigDir + " (directory does not exist yet) has no LLM provider configured." + ask},
	} {
		if got := guidedSetupPrompt(tc.paths); got != tc.want {
			t.Errorf("%s prompt = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got, want := guidedSetupPrompt(def), "No LLM provider configured ("+def.ConfigDir+")."+ask; got != want {
		t.Errorf("default existing prompt = %q, want %q", got, want)
	}

	// Existing directories drop the note.
	for _, dir := range []string{named.ConfigDir, customPaths.ConfigDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := guidedSetupPrompt(named), `Profile "wrk" has no LLM provider configured (`+named.ConfigDir+`).`+ask; got != want {
		t.Errorf("named existing prompt = %q, want %q", got, want)
	}
	if got, want := guidedSetupPrompt(customPaths), "Config directory "+customPaths.ConfigDir+" has no LLM provider configured."+ask; got != want {
		t.Errorf("custom existing prompt = %q, want %q", got, want)
	}

	// The default profile with no config directory yet.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.root, "empty-config"))
	def = mustProfilePaths(t, profileSelection{})
	if got, want := guidedSetupPrompt(def), "No LLM provider configured ("+def.ConfigDir+", directory does not exist yet)."+ask; got != want {
		t.Errorf("default missing prompt = %q, want %q", got, want)
	}
}

func TestValidateEmbeddedProviderSentinelOnlyForNoProvider(t *testing.T) {
	e := newProfileWiringEnv(t)
	fresh := mustProfilePaths(t, profileSelection{Profile: "fresh", ProfileSet: true})
	cfg := config{transportMode: modeLocal, profilePaths: fresh}
	err := validateEmbeddedProvider(cfg)
	if !errors.Is(err, errNoProviderConfigured) || !strings.Contains(err.Error(), "`mecatui --profile fresh providers setup`") {
		t.Fatalf("no-provider error = %v", err)
	}
	if !strings.HasPrefix(err.Error(), "no LLM provider configured for the embedded server. Choose one:\n") {
		t.Fatalf("message changed: %q", err.Error())
	}
	writeProfileTestFile(t, fresh.SettingsPath(), "providers: 5\n")
	if err := validateEmbeddedProvider(cfg); err == nil || errors.Is(err, errNoProviderConfigured) {
		t.Fatalf("parse error = %v, must not match the sentinel", err)
	}
	e.assertPoisonUntouched(t)
}

func TestProviderCommandsProfileAwareHints(t *testing.T) {
	e := newProfileWiringEnv(t)
	def := mustProfilePaths(t, profileSelection{})
	work := mustProfilePaths(t, profileSelection{Profile: "work", ProfileSet: true})
	customRoot := filepath.Join(e.root, "custom dir")
	custom := mustProfilePaths(t, profileSelection{
		ConfigDir: filepath.Join(customRoot, "config"), ConfigDirSet: true,
		StateDir: filepath.Join(customRoot, "state"), StateDirSet: true,
		DataDir: filepath.Join(customRoot, "data"), DataDirSet: true,
	})

	if got := def.ProvidersCommand(""); got != "mecatui providers" {
		t.Fatalf("default empty subcommand = %q", got)
	}
	if got := def.ProvidersCommand("status"); got != "mecatui providers status" {
		t.Fatalf("default status = %q", got)
	}
	if got := work.ProvidersCommand(""); got != "mecatui --profile work providers" {
		t.Fatalf("named empty subcommand = %q", got)
	}
	if got := work.ProvidersCommand("login corp"); got != "mecatui --profile work providers login corp" {
		t.Fatalf("named login = %q", got)
	}
	if got, want := custom.ProvidersCommand("setup"), "mecatui "+custom.SelectorHint()+" providers setup"; got != want {
		t.Fatalf("custom setup = %q, want %q", got, want)
	}
	if got := def.LoginCommand(""); got != "mecatui login" {
		t.Fatalf("default empty login = %q", got)
	}
	if got := def.LoginCommand("gw.example:443"); got != "mecatui login gw.example:443" {
		t.Fatalf("default target login = %q", got)
	}
	if got := work.LoginCommand(""); got != "mecatui --profile work login" {
		t.Fatalf("named empty login = %q", got)
	}
	if got := work.LoginCommand("ADDRESS"); got != "mecatui --profile work login ADDRESS" {
		t.Fatalf("named target login = %q", got)
	}
	if got, want := custom.LoginCommand("gw.example:443"), "mecatui "+custom.SelectorHint()+" login gw.example:443"; got != want {
		t.Fatalf("custom login = %q, want %q", got, want)
	}

	assertProfileScoped := func(t *testing.T, text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("output %q missing %q", text, want)
			}
		}
		if strings.Contains(text, "mecatui providers") {
			t.Errorf("output %q contains bare default-profile hint `mecatui providers`", text)
		}
	}

	t.Run("status empty and unknown provider", func(t *testing.T) {
		cmds := providerCommands{
			paths: work,
			backend: providerBackend{
				inspect:           func() (providerInspection, error) { return providerInspection{}, nil },
				toolHiveAvailable: func() bool { return false },
			},
		}
		var out bytes.Buffer
		if err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus}, &out, io.Discard); err != nil {
			t.Fatalf("runStatus empty: %v", err)
		}
		assertProfileScoped(t, out.String(),
			"`mecatui --profile work providers setup`",
			"`mecatui --profile work providers add PROVIDER`",
		)
		err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus, providerName: "missing"}, io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected unknown provider error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers`")
	})

	t.Run("status next steps across provider classes", func(t *testing.T) {
		oidcNotEnrolled := permconfig.ProviderDefinition{ID: "corp-oidc", APIFlavor: "openai-chat-completions", BaseURL: "https://oidc.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		oidcExpired := permconfig.ProviderDefinition{ID: "corp-exp", APIFlavor: "openai-chat-completions", BaseURL: "https://exp.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		cmds := providerCommands{
			paths: work,
			backend: providerBackend{
				toolHiveAvailable: func() bool { return false },
				inspect: func() (providerInspection, error) {
					return providerInspection{
						credentials:      cliconfig.ResolvedCredentials{OpenAI: "sk-work"},
						selectedProvider: "removed-default",
						definitions: permconfig.ProviderDefinitions{
							"corp-ready": {ID: "corp-ready", APIFlavor: "openai-chat-completions", BaseURL: "https://ready.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthNone}},
							"corp-key":   {ID: "corp-key", APIFlavor: "openai-chat-completions", BaseURL: "https://key.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthAPIKey}},
							"corp-oidc":  oidcNotEnrolled,
							"corp-exp":   oidcExpired,
						},
					}, nil
				},
				openOIDCRuntime: func(_ context.Context, def permconfig.ProviderDefinition, _ bool, _ io.Writer) (nativeEndpointRuntime, error) {
					if def.ID == "corp-exp" {
						return profileHintOIDCRuntime{status: llmendpoint.StatusExpired}, nil
					}
					return profileHintOIDCRuntime{status: llmendpoint.StatusNotEnrolled}, nil
				},
			},
		}
		var out bytes.Buffer
		if err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus}, &out, io.Discard); err != nil {
			t.Fatalf("runStatus: %v", err)
		}
		assertProfileScoped(t, out.String(),
			"`mecatui --profile work providers set-default PROVIDER MODEL`",
			"`mecatui --profile work providers set-default corp-ready`",
			"`mecatui --profile work providers login corp-key`",
			"`mecatui --profile work providers login corp-oidc`",
			"`mecatui --profile work providers login corp-exp`",
		)
	})

	t.Run("add duplicate and no-login hints", func(t *testing.T) {
		dup := providerCommands{
			paths: work,
			backend: providerBackend{
				inspect: func() (providerInspection, error) {
					return providerInspection{definitions: permconfig.ProviderDefinitions{"corp": {ID: "corp"}}}, nil
				},
			},
		}
		err := dup.runAdd(t.Context(), invocationResolution{mode: modeProviderAdd, providerAction: providerActionAdd, providerName: "corp"}, io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected duplicate provider error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers login corp`")

		add := providerCommands{
			paths: work,
			terminal: providerTerminal{
				readField: providerInput(t, "https://corp.example/v1", "1", "gpt-5", "1"),
			},
			backend: providerBackend{
				settingsPath: work.SettingsPath,
				inspect:      func() (providerInspection, error) { return providerInspection{}, nil },
				updateProviderMap: func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error) {
					return authfile.CommitDurable, nil
				},
			},
		}
		var out bytes.Buffer
		err = add.runAdd(t.Context(), invocationResolution{
			mode: modeProviderAdd, providerAction: providerActionAdd, providerName: "corp", remaining: []string{"--no-login"},
		}, &out, io.Discard)
		if err != nil {
			t.Fatalf("runAdd --no-login: %v", err)
		}
		assertProfileScoped(t, out.String(), "Next login command: mecatui --profile work providers login corp\n")
	})

	t.Run("credential set-default and setup recovery hints", func(t *testing.T) {
		cmds := providerCommands{
			paths: work,
			terminal: providerTerminal{
				readAPIKey: func(context.Context, string) (string, error) { return "sk-test", nil },
				readField:  func(context.Context, string) (string, error) { return "y", nil },
			},
			backend: providerBackend{
				settingsPath: work.SettingsPath,
				loadCredentials: func() (providerCredentialConfig, error) {
					return providerCredentialConfig{authPath: work.AuthPath()}, nil
				},
				updateAPIKey: func(context.Context, string, authfile.APIKeyUpdate) (authfile.CommitState, error) {
					return authfile.CommitReplacementAppliedDurabilityUnknown, errors.New("sync failed")
				},
				resolveDefault: func(context.Context, string, string) (string, string, error) {
					return "openai", "gpt-5", nil
				},
				updateDefaults: func(context.Context, string, permconfig.DefaultUpdate) (authfile.CommitState, error) {
					return authfile.CommitReplacementAppliedDurabilityUnknown, errors.New("sync failed")
				},
				openOIDCRuntime: func(context.Context, permconfig.ProviderDefinition, bool, io.Writer) (nativeEndpointRuntime, error) {
					return profileHintOIDCRuntime{loginErr: context.Canceled, logoutErr: context.Canceled}, nil
				},
				inspect: func() (providerInspection, error) { return providerInspection{}, nil },
				updateProviderMap: func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error) {
					return authfile.CommitDurable, nil
				},
			},
		}

		err := cmds.runAPIKey(t.Context(), invocationResolution{providerAction: providerActionLogin, providerName: "openai"}, work.AuthPath(), io.Discard, io.Discard)
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status openai`")

		var stderr bytes.Buffer
		oidcDef := permconfig.ProviderDefinition{ID: "corp", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		_ = cmds.runOIDC(t.Context(), invocationResolution{providerAction: providerActionLogin, providerName: "corp"}, oidcDef, io.Discard, &stderr)
		assertProfileScoped(t, stderr.String(), "`mecatui --profile work providers status`")
		stderr.Reset()
		_ = cmds.runOIDC(t.Context(), invocationResolution{providerAction: providerActionLogout, providerName: "corp"}, oidcDef, io.Discard, &stderr)
		assertProfileScoped(t, stderr.String(), "`mecatui --profile work providers status`")

		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogin, "corp", llmendpoint.ErrNotEnrolled).Error(), "`mecatui --profile work providers login corp`")
		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogout, "corp", llmendpoint.ErrNotEnrolled).Error(), "`mecatui --profile work providers status corp`")
		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogin, "corp", errors.New("boom")).Error(), "`mecatui --profile work providers status corp`")

		err = cmds.runSetDefault(t.Context(), invocationResolution{mode: modeProviderSetDefault, providerName: "openai"}, io.Discard, io.Discard)
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status`")

		cmds.terminal.readField = providerInput(t, "https://corp.example/v1", "1", "gpt-5", "3")
		err = cmds.setupCustomProvider(t.Context(), "corp", io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected disappeared provider definition error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status`")
	})

	e.assertPoisonUntouched(t)
}

type profileHintOIDCRuntime struct {
	status    llmendpoint.Status
	loginErr  error
	logoutErr error
}

func (r profileHintOIDCRuntime) Login(context.Context) error               { return r.loginErr }
func (r profileHintOIDCRuntime) Status(context.Context) llmendpoint.Status { return r.status }
func (r profileHintOIDCRuntime) Logout(context.Context) error              { return r.logoutErr }
func (profileHintOIDCRuntime) Close() error                                { return nil }
