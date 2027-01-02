package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/internal/adapter/llmendpoint"
	"github.com/stacklok/mecatl/internal/adapter/oidcclient"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

type providerCredentialConfig struct {
	definitions permconfig.ProviderDefinitions
	authPath    string
}

func currentProviderCredentialConfig(paths profilePaths) (providerCredentialConfig, error) {
	env := paths.ResolveEnv()
	resolver := permconfig.NewWithEnv(permconfig.Options{Conventional: true}, env)
	definitions, _, err := resolver.OperatorProviders()
	if err != nil {
		return providerCredentialConfig{}, err
	}
	path := authfile.DefaultPath(env)
	if store := resolver.OperatorCredentialStore(); store != nil && store.APIKey != nil {
		path = store.APIKey.File
	}
	return providerCredentialConfig{definitions: definitions, authPath: path}, nil
}

var (
	errProviderCredentialCancelled = errors.New("provider credential prompt cancelled")
	errProviderSaveDeclined        = errors.New("provider API key save declined")
)

func (c providerCommands) runCredential(ctx context.Context, res invocationResolution, stdout, stderr io.Writer) (err error) {
	defer func() {
		if errors.Is(err, errProviderSaveDeclined) {
			err = nil
		}
	}()
	if len(res.remaining) == 1 && isHelpMetaFlag(res.remaining[0]) {
		return providerHelpResult(stderr, res.providerAction)
	}
	if res.providerName == chatGPTEndpointID {
		return c.runChatGPTCredential(ctx, res, stdout, stderr)
	}
	if res.providerName == toolHiveEndpointID {
		if err := rejectLoopbackCustodyFlags(res.loginOpts); err != nil {
			return err
		}
		return c.runToolHiveCredential(ctx, res, stderr)
	}
	cfg, err := c.backend.loadCredentials()
	if err != nil {
		return fmt.Errorf("providers %s: load configured providers: %w", res.providerAction, err)
	}
	if isBuiltinAPIKeyProvider(res.providerName) {
		if err := rejectBrowserLoginFlags(res.loginOpts); err != nil {
			return err
		}
		return c.runAPIKey(ctx, res, cfg.authPath, stdout, stderr)
	}
	definition, ok := cfg.definitions[res.providerName]
	if !ok {
		return fmt.Errorf("provider %q is not a configured custom provider; login and logout are unavailable", res.providerName)
	}
	switch definition.Auth.Method {
	case providerAuthAPIKey:
		if err := rejectBrowserLoginFlags(res.loginOpts); err != nil {
			return err
		}
		return c.runAPIKey(ctx, res, cfg.authPath, stdout, stderr)
	case providerAuthOIDC:
		if err := rejectLoopbackCustodyFlags(res.loginOpts); err != nil {
			return err
		}
		return c.runOIDC(ctx, res, definition, stdout, stderr)
	default:
		return fmt.Errorf("provider %q uses auth.method %q; login and logout require locally managed credentials", res.providerName, definition.Auth.Method)
	}
}

// rejectLoopbackCustodyFlags refuses the fixed callback-port and credential-store
// flags for providers that do not support them, even when set to default values.
func rejectLoopbackCustodyFlags(opts providerLoginOptions) error {
	switch {
	case opts.callbackPortSet:
		return errors.New("providers login: --callback-port is available only for chatgpt")
	case opts.credentialStoreSet:
		return errors.New("providers login: --credential-store is available only for chatgpt")
	}
	return nil
}

// rejectBrowserLoginFlags refuses every browser-login flag for API-key providers.
func rejectBrowserLoginFlags(opts providerLoginOptions) error {
	if opts.noBrowser {
		return errors.New("providers login: --no-browser is available only for auth.method oidc, toolhive, and chatgpt")
	}
	return rejectLoopbackCustodyFlags(opts)
}

func isBuiltinAPIKeyProvider(provider string) bool {
	_, ok := stockAPIKeyProviderFor(provider)
	return ok
}

func (c providerCommands) runAPIKey(ctx context.Context, res invocationResolution, authPath string, stdout, stderr io.Writer) error {
	var key *string
	if res.providerAction == providerActionLogin {
		if err := writeProviderKeyGuidance(stderr, res.providerName); err != nil {
			return err
		}
		inspection, err := c.inspectForEnrollment()
		if err != nil {
			return err
		}
		if strings.HasSuffix(inspection.sources[res.providerName], " (environment)") {
			if _, err := fmt.Fprintln(stderr, "Warning: the effective environment credential will still win over the saved file key; saving does not change that environment."); err != nil {
				return err
			}
		}
		entered, err := c.terminal.readAPIKey(ctx, res.providerName)
		if err != nil {
			return c.providerKeyReadError(err, stderr)
		}
		if err := validateProviderAPIKey(entered); err != nil {
			return err
		}
		save, err := c.confirmProviderAction(ctx, "Save this API key to the configured owner-only plaintext file? [y/N]")
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return c.credentialCancellation(stderr)
			}
			return errors.New("providers login: could not confirm saving; no API key saved")
		}
		if !save {
			if _, err := fmt.Fprintln(stdout, "API key not saved; no credential changes made."); err != nil {
				return err
			}
			return errProviderSaveDeclined
		}
		key = &entered
	}
	state, err := c.backend.updateAPIKey(ctx, authPath, authfile.APIKeyUpdate{Provider: res.providerName, APIKey: key})
	if state == authfile.CommitReplacementAppliedDurabilityUnknown {
		return fmt.Errorf("providers: replacement_applied_durability_unknown; the API key change may already be active; crash durability is uncertain. Inspect `%s` and the configured credential file before a manual retry", c.paths.ProvidersCommand("status "+providerDisplay(res.providerName)))
	}
	if err != nil {
		if state == authfile.CommitNotApplied && errors.Is(err, context.Canceled) {
			return c.credentialCancellation(stderr)
		}
		return fmt.Errorf("providers %s: update locally managed API key: %w", res.providerAction, err)
	}
	if res.providerAction == providerActionLogin {
		if state == authfile.CommitNoop {
			_, err = fmt.Fprintf(stdout, "API key for provider %q is already configured\n", res.providerName)
		} else {
			_, err = fmt.Fprintf(stdout, "API key saved for provider %q\n", res.providerName)
		}
		return err
	}
	if state == authfile.CommitNoop {
		_, err = fmt.Fprintf(stdout, "no locally managed API key for provider %q\n", res.providerName)
	} else {
		_, err = fmt.Fprintf(stdout, "removed locally managed API key for provider %q\n", res.providerName)
	}
	return err
}

// Only fixed, reader-owned errors may cross the secret-input boundary verbatim.
func (c providerCommands) providerKeyReadError(err error, stderr io.Writer) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return c.credentialCancellation(stderr)
	}
	var safeError providerTerminalError
	if errors.As(err, &safeError) {
		return safeError
	}
	return errors.New("providers login: could not read API key from the local terminal")
}

func validateProviderAPIKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("providers login: API key cannot be empty")
	}
	if !utf8.ValidString(key) || strings.ContainsFunc(key, func(r rune) bool { return !unicode.IsPrint(r) || isTrustControl(r) }) {
		return errors.New("providers login: API key contains unsupported control characters or invalid text")
	}
	return nil
}

func (c providerCommands) runOIDC(ctx context.Context, res invocationResolution, definition permconfig.ProviderDefinition, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, nativeLLMEnrollmentTimeout)
	defer cancel()
	noBrowser := res.loginOpts.noBrowser
	rootWasAbsent := false
	if res.providerAction == providerActionLogin && c.backend.prepareOIDCRoot != nil {
		if definition.Auth.OIDC == nil || definition.Auth.OIDC.CredentialStore == nil {
			return c.oidcLifecycleError(res.providerAction, res.providerName, errors.New("OIDC credential store is not configured"))
		}
		_, statErr := os.Lstat(definition.Auth.OIDC.CredentialStore.Home)
		rootWasAbsent = errors.Is(statErr, os.ErrNotExist)
		if err := c.backend.prepareOIDCRoot(definition.Auth.OIDC.CredentialStore.Home); err != nil {
			return c.oidcLifecycleError(res.providerAction, res.providerName, err)
		}
	}
	runtime, err := c.backend.openOIDCRuntime(ctx, definition, noBrowser, stderr)
	if err == nil {
		defer func() { _ = runtime.Close() }()
		if res.providerAction == providerActionLogin {
			err = runtime.Login(ctx)
		} else {
			err = runtime.Logout(ctx)
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			statusCmd := c.paths.ProvidersCommand("status")
			message := fmt.Sprintf("Cancelled; OIDC enrollment did not complete. Inspect `%s` before retrying; local and remote credential state is not asserted unchanged.", statusCmd)
			if res.providerAction != providerActionLogin {
				message = fmt.Sprintf("Cancelled; OIDC logout did not complete. Inspect `%s` before retrying.", statusCmd)
			}
			if rootWasAbsent {
				message += " A local credential directory may have been created; it was not removed."
			}
			if _, writeErr := fmt.Fprintln(stderr, message); writeErr != nil {
				return writeErr
			}
			return errProviderCredentialCancelled
		}
		return c.oidcLifecycleError(res.providerAction, res.providerName, err)
	}
	if res.providerAction == providerActionLogin {
		_, err = fmt.Fprintf(stdout, "OIDC login successful for provider %q\n", res.providerName)
	} else {
		_, err = fmt.Fprintf(stdout, "removed locally managed OIDC credentials for provider %q\n", res.providerName)
	}
	return err
}

func writeProviderKeyGuidance(out io.Writer, provider string) error {
	guidance := "Custom provider: obtain an API key from your operator or service documentation; use the configured transport, not a guessed console."
	if stock, ok := stockAPIKeyProviderFor(provider); ok {
		guidance = stock.guidance
	}
	_, err := fmt.Fprintln(out, guidance+"\nAPI use may incur charges; check the service's billing terms. No browser is opened.\nSaving is optional and requires separate consent. The configured credential_store.api_key.file is owner-only plaintext, readable by same-UID processes, including permitted agent Shell commands. Never paste a key into a command argument.")
	return err
}

func (c providerCommands) confirmProviderAction(ctx context.Context, prompt string) (bool, error) {
	value, err := c.terminal.readField(ctx, prompt)
	if errors.Is(err, io.EOF) {
		err = context.Canceled
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(value), "y") || strings.EqualFold(strings.TrimSpace(value), "yes"), nil
}

func (c providerCommands) credentialCancellation(stderr io.Writer) error {
	if c.deferCredentialCancellation {
		return errProviderCredentialCancelled
	}
	return providerCredentialCancellation(stderr)
}

func providerCredentialCancellation(stderr io.Writer) error {
	_, writeErr := fmt.Fprintln(stderr, "Cancelled; no changes made.")
	if writeErr != nil {
		return writeErr
	}
	return errProviderCredentialCancelled
}

func (c providerCommands) runToolHiveCredential(ctx context.Context, res invocationResolution, stderr io.Writer) error {
	if res.providerAction != providerActionLogin {
		return errors.New("ToolHive owns this provider lifecycle; use `thv llm` tooling")
	}
	ctx, cancel := context.WithTimeout(ctx, nativeLLMEnrollmentTimeout)
	defer cancel()
	if err := c.backend.toolHiveLogin(ctx, res.loginOpts.noBrowser); err != nil {
		if errors.Is(err, context.Canceled) {
			return c.credentialCancellation(stderr)
		}
		return errors.New("ToolHive LLM gateway login failed")
	}
	_, err := fmt.Fprintln(stderr, "ToolHive LLM gateway login successful")
	return err
}

func (c providerCommands) oidcLifecycleError(action, provider string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("provider OIDC lifecycle timed out; retry and complete the browser callback within five minutes")
	case errors.Is(err, oidcclient.ErrStorage), errors.Is(err, credentialstore.ErrUnavailable), errors.Is(err, credentialstore.ErrClosed), errors.Is(err, credentialstore.ErrCorrupt):
		return errors.New("provider OIDC protected credential storage is unavailable; check credential_store.oidc.home and credential_store.oidc.key, then retry")
	case errors.Is(err, oidcclient.ErrDiscovery):
		return errors.New("provider OIDC issuer discovery failed; check issuer trust, DNS, TLS, and the exact provider configuration, then retry")
	case callbackAddressInUse(err):
		return errors.New("provider OIDC login cannot listen on localhost port 8666 because it is already in use; stop the process using port 8666, then retry")
	case errors.Is(err, oidcclient.ErrAuthorization):
		return errors.New("provider OIDC authorization was not completed; retry and complete the newest browser flow")
	case errors.Is(err, oidcclient.ErrToken):
		return errors.New("provider OIDC token was rejected; check the resource audience, scopes, and OIDC configuration, then retry login")
	case errors.Is(err, llmendpoint.ErrNotEnrolled):
		if action == providerActionLogout {
			return fmt.Errorf("provider OIDC enrollment is unavailable for logout; check the provider configuration and run `%s`", c.paths.ProvidersCommand("status "+provider))
		}
		return fmt.Errorf("provider is not enrolled; run `%s`", c.paths.ProvidersCommand("login "+provider))
	default:
		return fmt.Errorf("provider %s OIDC lifecycle failed; retry or run `%s` for local state", action, c.paths.ProvidersCommand("status "+provider))
	}
}

func callbackAddressInUse(err error) bool {
	var bind *oauthlogin.CallbackBindError
	return errors.As(err, &bind) && bind.Reason == oauthlogin.CallbackBindAddressInUse
}
