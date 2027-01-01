package app

import (
	"context"
	"errors"
	"iter"
	"net/http"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/llmresilience"
)

// chatGPTLoginHint is the one place the chatgpt re-login remedy is spelled.
const chatGPTLoginHint = "run `mecatui providers login chatgpt`"

// chatGPTErrorClass is the closed classification of a chatgpt failure.
type chatGPTErrorClass int

const (
	// chatGPTErrorOther passes through untouched: upstream API errors and
	// genuine transport failures keep their normal llmresilience semantics.
	chatGPTErrorOther chatGPTErrorClass = iota
	// chatGPTErrorTransient is a retryable token-refresh failure.
	chatGPTErrorTransient
	// chatGPTErrorAuth is a permanent local auth, custody, or policy failure.
	chatGPTErrorAuth
)

// classifyChatGPTErrorClass is the single source of truth for chatgpt error
// classification, shared by inference remediation and model listing. The
// chatgpt sentinels are checked with errors.Is BEFORE anything else could treat
// the error as a network failure: http.Client wraps every RoundTrip error in
// *url.Error, which satisfies net.Error, so a policy or token failure otherwise
// looks exactly like a flaky network. It returns harness-authored guidance for
// the auth class.
func classifyChatGPTErrorClass(err error) (chatGPTErrorClass, string) {
	if err == nil {
		return chatGPTErrorOther, ""
	}
	// First: a transient refresh may wrap any cause, including a token-endpoint
	// status that would otherwise read as an auth rejection.
	if errors.Is(err, chatgpt.ErrTransientRefresh) {
		return chatGPTErrorTransient, ""
	}
	var status *chatgpt.StatusError
	switch {
	case errors.Is(err, chatgpt.ErrKeyUnavailable), errors.Is(err, chatgpt.ErrSecretServiceDetection):
		return chatGPTErrorAuth, "chatgpt credential store key is unavailable: unlock the OS keyring, or run `mecatui providers login chatgpt --credential-store=file`"
	case errors.Is(err, chatgpt.ErrIdentityMismatch):
		return chatGPTErrorAuth, "chatgpt signed-in identity changed and was signed out: " + chatGPTLoginHint
	case errors.Is(err, chatgpt.ErrPlanUsageNotEnabled):
		return chatGPTErrorAuth, "chatgpt plan usage is not enabled: " + chatGPTLoginHint + " and approve ChatGPT plan usage"
	case errors.Is(err, chatgpt.ErrSignedOut), errors.Is(err, chatgpt.ErrNotEnrolled):
		return chatGPTErrorAuth, "chatgpt is signed out: " + chatGPTLoginHint
	case errors.Is(err, chatgpt.ErrInvalidClient):
		return chatGPTErrorAuth, "chatgpt OAuth client was rejected: " + chatGPTLoginHint
	case errors.Is(err, chatgpt.ErrStateInvalid), errors.Is(err, chatgpt.ErrBackendConflict):
		return chatGPTErrorAuth, "chatgpt local credential state is unusable: " + chatGPTLoginHint
	case errors.Is(err, chatgpt.ErrRefusedRequest), errors.Is(err, chatgpt.ErrRedirectRefused):
		return chatGPTErrorAuth, "chatgpt request refused by the ChatGPT request policy (non-allow-listed endpoint or redirect)"
	case errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden):
		return chatGPTErrorAuth, "chatgpt rejected the credentials: " + chatGPTLoginHint
	}
	return chatGPTErrorOther, ""
}

// isChatGPTAuthError reports a permanent chatgpt auth/state/policy failure.
func isChatGPTAuthError(err error) bool {
	class, _ := classifyChatGPTErrorClass(err)
	return class == chatGPTErrorAuth
}

// classifyChatGPTError rewrites a chatgpt failure for llmresilience: transient
// refresh failures are explicitly retryable; auth failures are permanent and
// breaker-neutral (ErrCredentials) with guidance replacing the adapter's
// generic network text. Everything else is returned unchanged.
func classifyChatGPTError(err error) error {
	switch class, guidance := classifyChatGPTErrorClass(err); class {
	case chatGPTErrorTransient:
		return &chatGPTRetryableError{err: err}
	case chatGPTErrorAuth:
		return &chatGPTCredentialError{msg: guidance, err: err}
	default:
		return err
	}
}

// chatGPTRetryableError guarantees a transient token refresh is retried even
// when its cause (an HTTP 500 OAuth error body) is not a net.Error.
type chatGPTRetryableError struct{ err error }

func (*chatGPTRetryableError) Error() string {
	return "chatgpt token refresh failed temporarily; check connectivity to auth.openai.com"
}
func (e *chatGPTRetryableError) Unwrap() error { return e.err }
func (*chatGPTRetryableError) RetryDisposition() session.RetryDisposition {
	return session.RetryDispositionRetryable
}

// chatGPTCredentialError is a permanent, breaker-neutral chatgpt failure.
type chatGPTCredentialError struct {
	msg string
	err error
}

func (e *chatGPTCredentialError) Error() string { return e.msg }
func (e *chatGPTCredentialError) Unwrap() []error {
	return []error{llmresilience.ErrCredentials, e.err}
}

// chatGPTRemediationProvider applies classifyChatGPTError to every error the
// protocol adapter returns, before resilience wrapping.
type chatGPTRemediationProvider struct{ port.LLMProvider }

func wrapChatGPTRemediation(llm port.LLMProvider) port.LLMProvider {
	return chatGPTRemediationProvider{LLMProvider: llm}
}

func (p chatGPTRemediationProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	stream, err := p.LLMProvider.Stream(ctx, req)
	if err != nil {
		return nil, classifyChatGPTError(err)
	}
	return func(yield func(port.Chunk, error) bool) {
		for chunk, err := range stream {
			if !yield(chunk, classifyChatGPTError(err)) {
				return
			}
		}
	}, nil
}

// chatGPTLister projects the account's picker-visible models, enriching
// omitted metadata from the embedded openai catalog. Permanent auth failures
// surface as HTTP 401 so the vendor-neutral classifyLiveListError projects
// provider_status "unauthorized", never "unreachable".
type chatGPTLister struct{ inner *chatgpt.Lister }

func (l chatGPTLister) ListModels(ctx context.Context) ([]modelEntry, error) {
	raw, err := l.inner.ListModels(ctx)
	if err != nil {
		if isChatGPTAuthError(err) {
			return nil, chatGPTUnauthorizedError{err: err}
		}
		return nil, err
	}
	models := make([]entitledModel, 0, len(raw))
	for _, m := range raw {
		models = append(models, entitledModel(m))
	}
	return entitledModelEntries(models), nil
}

type chatGPTUnauthorizedError struct{ err error }

func (e chatGPTUnauthorizedError) Error() string { return e.err.Error() }
func (e chatGPTUnauthorizedError) Unwrap() error { return e.err }
func (chatGPTUnauthorizedError) StatusCode() int { return http.StatusUnauthorized }
