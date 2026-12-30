package kernel

import (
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

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// errRedirectRefused is returned by the default HTTP client's CheckRedirect so
// X-Api-Key is never forwarded to a redirect target.
var errRedirectRefused = errors.New("anthropic-messages: redirects are not followed")

// classifyStreamError converts a non-cancellation SDK, HTTP, or stream error
// into a sanitized session.InvocationFailure and transient
// modelexec.FailureMetadata without embedding raw response bodies, headers,
// URLs, provider messages, or transport error strings.
func classifyStreamError(err error, messageID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"anthropic-messages response exceeded byte limit",
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}
	if errors.Is(err, errRedirectRefused) {
		return newObservedFailure(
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
		return newObservedFailure(
			session.InvocationFailureUpstream,
			explanationStreamError,
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
		}
	}

	return classifyTransportError(err, messageID)
}

// newObservedFailure returns a failure with a fixed explanation and, when
// rawCorrelation is a safe token, correlation evidence.
func newObservedFailure(class session.InvocationFailureClass, explanation, rawCorrelation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       class,
		Explanation: &explanation,
		Evidence:    correlationEvidence(rawCorrelation),
	}
}

// correlationEvidence returns evidence carrying rawID only when it is a safe
// correlation token, else nil.
func correlationEvidence(rawID string) *session.ObservedEvidence {
	safe := safeToken(rawID, maxCorrelationIDBytes)
	if safe == "" {
		return nil
	}
	id := strings.Clone(safe)
	return &session.ObservedEvidence{Correlation: &id}
}

// --- File-private state and helpers ---

const (
	// maxCorrelationIDBytes is this adapter's safe ASCII token bound for ObservedEvidence.Correlation.
	maxCorrelationIDBytes = 200

	explanationStreamError    = "anthropic-messages stream error"
	explanationPrefixMismatch = "anthropic-messages thinking block prefix mismatch"
	explanationLocalTLS       = "anthropic-messages TLS trust or hostname verification failed"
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
	if safeToken(apiErr.RequestID, maxCorrelationIDBytes) != "" {
		corrID = apiErr.RequestID
	}
	fields := extractAPIErrorFields(apiErr)
	status := apiErr.StatusCode

	// ssestream wraps a mid-stream `event: error` with the stream's own
	// (successful) status, which is not an HTTP error status.
	if status < 400 || status > 599 {
		class, ok := classifyErrorType(fields.errType)
		if !ok {
			return newObservedFailure(session.InvocationFailureUpstream, explanationStreamError, corrID),
				&modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}
		}
		if class == session.InvocationFailureInvalidRequest && isContextOverflow(fields) {
			class = session.InvocationFailureContextOverflow
		}
		meta := defaultFailureMetadata(class)
		if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
			meta.RetryAfter = parseRetryAfter(apiErr.Response.Header, now)
		}
		return newObservedFailure(class, explanationStreamError+" (type: "+fields.errType+")", corrID), &meta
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
		class = classifyHTTPStatus(status)
	}
	meta := defaultFailureMetadata(class)
	meta.HTTPStatus = status
	if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
		meta.RetryAfter = parseRetryAfter(apiErr.Response.Header, now)
	}
	return newObservedFailure(class, explanation, corrID), &meta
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

func classifyHTTPStatus(status int) session.InvocationFailureClass {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return session.InvocationFailureAuth
	case status == http.StatusPaymentRequired:
		return session.InvocationFailureQuota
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

// defaultFailureMetadata maps a durable failure class to its default
// operational retry and circuit-breaker metadata.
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

// classifyTransportError classifies non-HTTP wire, timeout, decode, and socket errors.
func classifyTransportError(err error, messageID string) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	// Check timeouts before *net.OpError so dial/connect/read timeouts classify
	// as InvocationFailureTimeout rather than TransportFailureConnect.
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return newObservedFailure(
			session.InvocationFailureTimeout,
			"anthropic-messages request timed out",
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"anthropic-messages stream JSON decode failed",
			messageID,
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
			"anthropic-messages stream JSON decode failed",
			messageID,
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
			messageID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
			TransportKind:    modelexec.TransportFailureTLS,
		}
	}

	meta := transportMetadata(err)
	return newObservedFailure(
		session.InvocationFailureTransport,
		"anthropic-messages stream transport error",
		messageID,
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
// fault: they stay permanent and breaker-neutral. It must be checked before
// isTLSError, since *tls.CertificateVerificationError wraps these errors.
func isLocalTLSMisconfiguration(err error) bool {
	var systemRoots x509.SystemRootsError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	return errors.As(err, &systemRoots) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname)
}

// isTLSError reports the remaining TLS handshake and x509 errors, which
// classify as retryable and provider-unhealthy because an unhealthy edge node
// can transiently serve bad records or stale certificates.
func isTLSError(err error) bool {
	var recordHeader tls.RecordHeaderError
	var certVerify *tls.CertificateVerificationError
	var certificateInvalid x509.CertificateInvalidError
	return errors.As(err, &recordHeader) ||
		errors.As(err, &certVerify) ||
		errors.As(err, &certificateInvalid)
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

// safeToken returns s when it matches [A-Za-z0-9._-]{1,maxLen}, else "".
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
