package chatgpt

import (
	"errors"
	"fmt"
	"net/http"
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

// ErrorKind is the closed classification of a chatgpt error for callers that
// map adapter failures to retry policy, breaker behavior, or host remediation.
// Call ClassifyError before treating a wrapped error as a network failure:
// http.Client wraps RoundTrip errors in *url.Error, which satisfies net.Error.
type ErrorKind int

const (
	// ErrorOther reports nil or an error outside the chatgpt auth/policy
	// taxonomy (such as upstream API or genuine transport failures).
	ErrorOther ErrorKind = iota
	// ErrorTransientRefresh reports a retryable token-refresh failure.
	ErrorTransientRefresh
	// ErrorKeyUnavailable reports a locked, refused, or undetectable keyring.
	ErrorKeyUnavailable
	// ErrorIdentityMismatch reports a refresh whose subject differs from the
	// registered account.
	ErrorIdentityMismatch
	// ErrorPlanUsageDisabled reports a grant lacking RequiredPlanUsageScope.
	ErrorPlanUsageDisabled
	// ErrorSignedOut reports no active ChatGPT sign-in (signed out or unenrolled).
	ErrorSignedOut
	// ErrorInvalidClient reports an OAuth client rejection by auth.openai.com.
	ErrorInvalidClient
	// ErrorStateInvalid reports unusable local state or a backend conflict.
	ErrorStateInvalid
	// ErrorPolicyRefused reports a request or redirect refused by RequestPolicy.
	ErrorPolicyRefused
	// ErrorUnauthorized reports an HTTP 401 or 403 StatusError from OpenAI.
	ErrorUnauthorized
)

// IsAuth reports whether k is a permanent local auth, custody, or policy
// failure (any classified chatgpt failure other than ErrorTransientRefresh).
func (k ErrorKind) IsAuth() bool {
	return k != ErrorOther && k != ErrorTransientRefresh
}

// ClassifyError maps err into the closed chatgpt ErrorKind taxonomy.
func ClassifyError(err error) ErrorKind {
	if err == nil {
		return ErrorOther
	}
	// First: a transient refresh may wrap any cause, including a token-endpoint
	// status that would otherwise read as an auth rejection.
	if errors.Is(err, ErrTransientRefresh) {
		return ErrorTransientRefresh
	}
	var status *StatusError
	switch {
	case errors.Is(err, ErrKeyUnavailable), errors.Is(err, ErrSecretServiceDetection):
		return ErrorKeyUnavailable
	case errors.Is(err, ErrIdentityMismatch):
		return ErrorIdentityMismatch
	case errors.Is(err, ErrPlanUsageNotEnabled):
		return ErrorPlanUsageDisabled
	case errors.Is(err, ErrSignedOut), errors.Is(err, ErrNotEnrolled):
		return ErrorSignedOut
	case errors.Is(err, ErrInvalidClient):
		return ErrorInvalidClient
	case errors.Is(err, ErrStateInvalid), errors.Is(err, ErrBackendConflict):
		return ErrorStateInvalid
	case errors.Is(err, ErrRefusedRequest), errors.Is(err, ErrRedirectRefused):
		return ErrorPolicyRefused
	case errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden):
		return ErrorUnauthorized
	}
	return ErrorOther
}

// --- Package-internal caller surface ---

func stateErr() error { return fmt.Errorf("chatgpt: %w", ErrStateInvalid) }

// emitWarning calls fn when it is non-nil.
func emitWarning(fn func(WarningKind), kind WarningKind) {
	if fn != nil {
		fn(kind)
	}
}
