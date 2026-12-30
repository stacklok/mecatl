package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// classifyStreamError converts a non-cancellation SDK, HTTP, or stream error
// into a sanitized session.InvocationFailure and transient
// modelexec.FailureMetadata without embedding raw response bodies, headers,
// URLs, provider messages, or transport error strings.
func classifyStreamError(err error, messageID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return providerhttp.NewObservedFailure(
			session.InvocationFailureTransport,
			"anthropic-messages response exceeded byte limit",
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}
	if errors.Is(err, providerhttp.ErrRedirectRefused) {
		return providerhttp.NewObservedFailure(
			session.InvocationFailureTransport,
			"anthropic-messages redirect refused",
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}

	var apiErr *sdk.Error
	if errors.As(err, &apiErr) {
		return classifyAPIError(apiErr, messageID, now)
	}

	// ssestream falls back to a plain error when it cannot build an *sdk.Error
	// from an `event: error` payload; its text embeds the raw payload, so never
	// copy it. (Non-JSON payloads normally arrive as an *sdk.Error with an
	// unknown type, handled by classifyAPIError.)
	if strings.HasPrefix(err.Error(), "received error while streaming:") {
		return providerhttp.NewObservedFailure(
			session.InvocationFailureUpstream,
			explanationStreamError,
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
		}
	}

	return providerhttp.ClassifyTransportError(APIFlavor, err, messageID)
}

// --- File-private state and helpers ---

const (
	explanationStreamError    = "anthropic-messages stream error"
	explanationPrefixMismatch = "anthropic-messages thinking block prefix mismatch"
	prefixMismatchPhrase      = "The block is bound to a different conversation"
)

// providerErrorFields carries disclosure-sensitive error metadata extracted
// from an Anthropic error envelope. message is inspected solely by private
// classification predicates and never enters Explanation, ObservedEvidence,
// or FailureMetadata.
type providerErrorFields struct {
	errType string
	message string
}

func classifyAPIError(apiErr *sdk.Error, messageID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	corrID := messageID
	if providerhttp.SafeToken(apiErr.RequestID, providerhttp.MaxCorrelationIDBytes) != "" {
		corrID = apiErr.RequestID
	}
	fields := extractAPIErrorFields(apiErr)
	status := apiErr.StatusCode

	// ssestream wraps a mid-stream `event: error` with the stream's own
	// (successful) status, which is not an HTTP error status.
	if status < 400 || status > 599 {
		class, ok := classifyErrorType(fields.errType)
		if !ok {
			return providerhttp.NewObservedFailure(session.InvocationFailureUpstream, explanationStreamError, corrID),
				&modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}
		}
		if class == session.InvocationFailureInvalidRequest && isContextOverflow(fields) {
			class = session.InvocationFailureContextOverflow
		}
		meta := providerhttp.DefaultFailureMetadata(class)
		if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
			meta.RetryAfter = providerhttp.ParseRetryAfter(apiErr.Response.Header, now)
		}
		return providerhttp.NewObservedFailure(class, explanationStreamError+" (type: "+fields.errType+")", corrID), &meta
	}

	typeClass, knownType := classifyErrorType(fields.errType)
	class := typeClass
	explanation := fmt.Sprintf("anthropic-messages HTTP %d", status)
	if knownType {
		explanation += " (type: " + fields.errType + ")"
	}
	switch {
	case status == http.StatusBadRequest && strings.Contains(fields.message, prefixMismatchPhrase):
		class = session.InvocationFailureInvalidRequest
		explanation = explanationPrefixMismatch
	case isContextOverflow(fields) && (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge ||
		typeClass == session.InvocationFailureInvalidRequest):
		class = session.InvocationFailureContextOverflow
	case !knownType:
		class = providerhttp.ClassifyHTTPStatus(status)
	}
	meta := providerhttp.DefaultFailureMetadata(class)
	meta.HTTPStatus = status
	if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
		meta.RetryAfter = providerhttp.ParseRetryAfter(apiErr.Response.Header, now)
	}
	return providerhttp.NewObservedFailure(class, explanation, corrID), &meta
}

func extractAPIErrorFields(apiErr *sdk.Error) providerErrorFields {
	fields := providerErrorFields{
		errType: string(apiErr.Type()),
		message: apiErr.Message,
	}
	var env struct {
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if raw := apiErr.RawJSON(); raw != "" && json.Unmarshal([]byte(raw), &env) == nil && env.Error != nil {
		if fields.errType == "" {
			fields.errType = env.Error.Type
		}
		if fields.message == "" {
			fields.message = env.Error.Message
		}
	}
	return fields
}

// classifyErrorType maps the closed allowlist of Anthropic error.type tokens
// to their durable class. Only tokens it accepts may enter Explanation text.
func classifyErrorType(errType string) (session.InvocationFailureClass, bool) {
	switch errType {
	case "invalid_request_error", "request_too_large":
		return session.InvocationFailureInvalidRequest, true
	case "authentication_error", "permission_error":
		return session.InvocationFailureAuth, true
	case "billing_error":
		return session.InvocationFailureQuota, true
	case "not_found_error":
		return session.InvocationFailureNotFound, true
	case "rate_limit_error":
		return session.InvocationFailureRateLimit, true
	case "api_error", "overloaded_error":
		return session.InvocationFailureUpstream, true
	case "timeout_error":
		return session.InvocationFailureTimeout, true
	default:
		return "", false
	}
}

// isContextOverflow reports whether private upstream error text matches a
// context-window overflow signature. Matched text never enters persisted fields.
func isContextOverflow(fields providerErrorFields) bool {
	m := strings.ToLower(fields.message)
	return strings.Contains(m, "prompt is too long") ||
		strings.Contains(m, "context window") ||
		strings.Contains(m, "context length") ||
		strings.Contains(m, "maximum context") ||
		strings.Contains(m, "exceeds the token limit") ||
		strings.Contains(m, "exceeded the token limit")
}
