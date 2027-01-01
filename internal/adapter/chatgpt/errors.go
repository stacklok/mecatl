package chatgpt

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

// Sentinels for errors.Is. Returned errors wrap them; messages never carry
// tokens, emails, or server-supplied text.
var (
	// ErrNotEnrolled reports that no ChatGPT registration exists under the root.
	ErrNotEnrolled = errors.New("chatgpt: not signed in to ChatGPT")
	// ErrSignedOut reports a retained registration whose tokens were removed.
	ErrSignedOut = errors.New("chatgpt: signed out of ChatGPT; sign in again")
	// ErrPlanUsageNotEnabled reports a grant lacking RequiredPlanUsageScope.
	ErrPlanUsageNotEnabled = errors.New("chatgpt: ChatGPT plan usage is not enabled for this client")
	// ErrInvalidClient reports that the authorization server rejected the
	// registered client. It is permanent; no new client is registered silently.
	ErrInvalidClient = errors.New("chatgpt: the registered OAuth client was rejected")
	// ErrTransientRefresh reports a retryable refresh failure with an expired
	// access token; stored tokens are preserved.
	ErrTransientRefresh = errors.New("chatgpt: token refresh failed temporarily")
	// ErrIdentityMismatch reports an id_token subject that differs from the
	// registered subject.
	ErrIdentityMismatch = errors.New("chatgpt: signed-in identity does not match the registration")

	// ErrStateInvalid reports invalid or unsafe local state under the root. It
	// is credentialbackend.ErrBackendState so backend and package state
	// failures share one errors.Is target.
	ErrStateInvalid = credentialbackend.ErrBackendState
	// ErrKeyUnavailable aliases credentialbackend.ErrKeyUnavailable.
	ErrKeyUnavailable = credentialbackend.ErrKeyUnavailable
	// ErrBackendConflict aliases credentialbackend.ErrBackendConflict.
	ErrBackendConflict = credentialbackend.ErrBackendConflict
	// ErrSecretServiceDetection aliases credentialbackend.ErrSecretServiceDetection.
	ErrSecretServiceDetection = credentialbackend.ErrSecretServiceDetection

	// ErrRefusedRequest reports a request the policy refused to authorize.
	ErrRefusedRequest = errors.New("chatgpt: refused endpoint override")
	// ErrRedirectRefused reports an upstream redirect the policy refused to follow.
	ErrRedirectRefused = errors.New("chatgpt: redirect refused")
)

// WarningKind is the closed vocabulary of non-fatal conditions reported
// through an OnWarning callback. Values carry no user or secret text.
type WarningKind string

// Supported warnings.
const (
	// WarningRefreshConflictAdopted reports that a concurrent refresh won the
	// compare-and-swap and its committed bundle was adopted.
	WarningRefreshConflictAdopted WarningKind = "refresh_conflict_adopted"
	// WarningRefreshIDTokenSkipped reports that a refreshed id_token could not
	// be verified transiently and the prior verified id_token was retained.
	WarningRefreshIDTokenSkipped WarningKind = "refresh_id_token_skipped"
)

// StatusError reports an unexpected HTTP status from an OpenAI endpoint. It
// carries only the status code; response bodies are never retained.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return "chatgpt: unexpected HTTP status " + strconv.Itoa(e.Code)
}

// StatusCode returns the HTTP status code.
func (e *StatusError) StatusCode() int { return e.Code }

// --- Package-internal caller surface ---

func stateErr() error { return fmt.Errorf("chatgpt: %w", ErrStateInvalid) }

// emitWarning calls fn when it is non-nil.
func emitWarning(fn func(WarningKind), kind WarningKind) {
	if fn != nil {
		fn(kind)
	}
}
