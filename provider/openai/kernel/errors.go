package kernel

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/ssestream"

	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// classifyStreamError converts a non-cancellation SDK/HTTP/stream error into a
// sanitized session.InvocationFailure and transient modelexec.FailureMetadata
// without embedding raw response bodies, headers, URLs, or transport error strings.
func classifyStreamError(err error, responseID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return providerhttp.NewObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses response exceeded byte limit",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}
	if errors.Is(err, providerhttp.ErrRedirectRefused) {
		return providerhttp.NewObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses redirect refused",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}

	var streamErr *ssestream.StreamError
	if errors.As(err, &streamErr) {
		fields := extractErrorEnvelope(streamErr.Event.Data)
		class, meta := classifyInBandProviderError(fields)
		return providerhttp.NewObservedFailure(
			class,
			failedStreamExplanation("openai-responses stream error", fields.code),
			responseID,
		), &meta
	}

	var apiErr *oai.Error
	if errors.As(err, &apiErr) {
		return classifyAPIError(apiErr, responseID, now)
	}

	return providerhttp.ClassifyTransportError(APIFlavor, err, responseID)
}

// providerErrorFields carries private, disclosure-sensitive error metadata
// extracted from provider HTTP or SSE payloads. message and param are inspected
// solely by private classification predicates and never enter Explanation,
// ObservedEvidence, or FailureMetadata.
type providerErrorFields struct {
	code    string
	errType string
	message string
	param   string
}

func fillErrorFields(primary, fallback providerErrorFields) providerErrorFields {
	return providerErrorFields{
		code:    cmp.Or(primary.code, fallback.code),
		errType: cmp.Or(primary.errType, fallback.errType),
		message: cmp.Or(primary.message, fallback.message),
		param:   cmp.Or(primary.param, fallback.param),
	}
}

func extractErrorEnvelope(data []byte) providerErrorFields {
	var env struct {
		rawErrorFields
		Error *rawErrorFields `json:"error"`
	}
	if json.Unmarshal(data, &env) != nil {
		return providerErrorFields{}
	}
	top := env.toProviderFields()
	if env.Error == nil {
		return top
	}
	return fillErrorFields(env.Error.toProviderFields(), top)
}

func classifyInBandProviderError(fields providerErrorFields) (session.InvocationFailureClass, modelexec.FailureMetadata) {
	if isContextOverflow(fields) {
		return session.InvocationFailureContextOverflow, providerhttp.DefaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, providerhttp.DefaultFailureMetadata(class)
	}
	return session.InvocationFailureOther, providerhttp.DefaultFailureMetadata(session.InvocationFailureOther)
}

func failedStreamExplanation(prefix, rawCode string) string {
	if code := knownProviderErrorCode(rawCode); code != "" {
		return prefix + " (code: " + code + ")"
	}
	return prefix
}

func sanitizeStopReasonToken(s string) string {
	return providerhttp.SafeToken(s, maxStopReasonTokenBytes)
}

// --- File-private state and helpers ---

// maxStopReasonTokenBytes bounds provider stop-reason detail suffixes.
const maxStopReasonTokenBytes = 64

func classifyAPIError(apiErr *oai.Error, responseID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	corrID := responseID
	if apiErr.Response != nil {
		if reqID := apiErr.Response.Header.Get("X-Request-ID"); reqID != "" {
			corrID = reqID
		}
	}
	fields := extractAPIErrorFields(apiErr)
	class, meta := classifyHTTPError(apiErr.StatusCode, fields)
	if apiErr.StatusCode >= 100 && apiErr.StatusCode <= 599 {
		meta.HTTPStatus = apiErr.StatusCode
	}
	if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
		meta.RetryAfter = providerhttp.ParseRetryAfter(apiErr.Response.Header, now)
	}
	explanation := "openai-responses HTTP error"
	if apiErr.StatusCode >= 100 && apiErr.StatusCode <= 599 {
		explanation = fmt.Sprintf("openai-responses HTTP %d", apiErr.StatusCode)
	}
	return providerhttp.NewObservedFailure(class, explanation, corrID), &meta
}

func extractAPIErrorFields(apiErr *oai.Error) providerErrorFields {
	fields := providerErrorFields{
		code:    apiErr.Code,
		errType: apiErr.Type,
		message: apiErr.Message,
		param:   apiErr.Param,
	}
	if apiErr.RawJSON() != "" {
		fields = fillErrorFields(fields, extractErrorEnvelope([]byte(apiErr.RawJSON())))
	}
	return fields
}

type rawErrorFields struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

func (r rawErrorFields) toProviderFields() providerErrorFields {
	return providerErrorFields{
		code:    r.Code,
		errType: r.Type,
		message: r.Message,
		param:   r.Param,
	}
}

// isContextOverflowMessage reports whether private upstream error text matches
// one of the five anchored context-window overflow signatures. It is strictly a
// private classification predicate; matched text never enters persisted fields.
func isContextOverflowMessage(s string) bool {
	if s == "" {
		return false
	}
	m := strings.ToLower(s)
	return strings.Contains(m, "context window") ||
		strings.Contains(m, "context length") ||
		strings.Contains(m, "maximum context") ||
		strings.Contains(m, "exceeds the token limit") ||
		strings.Contains(m, "exceeded the token limit")
}

func isContextOverflow(fields providerErrorFields) bool {
	return fields.code == "context_length_exceeded" ||
		isContextOverflowMessage(fields.message) ||
		isContextOverflowMessage(fields.param)
}

// classifyProviderCode maps known OpenAI/Responses provider error codes to
// their durable InvocationFailureClass.
func classifyProviderCode(code string) (session.InvocationFailureClass, bool) {
	switch code {
	case "context_length_exceeded":
		return session.InvocationFailureContextOverflow, true
	case "rate_limit_exceeded", "rate_limit_error":
		return session.InvocationFailureRateLimit, true
	case "insufficient_quota":
		return session.InvocationFailureQuota, true
	case "server_error", "engine_overloaded", "service_unavailable":
		return session.InvocationFailureUpstream, true
	case "gateway_timeout", "timeout":
		return session.InvocationFailureTimeout, true
	case "access_denied":
		return session.InvocationFailureAuth, true
	case "model_not_found":
		return session.InvocationFailureNotFound, true
	case "invalid_request_error", "invalid_prompt", "invalid_encrypted_content":
		return session.InvocationFailureInvalidRequest, true
	case "content_filter", "content_policy_violation":
		return session.InvocationFailureContentPolicy, true
	default:
		return "", false
	}
}

func classifyHTTPError(status int, fields providerErrorFields) (session.InvocationFailureClass, modelexec.FailureMetadata) {
	if isContextOverflow(fields) {
		return session.InvocationFailureContextOverflow, providerhttp.DefaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, providerhttp.DefaultFailureMetadata(class)
	}
	// When code is omitted on HTTP 429, OpenAI may still identify quota exhaustion in type.
	if fields.code == "" && fields.errType == "insufficient_quota" {
		return session.InvocationFailureQuota, providerhttp.DefaultFailureMetadata(session.InvocationFailureQuota)
	}
	if status == http.StatusConflict {
		return session.InvocationFailureOther, modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionRetryable,
		}
	}
	class := providerhttp.ClassifyHTTPStatus(status)
	return class, providerhttp.DefaultFailureMetadata(class)
}

// knownProviderErrorCode filters provider error codes through a closed
// allowlist so arbitrary upstream strings never reach persisted Explanation text.
func knownProviderErrorCode(code string) string {
	switch code {
	case "invalid_request_error",
		"invalid_prompt",
		"invalid_encrypted_content",
		"context_length_exceeded",
		"rate_limit_exceeded",
		"rate_limit_error",
		"server_error",
		"engine_overloaded",
		"service_unavailable",
		"gateway_timeout",
		"timeout",
		"content_filter",
		"content_policy_violation",
		"model_not_found",
		"insufficient_quota",
		"access_denied":
		return code
	default:
		return ""
	}
}
