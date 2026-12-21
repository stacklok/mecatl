package modelexec_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestInvocationStatusPhaseValidAndString(t *testing.T) {
	valid := map[modelexec.InvocationStatusPhase]string{
		modelexec.InvocationStatusCleared:         "cleared",
		modelexec.InvocationStatusWaitingRetry:    "waiting-retry",
		modelexec.InvocationStatusRetrying:        "retrying",
		modelexec.InvocationStatusWaitingBreaker:  "waiting-breaker",
		modelexec.InvocationStatusWaitingUpstream: "waiting-upstream",
	}
	for phase, want := range valid {
		if !phase.Valid() {
			t.Errorf("InvocationStatusPhase(%d).Valid() = false, want true", int(phase))
		}
		if got := phase.String(); got != want {
			t.Errorf("InvocationStatusPhase(%d).String() = %q, want %q", int(phase), got, want)
		}
	}
	for _, invalid := range []modelexec.InvocationStatusPhase{0, -1, 6, 99} {
		if invalid.Valid() {
			t.Errorf("InvocationStatusPhase(%d).Valid() = true, want false", int(invalid))
		}
	}
	if got := modelexec.InvocationStatusPhase(0).String(); got != "InvocationStatusPhase(0)" {
		t.Errorf("InvocationStatusPhase(0).String() = %q", got)
	}
	if got := modelexec.InvocationStatusPhase(-2).String(); got != "InvocationStatusPhase(-2)" {
		t.Errorf("InvocationStatusPhase(-2).String() = %q", got)
	}
}

func TestInvocationStatusCloneAndEqual(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	// Build a non-UTC time with a monotonic clock reading attached.
	localNow := time.Now().In(est)
	orig := modelexec.InvocationStatus{
		Phase:         modelexec.InvocationStatusWaitingRetry,
		Attempt:       2,
		MaxAttempts:   5,
		NextAttemptAt: localNow,
		FailureClass:  session.InvocationFailureRateLimit,
		HTTPStatus:    429,
		TransportKind: modelexec.TransportFailureUnexpectedEOF,
		Summary:       "rate limited; backing off",
	}
	// Clone preserves caller literals verbatim without altering location or monotonic reading.
	cloned := orig.Clone()
	if cloned != orig {
		t.Fatalf("Clone() = %+v, want verbatim %+v", cloned, orig)
	}
	if cloned.NextAttemptAt.Location() != est {
		t.Fatalf("Clone() altered location to %v, want %v", cloned.NextAttemptAt.Location(), est)
	}
	if strings.Contains(localNow.String(), "m=") && !strings.Contains(cloned.NextAttemptAt.String(), "m=") {
		t.Fatalf("Clone() stripped monotonic reading: %q -> %q", localNow.String(), cloned.NextAttemptAt.String())
	}

	// Equal compares instants across locations and monotonic readings.
	utcCopy := orig
	utcCopy.NextAttemptAt = localNow.UTC().Round(0)
	if !orig.Equal(utcCopy) {
		t.Fatalf("Equal() = false for same instant in different locations")
	}

	// Each field differing makes Equal return false.
	mutators := map[string]func(*modelexec.InvocationStatus){
		"phase":         func(s *modelexec.InvocationStatus) { s.Phase = modelexec.InvocationStatusRetrying },
		"attempt":       func(s *modelexec.InvocationStatus) { s.Attempt = 3 },
		"maxAttempts":   func(s *modelexec.InvocationStatus) { s.MaxAttempts = 6 },
		"nextAttemptAt": func(s *modelexec.InvocationStatus) { s.NextAttemptAt = s.NextAttemptAt.Add(time.Second) },
		"zeroTime":      func(s *modelexec.InvocationStatus) { s.NextAttemptAt = time.Time{} },
		"failureClass":  func(s *modelexec.InvocationStatus) { s.FailureClass = session.InvocationFailureUpstream },
		"httpStatus":    func(s *modelexec.InvocationStatus) { s.HTTPStatus = 503 },
		"transportKind": func(s *modelexec.InvocationStatus) { s.TransportKind = modelexec.TransportFailureDNS },
		"summary":       func(s *modelexec.InvocationStatus) { s.Summary = "other" },
	}
	for name, mutate := range mutators {
		t.Run("diff/"+name, func(t *testing.T) {
			other := orig
			mutate(&other)
			if orig.Equal(other) {
				t.Fatalf("Equal() = true after mutating %s", name)
			}
		})
	}
}

func TestInvocationStatusEmitValidationDetachmentAndNormalization(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	// Attach a monotonic reading and non-UTC timezone to verify trust-boundary normalization.
	withMono := time.Now().Add(3 * time.Second).In(est)
	wantUTC := withMono.UTC().Round(0)

	t.Run("valid phases detach and normalize NextAttemptAt", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		emitted := []modelexec.InvocationStatus{
			{
				Phase:         modelexec.InvocationStatusWaitingRetry,
				Attempt:       1,
				MaxAttempts:   3,
				NextAttemptAt: withMono,
				FailureClass:  session.InvocationFailureRateLimit,
				HTTPStatus:    429,
				TransportKind: modelexec.TransportFailureNone,
				Summary:       strings.Repeat("x", min(modelexec.MaxInvocationStatusSummaryBytes, commitLimits().MaxStringBytes)),
			},
			{
				Phase:         modelexec.InvocationStatusRetrying,
				Attempt:       2,
				MaxAttempts:   0, // unbounded
				FailureClass:  session.InvocationFailureTransport,
				HTTPStatus:    100,
				TransportKind: modelexec.TransportFailureConnectionReset,
			},
			{
				Phase:         modelexec.InvocationStatusWaitingBreaker,
				NextAttemptAt: withMono,
				HTTPStatus:    599,
				Summary:       "circuit open",
			},
			{
				Phase: modelexec.InvocationStatusWaitingUpstream,
			},
			{
				Phase: modelexec.InvocationStatusCleared,
			},
		}
		inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			for _, st := range emitted {
				s := st
				emit(modelexec.Progress{Status: &s})
				// Mutate caller's struct after emit returns to prove detachment.
				s.Phase = modelexec.InvocationStatusWaitingUpstream
				s.Attempt = 99
				s.Summary = "mutated"
				s.NextAttemptAt = time.Unix(1, 0)
			}
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		})
		res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if len(o.progress) != len(emitted) {
			t.Fatalf("OnProgress calls = %d; want %d", len(o.progress), len(emitted))
		}
		for i, want := range emitted {
			got := o.progress[i].Status
			if got == nil {
				t.Fatalf("progress[%d].Status = nil", i)
			}
			if !got.Equal(want) {
				t.Fatalf("progress[%d].Status = %+v; want %+v", i, *got, want)
			}
			if !want.NextAttemptAt.IsZero() {
				if got.NextAttemptAt.Location() != time.UTC {
					t.Fatalf("progress[%d].NextAttemptAt.Location() = %v, want UTC", i, got.NextAttemptAt.Location())
				}
				if strings.Contains(got.NextAttemptAt.String(), "m=") {
					t.Fatalf("progress[%d].NextAttemptAt retained monotonic reading: %q", i, got.NextAttemptAt.String())
				}
				if got.NextAttemptAt != wantUTC {
					t.Fatalf("progress[%d].NextAttemptAt = %v, want %v", i, got.NextAttemptAt, wantUTC)
				}
			} else if !got.NextAttemptAt.IsZero() {
				t.Fatalf("progress[%d].NextAttemptAt = %v, want zero", i, got.NextAttemptAt)
			}
		}
	})

	t.Run("invalid status updates dropped fail-closed", func(t *testing.T) {
		status := func(s modelexec.InvocationStatus) modelexec.Progress {
			return modelexec.Progress{Status: &s}
		}
		invalid := map[string]modelexec.Progress{
			"zero phase":                    status(modelexec.InvocationStatus{Attempt: 1}),
			"negative phase":                status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusPhase(-1)}),
			"unknown phase":                 status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusPhase(99)}),
			"negative attempt":              status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, Attempt: -1}),
			"negative max attempts":         status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, MaxAttempts: -1}),
			"attempt exceeds max attempts":  status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, Attempt: 4, MaxAttempts: 3}),
			"unknown failure class":         status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, FailureClass: "unknown"}),
			"invalid failure class casing":  status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, FailureClass: "RATE-LIMIT"}),
			"negative http status":          status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, HTTPStatus: -1}),
			"http status 99":                status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, HTTPStatus: 99}),
			"http status 600":               status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, HTTPStatus: 600}),
			"negative transport kind":       status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, TransportKind: modelexec.TransportFailureKind(-1)}),
			"unknown transport kind":        status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, TransportKind: modelexec.TransportFailureKind(99)}),
			"invalid utf8 summary":          status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "\xff"}),
			"summary over limits maxString": status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: strings.Repeat("a", commitLimits().MaxStringBytes+1)}),
			"summary over 512 bytes":        status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: strings.Repeat("a", modelexec.MaxInvocationStatusSummaryBytes+1)}),
			"cleared with attempt":          status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, Attempt: 1}),
			"cleared with max attempts":     status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, MaxAttempts: 3}),
			"cleared with next attempt at":  status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, NextAttemptAt: wantUTC}),
			"cleared with failure class":    status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, FailureClass: session.InvocationFailureUpstream}),
			"cleared with http status":      status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, HTTPStatus: 503}),
			"cleared with transport kind":   status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, TransportKind: modelexec.TransportFailureDNS}),
			"cleared with summary":          status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, Summary: "recovered"}),
			"status paired with content":    {Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry}, ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput}},
			"status paired with call":       {Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry}, CallDelta: &modelexec.RequestedCallDelta{}},
			"status paired with usage":      {Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry}, UsageSnapshot: usageReport()},
		}
		sentinel := status(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream})
		for name, p := range invalid {
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				var o observed
				inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
					emit(p)
					emit(sentinel)
					return modelexec.Outcome{Response: textResponse("ok")}, nil
				})
				res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background())
				if err != nil || res.Stage != modelexec.StageCompleted {
					t.Fatalf("Execute() = %+v, %v", res, err)
				}
				if len(o.progress) != 1 {
					t.Fatalf("OnProgress calls = %d; want only sentinel", len(o.progress))
				}
				requireProgress(t, o.progress[0], sentinel)
			})
		}
	})

	t.Run("summary respects 512-byte constant cap under wide limits", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		in := observedInput(&o)
		in.Limits.MaxStringBytes = 1024
		atCap := modelexec.Progress{Status: &modelexec.InvocationStatus{
			Phase:   modelexec.InvocationStatusWaitingUpstream,
			Summary: strings.Repeat("a", modelexec.MaxInvocationStatusSummaryBytes),
		}}
		overCap := modelexec.Progress{Status: &modelexec.InvocationStatus{
			Phase:   modelexec.InvocationStatusWaitingUpstream,
			Summary: strings.Repeat("a", modelexec.MaxInvocationStatusSummaryBytes+1),
		}}
		inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(overCap)
			emit(atCap)
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		})
		res, err := newInteraction(t, f, inv, in).Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if len(o.progress) != 1 {
			t.Fatalf("OnProgress calls = %d; want 1", len(o.progress))
		}
		requireProgress(t, o.progress[0], atCap)
	})
}

func TestInvocationStatusDefaultSummary(t *testing.T) {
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
			if got := tt.s.DefaultSummary(); got != tt.want {
				t.Fatalf("DefaultSummary() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestInvocationStatusDefaultSummaryBoundedAndDerivedFromClassifiedFields
// exhausts the classified vocabularies at the largest numbers and verifies that
// unclassified fields never influence DefaultSummary.
func TestInvocationStatusDefaultSummaryBoundedAndDerivedFromClassifiedFields(t *testing.T) {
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
				got := s.DefaultSummary()
				if !utf8.ValidString(got) || len(got) > modelexec.MaxInvocationStatusSummaryBytes/2 {
					t.Fatalf("DefaultSummary(%+v) = %q: invalid or too long", s, got)
				}
				s.NextAttemptAt = time.Unix(42, 0)
				s.Summary = "SECRET-PRIOR-SUMMARY"
				if again := s.DefaultSummary(); again != got {
					t.Fatalf("DefaultSummary changed with unclassified fields: %q vs %q", again, got)
				}
			}
		}
	}
}
