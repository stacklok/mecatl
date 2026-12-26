package modelexec_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// oversizedPrivate attaches private data admissible as a payload but over the
// commit's byte-string limit, so it fails only commit preflight.
func oversizedPrivate(r *session.ModelResponse, n int) *session.ModelResponse {
	r.Items[0].Private = &session.OpaqueProviderData{Producer: "test", Format: "blob", Version: 1, Data: bigBytes(n)}
	return r
}

// requireCaptureFailed checks a capture failure's bounded, payload-free
// evidence and that nothing followed the request.
func requireCaptureFailed(t *testing.T, f *fixture, inv *invoker, res modelexec.Result, err error, detail string) {
	t.Helper()
	if !errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != modelexec.StageCaptureFailed || !res.Invoked || inv.calls != 1 {
		t.Fatalf("Execute() = %+v, %v (calls %d)", res, err, inv.calls)
	}
	ev := res.CaptureFailure
	if ev == nil || ev.RequestID != res.RequestID.RunRelative() || ev.RequestID == 0 {
		t.Fatalf("CaptureFailure = %+v", ev)
	}
	if ev.Evidence == nil || ev.Evidence.Detail == nil || *ev.Evidence.Detail != detail || ev.Evidence.Correlation != nil {
		t.Fatalf("evidence = %+v, want detail %q", ev.Evidence, detail)
	}
	if strings.Contains(*ev.Evidence.Detail, "SECRET") || codec.Check(*ev, commitLimits()) != nil {
		t.Fatal("evidence leaks payload or exceeds limits")
	}
	if c := countRecords(f.loaded(t)); c.requests != 1 || c.responses != 0 || c.failures != 0 || c.usages != 0 || c.ended != 0 {
		t.Fatalf("records = %+v", c)
	}
	if f.backend.appends.Load() != 1 || f.snapshot(t).ActiveRun() != res.RunID {
		t.Fatal("capture failure appended or ended the run")
	}
}

func TestCaptureFailedInvalidOutcomeShape(t *testing.T) {
	for name, out := range map[string]modelexec.Outcome{
		"empty":         {},
		"usage only":    {Usage: usageReport()},
		"both branches": {Response: textResponse("SECRET"), Failure: failure(), Usage: usageReport()},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			inv := returning(out)
			it := newInteraction(t, f, inv, stepInput())
			res, err := it.Execute(context.Background())
			requireCaptureFailed(t, f, inv, res, err, "invalid model outcome")
			if res.OutcomeKind != modelexec.OutcomeNone {
				t.Fatalf("OutcomeKind = %v", res.OutcomeKind)
			}
			if (out.Usage != nil) != (res.PendingUsage != nil) || res.UsageErr != nil {
				t.Fatalf("PendingUsage = %v, UsageErr = %v", res.PendingUsage, res.UsageErr)
			}
			if _, err := it.Execute(context.Background()); !errors.Is(err, modelexec.ErrInteractionComplete) || inv.calls != 1 {
				t.Fatal("capture failure re-invoked")
			}
		})
	}
}

func TestCaptureFailedOutcomePayload(t *testing.T) {
	cases := map[string]struct {
		out    func() modelexec.Outcome
		detail string
	}{
		"response with synthesized identity": {
			out: func() modelexec.Outcome {
				r := textResponse("SECRET")
				r.RunID = 7
				return modelexec.Outcome{Response: r}
			},
			detail: "model outcome invalid",
		},
		"response over payload limit": {
			out: func() modelexec.Outcome {
				return modelexec.Outcome{Response: oversizedPrivate(textResponse("x"), 5000)}
			},
			detail: "model outcome exceeded limits",
		},
		"response over commit limit": {
			out: func() modelexec.Outcome {
				return modelexec.Outcome{Response: oversizedPrivate(textResponse("x"), 2000)}
			},
			detail: "model outcome exceeded limits",
		},
		"failure over payload limit": {
			out: func() modelexec.Outcome {
				fail := failure()
				fail.Explanation = new(strings.Repeat("SECRET", 100))
				return modelexec.Outcome{Failure: fail}
			},
			detail: "model outcome exceeded limits",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			inv := returning(tc.out())
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			requireCaptureFailed(t, f, inv, res, err, tc.detail)
			if res.OutcomeKind == modelexec.OutcomeNone || res.PendingUsage != nil || res.UsageErr != nil {
				t.Fatalf("Result = %+v", res)
			}
			if strings.Contains(errorText(err), "SECRET") {
				t.Fatal("error leaks payload")
			}
		})
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestCaptureFailedPendingUsage(t *testing.T) {
	withdrawn := session.UsageReport{State: session.UsageReportWithdrawn}
	oversized := labeledUsage(16) // over Limits.MaxBytes as a standalone report
	invalid := usageReport()
	*invalid.Buckets[0].Counters.Input = -1
	cases := map[string]struct {
		usage   *session.UsageReport
		pending bool
	}{
		"valid":     {usage: usageReport(), pending: true},
		"withdrawn": {usage: &withdrawn},
		"oversized": {usage: oversized},
		"invalid":   {usage: invalid},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			want := tc.usage.Clone()
			// The response passes AddModelResponse but fails commit preflight,
			// with and without usage, so capture fails after the fallback.
			inv := returning(modelexec.Outcome{Response: oversizedPrivate(textResponse("x"), 2000), Usage: tc.usage})
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			requireCaptureFailed(t, f, inv, res, err, "model outcome exceeded limits")
			if !tc.pending {
				if res.PendingUsage != nil || res.UsageErr == nil {
					t.Fatalf("PendingUsage = %v, UsageErr = %v", res.PendingUsage, res.UsageErr)
				}
				return
			}
			if res.PendingUsage == nil || res.UsageErr != nil || !res.PendingUsage.Equal(want) {
				t.Fatalf("PendingUsage = %+v, UsageErr = %v", res.PendingUsage, res.UsageErr)
			}
			*tc.usage.Buckets[0].SelectedModel = "mutated"
			tc.usage.Buckets[0].SelectedRoute = nil
			if tc.usage.Buckets[0].Counters.Input != nil {
				*tc.usage.Buckets[0].Counters.Input = 999
			}
			if !res.PendingUsage.Equal(want) {
				t.Fatal("PendingUsage aliases Invoker backing")
			}
		})
	}
}

func TestCaptureEvidenceOmittedUnderTinyLimits(t *testing.T) {
	f := newFixture(t)
	in := stepInput()
	in.Limits.MaxStringBytes = 16 // fits construction, not the fixed detail
	inv := returning(modelexec.Outcome{})
	res, err := newInteraction(t, f, inv, in).Execute(context.Background())
	if !errors.Is(err, modelexec.ErrCaptureFailed) || res.CaptureFailure == nil || res.CaptureFailure.Evidence != nil || res.CaptureFailure.RequestID != res.RequestID.RunRelative() {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
}

func TestUsageAddFailureKeepsOutcome(t *testing.T) {
	for name, usage := range map[string]session.UsageReport{
		"invalid state":       {},
		"over payload limits": *labeledUsage(17),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			resp := textResponse("kept")
			want := resp.Clone()
			inv := returning(modelexec.Outcome{Response: resp, Usage: &usage})
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted || res.UsageErr == nil || res.UsageID != (session.UsageID{}) || inv.calls != 1 {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			s := f.loaded(t)
			requireResponse(t, s, res.RequestID, want)
			if countRecords(s).usages != 0 || f.backend.appends.Load() != 2 {
				t.Fatal("usage persisted or extra append")
			}
		})
	}
}

// A withdrawn or unset report is never an Outcome.Usage: the success path
// rejects it before AddUsage, as captureFailed does.
func TestWithdrawnUsageKeepsOutcome(t *testing.T) {
	for name, state := range map[string]session.UsageReportState{
		"withdrawn": session.UsageReportWithdrawn,
		"unset":     "",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			resp := textResponse("kept")
			want := resp.Clone()
			inv := returning(modelexec.Outcome{Response: resp, Usage: &session.UsageReport{State: state}})
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted || !errors.Is(res.UsageErr, codec.ErrInvalidData) || res.UsageID != (session.UsageID{}) || inv.calls != 1 {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			s := f.loaded(t)
			requireResponse(t, s, res.RequestID, want)
			if countRecords(s).usages != 0 || f.backend.appends.Load() != 2 {
				t.Fatalf("usages = %d, appends = %d", countRecords(s).usages, f.backend.appends.Load())
			}
		})
	}
}

func TestUsageCommitLimitFallsBackBeforeAppend(t *testing.T) {
	f := newFixture(t)
	resp := textResponse("kept")
	want := resp.Clone()
	usage := labeledUsage(8) // admissible payload, over the commit limit
	inv := returning(modelexec.Outcome{Response: resp, Usage: usage})
	res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || !errors.Is(res.UsageErr, codec.ErrLimitExceeded) || res.UsageID != (session.UsageID{}) || inv.calls != 1 {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	s := f.loaded(t)
	requireResponse(t, s, res.RequestID, want)
	if countRecords(s).usages != 0 || f.backend.appends.Load() != 2 {
		t.Fatalf("usages = %d, appends = %d", countRecords(s).usages, f.backend.appends.Load())
	}
}

func TestAppendLimitErrorDoesNotFallBack(t *testing.T) {
	f := newFixture(t)
	resp, usage := textResponse("kept"), usageReport()
	wantResp, wantUsage := resp.Clone(), usage.Clone()
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, fmt.Errorf("backend: %w", codec.ErrLimitExceeded)
		})
		return modelexec.Outcome{Response: resp, Usage: usage}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, codec.ErrLimitExceeded) || paused.Stage != modelexec.StageOutcomeCommit ||
		paused.OutcomeCommit.Proposal == (history.CommitRef{}) || paused.UsageErr != nil {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	if f.backend.appends.Load() != 2 {
		t.Fatalf("appends = %d; fallback re-authored", f.backend.appends.Load())
	}
	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeCommit.Proposal != paused.OutcomeCommit.Proposal || res.UsageID == (session.UsageID{}) || inv.calls != 1 {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	s := f.loaded(t)
	requireResponse(t, s, res.RequestID, wantResp)
	if !lastUsage(t, s).Report().MutableClone().Equal(wantUsage) {
		t.Fatal("frozen batch lost usage")
	}
}

func TestCaptureFailedPendingUsageDefaultsSelectedRoute(t *testing.T) {
	cases := map[string]struct {
		opts  []fixtureOption
		usage func() *session.UsageReport
		route string
	}{
		"mixed labels": {usage: mixedRouteUsage, route: "test"},
		"unlabeled":    {usage: routelessUsage, route: "test"},
		// Defaulting pushes the report over Limits: it is lost, never retained
		// with a stripped route.
		"over limits after defaulting": {opts: []fixtureOption{withBindingRoute(longRoute)}, usage: routelessUsage},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			usage := tc.usage()
			before := usage.Clone()
			inv := returning(modelexec.Outcome{Response: oversizedPrivate(textResponse("x"), 2000), Usage: usage})
			it := newInteraction(t, f, inv, stepInput())
			res, err := it.Execute(context.Background())
			requireCaptureFailed(t, f, inv, res, err, "model outcome exceeded limits")
			if !usage.Equal(before) {
				t.Fatal("Interaction mutated the Invoker's Outcome.Usage")
			}
			if tc.route == "" {
				if res.PendingUsage != nil || !errors.Is(res.UsageErr, codec.ErrLimitExceeded) {
					t.Fatalf("PendingUsage = %+v, UsageErr = %v", res.PendingUsage, res.UsageErr)
				}
				return
			}
			want := withSelectedRoute(&before, tc.route)
			if res.PendingUsage == nil || res.UsageErr != nil || !res.PendingUsage.Equal(want) {
				t.Fatalf("PendingUsage = %+v, UsageErr = %v", res.PendingUsage, res.UsageErr)
			}
			// The terminal Interaction keeps the attributed PendingUsage.
			again, err := it.RetryCommit(context.Background())
			if !errors.Is(err, sessiongate.ErrNoPendingCommit) || again.PendingUsage == nil || !again.PendingUsage.Equal(want) {
				t.Fatalf("RetryCommit() = %+v, %v", again, err)
			}
		})
	}
}
