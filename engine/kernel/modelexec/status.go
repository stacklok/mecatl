package modelexec

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// MaxInvocationStatusSummaryBytes bounds InvocationStatus.Summary in UTF-8
// bytes so provisional status updates remain small and O(1) even when
// codec.Limits permits multi-megabyte payloads.
const MaxInvocationStatusSummaryBytes = 512

// InvocationStatusPhase is the closed in-memory vocabulary for transient,
// display-only trouble and recovery phases reported while an Invoker is active.
//
// The zero value is invalid and unset so an omitted Phase fails validation and
// is dropped rather than silently acting as InvocationStatusCleared.
type InvocationStatusPhase int

const (
	// InvocationStatusCleared explicitly clears any active trouble status once
	// the invocation recovers to normal streaming.
	InvocationStatusCleared InvocationStatusPhase = iota + 1
	// InvocationStatusWaitingRetry indicates the Invoker is backing off after a
	// retryable failure before starting the next attempt.
	InvocationStatusWaitingRetry
	// InvocationStatusRetrying indicates the Invoker is actively executing a
	// retry attempt.
	InvocationStatusRetrying
	// InvocationStatusWaitingBreaker indicates the Invoker is waiting on a
	// shared provider circuit-breaker cooldown or probe slot.
	InvocationStatusWaitingBreaker
	// InvocationStatusWaitingUpstream indicates an in-flight attempt has
	// exceeded a slow-first-byte or silent-stall threshold.
	InvocationStatusWaitingUpstream
)

// Valid reports whether p is a defined InvocationStatusPhase value. The zero
// value is invalid.
func (p InvocationStatusPhase) Valid() bool {
	switch p {
	case InvocationStatusCleared,
		InvocationStatusWaitingRetry,
		InvocationStatusRetrying,
		InvocationStatusWaitingBreaker,
		InvocationStatusWaitingUpstream:
		return true
	}
	return false
}

// String returns a stable lowercase label, or InvocationStatusPhase(n) for
// unknown or zero values.
func (p InvocationStatusPhase) String() string {
	switch p {
	case InvocationStatusCleared:
		return "cleared"
	case InvocationStatusWaitingRetry:
		return "waiting-retry"
	case InvocationStatusRetrying:
		return "retrying"
	case InvocationStatusWaitingBreaker:
		return "waiting-breaker"
	case InvocationStatusWaitingUpstream:
		return "waiting-upstream"
	}
	return "InvocationStatusPhase(" + strconv.Itoa(int(p)) + ")"
}

// InvocationStatus reports transient, display-only retry, circuit-breaker, or
// slow-upstream trouble status while an Invoker is executing a single model
// request. It is never persisted to Session history, grants no execution
// authority, and must never carry raw provider headers or credentials.
//
// When Phase is InvocationStatusCleared, all trouble metadata fields must be
// zero/empty; any non-zero field causes the update to be dropped so live
// subscribers and late-joining snapshots (which clear Status to nil) never
// diverge. For trouble phases, validation checks per-field bounds plus
// Attempt <= MaxAttempts when MaxAttempts > 0, avoiding brittle cross-field
// rejections against Phase or FailureClass; producers follow these conventions:
//   - WaitingRetry and WaitingBreaker populate NextAttemptAt when a wake-up
//     time is known.
//   - WaitingRetry and Retrying populate Attempt, MaxAttempts, and the prior
//     failure's FailureClass, HTTPStatus, and TransportKind when known.
//   - WaitingUpstream typically omits NextAttemptAt and failure fields.
//
// Retries are strictly pre-emission: provisional response items are
// append-only with no attempt-reset primitive, so a resilience decorator
// producing these statuses emits WaitingRetry, Retrying, and WaitingBreaker
// only before the invocation's first ContentDelta or CallDelta, and may emit
// WaitingUpstream (for a slow first byte or mid-stream stall) and Cleared at
// any time. Interaction enforces this defensively: once it has accepted a
// valid ContentDelta or CallDelta, it silently drops later WaitingRetry,
// Retrying, and WaitingBreaker updates while still delivering WaitingUpstream
// and Cleared. UsageSnapshot alone does not lock out retry statuses.
// Consumers treat any ContentDelta, CallDelta, or explicit
// InvocationStatusCleared as clearing active trouble status; UsageSnapshot does
// not clear Status.
//
// Provisional: the phase vocabulary and metadata fields are shaped for #3289
// and the #3386 resilience decorator; revisit once host retry UX (#2668)
// projects them.
type InvocationStatus struct {
	// Phase is required and must be a defined InvocationStatusPhase.
	Phase InvocationStatusPhase
	// Attempt is the optional 1-based attempt number (0 means omitted; negative
	// is invalid).
	Attempt int
	// MaxAttempts is the optional attempt cap (0 means omitted or unbounded;
	// negative is invalid; when positive, Attempt must not exceed MaxAttempts).
	MaxAttempts int
	// NextAttemptAt is the optional expected time of the next attempt or
	// breaker probe (zero means absent). At the emit trust boundary, non-zero
	// values are normalized to UTC with any monotonic clock reading stripped.
	//
	// Clock domain: NextAttemptAt is expressed in the Invoker's clock domain so
	// cached SubscribeState.Provisional stays fresh for late-joining
	// subscribers. Remote projectors (such as gRPC surfaces) sensitive to
	// client clock skew should compute remaining wait against the server's
	// clock at projection time rather than relying on client wall clocks.
	NextAttemptAt time.Time
	// FailureClass is the optional durable classification of the preceding
	// failure (empty means absent; non-empty must satisfy Valid()).
	FailureClass session.InvocationFailureClass
	// HTTPStatus is the optional HTTP status code of the preceding failure
	// (0 means absent; otherwise 100..599).
	HTTPStatus int
	// TransportKind is the optional transport failure sub-kind of the preceding
	// failure (TransportFailureNone means absent; must satisfy Valid()).
	TransportKind TransportFailureKind
	// Summary is an optional, redacted, display-only valid UTF-8 message
	// bounded by min(MaxInvocationStatusSummaryBytes, limits.MaxStringBytes,
	// limits.MaxBytes). It must never contain raw headers or credentials.
	// Producers and projectors without custom copy may use DefaultSummary.
	Summary string
}

// Clone returns a copy of s. InvocationStatus contains only value fields, so
// Clone returns s verbatim without normalizing NextAttemptAt (trust-boundary
// normalization happens once in Progress validation) while providing a stable
// detachment seam if reference-bearing fields are added later.
func (s InvocationStatus) Clone() InvocationStatus {
	return s
}

// Equal reports whether s and other represent the same InvocationStatus,
// comparing NextAttemptAt as an instant via time.Time.Equal and all other
// fields directly.
func (s InvocationStatus) Equal(other InvocationStatus) bool {
	return s.Phase == other.Phase &&
		s.Attempt == other.Attempt &&
		s.MaxAttempts == other.MaxAttempts &&
		s.NextAttemptAt.Equal(other.NextAttemptAt) &&
		s.FailureClass == other.FailureClass &&
		s.HTTPStatus == other.HTTPStatus &&
		s.TransportKind == other.TransportKind &&
		s.Summary == other.Summary
}

// DefaultSummary returns a short, disclosure-safe display summary synthesized
// solely from s's classified fields: Phase, Attempt, MaxAttempts, FailureClass,
// HTTPStatus, and TransportKind. Because it renders only closed-vocabulary
// labels and range-checked numbers, the result is valid ASCII, well below
// MaxInvocationStatusSummaryBytes, and cannot disclose provider explanations,
// evidence, headers, credentials, or any pre-existing Summary.
// InvocationStatusCleared and invalid or unset phases return "".
func (s InvocationStatus) DefaultSummary() string {
	var b strings.Builder
	switch s.Phase {
	case InvocationStatusWaitingRetry:
		b.WriteString("Waiting to retry after ")
		writeStatusCause(&b, s)
	case InvocationStatusRetrying:
		b.WriteString("Retrying after ")
		writeStatusCause(&b, s)
	case InvocationStatusWaitingBreaker:
		b.WriteString("Provider circuit breaker is open; waiting")
	case InvocationStatusWaitingUpstream:
		b.WriteString("Waiting for the provider to respond")
	default:
		return ""
	}
	if s.Attempt > 0 {
		b.WriteString("; attempt ")
		b.WriteString(strconv.Itoa(s.Attempt))
		if s.MaxAttempts > 0 {
			b.WriteString(" of ")
			b.WriteString(strconv.Itoa(s.MaxAttempts))
		}
	}
	return b.String()
}

// writeStatusCause describes the preceding failure from its classified fields
// only, omitting any that are absent or outside their closed vocabularies.
func writeStatusCause(b *strings.Builder, s InvocationStatus) {
	if s.FailureClass.Valid() {
		b.WriteString(string(s.FailureClass))
		b.WriteString(" failure")
	} else {
		b.WriteString("a transient failure")
	}
	var details []string
	if s.HTTPStatus != 0 && validHTTPStatus(s.HTTPStatus) {
		details = append(details, "HTTP "+strconv.Itoa(s.HTTPStatus))
	}
	if s.TransportKind != TransportFailureNone && s.TransportKind.Valid() {
		details = append(details, s.TransportKind.String())
	}
	if len(details) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(details, ", "))
		b.WriteString(")")
	}
}

// validInvocationStatus validates one InvocationStatus against per-field rules
// and per-update limits.
func validInvocationStatus(s InvocationStatus, limits codec.Limits) bool {
	if !s.Phase.Valid() {
		return false
	}
	if s.Phase == InvocationStatusCleared {
		return s.metadataZero()
	}
	if s.Attempt < 0 || s.MaxAttempts < 0 || (s.MaxAttempts > 0 && s.Attempt > s.MaxAttempts) {
		return false
	}
	if s.FailureClass != "" && !s.FailureClass.Valid() {
		return false
	}
	if !validHTTPStatus(s.HTTPStatus) {
		return false
	}
	if !s.TransportKind.Valid() {
		return false
	}
	if len(s.Summary) > MaxInvocationStatusSummaryBytes || len(s.Summary) > limits.MaxStringBytes || len(s.Summary) > limits.MaxBytes {
		return false
	}
	return utf8.ValidString(s.Summary)
}

// metadataZero reports whether all trouble-metadata fields on s are zero/empty.
func (s InvocationStatus) metadataZero() bool {
	return s.Attempt == 0 &&
		s.MaxAttempts == 0 &&
		s.NextAttemptAt.IsZero() &&
		s.FailureClass == "" &&
		s.HTTPStatus == 0 &&
		s.TransportKind == TransportFailureNone &&
		s.Summary == ""
}
