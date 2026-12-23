package kernel

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/ssestream"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// errRedirectRefused signals that the default HTTP client refused an HTTP redirect.
var errRedirectRefused = errors.New("openai-responses redirects are not allowed")

// classifyStreamError converts a non-cancellation SDK/HTTP/stream error into a
// sanitized session.InvocationFailure and transient modelexec.FailureMetadata
// without embedding raw response bodies, headers, URLs, or transport error strings.
func classifyStreamError(err error, responseID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses response exceeded byte limit",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}
	if errors.Is(err, errRedirectRefused) {
		return newObservedFailure(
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
		return newObservedFailure(
			class,
			failedStreamExplanation("openai-responses stream error", fields.code),
			responseID,
		), &meta
	}

	var apiErr *oai.Error
	if errors.As(err, &apiErr) {
		return classifyAPIError(apiErr, responseID, now)
	}

	return classifyTransportError(err, responseID)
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
		return session.InvocationFailureContextOverflow, defaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, defaultFailureMetadata(class)
	}
	return session.InvocationFailureOther, defaultFailureMetadata(session.InvocationFailureOther)
}

func failedStreamExplanation(prefix, rawCode string) string {
	if code := knownProviderErrorCode(rawCode); code != "" {
		return prefix + " (code: " + code + ")"
	}
	return prefix
}

func newObservedFailure(class session.InvocationFailureClass, explanation, rawCorrelation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       class,
		Explanation: &explanation,
		Evidence:    correlationEvidence(rawCorrelation),
	}
}

func correlationEvidence(rawID string) *session.ObservedEvidence {
	safe := sanitizeCorrelationID(rawID)
	if safe == "" {
		return nil
	}
	id := strings.Clone(safe)
	return &session.ObservedEvidence{Correlation: &id}
}

func sanitizeStopReasonToken(s string) string {
	return safeToken(s, maxStopReasonTokenBytes)
}

// --- File-private state and helpers ---

const (
	// maxCorrelationIDBytes is this adapter's safe ASCII token bound for ObservedEvidence.Correlation.
	maxCorrelationIDBytes = 200
	// maxStopReasonTokenBytes bounds provider stop-reason detail suffixes.
	maxStopReasonTokenBytes = 64
)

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
		meta.RetryAfter = parseRetryAfter(apiErr.Response.Header, now)
	}
	explanation := "openai-responses HTTP error"
	if apiErr.StatusCode >= 100 && apiErr.StatusCode <= 599 {
		explanation = fmt.Sprintf("openai-responses HTTP %d", apiErr.StatusCode)
	}
	return newObservedFailure(class, explanation, corrID), &meta
}

const explanationLocalTLS = "openai-responses TLS trust or hostname verification failed"

// classifyTransportError classifies non-HTTP wire, timeout, decode, and socket errors.
func classifyTransportError(err error, responseID string) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	// Check timeouts before *net.OpError so dial/connect/read timeouts classify
	// as InvocationFailureTimeout rather than TransportFailureConnect.
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return newObservedFailure(
			session.InvocationFailureTimeout,
			"openai-responses request timed out",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses stream JSON decode failed",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureDecode,
		}
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses stream JSON decode failed",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
			TransportKind:    modelexec.TransportFailureDecode,
		}
	}

	if isLocalTLSMisconfiguration(err) {
		// Fixed text: x509 error strings embed hostnames and certificate subjects.
		return newObservedFailure(
			session.InvocationFailureTransport,
			explanationLocalTLS,
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
			TransportKind:    modelexec.TransportFailureTLS,
		}
	}

	meta := transportMetadata(err)
	return newObservedFailure(
		session.InvocationFailureTransport,
		"openai-responses stream transport error",
		responseID,
	), &meta
}

func transportMetadata(err error) modelexec.FailureMetadata {
	if kind, ok := transportFailureKind(err); ok {
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     kind,
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}
	return modelexec.FailureMetadata{
		RetryDisposition: modelexec.RetryDispositionUnknown,
	}
}

func transportFailureKind(err error) (modelexec.TransportFailureKind, bool) {
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return modelexec.TransportFailureUnexpectedEOF, true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return modelexec.TransportFailureDNS, true
	}
	if isTLSError(err) {
		return modelexec.TransportFailureTLS, true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return modelexec.TransportFailureConnectionReset, true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "connect") {
		return modelexec.TransportFailureConnect, true
	}
	return modelexec.TransportFailureNone, false
}

// isLocalTLSMisconfiguration reports x509 failures that indicate a local
// trust-store, CA, or hostname misconfiguration rather than a transient edge
// fault: they stay permanent and breaker-neutral because retrying cannot fix
// them and they say nothing about provider health. It must be checked before
// the generic isTLSError set, since *tls.CertificateVerificationError wraps
// these x509 errors via Unwrap.
func isLocalTLSMisconfiguration(err error) bool {
	var systemRoots x509.SystemRootsError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	return errors.As(err, &systemRoots) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname)
}

// isTLSError reports TLS handshake and x509 verification errors. Local
// misconfigurations are split off by isLocalTLSMisconfiguration first; the
// remainder classify as retryable and provider-unhealthy (matching legacy
// llmresilience) because an unhealthy CDN/LB edge node can transiently serve
// bad records or stale certificates.
func isTLSError(err error) bool {
	var recordHeader tls.RecordHeaderError
	var certVerify *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var certificateInvalid x509.CertificateInvalidError
	var systemRoots x509.SystemRootsError
	return errors.As(err, &recordHeader) ||
		errors.As(err, &certVerify) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname) ||
		errors.As(err, &certificateInvalid) ||
		errors.As(err, &systemRoots)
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

// defaultFailureMetadata maps a provider-reported durable failure class to its
// default operational retry and circuit-breaker metadata. Callers with an
// orthogonal signal (such as HTTP 409 conflict) override explicitly.
func defaultFailureMetadata(class session.InvocationFailureClass) modelexec.FailureMetadata {
	switch class {
	case session.InvocationFailureRateLimit,
		session.InvocationFailureUpstream,
		session.InvocationFailureTimeout:
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	case session.InvocationFailureContextOverflow,
		session.InvocationFailureQuota,
		session.InvocationFailureAuth,
		session.InvocationFailureNotFound,
		session.InvocationFailureInvalidRequest,
		session.InvocationFailureContentPolicy:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	default:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
		}
	}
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
		return session.InvocationFailureContextOverflow, defaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, defaultFailureMetadata(class)
	}
	// When code is omitted on HTTP 429, OpenAI may still identify quota exhaustion in type.
	if fields.code == "" && fields.errType == "insufficient_quota" {
		return session.InvocationFailureQuota, defaultFailureMetadata(session.InvocationFailureQuota)
	}
	if status == http.StatusConflict {
		return session.InvocationFailureOther, modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionRetryable,
		}
	}
	class := classifyHTTPStatus(status)
	return class, defaultFailureMetadata(class)
}

func classifyHTTPStatus(status int) session.InvocationFailureClass {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return session.InvocationFailureAuth
	case status == http.StatusNotFound:
		return session.InvocationFailureNotFound
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return session.InvocationFailureTimeout
	case status == http.StatusTooManyRequests:
		return session.InvocationFailureRateLimit
	case status >= 500 && status <= 599:
		return session.InvocationFailureUpstream
	case status >= 400 && status <= 499:
		return session.InvocationFailureInvalidRequest
	default:
		return session.InvocationFailureOther
	}
}

// parseRetryAfter parses a single standard RFC 9110 Retry-After header value
// (either delay-seconds or HTTP-date). Multiple headers, empty/malformed values,
// zero delays, and past dates return 0. Positive values exceeding time.Duration
// range saturate at math.MaxInt64.
func parseRetryAfter(header http.Header, now func() time.Time) time.Duration {
	values := header.Values("Retry-After")
	if len(values) != 1 {
		return 0
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		if seconds == 0 {
			return 0
		}
		const maxSeconds = uint64(math.MaxInt64) / uint64(time.Second)
		if seconds > maxSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && strings.IndexFunc(raw, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		return time.Duration(math.MaxInt64)
	}
	at, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}
	ref := time.Now()
	if now != nil {
		ref = now()
	}
	if !at.After(ref) {
		return 0
	}
	return at.Sub(ref)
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

// sanitizeCorrelationID validates an opaque provider correlation identifier
// against the safe ASCII token grammar ([A-Za-z0-9._-], 1..200 bytes).
func sanitizeCorrelationID(id string) string {
	return safeToken(id, maxCorrelationIDBytes)
}

func safeToken(s string, maxLen int) string {
	if s == "" || len(s) > maxLen {
		return ""
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
			(c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return ""
		}
	}
	return s
}
