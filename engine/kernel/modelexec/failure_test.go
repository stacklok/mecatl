package modelexec_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func lastFailure(t *testing.T, s session.Snapshot) session.InvocationFailureView {
	t.Helper()
	var got session.InvocationFailureView
	var ok bool
	for rec := range s.Records() {
		if fv, is := rec.InvocationFailure(); is {
			got, ok = fv, true
		}
	}
	if !ok {
		t.Fatal("no invocation failure record found")
	}
	return got
}

func TestRetryDispositionValidAndString(t *testing.T) {
	valid := map[modelexec.RetryDisposition]string{
		modelexec.RetryDispositionUnknown:   "unknown",
		modelexec.RetryDispositionRetryable: "retryable",
		modelexec.RetryDispositionPermanent: "permanent",
	}
	for d, want := range valid {
		if !d.Valid() {
			t.Errorf("RetryDisposition(%d).Valid() = false, want true", int(d))
		}
		if got := d.String(); got != want {
			t.Errorf("RetryDisposition(%d).String() = %q, want %q", int(d), got, want)
		}
	}
	for _, invalid := range []modelexec.RetryDisposition{-1, 3, 99} {
		if invalid.Valid() {
			t.Errorf("RetryDisposition(%d).Valid() = true, want false", int(invalid))
		}
		if got := invalid.String(); got == "" || got[0] != 'R' {
			t.Errorf("RetryDisposition(%d).String() = %q, want RetryDisposition(n)", int(invalid), got)
		}
	}
	if got := modelexec.RetryDisposition(42).String(); got != "RetryDisposition(42)" {
		t.Errorf("RetryDisposition(42).String() = %q", got)
	}
}

func TestTransportFailureKindValidAndString(t *testing.T) {
	valid := map[modelexec.TransportFailureKind]string{
		modelexec.TransportFailureNone:            "none",
		modelexec.TransportFailureDNS:             "dns",
		modelexec.TransportFailureConnect:         "connect",
		modelexec.TransportFailureTLS:             "tls",
		modelexec.TransportFailureConnectionReset: "connection-reset",
		modelexec.TransportFailureUnexpectedEOF:   "unexpected-eof",
		modelexec.TransportFailureDecode:          "decode",
	}
	for k, want := range valid {
		if !k.Valid() {
			t.Errorf("TransportFailureKind(%d).Valid() = false, want true", int(k))
		}
		if got := k.String(); got != want {
			t.Errorf("TransportFailureKind(%d).String() = %q, want %q", int(k), got, want)
		}
	}
	for _, invalid := range []modelexec.TransportFailureKind{-1, 7, 99} {
		if invalid.Valid() {
			t.Errorf("TransportFailureKind(%d).Valid() = true, want false", int(invalid))
		}
	}
	if got := modelexec.TransportFailureKind(-2).String(); got != "TransportFailureKind(-2)" {
		t.Errorf("TransportFailureKind(-2).String() = %q", got)
	}
}

func TestFailureMetadataValidateAndClone(t *testing.T) {
	validCases := map[string]modelexec.FailureMetadata{
		"zero": {},
		"retryable rate limit": {
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			RetryAfter:        5 * time.Second,
			HTTPStatus:        429,
		},
		"saturated retry-after": {
			RetryDisposition: modelexec.RetryDispositionRetryable,
			RetryAfter:       time.Duration(math.MaxInt64),
			HTTPStatus:       503,
		},
		"boundary status 100": {
			HTTPStatus: 100,
		},
		"boundary status 599": {
			HTTPStatus: 599,
		},
		"orthogonal permanent with retry-after allowed by per-field validation": {
			RetryDisposition: modelexec.RetryDispositionPermanent,
			RetryAfter:       time.Second,
			HTTPStatus:       500,
			TransportKind:    modelexec.TransportFailureUnexpectedEOF,
		},
	}
	for name, m := range validCases {
		t.Run("valid/"+name, func(t *testing.T) {
			if err := m.Validate(); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			if got := m.Clone(); got != m {
				t.Fatalf("Clone() = %+v, want %+v", got, m)
			}
		})
	}

	invalidCases := map[string]modelexec.FailureMetadata{
		"invalid retry disposition":  {RetryDisposition: modelexec.RetryDisposition(99)},
		"negative retry disposition": {RetryDisposition: modelexec.RetryDisposition(-1)},
		"invalid transport kind":     {TransportKind: modelexec.TransportFailureKind(99)},
		"negative transport kind":    {TransportKind: modelexec.TransportFailureKind(-1)},
		"negative retry-after":       {RetryAfter: -time.Nanosecond},
		"negative http status":       {HTTPStatus: -1},
		"http status 99":             {HTTPStatus: 99},
		"http status 600":            {HTTPStatus: 600},
	}
	for name, m := range invalidCases {
		t.Run("invalid/"+name, func(t *testing.T) {
			if err := m.Validate(); err == nil {
				t.Fatalf("Validate() = nil for %+v", m)
			}
		})
	}
}

func TestCaptureFailedInvalidFailureMetadata(t *testing.T) {
	cases := map[string]modelexec.Outcome{
		"response paired with metadata": {
			Response:        textResponse("SECRET"),
			FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable},
			Usage:           usageReport(),
		},
		"failure with invalid http status": {
			Failure:         failure(),
			FailureMetadata: &modelexec.FailureMetadata{HTTPStatus: 99},
			Usage:           usageReport(),
		},
		"failure with http status 600": {
			Failure:         failure(),
			FailureMetadata: &modelexec.FailureMetadata{HTTPStatus: 600},
		},
		"failure with negative retry-after": {
			Failure:         failure(),
			FailureMetadata: &modelexec.FailureMetadata{RetryAfter: -time.Second},
			Usage:           usageReport(),
		},
		"failure with invalid retry disposition": {
			Failure:         failure(),
			FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDisposition(99)},
		},
		"failure with invalid transport kind": {
			Failure:         failure(),
			FailureMetadata: &modelexec.FailureMetadata{TransportKind: modelexec.TransportFailureKind(99)},
		},
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			inv := returning(out)
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			requireCaptureFailed(t, f, inv, res, err, "invalid model outcome")
			if res.OutcomeKind != modelexec.OutcomeNone {
				t.Fatalf("OutcomeKind = %v, want OutcomeNone", res.OutcomeKind)
			}
			if res.FailureClass != "" || res.FailureMetadata != nil {
				t.Fatalf("FailureClass=%q FailureMetadata=%+v, want empty/nil", res.FailureClass, res.FailureMetadata)
			}
			if (out.Usage != nil) != (res.PendingUsage != nil) || res.UsageErr != nil {
				t.Fatalf("PendingUsage = %v, UsageErr = %v", res.PendingUsage, res.UsageErr)
			}
		})
	}
}

func TestFailureClassReadFromAcceptedRecord(t *testing.T) {
	allClasses := []session.InvocationFailureClass{
		session.InvocationFailureRateLimit,
		session.InvocationFailureQuota,
		session.InvocationFailureUpstream,
		session.InvocationFailureContextOverflow,
		session.InvocationFailureAuth,
		session.InvocationFailureInvalidRequest,
		session.InvocationFailureNotFound,
		session.InvocationFailureContentPolicy,
		session.InvocationFailureTransport,
		session.InvocationFailureTimeout,
		session.InvocationFailureLocal,
		session.InvocationFailureOther,
	}
	for _, class := range allClasses {
		t.Run(string(class), func(t *testing.T) {
			f := newFixture(t)
			out := modelexec.Outcome{
				Failure: &session.InvocationFailure{Class: class},
			}
			res, err := newInteraction(t, f, returning(out), stepInput()).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeFailure {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if res.FailureClass != class || res.FailureClass != lastFailure(t, f.loaded(t)).Class() {
				t.Fatalf("FailureClass = %q, want %q", res.FailureClass, class)
			}
			if res.FailureMetadata != nil {
				t.Fatalf("FailureMetadata = %+v, want nil", res.FailureMetadata)
			}
		})
	}
}

func TestFailureClassAndMetadataWithUsageAndUsageDrop(t *testing.T) {
	t.Run("coexists with accepted usage", func(t *testing.T) {
		f := newFixture(t)
		meta := &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			RetryAfter:        3 * time.Second,
			HTTPStatus:        429,
		}
		out := modelexec.Outcome{
			Failure:         &session.InvocationFailure{Class: session.InvocationFailureRateLimit},
			FailureMetadata: meta,
			Usage:           usageReport(),
		}
		it := newInteraction(t, f, returning(out), stepInput())
		res, err := it.Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeFailure {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if res.UsageID == (session.UsageID{}) {
			t.Fatal("expected accepted UsageID alongside failure")
		}
		if res.FailureClass != session.InvocationFailureRateLimit {
			t.Fatalf("FailureClass = %q, want rate-limit", res.FailureClass)
		}
		if res.FailureMetadata == nil || *res.FailureMetadata != *meta {
			t.Fatalf("FailureMetadata = %+v, want %+v", res.FailureMetadata, *meta)
		}
		// Mutating caller's Result.FailureMetadata must not alias Interaction state.
		res.FailureMetadata.HTTPStatus = 500
		res.FailureMetadata.RetryAfter = 99 * time.Second
		again, err := it.Execute(context.Background())
		if !errors.Is(err, modelexec.ErrInteractionComplete) {
			t.Fatalf("second Execute() err = %v", err)
		}
		if again.FailureMetadata == nil || again.FailureMetadata.HTTPStatus != 429 || again.FailureMetadata.RetryAfter != 3*time.Second {
			t.Fatalf("Interaction FailureMetadata aliased caller mutation: %+v", again.FailureMetadata)
		}
	})

	t.Run("survives usage drop on commit limit", func(t *testing.T) {
		f := newFixture(t)
		usage := usageReport()
		usage.Raw.Data = bigBytes(2000) // admissible payload, over the commit limit
		meta := &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			HTTPStatus:        503,
		}
		out := modelexec.Outcome{
			Failure:         &session.InvocationFailure{Class: session.InvocationFailureUpstream},
			FailureMetadata: meta,
			Usage:           usage,
		}
		res, err := newInteraction(t, f, returning(out), stepInput()).Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted || !errors.Is(res.UsageErr, codec.ErrLimitExceeded) {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if res.FailureClass != session.InvocationFailureUpstream {
			t.Fatalf("FailureClass = %q, want upstream", res.FailureClass)
		}
		if res.FailureMetadata == nil || *res.FailureMetadata != *meta {
			t.Fatalf("FailureMetadata = %+v, want %+v", res.FailureMetadata, *meta)
		}
	})
}

func TestFailureClassAndMetadataPublishedOnlyAfterAcceptance(t *testing.T) {
	f := newFixture(t)
	meta := &modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		RetryAfter:        2 * time.Second,
		HTTPStatus:        502,
		TransportKind:     modelexec.TransportFailureUnexpectedEOF,
	}
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, errStorage
		})
		return modelexec.Outcome{
			Failure:         &session.InvocationFailure{Class: session.InvocationFailureUpstream},
			FailureMetadata: meta,
			Usage:           usageReport(),
		}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != modelexec.StageOutcomeCommit {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	if paused.FailureClass != "" || paused.FailureMetadata != nil {
		t.Fatalf("paused result leaked failure fields: class=%q meta=%+v", paused.FailureClass, paused.FailureMetadata)
	}
	// Mutate the invoker's original struct while paused to prove detachment happened during commit authoring.
	want := *meta
	meta.HTTPStatus = 418
	meta.RetryDisposition = modelexec.RetryDispositionPermanent

	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeFailure {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	if res.FailureClass != session.InvocationFailureUpstream || lastFailure(t, f.loaded(t)).Class() != res.FailureClass {
		t.Fatalf("FailureClass = %q, want upstream", res.FailureClass)
	}
	if res.FailureMetadata == nil || *res.FailureMetadata != want {
		t.Fatalf("FailureMetadata = %+v, want %+v", res.FailureMetadata, want)
	}
}

func TestFailureFieldsEmptyWithoutAcceptedFailure(t *testing.T) {
	t.Run("model response", func(t *testing.T) {
		f := newFixture(t)
		res, err := newInteraction(t, f, returning(modelexec.Outcome{Response: textResponse("ok")}), stepInput()).Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted || res.FailureClass != "" || res.FailureMetadata != nil {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("invoker error", func(t *testing.T) {
		f := newFixture(t)
		boom := errors.New("invoker failed")
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			return modelexec.Outcome{
				Failure:         failure(),
				FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable},
			}, boom
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if !errors.Is(err, boom) || res.Stage != modelexec.StageInvoke || res.FailureClass != "" || res.FailureMetadata != nil {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("commit failure", func(t *testing.T) {
		f := newFixture(t)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			if err := f.loseLease(); err != nil {
				t.Fatal(err)
			}
			return modelexec.Outcome{
				Failure:         failure(),
				FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable},
			}, nil
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if err == nil || res.Stage == modelexec.StageCompleted || res.FailureClass != "" || res.FailureMetadata != nil {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
}
