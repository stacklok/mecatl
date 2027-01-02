package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

const (
	chatGPTEndpointID = "chatgpt"
	// chatGPTLogoutTimeout bounds remote revocation plus local cleanup.
	chatGPTLogoutTimeout = 30 * time.Second
)

// runChatGPTCredential runs Sign in with ChatGPT login or logout against the
// selected profile's store root. Tokens and raw provider responses never reach
// stdout or stderr.
func (c providerCommands) runChatGPTCredential(ctx context.Context, res invocationResolution, stdout, stderr io.Writer) error {
	if res.providerAction == providerActionLogout {
		return c.runChatGPTLogout(ctx, stdout, stderr)
	}
	return c.runChatGPTLogin(ctx, res.loginOpts, stdout, stderr)
}

func (c providerCommands) runChatGPTLogin(ctx context.Context, opts providerLoginOptions, stdout, stderr io.Writer) error {
	mode := opts.credentialStore
	if mode == "" {
		mode = credentialbackend.ModeAuto
	}
	root := c.paths.ChatGPTRoot()
	if root == "" {
		return errors.New("providers login chatgpt: no ChatGPT credential directory could be resolved for this profile; set HOME or select a profile with --profile or --config-dir")
	}
	_, statErr := os.Lstat(root) //nolint:gosec // profile-derived ChatGPT store root; created owner-only without following symlinks.
	rootWasAbsent := errors.Is(statErr, os.ErrNotExist)
	if err := credentialstore.EnsurePrivateRoot(root); err != nil {
		return c.chatGPTLoginError(err, opts)
	}
	ctx, cancel := context.WithTimeout(ctx, nativeLLMEnrollmentTimeout)
	defer cancel()
	var noticeErr error
	result, err := c.backend.chatGPTLogin(ctx, chatgpt.LoginOptions{
		Root:                root,
		CredentialStoreMode: mode,
		NoBrowser:           opts.noBrowser,
		URLWriter:           stderr,
		CallbackPort:        opts.callbackPort,
		OnBackendSelected: func(sel credentialbackend.Selection) {
			if sel.Backend == credentialbackend.BackendFile {
				_, noticeErr = fmt.Fprintln(stderr, "ChatGPT credentials are stored in an owner-only plaintext file, readable by same-UID processes, including permitted agent Shell commands.")
			}
		},
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			message := fmt.Sprintf("Cancelled; ChatGPT sign-in did not complete. Inspect `%s` before retrying; local credential state is not asserted unchanged.", c.paths.ProvidersCommand("status "+chatGPTEndpointID))
			if rootWasAbsent {
				message += " A local credential directory may have been created; it was not removed."
			}
			if _, writeErr := fmt.Fprintln(stderr, message); writeErr != nil {
				return writeErr
			}
			return errProviderCredentialCancelled
		}
		return c.chatGPTLoginError(err, opts)
	}
	if noticeErr != nil {
		return noticeErr
	}
	who := ""
	if email := providerDisplay(result.Email); email != "" {
		who = " as " + email
	}
	_, err = fmt.Fprintf(stdout, "Signed in to ChatGPT%s; credentials saved in the %s credential store.\n", who, providerDisplay(string(result.Backend)))
	return err
}

// chatGPTLoginError maps a login failure to one secret-free, profile-scoped
// recovery message; provider error text never crosses this boundary.
func (c providerCommands) chatGPTLoginError(err error, opts providerLoginOptions) error {
	login := c.paths.ProvidersCommand("login " + chatGPTEndpointID)
	status := c.paths.ProvidersCommand("status " + chatGPTEndpointID)
	var authErr *oauthlogin.AuthorizationErrorResponse
	switch {
	case errors.Is(err, chatgpt.ErrPlanUsageNotEnabled):
		return fmt.Errorf("ChatGPT sign-in succeeded, but ChatGPT plan usage was not enabled for mecatl; run `%s` again and approve ChatGPT plan usage", login)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("ChatGPT sign-in timed out; run `%s` again and complete the browser callback within five minutes", login)
	case errors.Is(err, oauthlogin.ErrBrowserLaunch):
		return fmt.Errorf("ChatGPT sign-in could not open a browser; run `%s --no-browser` to print the sign-in URL (add --callback-port PORT to forward a fixed callback port over SSH)", login)
	case callbackAddressInUse(err):
		if opts.callbackPort != 0 {
			return fmt.Errorf("ChatGPT sign-in cannot listen on localhost port %d because it is already in use; stop the process using it or choose another --callback-port, then retry `%s`", opts.callbackPort, login)
		}
		return fmt.Errorf("ChatGPT sign-in could not start its loopback callback listener; retry `%s`", login)
	case errors.As(err, &authErr):
		return fmt.Errorf("ChatGPT sign-in was not authorized (%s); run `%s` again and approve access in the browser", authErr.Sanitized().Code, login)
	case errors.Is(err, chatgpt.ErrSecretServiceDetection):
		return fmt.Errorf("ChatGPT sign-in could not reach the OS keyring; unlock or start your keyring and retry, or run `%s --credential-store=file` to store credentials in an owner-only plaintext file readable by same-UID processes", login)
	case errors.Is(err, chatgpt.ErrKeyUnavailable):
		return fmt.Errorf("ChatGPT credential store key is unavailable; unlock your OS keyring and retry `%s`. To switch this keyring-pinned store to owner-only plaintext file storage, first remove the local chatgpt/ store directory, then run `%s --credential-store=file`", login, login)
	case errors.Is(err, chatgpt.ErrBackendConflict):
		return fmt.Errorf("the requested --credential-store conflicts with the backend this ChatGPT store is pinned to; run `%s` to see it. Changing backends requires removing the local chatgpt/ store directory first and running `%s` again (file storage is owner-only plaintext readable by same-UID processes)", status, login)
	case errors.Is(err, chatgpt.ErrIdentityMismatch):
		return fmt.Errorf("ChatGPT sign-in used a different account than the saved registration; sign in with the same account, or run `%s` and then `%s` to switch accounts", c.paths.ProvidersCommand("logout "+chatGPTEndpointID), login)
	case errors.Is(err, chatgpt.ErrInvalidClient):
		return fmt.Errorf("ChatGPT rejected the saved client registration; run `%s` again to register a new client", login)
	case errors.Is(err, chatgpt.ErrStateInvalid):
		return fmt.Errorf("local ChatGPT credential state is invalid or unsafe; run `%s` to inspect it before retrying", status)
	case errors.Is(err, credentialstore.ErrUnavailable):
		return fmt.Errorf("ChatGPT local credential storage is unavailable; check the profile directory's ownership and permissions (symlinked or shared directories are refused), then retry `%s`", login)
	default:
		return fmt.Errorf("ChatGPT sign-in failed; retry `%s` or run `%s` for local state", login, status)
	}
}

func (c providerCommands) runChatGPTLogout(ctx context.Context, stdout, stderr io.Writer) error {
	root := c.paths.ChatGPTRoot()
	if root == "" {
		_, err := fmt.Fprintln(stdout, "chatgpt is not enrolled locally; nothing to log out.")
		return err
	}
	if status, err := c.backend.chatGPTInspect(root); err == nil && status.State == chatgpt.StateNotEnrolled {
		_, err := fmt.Fprintln(stdout, "chatgpt is not enrolled locally; nothing to log out.")
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, chatGPTLogoutTimeout)
	defer cancel()
	result, err := c.backend.chatGPTLogout(ctx, chatgpt.LogoutOptions{Root: root})
	if err != nil {
		status := c.paths.ProvidersCommand("status " + chatGPTEndpointID)
		const failed = "ChatGPT logout failed; local credentials may remain stored"
		switch {
		case errors.Is(err, context.Canceled):
			if _, writeErr := fmt.Fprintf(stderr, "Cancelled; %s. Inspect `%s` before retrying.\n", failed, status); writeErr != nil {
				return writeErr
			}
			return errProviderCredentialCancelled
		case errors.Is(err, chatgpt.ErrKeyUnavailable):
			return fmt.Errorf("%s: the credential store key is unavailable; unlock your OS keyring and retry, then run `%s`", failed, status)
		case errors.Is(err, chatgpt.ErrSecretServiceDetection):
			return fmt.Errorf("%s: the OS keyring could not be reached; unlock or start it and retry, then run `%s`", failed, status)
		case errors.Is(err, chatgpt.ErrStateInvalid):
			return fmt.Errorf("%s: local ChatGPT credential state is invalid or unsafe; run `%s` to inspect it", failed, status)
		default:
			return fmt.Errorf("%s; retry or run `%s`", failed, status)
		}
	}
	login := c.paths.ProvidersCommand("login " + chatGPTEndpointID)
	if _, err := fmt.Fprintf(stdout, "Cleared local ChatGPT credentials; the registration is retained for re-login with `%s`.\n", login); err != nil {
		return err
	}
	switch {
	case result.RevocationConfirmed:
		_, err = fmt.Fprintln(stdout, "Remote token revocation confirmed.")
	case !result.HadTokens:
		_, err = fmt.Fprintln(stdout, "No local refresh token was present to revoke remotely.")
	default:
		_, err = fmt.Fprintln(stderr, "Warning: remote token revocation could not be confirmed; local credentials were cleared. Revoke mecatl's access in your ChatGPT settings if needed.")
	}
	return err
}
