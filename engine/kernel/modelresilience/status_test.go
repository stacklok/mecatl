package modelresilience

import (
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestSummarize(t *testing.T) {
	tests := []struct {
		name string
		s    modelexec.InvocationStatus
		want string
	}{
		{"cleared", modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}, ""},
		{"unset phase", modelexec.InvocationStatus{Attempt: 1}, ""},
		{
			"waiting retry with every cause field",
			modelexec.InvocationStatus{
				Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 2, MaxAttempts: 3,
				FailureClass: session.InvocationFailureUpstream, HTTPStatus: 503,
				TransportKind: modelexec.TransportFailureConnectionReset,
			},
			"Waiting to retry after upstream failure (HTTP 503, connection-reset); attempt 2 of 3",
		},
		{
			"retrying with class only",
			modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, Attempt: 3, MaxAttempts: 3, FailureClass: session.InvocationFailureRateLimit},
			"Retrying after rate-limit failure; attempt 3 of 3",
		},
		{
			"retrying with transport only",
			modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, Attempt: 2, TransportKind: modelexec.TransportFailureTLS},
			"Retrying after a transient failure (tls); attempt 2",
		},
		{
			"waiting breaker",
			modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingBreaker, Attempt: 1, MaxAttempts: 2},
			"Provider circuit breaker is open; waiting; attempt 1 of 2",
		},
		{
			"waiting upstream without attempt",
			modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream},
			"Waiting for the provider to respond",
		},
		{
			"out-of-vocabulary fields are omitted",
			modelexec.InvocationStatus{
				Phase: modelexec.InvocationStatusRetrying, FailureClass: "secret-class",
				HTTPStatus: 99, TransportKind: modelexec.TransportFailureKind(99),
			},
			"Retrying after a transient failure",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := summarize(tt.s)
			if got != tt.want {
				t.Fatalf("summarize() = %q, want %q", got, tt.want)
			}
			p := newStatus(tt.s)
			if p.Status.Summary != got {
				t.Fatalf("newStatus Summary = %q, want %q", p.Status.Summary, got)
			}
		})
	}
}

// TestSummarizeBoundedAndDerivedFromClassifiedFields exhausts the classified
// vocabularies at the largest numbers and checks that unclassified fields never
// influence the Summary.
func TestSummarizeBoundedAndDerivedFromClassifiedFields(t *testing.T) {
	phases := []modelexec.InvocationStatusPhase{
		modelexec.InvocationStatusCleared, modelexec.InvocationStatusWaitingRetry,
		modelexec.InvocationStatusRetrying, modelexec.InvocationStatusWaitingBreaker,
		modelexec.InvocationStatusWaitingUpstream,
	}
	classes := []session.InvocationFailureClass{
		"", session.InvocationFailureRateLimit, session.InvocationFailureQuota,
		session.InvocationFailureUpstream, session.InvocationFailureContextOverflow,
		session.InvocationFailureAuth, session.InvocationFailureInvalidRequest,
		session.InvocationFailureNotFound, session.InvocationFailureContentPolicy,
		session.InvocationFailureTransport, session.InvocationFailureTimeout,
		session.InvocationFailureLocal, session.InvocationFailureOther,
	}
	maxInt := int(^uint(0) >> 1)
	for _, phase := range phases {
		for _, class := range classes {
			for kind := modelexec.TransportFailureNone; kind <= modelexec.TransportFailureDecode; kind++ {
				s := modelexec.InvocationStatus{
					Phase: phase, Attempt: maxInt, MaxAttempts: maxInt,
					FailureClass: class, HTTPStatus: 599, TransportKind: kind,
				}
				got := summarize(s)
				if !utf8.ValidString(got) || len(got) > modelexec.MaxInvocationStatusSummaryBytes/2 {
					t.Fatalf("summarize(%+v) = %q: invalid or too long", s, got)
				}
				s.NextAttemptAt = time.Unix(42, 0)
				s.Summary = "SECRET-PRIOR-SUMMARY"
				if again := summarize(s); again != got {
					t.Fatalf("summarize changed with unclassified fields: %q vs %q", again, got)
				}
			}
		}
	}
}
