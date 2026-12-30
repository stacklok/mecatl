package providerhttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// MaxCorrelationIDBytes is the longest provider correlation token that
// [CorrelationEvidence] accepts for ObservedEvidence.Correlation.
const MaxCorrelationIDBytes = 200

// DefaultFailureMetadata maps a durable failure class to its default
// operational retry and circuit-breaker metadata: rate-limit, upstream, and
// timeout are retryable and provider-unhealthy; context-overflow, quota, auth,
// not-found, invalid-request, content-policy, and local are permanent; every
// other value (including transport, other, and unknown classes) is
// [modelexec.RetryDispositionUnknown].
//
// The result carries no RetryAfter, HTTPStatus, or TransportKind. Adapters
// whose operational signal is orthogonal to the class (for example an HTTP 409
// that is retryable without implicating the provider) override explicitly.
func DefaultFailureMetadata(class session.InvocationFailureClass) modelexec.FailureMetadata {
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
		session.InvocationFailureContentPolicy,
		session.InvocationFailureLocal:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	default:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
		}
	}
}

// ClassifyHTTPStatus maps an HTTP status to a durable failure class when the
// provider error body gives no more specific class: 401 and 403 are auth, 402
// is quota, 404 is not-found, 408 and 504 are timeout, 429 is rate-limit, other
// 5xx are upstream, other 4xx are invalid-request, and anything else is other.
func ClassifyHTTPStatus(status int) session.InvocationFailureClass {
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

// ParseRetryAfter parses a single RFC 9110 Retry-After header value, either
// delay-seconds or an HTTP-date, into a delay relative to now (time.Now when
// now is nil). Multiple headers, empty or malformed values, zero delays, and
// dates that are not in the future return 0. Positive delays beyond the
// [time.Duration] range saturate at math.MaxInt64.
func ParseRetryAfter(header http.Header, now func() time.Time) time.Duration {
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

// ClassifyTransportError classifies a non-HTTP-status wire, timeout, decode, or
// socket error into a sanitized failure and transient metadata. Timeouts take
// precedence over connect errors, and local TLS trust or hostname
// misconfiguration is permanent and provider-healthy. The explanation is a
// fixed sentence prefixed with adapter (when non-empty); it never embeds URLs,
// hostnames, certificate subjects, or err's text. rawCorrelation is attached
// only when it passes [CorrelationEvidence].
func ClassifyTransportError(adapter string, err error, rawCorrelation string) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	// Check timeouts before *net.OpError so dial/connect/read timeouts classify
	// as InvocationFailureTimeout rather than TransportFailureConnect.
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return NewObservedFailure(
			session.InvocationFailureTimeout,
			prefixAdapter(adapter, "request timed out"),
			rawCorrelation,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}

	explanationDecode := prefixAdapter(adapter, "stream JSON decode failed")

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return NewObservedFailure(
			session.InvocationFailureTransport,
			explanationDecode,
			rawCorrelation,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureDecode,
		}
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return NewObservedFailure(
			session.InvocationFailureTransport,
			explanationDecode,
			rawCorrelation,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
			TransportKind:    modelexec.TransportFailureDecode,
		}
	}

	if isLocalTLSMisconfiguration(err) {
		// Fixed text: x509 error strings embed hostnames and certificate subjects.
		return NewObservedFailure(
			session.InvocationFailureTransport,
			prefixAdapter(adapter, "TLS trust or hostname verification failed"),
			rawCorrelation,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
			TransportKind:    modelexec.TransportFailureTLS,
		}
	}

	meta := transportMetadata(err)
	return NewObservedFailure(
		session.InvocationFailureTransport,
		prefixAdapter(adapter, "stream transport error"),
		rawCorrelation,
	), &meta
}

// SafeToken returns s when it is 1 to maxLen bytes of [A-Za-z0-9._-], else "".
// A maxLen <= 0 always yields "".
func SafeToken(s string, maxLen int) string {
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

// CorrelationEvidence returns evidence carrying a detached copy of rawID when
// it is a [SafeToken] of at most [MaxCorrelationIDBytes], else nil.
func CorrelationEvidence(rawID string) *session.ObservedEvidence {
	safe := SafeToken(rawID, MaxCorrelationIDBytes)
	if safe == "" {
		return nil
	}
	id := strings.Clone(safe)
	return &session.ObservedEvidence{Correlation: &id}
}

// NewObservedFailure returns a failure of class with a fixed explanation and,
// when rawCorrelation passes [CorrelationEvidence], correlation evidence.
// The caller must pass an explanation free of raw upstream text.
func NewObservedFailure(class session.InvocationFailureClass, explanation, rawCorrelation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       class,
		Explanation: &explanation,
		Evidence:    CorrelationEvidence(rawCorrelation),
	}
}

// --- File-private helpers ---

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

// isLocalTLSMisconfiguration reports x509 trust-store, CA, or hostname failures:
// local misconfiguration, not a transient edge fault. Check it before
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
