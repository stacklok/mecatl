package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/stacklok/mecatl/internal/adapter/permconfig"
)

const customProviderSetupChoice = "custom"

// guidedSetup is the pre-TUI roll-in that offers `providers setup` when an
// interactive local launch finds no provider. Zero fields use the production
// terminal; tests replace them.
type guidedSetup struct {
	interactive func() bool                               // stdin AND stdout are terminals
	in          io.Reader                                 // answer to the offer
	out         io.Writer                                 // the offer
	run         func(context.Context, profilePaths) error // guided setup bound to the profile
}

func (g guidedSetup) isInteractive() bool {
	if g.interactive != nil {
		return g.interactive()
	}
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func (g guidedSetup) runSetup(ctx context.Context, paths profilePaths) error {
	if g.run != nil {
		return g.run(ctx, paths)
	}
	return newProviderCommands(paths).runSetup(ctx, invocationResolution{mode: modeProviderSetup}, os.Stdout, os.Stderr)
}

// eligible reports whether err is the no-provider failure of an interactive,
// non-headless, embedded launch with somewhere to write. It fails closed: any
// other failure, a recovery-only run, a mock run, a sessions browse, a debug
// session, a --prompt/--prompt-file launch, or a non-terminal stream never
// prompts.
func (g guidedSetup) eligible(cfg config, recoveryOnly bool, err error) bool {
	return errors.Is(err, errNoProviderConfigured) &&
		!recoveryOnly &&
		cfg.transportMode == modeLocal &&
		!cfg.mock &&
		!cfg.browseSessions &&
		cfg.debugTarget == "" &&
		cfg.prompt == "" && cfg.promptFile == "" &&
		cfg.paths().ConfigDir != "" &&
		g.isInteractive()
}

// rollIn offers guided setup after validation failed with cause. A decline
// returns cause unchanged and creates nothing. After a successful setup it
// re-parses the whole configuration (credentials, command_runner, and every other
// auth.yaml/settings.yaml-derived field) and re-runs full startup validation,
// including the posture refusal, so setup output can never bypass a backstop. It
// offers once; a setup that configures nothing fails validation instead of looping.
func (g guidedSetup) rollIn(res invocationResolution, cfg config, cause error) (config, error) {
	paths := cfg.paths()
	if !g.confirm(paths) {
		return cfg, cause
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := g.runSetup(ctx, paths); err != nil {
		return cfg, err
	}
	fresh, err := parseRunConfig(res)
	if err != nil {
		return cfg, err
	}
	fresh.microVMProgress, fresh.microVMSelected = cfg.microVMProgress, cfg.microVMSelected
	if err := validateRunConfig(fresh); err != nil {
		return cfg, err
	}
	if warning := fresh.providerKeys.AuthFileWarning; warning != "" && warning != cfg.providerKeys.AuthFileWarning {
		fmt.Fprintln(os.Stderr, "mecatui: WARNING: "+wrapAuthFileWarning(warning))
	}
	return fresh, nil
}

// confirm asks the Y/n question; empty, "y", and "yes" accept. EOF, a read or
// write failure, and every other answer decline.
func (g guidedSetup) confirm(paths profilePaths) bool {
	in, out := g.in, g.out
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stderr
	}
	if _, err := fmt.Fprint(out, guidedSetupPrompt(paths)); err != nil {
		return false
	}
	answer, err := readAnswerLine(in)
	answer = strings.ToLower(strings.TrimSpace(answer))
	affirmative := answer == "y" || answer == "yes"
	if err != nil {
		// Only a final unterminated line is an answer; a bare EOF declines.
		return errors.Is(err, io.EOF) && affirmative
	}
	return answer == "" || affirmative
}

// readAnswerLine reads one line a byte at a time so it never consumes input
// meant for the setup prompts that follow on the same stream.
func readAnswerLine(r io.Reader) (string, error) {
	var line []byte
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return string(line), nil
			}
			line = append(line, buf[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}

func guidedSetupPrompt(paths profilePaths) string {
	dir := paths.ConfigDir
	_, statErr := os.Stat(dir)
	missing := errors.Is(statErr, fs.ErrNotExist)
	const ask = " Run guided provider setup now? [Y/n] "
	if paths.Mode == profileModeCustom {
		if missing {
			dir += " (directory does not exist yet)"
		}
		return "Config directory " + dir + " has no LLM provider configured." + ask
	}
	if missing {
		dir += ", directory does not exist yet"
	}
	if paths.Mode == profileModeNamed {
		return fmt.Sprintf("Profile %q has no LLM provider configured (%s).", paths.Name, dir) + ask
	}
	return "No LLM provider configured (" + dir + ")." + ask
}

func (c providerCommands) runSetup(ctx context.Context, res invocationResolution, stdout, stderr io.Writer) error {
	if len(res.remaining) == 1 && isHelpMetaFlag(res.remaining[0]) {
		return providerHelpResult(stderr, providerActionSetup)
	}

	provider := res.providerName
	if provider == "" {
		var err error
		provider, err = c.chooseForSetup(ctx, stdout)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return providerCredentialCancellation(stderr)
			}
			return fmt.Errorf("providers setup: select provider: %w", err)
		}
		if provider == customProviderSetupChoice {
			provider, err = c.terminal.readField(ctx, "Custom provider ID (1-63 lowercase letters, digits, or hyphens; start with a letter and end with a letter or digit)")
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return providerCredentialCancellation(stderr)
				}
				return fmt.Errorf("providers setup: read provider name: %w", err)
			}
			if provider == "" {
				return errors.New("providers setup: custom provider name cannot be empty")
			}
			if err := permconfig.ValidateProviderID(provider); err != nil {
				return fmt.Errorf("providers setup: %w", err)
			}
		}
	}
	return c.runNamedSetup(ctx, provider, stdout, stderr)
}

func (c providerCommands) chooseForSetup(ctx context.Context, out io.Writer) (string, error) {
	inspection, err := c.inspectForEnrollment()
	if err != nil {
		return "", err
	}
	statuses := c.statuses(ctx, inspection, true)
	statuses = providerSetupCandidates(statuses)
	if _, err := fmt.Fprintln(out, "Provider setup\n\nChoose a provider:"); err != nil {
		return "", err
	}
	for i, status := range statuses {
		if _, err := fmt.Fprintf(out, "  %d. %s (%s)\n", i+1, status.Name, providerSetupCapability(status)); err != nil {
			return "", err
		}
	}
	if _, err := fmt.Fprintf(out, "  %d. custom (custom provider: API key, OIDC, or no authentication)\n", len(statuses)+1); err != nil {
		return "", err
	}
	selected, err := c.terminal.readField(ctx, "Selection")
	if err != nil {
		return "", err
	}
	choice, err := strconv.Atoi(strings.TrimSpace(selected))
	if err != nil || choice < 1 || choice > len(statuses)+1 {
		return "", errors.New("enter a listed provider number")
	}
	if choice == len(statuses)+1 {
		return customProviderSetupChoice, nil
	}
	return statuses[choice-1].Name, nil
}

func providerSetupCandidates(statuses []providerStatus) []providerStatus {
	candidates := slices.DeleteFunc(slices.Clone(statuses), func(status providerStatus) bool {
		if status.Name == openAICodexEndpointID {
			return !status.Configured
		}
		return status.Class == "custom" && status.AuthMethod == providerAuthNone
	})
	slices.SortFunc(candidates, func(a, b providerStatus) int { return strings.Compare(a.Name, b.Name) })
	return candidates
}

func providerSetupCapability(status providerStatus) string {
	switch status.Name {
	case toolHiveEndpointID:
		return "external lifecycle"
	case openAICodexEndpointID:
		return "manual credential"
	}
	if status.Class == "custom" {
		if status.AuthMethod == providerAuthOIDC {
			return "custom OIDC"
		}
		return "custom API key"
	}
	return "API key"
}

func (c providerCommands) runNamedSetup(ctx context.Context, provider string, stdout, stderr io.Writer) error {
	inspection, err := c.inspectForEnrollment()
	if err != nil {
		return err
	}
	for _, status := range c.statuses(ctx, inspection, true) {
		if status.Name != provider {
			continue
		}
		if provider == openAICodexEndpointID {
			if !status.Configured {
				return writeProviderStatus(stdout, status)
			}
			if _, err := fmt.Fprintln(stdout, "Reusing the locally usable manual OpenAI Codex subscription token; no credential writes or entitlement checks."); err != nil {
				return err
			}
			return c.offerSetupDefault(ctx, provider, "", stdout, stderr)
		}
		if status.AuthMethod == providerAuthNone {
			return c.offerSetupDefault(ctx, provider, "", stdout, stderr)
		}
		if status.AuthMethod != providerAuthAPIKey {
			if err := c.runCredential(ctx, invocationResolution{mode: modeProviderCredential, providerAction: providerActionLogin, providerName: provider}, stdout, stderr); err != nil {
				return err
			}
			if status.AuthMethod == providerAuthOIDC {
				return c.offerSetupDefault(ctx, provider, "Completed OIDC enrollment remains saved", stdout, stderr)
			}
			if status.AuthMethod == providerAuthExternal {
				return c.offerSetupDefault(ctx, provider, "Completed ToolHive login remains saved", stdout, stderr)
			}
			return nil
		}
		if status.Configured {
			reuse, err := c.confirmProviderAction(ctx, "Reuse the effective credential from "+providerDisplay(status.Source)+"? [y/N; no replaces it]")
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return providerCredentialCancellation(stderr)
				}
				return err
			}
			if reuse {
				return c.offerSetupDefault(ctx, provider, "", stdout, stderr)
			}
		}
		cfg, err := c.backend.loadCredentials()
		if err != nil {
			return err
		}
		err = c.runAPIKey(ctx, invocationResolution{providerAction: providerActionLogin, providerName: provider}, cfg.authPath, stdout, stderr)
		if errors.Is(err, errProviderSaveDeclined) {
			return nil
		}
		if err != nil {
			return err
		}
		return c.offerSetupDefault(ctx, provider, "API key remains saved", stdout, stderr)
	}
	return c.setupCustomProvider(ctx, provider, stdout, stderr)
}

func (c providerCommands) setupCustomProvider(ctx context.Context, provider string, stdout, stderr io.Writer) error {
	if err := c.runAdd(ctx, invocationResolution{mode: modeProviderAdd, providerAction: providerActionAdd, providerName: provider}, stdout, stderr); err != nil {
		return err
	}
	inspection, err := c.inspectForEnrollment()
	if err != nil {
		return fmt.Errorf("provider definition was saved; inspect before continuing: %w", err)
	}
	if _, exists := inspection.definitions[provider]; !exists {
		return fmt.Errorf("provider definition is no longer present; credentials may remain saved. Inspect `%s` and settings before retrying", c.paths.ProvidersCommand("status"))
	}
	for _, status := range c.statuses(ctx, inspection, true) {
		if status.Name == provider && (status.Configured || status.AuthMethod == providerAuthNone) {
			return c.offerSetupDefault(ctx, provider, "Provider definition and any completed credential enrollment remain saved", stdout, stderr)
		}
	}
	return nil
}

func (c providerCommands) offerSetupDefault(ctx context.Context, provider, committed string, stdout, stderr io.Writer) error {
	// Capture downstream cancellation output: the default action cannot claim
	// whole-command rollback after the independently committed key operation.
	var defaultErr strings.Builder
	err := c.setupDefault(ctx, provider, stdout, &defaultErr)
	if committed != "" && errors.Is(err, errProviderCredentialCancelled) {
		if _, writeErr := fmt.Fprintln(stderr, "Cancelled; "+committed+". Deployment default was not changed."); writeErr != nil {
			return writeErr
		}
		return errProviderCredentialCancelled
	}
	if _, writeErr := io.WriteString(stderr, defaultErr.String()); writeErr != nil {
		return writeErr
	}
	if committed != "" && err != nil {
		return fmt.Errorf("%s; default selection failed: %w", committed, err)
	}
	return err
}

func (c providerCommands) setupDefault(ctx context.Context, provider string, stdout, stderr io.Writer) error {
	selectDefault, err := c.confirmProviderAction(ctx, "Set this provider as the embedded deployment default? [y/N]")
	if errors.Is(err, context.Canceled) {
		return providerCredentialCancellation(stderr)
	}
	if err != nil || !selectDefault {
		return err
	}
	model, err := c.terminal.readField(ctx, "Model selector (blank keeps the current selector or declared default; no network lookup)")
	if errors.Is(err, context.Canceled) {
		return providerCredentialCancellation(stderr)
	}
	if err != nil {
		return err
	}
	var args []string
	if model != "" {
		args = []string{model}
	}
	return c.runSetDefault(ctx, invocationResolution{providerName: provider, remaining: args}, stdout, stderr)
}
