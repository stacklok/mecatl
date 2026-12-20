package modelresilience

import (
	"strconv"
	"strings"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
)

// newStatus returns s as an emittable Progress with a synthesized Summary.
// Cleared statuses carry no metadata, so callers pass only the Phase.
func newStatus(s modelexec.InvocationStatus) modelexec.Progress {
	s.Summary = summarize(s)
	return modelexec.Progress{Status: &s}
}

// summarize returns a short display Summary for s. It reads only Phase,
// Attempt, MaxAttempts, FailureClass, HTTPStatus, and TransportKind, and
// renders only closed-vocabulary labels and range-checked numbers, so the
// result is valid ASCII, far below modelexec.MaxInvocationStatusSummaryBytes,
// and can never disclose provider explanations, evidence, headers, or
// credentials. Cleared and unknown phases yield "", as Cleared requires.
func summarize(s modelexec.InvocationStatus) string {
	var b strings.Builder
	switch s.Phase {
	case modelexec.InvocationStatusWaitingRetry:
		b.WriteString("Waiting to retry after ")
		writeCause(&b, s)
	case modelexec.InvocationStatusRetrying:
		b.WriteString("Retrying after ")
		writeCause(&b, s)
	case modelexec.InvocationStatusWaitingBreaker:
		b.WriteString("Provider circuit breaker is open; waiting")
	case modelexec.InvocationStatusWaitingUpstream:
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

// writeCause describes the preceding failure from its classified fields only,
// omitting any that are absent or outside their closed vocabularies.
func writeCause(b *strings.Builder, s modelexec.InvocationStatus) {
	if s.FailureClass.Valid() {
		b.WriteString(string(s.FailureClass))
		b.WriteString(" failure")
	} else {
		b.WriteString("a transient failure")
	}
	var details []string
	if s.HTTPStatus >= 100 && s.HTTPStatus <= 599 {
		details = append(details, "HTTP "+strconv.Itoa(s.HTTPStatus))
	}
	if s.TransportKind != modelexec.TransportFailureNone && s.TransportKind.Valid() {
		details = append(details, s.TransportKind.String())
	}
	if len(details) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(details, ", "))
		b.WriteString(")")
	}
}
