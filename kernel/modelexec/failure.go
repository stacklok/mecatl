package modelexec

import (
	"errors"
	"strconv"
	"time"
)

// RetryDisposition is the closed in-memory vocabulary for an Invoker's
// authoritative causal retryability assessment of an observed invocation
// failure. It is transient operational metadata and is never persisted.
type RetryDisposition int

const (
	// RetryDispositionUnknown is the conservative zero default when an adapter
	// cannot establish whether retrying the request is safe or futile. Resilience
	// wrappers should neither auto-retry nor promote it to permanent.
	RetryDispositionUnknown RetryDisposition = iota
	// RetryDispositionRetryable indicates the failure is transiently retryable
	// (for example rate limits, upstream faults, timeouts, or transient wire errors).
	RetryDispositionRetryable
	// RetryDispositionPermanent indicates retrying the same request is futile
	// (for example auth rejection, invalid request, context overflow, quota
	// exhaustion, content policy, or local pre-wire validation errors).
	RetryDispositionPermanent
)

// Valid reports whether d is a defined RetryDisposition value.
func (d RetryDisposition) Valid() bool {
	switch d {
	case RetryDispositionUnknown, RetryDispositionRetryable, RetryDispositionPermanent:
		return true
	}
	return false
}

// String returns a stable lowercase label, or RetryDisposition(n) for unknown values.
func (d RetryDisposition) String() string {
	switch d {
	case RetryDispositionUnknown:
		return "unknown"
	case RetryDispositionRetryable:
		return "retryable"
	case RetryDispositionPermanent:
		return "permanent"
	}
	return "RetryDisposition(" + strconv.Itoa(int(d)) + ")"
}

// TransportFailureKind is the closed in-memory vocabulary for wire, socket, or
// stream decode sub-classifications of an observed invocation failure. It is
// transient diagnostic metadata and is never persisted.
type TransportFailureKind int

const (
	// TransportFailureNone indicates no specific transport sub-kind applies.
	TransportFailureNone TransportFailureKind = iota
	// TransportFailureDNS indicates a DNS resolution failure.
	TransportFailureDNS
	// TransportFailureConnect indicates a TCP dial or connect failure.
	TransportFailureConnect
	// TransportFailureTLS indicates a TLS handshake or certificate verification failure.
	TransportFailureTLS
	// TransportFailureConnectionReset indicates a peer connection reset, broken pipe,
	// or aborted connection.
	TransportFailureConnectionReset
	// TransportFailureUnexpectedEOF indicates a premature EOF or truncated stream
	// without a terminal provider event.
	TransportFailureUnexpectedEOF
	// TransportFailureDecode indicates a wire payload or JSON decode failure.
	TransportFailureDecode
)

// Valid reports whether k is a defined TransportFailureKind value.
func (k TransportFailureKind) Valid() bool {
	switch k {
	case TransportFailureNone,
		TransportFailureDNS,
		TransportFailureConnect,
		TransportFailureTLS,
		TransportFailureConnectionReset,
		TransportFailureUnexpectedEOF,
		TransportFailureDecode:
		return true
	}
	return false
}

// String returns a stable lowercase label, or TransportFailureKind(n) for unknown values.
func (k TransportFailureKind) String() string {
	switch k {
	case TransportFailureNone:
		return "none"
	case TransportFailureDNS:
		return "dns"
	case TransportFailureConnect:
		return "connect"
	case TransportFailureTLS:
		return "tls"
	case TransportFailureConnectionReset:
		return "connection-reset"
	case TransportFailureUnexpectedEOF:
		return "unexpected-eof"
	case TransportFailureDecode:
		return "decode"
	}
	return "TransportFailureKind(" + strconv.Itoa(int(k)) + ")"
}

// FailureMetadata carries transient, non-persisted operational signals alongside
// an Outcome.Failure. It is consumed immediately by in-process resilience
// wrappers or callers handling a terminal failure and is never encoded into
// durable Session history.
//
// RetryDisposition and ProviderUnhealthy are the adapter's authoritative
// operational signals and are orthogonal to the durable InvocationFailure.Class.
// Adapters should set RetryAfter > 0 only when RetryDisposition is
// RetryDispositionRetryable as a convention; Validate checks per-field
// contracts only and does not enforce cross-field rules against Failure.Class.
type FailureMetadata struct {
	// RetryDisposition is the adapter's authoritative causal retryability
	// classification. The zero value (RetryDispositionUnknown) is conservative.
	RetryDisposition RetryDisposition
	// ProviderUnhealthy reports whether this failure should count against a
	// shared provider circuit breaker. Independent of RetryDisposition: for
	// example, an HTTP 409 conflict may be retryable with ProviderUnhealthy
	// false, whereas context overflow on HTTP 500 is permanent and
	// ProviderUnhealthy false.
	ProviderUnhealthy bool
	// RetryAfter is an optional minimum delay before retrying (for example from
	// a provider retry-after hint). Zero means absent; negative values are
	// invalid. Positive values are preserved verbatim without shrinking so
	// recovery budgets can fail fast; delays exceeding representable range may
	// saturate at math.MaxInt64.
	RetryAfter time.Duration
	// HTTPStatus is an optional HTTP status code (0 means absent; 100..599 when
	// set). Diagnostic and display metadata only; resilience wrappers should
	// govern retry and breaker policy from RetryDisposition and ProviderUnhealthy.
	HTTPStatus int
	// TransportKind is an optional wire or stream sub-kind for diagnostics and
	// user-facing trouble reporting.
	TransportKind TransportFailureKind
}

// Clone returns a copy of m. FailureMetadata currently contains only value
// fields, so Clone returns m verbatim while providing a stable detachment seam
// if reference-bearing fields are added later.
func (m FailureMetadata) Clone() FailureMetadata {
	return m
}

// Validate checks per-field contracts on m: defined RetryDisposition and
// TransportKind, non-negative RetryAfter, and HTTPStatus either 0 or in
// 100..599. It does not perform cross-field checks against InvocationFailure.Class
// or between metadata fields.
func (m FailureMetadata) Validate() error {
	if !m.RetryDisposition.Valid() {
		return errors.New("unknown retry disposition")
	}
	if !m.TransportKind.Valid() {
		return errors.New("unknown transport failure kind")
	}
	if m.RetryAfter < 0 {
		return errors.New("retry-after duration must be non-negative")
	}
	if !validHTTPStatus(m.HTTPStatus) {
		return errors.New("http status must be 0 or in 100..599")
	}
	return nil
}

// --- Package-internal caller surface ---

// validHTTPStatus reports whether code is absent (0) or in the HTTP status
// range 100..599. FailureMetadata and InvocationStatus share this field rule.
func validHTTPStatus(code int) bool {
	return code == 0 || (code >= 100 && code <= 599)
}
