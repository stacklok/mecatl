package app

import (
	"context"
	"iter"
	"net/http"
	"strings"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/llmresilience"
)

// chatGPTLoginCommands is the one place the chatgpt re-login remedy is spelled.
// A configured cfg.ChatGPTLoginCommand is used verbatim; otherwise the remedy
// is the server-host default, which must be run on the host where the server
// (not the client) keeps its ChatGPT store.
func chatGPTLoginCommands(cfg Config) (bareCmd, hostSuffix string) {
	if cmd := strings.TrimSpace(cfg.ChatGPTLoginCommand); cmd != "" {
		return cmd, ""
	}
	return "mecatui providers login chatgpt", " on the server host"
}

// chatGPTLoginHints holds the resolved re-login remedy phrases for one Config.
type chatGPTLoginHints struct {
	// runCmd is "run `<login command>`" plus any host suffix.
	runCmd string
	// fileStoreCmd is "`<login command> --credential-store=file`" plus any host suffix.
	fileStoreCmd string
}

func newChatGPTLoginHints(cfg Config) chatGPTLoginHints {
	bareCmd, hostSuffix := chatGPTLoginCommands(cfg)
	return chatGPTLoginHints{
		runCmd:       "run `" + bareCmd + "`" + hostSuffix,
		fileStoreCmd: "`" + bareCmd + " --credential-store=file`" + hostSuffix,
	}
}

// chatGPTAuthGuidance returns harness-authored remediation copy for a permanent
// chatgpt auth, custody, or policy ErrorKind.
func chatGPTAuthGuidance(kind chatgpt.ErrorKind, h chatGPTLoginHints) string {
	switch kind {
	case chatgpt.ErrorKeyUnavailable:
		// --credential-store=file on a keyring-pinned store always fails with
		// ErrBackendConflict, so the file-store switch needs the store removed first.
		return "chatgpt credential store key is unavailable: unlock the OS keyring (to switch a keyring-pinned store to owner-only plaintext file storage instead, remove the local chatgpt store directory and re-run " + h.fileStoreCmd + ")"
	case chatgpt.ErrorIdentityMismatch:
		return "chatgpt signed-in identity changed and was signed out: " + h.runCmd
	case chatgpt.ErrorPlanUsageDisabled:
		return "chatgpt plan usage is not enabled: " + h.runCmd + " and approve ChatGPT plan usage"
	case chatgpt.ErrorSignedOut:
		return "chatgpt is signed out: " + h.runCmd
	case chatgpt.ErrorInvalidClient:
		return "chatgpt OAuth client was rejected: " + h.runCmd
	case chatgpt.ErrorStateInvalid:
		return "chatgpt local credential state is unusable: " + h.runCmd
	case chatgpt.ErrorPolicyRefused:
		return "chatgpt request refused by the ChatGPT request policy (non-allow-listed endpoint or redirect)"
	case chatgpt.ErrorUnauthorized:
		return "chatgpt rejected the credentials: " + h.runCmd
	default:
		return "chatgpt authentication failed: " + h.runCmd
	}
}

// classifyChatGPTError rewrites a chatgpt failure for llmresilience: transient
// refresh failures are explicitly retryable; auth failures are permanent and
// breaker-neutral (ErrCredentials) with guidance replacing the adapter's
// generic network text. Everything else is returned unchanged.
func classifyChatGPTError(err error, h chatGPTLoginHints) error {
	switch kind := chatgpt.ClassifyError(err); kind {
	case chatgpt.ErrorOther:
		return err
	case chatgpt.ErrorTransientRefresh:
		return &chatGPTRetryableError{err: err}
	default:
		return &chatGPTCredentialError{msg: chatGPTAuthGuidance(kind, h), err: err}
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
type chatGPTRemediationProvider struct {
	port.LLMProvider
	hints chatGPTLoginHints
}

func wrapChatGPTRemediation(h chatGPTLoginHints) func(port.LLMProvider) port.LLMProvider {
	return func(llm port.LLMProvider) port.LLMProvider {
		return chatGPTRemediationProvider{LLMProvider: llm, hints: h}
	}
}

func (p chatGPTRemediationProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	stream, err := p.LLMProvider.Stream(ctx, req)
	if err != nil {
		return nil, classifyChatGPTError(err, p.hints)
	}
	return func(yield func(port.Chunk, error) bool) {
		for chunk, err := range stream {
			if !yield(chunk, classifyChatGPTError(err, p.hints)) {
				return
			}
		}
	}, nil
}

// chatGPTLister projects the account's picker-visible models, enriching
// omitted metadata from the embedded openai catalog. Permanent auth failures
// surface as HTTP 401 so the vendor-neutral classifyLiveListError projects
// provider_status "unauthorized", never "unreachable"; transient refresh
// failures surface as HTTP 503 so an inner token-endpoint 401/403 (e.g. a WAF
// or proxy page) projects "unreachable", never "unauthorized".
type chatGPTLister struct{ inner *chatgpt.Lister }

func (l chatGPTLister) ListModels(ctx context.Context) ([]modelEntry, error) {
	raw, err := l.inner.ListModels(ctx)
	if err != nil {
		switch kind := chatgpt.ClassifyError(err); {
		case kind.IsAuth():
			return nil, chatGPTUnauthorizedError{err: err}
		case kind == chatgpt.ErrorTransientRefresh:
			return nil, chatGPTUnreachableError{err: err}
		default:
			return nil, err
		}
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

type chatGPTUnreachableError struct{ err error }

func (e chatGPTUnreachableError) Error() string { return e.err.Error() }
func (e chatGPTUnreachableError) Unwrap() error { return e.err }
func (chatGPTUnreachableError) StatusCode() int { return http.StatusServiceUnavailable }
