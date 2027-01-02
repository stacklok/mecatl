package modelexec_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessiongate"
)

func TestNewValidation(t *testing.T) {
	f := newFixture(t)
	inv := returning(modelexec.Outcome{Response: textResponse("hi")})
	for name, call := range map[string]func() (*modelexec.Interaction, error){
		"nil gate": func() (*modelexec.Interaction, error) { return modelexec.New(nil, inv, stepInput()) },
		"typed nil gate": func() (*modelexec.Interaction, error) {
			return modelexec.New((*sessiongate.Gate)(nil), inv, stepInput())
		},
		"nil invoker":    func() (*modelexec.Interaction, error) { return modelexec.New(f.gate, nil, stepInput()) },
		"invalid limits": func() (*modelexec.Interaction, error) { return modelexec.New(f.gate, inv, modelexec.StepInput{}) },
	} {
		t.Run(name, func(t *testing.T) {
			if it, err := call(); it != nil || !errors.Is(err, modelexec.ErrInvalid) {
				t.Fatalf("New() = %v, %v; want ErrInvalid", it, err)
			}
		})
	}
	if f.backend.appends.Load() != 0 {
		t.Fatal("New performed I/O")
	}
}

func TestExecuteRetryValidation(t *testing.T) {
	var zero modelexec.Interaction
	var nilInteraction *modelexec.Interaction
	for name, call := range map[string]func() (modelexec.Result, error){
		"zero Execute":     func() (modelexec.Result, error) { return zero.Execute(context.Background()) },
		"nil Execute":      func() (modelexec.Result, error) { return nilInteraction.Execute(context.Background()) },
		"zero RetryCommit": func() (modelexec.Result, error) { return zero.RetryCommit(context.Background()) },
		"nil RetryCommit":  func() (modelexec.Result, error) { return nilInteraction.RetryCommit(context.Background()) },
	} {
		if _, err := call(); !errors.Is(err, modelexec.ErrInvalid) {
			t.Fatalf("%s = %v; want ErrInvalid", name, err)
		}
	}
	f := newFixture(t)
	inv := returning(modelexec.Outcome{Response: textResponse("hi")})
	it := newInteraction(t, f, inv, stepInput())
	//nolint:staticcheck // SA1012: nil context is the rejected input under test.
	if _, err := it.Execute(nil); !errors.Is(err, modelexec.ErrInvalid) {
		t.Fatalf("Execute(nil) = %v", err)
	}
	//nolint:staticcheck // SA1012: nil context is the rejected input under test.
	if _, err := it.RetryCommit(nil); !errors.Is(err, modelexec.ErrInvalid) {
		t.Fatalf("RetryCommit(nil) = %v", err)
	}
	if res, err := it.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) || res.Stage != modelexec.StageInitial {
		t.Fatalf("idle RetryCommit() = %+v, %v", res, err)
	}
	if _, err := it.Execute(context.Background()); err != nil {
		t.Fatalf("Execute() = %v", err)
	}
	if res, err := it.Execute(context.Background()); !errors.Is(err, modelexec.ErrInteractionComplete) || res.Stage != modelexec.StageCompleted {
		t.Fatalf("second Execute() = %+v, %v", res, err)
	}
	if _, err := it.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("terminal RetryCommit() = %v", err)
	}
	if inv.calls != 1 || f.backend.appends.Load() != 2 {
		t.Fatalf("calls = %d, appends = %d", inv.calls, f.backend.appends.Load())
	}
}

func TestExecuteResponseWithUsage(t *testing.T) {
	f := newFixture(t)
	resp, usage := richResponse(), usageReport()
	wantResp, wantUsage := resp.Clone(), usage.Clone()
	inv := returning(modelexec.Outcome{Response: resp, Usage: usage})
	before := f.snapshot(t).RunCount()

	res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || !res.Invoked || res.OutcomeKind != modelexec.OutcomeResponse {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if inv.calls != 1 || !inv.liveCtx || inv.ctx.Err() == nil {
		t.Fatalf("invoker calls = %d, live during call = %t, canceled after release = %t", inv.calls, inv.liveCtx, inv.ctx.Err() != nil)
	}
	if !res.RequestCommit.Accepted || res.RequestCommit.ReloadRequired || !res.OutcomeCommit.Accepted || res.OutcomeCommit.ReloadRequired {
		t.Fatalf("commits = %+v / %+v", res.RequestCommit, res.OutcomeCommit)
	}
	snap := f.snapshot(t)
	if snap.RunCount() != before+1 || res.RunID != snap.ActiveRun() || res.RequestID.RunID() != res.RunID {
		t.Fatalf("run = %v, active = %v", res.RunID, snap.ActiveRun())
	}
	rebuilt, err := modelrequest.Reconstruct(snap, res.RequestID, commitLimits())
	if err != nil {
		t.Fatalf("Reconstruct() = %v", err)
	}
	if rebuilt.CID() != inv.req.CID() || res.Request.CID() != inv.req.CID() {
		t.Fatal("invoked request does not match accepted commitment")
	}
	// The Invoker reusing its buffers after Execute cannot alter history.
	resp.Items[1].Call.Arguments[0] = 'X'
	resp.Evidence.Detail = new("mutated")
	resp.Items[2].Private.Data[0] = 'X'
	*usage.Buckets[0].Counters.Output = 999
	*usage.Buckets[0].SelectedModel = "mutated"
	usage.Buckets[0].SelectedRoute = nil
	for _, s := range []session.Snapshot{snap, f.loaded(t)} {
		requireResponse(t, s, res.RequestID, wantResp)
		u := lastUsage(t, s)
		if u.ID() != res.UsageID || !u.Report().MutableClone().Equal(wantUsage) {
			t.Fatal("accepted usage mismatch")
		}
		def, ok := u.Definition()
		if !ok || def.Purpose() != session.UsagePurposeMain {
			t.Fatal("usage purpose")
		}
		if got, ok := def.RequestID(); !ok || got != res.RequestID {
			t.Fatal("usage request correlation")
		}
		if c := countRecords(s); c.requests != 1 || c.responses != 1 || c.usages != 1 || c.ended != 0 || c.dispositions != 0 {
			t.Fatalf("records = %+v", c)
		}
	}
	if res.UsageErr != nil || f.backend.appends.Load() != 2 {
		t.Fatalf("UsageErr = %v, appends = %d", res.UsageErr, f.backend.appends.Load())
	}
}

func TestExecuteInvocationFailureWithUsage(t *testing.T) {
	f := newFixture(t)
	fail := failure()
	want := fail.Clone()
	inv := returning(modelexec.Outcome{Failure: fail, Usage: usageReport()})
	res, err := newInteraction(t, f, inv, modelexec.StepInput{Prepare: prepareRun, Limits: commitLimits(), UsagePurpose: "custom"}).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeFailure || res.RequestedCalls != nil || inv.calls != 1 {
		t.Fatalf("Execute() = %+v, %v (calls %d)", res, err, inv.calls)
	}
	*fail.Explanation = "mutated"
	fail.Evidence.Detail = nil
	s := f.loaded(t)
	var got session.InvocationFailureView
	for r := range s.Records() {
		if v, ok := r.InvocationFailure(); ok {
			got = v
		}
	}
	if got.RequestID() != res.RequestID {
		t.Fatal("failure request correlation")
	}
	clone := got.MutableClone()
	clone.RunID, clone.RequestID = 0, 0
	if !clone.Equal(want) {
		t.Fatalf("accepted failure = %+v", clone)
	}
	if def, _ := lastUsage(t, s).Definition(); def.Purpose() != "custom" {
		t.Fatal("usage purpose not applied")
	}
	if c := countRecords(s); c.failures != 1 || c.usages != 1 || c.responses != 0 || c.ended != 0 {
		t.Fatalf("records = %+v", c)
	}
}

func TestRequestedCallsCapturedWithoutSettlement(t *testing.T) {
	f := newFixture(t)
	inv := returning(modelexec.Outcome{Response: richResponse()})
	res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if len(res.RequestedCalls) != 3 {
		t.Fatalf("RequestedCalls = %v", res.RequestedCalls)
	}
	for i, got := range res.RequestedCalls {
		want, err := session.NewRequestedCallID(res.RequestID, uint64(i)+1)
		if err != nil || got != want {
			t.Fatalf("call %d = %v, want %v", i, got, want)
		}
	}
	view := lastResponse(t, f.snapshot(t))
	i := 0
	for call := range view.Calls() {
		if call.ID() != res.RequestedCalls[i] {
			t.Fatal("RequestedCalls differ from accepted derived order")
		}
		i++
	}
	s := f.snapshot(t)
	if s.ActiveRun() != res.RunID || countRecords(s).dispositions != 0 || countRecords(s).ended != 0 {
		t.Fatal("calls settled or run ended")
	}
	if res.UsageID != (session.UsageID{}) {
		t.Fatal("UsageID without usage")
	}
}

func TestResultDetached(t *testing.T) {
	f := newFixture(t)
	it := newInteraction(t, f, returning(modelexec.Outcome{Response: richResponse()}), stepInput())
	res, err := it.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := res.RequestedCalls[0]
	res.RequestedCalls[0] = session.RequestedCallID{}
	again, _ := it.Execute(context.Background())
	if again.RequestedCalls[0] != want {
		t.Fatal("Result aliases Interaction state")
	}
}

func TestRequestCommitZeroInvocation(t *testing.T) {
	errPrepare := errors.New("prepare failed")
	cases := map[string]struct {
		opts  []fixtureOption
		input func(*fixture) modelexec.StepInput
	}{
		"missing binding": {opts: []fixtureOption{withoutBinding}, input: func(*fixture) modelexec.StepInput { return stepInput() }},
		"invalid parameters": {input: func(*fixture) modelexec.StepInput {
			in := stepInput()
			in.Policy = &policyStub{params: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{{}}}}
			return in
		}},
		"prepare error": {input: func(*fixture) modelexec.StepInput {
			in := stepInput()
			in.Prepare = func(b *session.SessionCommit) error {
				if err := prepareRun(b); err != nil {
					return err
				}
				return errPrepare
			}
			return in
		}},
		"prepare discards": {input: func(*fixture) modelexec.StepInput {
			in := stepInput()
			in.Prepare = func(b *session.SessionCommit) error {
				if err := prepareRun(b); err != nil {
					return err
				}
				return b.Discard()
			}
			return in
		}},
		"prepare adds request": {input: func(*fixture) modelexec.StepInput {
			in := stepInput()
			in.Prepare = func(b *session.SessionCommit) error {
				if err := prepareRun(b); err != nil {
					return err
				}
				src, err := b.View()
				if err != nil {
					return err
				}
				built, err := modelrequest.Construct(src, modelrequestformat.ParametersV1{}, commitLimits())
				if err != nil {
					return err
				}
				_, err = b.AddModelRequest(src.ActiveRun(), src, session.ModelRequest{Recipe: built.Recipe()})
				return err
			}
			return in
		}},
		"preflight limit": {input: func(*fixture) modelexec.StepInput {
			in := stepInput()
			in.Prepare = func(b *session.SessionCommit) error {
				if err := prepareRun(b); err != nil {
					return err
				}
				// Admissible as a payload but over the commit's byte-string limit.
				_, err := b.AddUsage(nil, nil, session.UsagePurposeMain, *labeledUsage(8))
				return err
			}
			return in
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			before := f.snapshot(t)
			inv := returning(modelexec.Outcome{Response: textResponse("unreachable")})
			res, err := newInteraction(t, f, inv, tc.input(f)).Execute(context.Background())
			if err == nil || res.Stage != modelexec.StageRequestCommit || res.Invoked || inv.calls != 0 {
				t.Fatalf("Execute() = %+v, %v (calls %d)", res, err, inv.calls)
			}
			if name == "prepare error" && !errors.Is(err, errPrepare) {
				t.Fatalf("err = %v", err)
			}
			if name == "preflight limit" && !errors.Is(err, codec.ErrLimitExceeded) {
				t.Fatalf("err = %v", err)
			}
			if res.RequestID != (session.ModelRequestID{}) || res.RunID != (session.RunID{}) || res.RequestCommit.Proposal != (history.CommitRef{}) {
				t.Fatalf("pre-append failure exposed provisional identities: %+v", res)
			}
			after := f.snapshot(t)
			if after.Head() != before.Head() || after.ActiveRun() != (session.RunID{}) || after.RunCount() != before.RunCount() || f.backend.appends.Load() != 0 {
				t.Fatal("pre-append failure left a run or appended")
			}
			if _, err := f.gate.Commit(prepareRun); err != nil {
				t.Fatalf("gate unusable after failure: %v", err)
			}
		})
	}
}

func TestRequestCommitUnknownPausesUntilRetry(t *testing.T) {
	f := newFixture(t)
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	it := newInteraction(t, f, inv, stepInput())
	f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
		return history.Observation{}, errStorage
	})
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != modelexec.StageRequestCommit || paused.Invoked ||
		paused.RequestCommit.Proposal == (history.CommitRef{}) || paused.RequestID == (session.ModelRequestID{}) || inv.calls != 0 {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	if res, err := it.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) || res.Stage != modelexec.StageRequestCommit || inv.calls != 0 {
		t.Fatalf("paused Execute() = %+v, %v", res, err)
	}
	if f.backend.appends.Load() != 1 {
		t.Fatal("paused Execute appended")
	}
	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || inv.calls != 1 {
		t.Fatalf("RetryCommit() = %+v, %v (calls %d)", res, err, inv.calls)
	}
	if res.RequestCommit.Proposal != paused.RequestCommit.Proposal || !res.RequestCommit.Accepted || res.RequestID != paused.RequestID {
		t.Fatal("RetryCommit did not resubmit the exact frozen proposal")
	}
	rebuilt, err := modelrequest.Reconstruct(f.snapshot(t), res.RequestID, commitLimits())
	if err != nil || rebuilt.CID() != inv.req.CID() {
		t.Fatalf("Reconstruct() = %v", err)
	}
}

func TestRequestCommitReloadZeroInvocation(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		f := newFixture(t)
		f.commitBehind(t)
		inv := returning(modelexec.Outcome{Response: textResponse("ok")})
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if !errors.Is(err, session.ErrConflict) || res.Stage != modelexec.StageRequestCommit || !res.RequestCommit.ReloadRequired || res.Invoked || inv.calls != 0 {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	for _, tc := range []struct {
		name   string
		window int64
		want   error
	}{{"retry expired", 1, session.ErrRetryExpired}, {"accepted newer head", 16, session.ErrReloadRequired}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, withRetryWindow(tc.window))
			inv := returning(modelexec.Outcome{Response: textResponse("ok")})
			it := newInteraction(t, f, inv, stepInput())
			f.backend.setHook(lostAckAppend)
			if _, err := it.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
				t.Fatalf("Execute() = %v", err)
			}
			f.commitBehind(t)
			res, err := it.RetryCommit(context.Background())
			if !errors.Is(err, tc.want) || res.Stage != modelexec.StageRequestCommit || !res.RequestCommit.ReloadRequired || res.Invoked || inv.calls != 0 {
				t.Fatalf("RetryCommit() = %+v, %v", res, err)
			}
			if tc.want == session.ErrReloadRequired && !res.RequestCommit.Accepted {
				t.Fatal("newer head not reported accepted")
			}
			if _, err := it.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
				t.Fatalf("terminal RetryCommit() = %v", err)
			}
		})
	}
}

func TestAdmissionRefusedZeroInvocation(t *testing.T) {
	cases := map[string]struct {
		opts  []fixtureOption
		opCtx func() context.Context
		arm   func(t *testing.T, f *fixture)
		want  func(f *fixture) error
	}{
		"canceled opCtx": {
			opCtx: canceledContext,
			want:  func(*fixture) error { return context.Canceled },
		},
		"lease loss": {
			opts: []fixtureOption{withShutdownHold},
			arm: func(t *testing.T, f *fixture) {
				f.backend.setHook(afterAppend(func() {
					if err := f.loseLease(); err != nil {
						t.Error(err)
					}
				}))
			},
			want: func(f *fixture) error { return f.handle.Context().Err() },
		},
		"gate shutdown": {
			arm: func(t *testing.T, f *fixture) {
				f.backend.setHook(afterAppend(func() {
					go func() { _ = f.gate.Shutdown(context.Background()) }()
					if err := f.awaitClosed(); err != nil {
						t.Error(err)
					}
				}))
			},
			want: func(*fixture) error { return resourcegroup.ErrGroupShuttingDown },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			if tc.arm != nil {
				tc.arm(t, f)
			}
			opCtx := context.Background()
			if tc.opCtx != nil {
				opCtx = tc.opCtx()
			}
			inv := returning(modelexec.Outcome{Response: textResponse("ok")})
			res, err := newInteraction(t, f, inv, stepInput()).Execute(opCtx)
			want := tc.want(f)
			if want == nil || !errors.Is(err, want) || res.Stage != modelexec.StageAdmission || res.Invoked || inv.calls != 0 {
				t.Fatalf("Execute() = %+v, %v; want %v", res, err, want)
			}
			if !res.RequestCommit.Accepted || res.RequestID == (session.ModelRequestID{}) || res.RunID == (session.RunID{}) {
				t.Fatalf("accepted request not preserved: %+v", res)
			}
		})
	}
}

func TestInvokeErrorWins(t *testing.T) {
	f := newFixture(t)
	errInvoke := errors.New("provider aborted")
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		return modelexec.Outcome{Response: textResponse("partial"), Usage: usageReport()}, errInvoke
	}}
	it := newInteraction(t, f, inv, stepInput())
	res, err := it.Execute(context.Background())
	if !errors.Is(err, errInvoke) || res.Stage != modelexec.StageInvoke || !res.Invoked || res.OutcomeKind != modelexec.OutcomeNone || inv.calls != 1 {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if c := countRecords(f.loaded(t)); c.requests != 1 || c.responses != 0 || c.failures != 0 || c.usages != 0 {
		t.Fatalf("records = %+v", c)
	}
	if f.backend.appends.Load() != 1 {
		t.Fatal("invoke error appended an outcome")
	}
	if _, err := it.Execute(context.Background()); !errors.Is(err, modelexec.ErrInteractionComplete) || inv.calls != 1 {
		t.Fatal("re-entered invocation")
	}
}

func TestInvokePanicReleasesAdmission(t *testing.T) {
	f := newFixture(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) { panic("invoker bug") }}
	it := newInteraction(t, f, inv, stepInput())
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		_, _ = it.Execute(context.Background())
	}()
	if inv.ctx.Err() == nil {
		t.Fatal("admission not released")
	}
	if _, err := it.Execute(context.Background()); !errors.Is(err, modelexec.ErrInteractionComplete) || inv.calls != 1 {
		t.Fatalf("Execute after panic = %v", err)
	}
	// Reload waits for no admissions; an unreleased one would report ErrBusy.
	if err := f.gate.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
		t.Fatalf("Reload() = %v", err)
	}
}

func TestOutcomeCommitUnknownRetryKeepsSingleInvocation(t *testing.T) {
	f := newFixture(t)
	resp, usage := richResponse(), usageReport()
	wantResp, wantUsage := resp.Clone(), usage.Clone()
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, errStorage
		})
		return modelexec.Outcome{Response: resp, Usage: usage}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != modelexec.StageOutcomeCommit || !paused.Invoked ||
		paused.OutcomeKind != modelexec.OutcomeResponse || paused.OutcomeCommit.Proposal == (history.CommitRef{}) ||
		paused.RequestedCalls != nil || paused.UsageID != (session.UsageID{}) {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	// Mutate every returned buffer while the outcome batch is frozen.
	resp.Items[1].Call.Arguments[0] = 'X'
	resp.Items[0].Content.Parts[0].Text = new("mutated")
	resp.Items[2].Private.Data[0] = 'X'
	resp.Items = append(resp.Items[:1], resp.Items[2:]...)
	*usage.Buckets[0].Counters.Input = 999
	*usage.Buckets[0].SelectedModel = "mutated"
	usage.Buckets[0].SelectedRoute = nil
	if _, err := it.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) || inv.calls != 1 {
		t.Fatalf("paused Execute() = %v", err)
	}
	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || inv.calls != 1 || res.OutcomeCommit.Proposal != paused.OutcomeCommit.Proposal || !res.OutcomeCommit.Accepted {
		t.Fatalf("RetryCommit() = %+v, %v (calls %d)", res, err, inv.calls)
	}
	if len(res.RequestedCalls) != 3 || res.UsageID == (session.UsageID{}) || res.UsageErr != nil {
		t.Fatalf("provisional results not published: %+v", res)
	}
	for _, s := range []session.Snapshot{f.snapshot(t), f.loaded(t)} {
		requireResponse(t, s, res.RequestID, wantResp)
		if !lastUsage(t, s).Report().MutableClone().Equal(wantUsage) {
			t.Fatal("accepted usage mutated")
		}
	}
	if f.backend.appends.Load() != 3 {
		t.Fatalf("appends = %d", f.backend.appends.Load())
	}
}

// pauseOutcome executes until the outcome commit's acceptance is unknown.
func pauseOutcome(t *testing.T, f *fixture) (*modelexec.Interaction, *invoker, modelexec.Result) {
	t.Helper()
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, errStorage
		})
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != modelexec.StageOutcomeCommit {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	return it, inv, paused
}

func TestRetryRefusedBeforeAttempt(t *testing.T) {
	t.Run("busy stays paused", func(t *testing.T) {
		f := newFixture(t)
		it, inv, paused := pauseOutcome(t, f)
		entered, release := make(chan struct{}), make(chan struct{})
		f.backend.setHook(func(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
			close(entered)
			<-release
			return next()
		})
		other := make(chan error, 1)
		go func() { _, err := f.gate.Retry(); other <- err }()
		<-entered
		res, err := it.RetryCommit(context.Background())
		if !errors.Is(err, sessiongate.ErrBusy) || res.Stage != modelexec.StageOutcomeCommit || res.OutcomeCommit != paused.OutcomeCommit {
			t.Fatalf("busy RetryCommit() = %+v, %v", res, err)
		}
		if _, err := it.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) {
			t.Fatalf("Execute() after busy RetryCommit = %v", err)
		}
		close(release)
		if err := <-other; err != nil {
			t.Fatalf("competing Retry() = %v", err)
		}
		if inv.calls != 1 {
			t.Fatal("re-invoked")
		}
	})
	t.Run("lease loss is terminal", func(t *testing.T) {
		f := newFixture(t, withShutdownHold)
		it, inv, paused := pauseOutcome(t, f)
		if err := f.loseLease(); err != nil {
			t.Fatal(err)
		}
		res, err := it.RetryCommit(context.Background())
		if !errors.Is(err, f.handle.Context().Err()) || res.Stage != modelexec.StageOutcomeCommit || res.OutcomeCommit != paused.OutcomeCommit || inv.calls != 1 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		if _, err := it.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
			t.Fatalf("terminal RetryCommit() = %v", err)
		}
	})
}

func TestOutcomeCommitAcceptedNewerHead(t *testing.T) {
	f := newFixture(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(lostAckAppend)
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	if _, err := it.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() = %v", err)
	}
	f.commitBehind(t)
	res, err := it.RetryCommit(context.Background())
	if !errors.Is(err, session.ErrReloadRequired) || res.Stage != modelexec.StageOutcomeCommit || !res.OutcomeCommit.Accepted || !res.OutcomeCommit.ReloadRequired || inv.calls != 1 {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
}

func TestOutcomeCommitOwnershipErrorsAreNotCaptureFailures(t *testing.T) {
	t.Run("lease loss", func(t *testing.T) {
		f := newFixture(t, withShutdownHold)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			if err := f.loseLease(); err != nil {
				t.Fatal(err)
			}
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if err == nil || !errors.Is(err, f.handle.Context().Err()) || errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != modelexec.StageOutcomeCommit || res.CaptureFailure != nil {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("gate shutdown", func(t *testing.T) {
		f := newFixture(t)
		done := make(chan error, 1)
		inv := &invoker{fn: func(ctx context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
			go func() { done <- f.gate.Shutdown(context.Background()) }()
			<-ctx.Done() // Shutdown cancels the admission after closing the gate.
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res.Stage != modelexec.StageOutcomeCommit || res.CaptureFailure != nil {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
	})
}

// heldAppend holds the first append it intercepts until release closes or the
// attempt context ends (reporting that context's error); later appends pass
// through. With lostAck it appends on entry, so an attempt that ends before
// release loses the acknowledgement of an accepted write; otherwise such an
// attempt fails before write. newHeldAppend registers an idempotent release
// cleanup; create it after newFixture so it runs before Manager.Shutdown.
type heldAppend struct {
	lostAck bool
	entered chan struct{}
	ch      chan struct{}
	once    sync.Once
	fired   atomic.Bool
}

func newHeldAppend(t *testing.T, lostAck bool) *heldAppend {
	h := &heldAppend{lostAck: lostAck, entered: make(chan struct{}), ch: make(chan struct{})}
	t.Cleanup(h.release)
	return h
}

func (h *heldAppend) release() { h.once.Do(func() { close(h.ch) }) }

func (h *heldAppend) hook(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error) {
	if !h.fired.CompareAndSwap(false, true) {
		return next()
	}
	var obs history.Observation
	if h.lostAck {
		var err error
		if obs, err = next(); err != nil {
			return obs, err
		}
	}
	close(h.entered)
	select {
	case <-h.ch:
		if h.lostAck {
			return obs, nil
		}
		return next()
	case <-ctx.Done():
		return history.Observation{}, ctx.Err()
	}
}

type interactionOutcome struct {
	res modelexec.Result
	err error
}

// goExecute runs it.Execute(opCtx) off the test goroutine.
func goExecute(opCtx context.Context, it *modelexec.Interaction) <-chan interactionOutcome {
	ch := make(chan interactionOutcome, 1)
	go func() {
		res, err := it.Execute(opCtx)
		ch <- interactionOutcome{res, err}
	}()
	return ch
}

// within waits for ch with a wall-clock safety net that never orders events.
func within[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		var zero T
		t.Fatalf("timed out waiting for %s", desc)
		return zero
	}
}

// promptly runs fn off the test goroutine and fails unless it returns, proving
// fn does not wait for the held append.
func promptly(t *testing.T, desc string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	within(t, done, desc)
}

// requireGateRefuses checks that competing Commit and Admit fail fast with want.
func requireGateRefuses(t *testing.T, f *fixture, want error) {
	t.Helper()
	promptly(t, "competing Commit and Admit", func() {
		if _, err := f.gate.Commit(prepareRun); !errors.Is(err, want) {
			t.Errorf("competing Commit() = %v, want %v", err, want)
		}
		if adm, err := f.gate.Admit(context.Background()); !errors.Is(err, want) {
			if adm != nil {
				adm.Release()
			}
			t.Errorf("competing Admit() = %v, want %v", err, want)
		}
	})
}

// expireCommit waits until the in-flight commit attempt waits on its
// CommitTimeout, then advances the gate clock past it.
func (f *fixture) expireCommit(t *testing.T) {
	t.Helper()
	deadline := f.gateClock.Now().Add(commitTimeout)
	f.gateClock.WaitForDeadline(t, deadline)
	f.gateClock.Advance(commitTimeout)
}

func TestCancelDuringHeldRequestCommitWinsAdmission(t *testing.T) {
	f := newFixture(t)
	held := newHeldAppend(t, false)
	f.backend.setHook(held.hook)
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	it := newInteraction(t, f, inv, stepInput())
	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := goExecute(opCtx, it)
	within(t, held.entered, "request append")
	promptly(t, "opCtx cancel and Snapshot", func() {
		cancel()
		if snap, err := f.gate.Snapshot(); err != nil || countRecords(snap).requests != 0 {
			t.Errorf("Snapshot() during held request append = %+v, %v", countRecords(snap), err)
		}
	})
	held.release()
	got := within(t, done, "Interaction.Execute")
	if !errors.Is(got.err, context.Canceled) || got.res.Stage != modelexec.StageAdmission || got.res.Invoked || inv.calls != 0 {
		t.Fatalf("Execute() = %+v, %v (calls %d); want context.Canceled at admission", got.res, got.err, inv.calls)
	}
	if !got.res.RequestCommit.Accepted || got.res.RequestID == (session.ModelRequestID{}) {
		t.Fatalf("accepted request not preserved: %+v", got.res)
	}
	if c := countRecords(f.loaded(t)); c.requests != 1 || c.responses != 0 || c.failures != 0 {
		t.Fatalf("records = %+v", c)
	}
}

func TestCancelDuringHeldOutcomeCommitPreservesResponse(t *testing.T) {
	f := newFixture(t)
	held := newHeldAppend(t, false)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(held.hook) // the next append is the outcome commit
		return modelexec.Outcome{Response: textResponse("kept")}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := goExecute(opCtx, it)
	within(t, held.entered, "outcome append")
	promptly(t, "opCtx cancel", cancel)
	held.release()
	got := within(t, done, "Interaction.Execute")
	if got.err != nil || got.res.Stage != modelexec.StageCompleted || !got.res.Invoked || inv.calls != 1 ||
		got.res.OutcomeKind != modelexec.OutcomeResponse || !got.res.OutcomeCommit.Accepted {
		t.Fatalf("Execute() = %+v, %v (calls %d); want accepted response", got.res, got.err, inv.calls)
	}
	for _, s := range []session.Snapshot{f.snapshot(t), f.loaded(t)} {
		requireResponse(t, s, got.res.RequestID, *textResponse("kept"))
	}
}

func TestCommitTimeoutDuringHeldCommitKeepsProposal(t *testing.T) {
	for _, outcome := range []bool{false, true} {
		for _, lostAck := range []bool{false, true} {
			name := "request"
			if outcome {
				name = "outcome"
			}
			if lostAck {
				name += " lost ack"
			} else {
				name += " failed before write"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				held := newHeldAppend(t, lostAck)
				inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
					if outcome {
						f.backend.setHook(held.hook)
					}
					return modelexec.Outcome{Response: textResponse("ok")}, nil
				}}
				if !outcome {
					f.backend.setHook(held.hook)
				}
				commit := func(r modelexec.Result) session.CommitResult {
					if outcome {
						return r.OutcomeCommit
					}
					return r.RequestCommit
				}
				wantCalls := 0
				if outcome {
					wantCalls = 1
				}
				it := newInteraction(t, f, inv, stepInput())

				done := goExecute(context.Background(), it)
				within(t, held.entered, "held append")
				requireGateRefuses(t, f, sessiongate.ErrBusy)
				f.expireCommit(t)
				paused := within(t, done, "paused Interaction.Execute")
				proposal := commit(paused.res).Proposal
				if !errors.Is(paused.err, session.ErrAcceptanceUnknown) || !errors.Is(paused.err, context.DeadlineExceeded) ||
					proposal == (history.CommitRef{}) || commit(paused.res).Accepted || inv.calls != wantCalls {
					t.Fatalf("Execute() = %+v, %v (calls %d); want ErrAcceptanceUnknown with a proposal", paused.res, paused.err, inv.calls)
				}
				refs := f.backend.proposals()
				if refs[len(refs)-1] != proposal {
					t.Fatalf("held append proposal = %v, want %v", refs[len(refs)-1], proposal)
				}
				requireGateRefuses(t, f, sessiongate.ErrPendingCommit)

				retryAt := len(refs)
				res, err := it.RetryCommit(context.Background())
				if err != nil || res.Stage != modelexec.StageCompleted || inv.calls != 1 || commit(res).Proposal != proposal || !commit(res).Accepted {
					t.Fatalf("RetryCommit() = %+v, %v (calls %d)", res, err, inv.calls)
				}
				if refs := f.backend.proposals(); refs[retryAt] != proposal {
					t.Fatalf("retried proposal = %v, want exact %v", refs[retryAt], proposal)
				}
				if c := countRecords(f.loaded(t)); c.requests != 1 || c.responses != 1 {
					t.Fatalf("records = %+v", c)
				}
			})
		}
	}
}

// terminalResponse returns a response with the given terminal class and n
// requested calls.
func terminalResponse(terminal session.ResponseTerminalClass, n int) *session.ModelResponse {
	r := textResponse("terminal")
	r.Terminal = terminal
	for i := range n {
		r.Items = append(r.Items, session.ResponseItem{Call: &session.RequestedCall{ProviderCallID: "call-" + string(rune('a'+i)), Name: "read", Arguments: []byte(`{}`)}})
	}
	return r
}

func TestResponseTerminalReadFromAcceptedRecord(t *testing.T) {
	for _, terminal := range []session.ResponseTerminalClass{
		session.ResponseTerminalNormal, session.ResponseTerminalLimit, session.ResponseTerminalRefusal,
		session.ResponseTerminalError, session.ResponseTerminalCancelled, session.ResponseTerminalOther,
	} {
		for _, calls := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/%d calls", terminal, calls), func(t *testing.T) {
				f := newFixture(t)
				resp := terminalResponse(terminal, calls)
				res, err := newInteraction(t, f, returning(modelexec.Outcome{Response: resp}), stepInput()).Execute(context.Background())
				if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeResponse {
					t.Fatalf("Execute() = %+v, %v", res, err)
				}
				view := lastResponse(t, f.loaded(t))
				if res.ResponseTerminal != terminal || res.ResponseTerminal != view.Terminal() {
					t.Fatalf("ResponseTerminal = %q, want %q (record %q)", res.ResponseTerminal, terminal, view.Terminal())
				}
				if len(res.RequestedCalls) != calls || view.CallCount() != calls {
					t.Fatalf("RequestedCalls = %v, want %d", res.RequestedCalls, calls)
				}
			})
		}
	}
}

func TestResponseTerminalSurvivesUsageDrop(t *testing.T) {
	f := newFixture(t)
	usage := labeledUsage(8) // admissible payload, over the commit limit
	inv := returning(modelexec.Outcome{Response: terminalResponse(session.ResponseTerminalLimit, 1), Usage: usage})
	res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || !errors.Is(res.UsageErr, codec.ErrLimitExceeded) {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if res.ResponseTerminal != session.ResponseTerminalLimit || len(res.RequestedCalls) != 1 {
		t.Fatalf("ResponseTerminal = %q, calls %v", res.ResponseTerminal, res.RequestedCalls)
	}
}

func TestResponseTerminalPublishedOnlyAfterAcceptance(t *testing.T) {
	f := newFixture(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, errStorage
		})
		return modelexec.Outcome{Response: terminalResponse(session.ResponseTerminalRefusal, 2)}, nil
	}}
	it := newInteraction(t, f, inv, stepInput())
	paused, err := it.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != modelexec.StageOutcomeCommit || paused.ResponseTerminal != "" || paused.RequestedCalls != nil {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || res.ResponseTerminal != session.ResponseTerminalRefusal || len(res.RequestedCalls) != 2 {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	if lastResponse(t, f.loaded(t)).Terminal() != res.ResponseTerminal {
		t.Fatal("ResponseTerminal differs from accepted record")
	}
}

func TestResponseTerminalEmptyWithoutAcceptedResponse(t *testing.T) {
	t.Run("invocation failure", func(t *testing.T) {
		f := newFixture(t)
		res, err := newInteraction(t, f, returning(modelexec.Outcome{Failure: failure()}), stepInput()).Execute(context.Background())
		if err != nil || res.Stage != modelexec.StageCompleted || res.OutcomeKind != modelexec.OutcomeFailure || res.ResponseTerminal != "" {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("capture failed", func(t *testing.T) {
		f := newFixture(t)
		res, err := newInteraction(t, f, returning(modelexec.Outcome{Response: oversizedPrivate(terminalResponse(session.ResponseTerminalLimit, 1), 5000)}), stepInput()).Execute(context.Background())
		if !errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != modelexec.StageCaptureFailed || res.ResponseTerminal != "" {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("invoker error", func(t *testing.T) {
		f := newFixture(t)
		boom := errors.New("invoker failed")
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			return modelexec.Outcome{Response: terminalResponse(session.ResponseTerminalLimit, 1)}, boom
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if !errors.Is(err, boom) || res.Stage != modelexec.StageInvoke || res.ResponseTerminal != "" {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("commit failure", func(t *testing.T) {
		f := newFixture(t)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			if err := f.loseLease(); err != nil {
				t.Fatal(err)
			}
			return modelexec.Outcome{Response: terminalResponse(session.ResponseTerminalLimit, 1)}, nil
		}}
		res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
		if err == nil || res.Stage == modelexec.StageCompleted || res.ResponseTerminal != "" {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
}

func TestInvokerContextCarriesAcceptedRequestID(t *testing.T) {
	f := newFixture(t)
	// A forged caller identity must never reach the Invoker, whether or not the
	// admission context inherits opCtx values.
	forged := requestID(t, 7, 9)
	opCtx := modelexec.WithRequestID(context.Background(), forged)
	var got session.ModelRequestID
	var gotOK bool
	inv := streamer(func(ctx context.Context, _ modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
		got, gotOK = modelexec.RequestIDFromContext(ctx)
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	})
	res, err := newInteraction(t, f, inv, stepInput()).Execute(opCtx)
	if err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if !gotOK || got != res.RequestID || got == forged || res.RequestID.RunID().SessionID() != f.sid {
		t.Fatalf("Invoker RequestID = %v, %v; want accepted %v, not forged %v", got, gotOK, res.RequestID, forged)
	}
	// The stamp is confined to the Invoker's context.
	if id, ok := modelexec.RequestIDFromContext(opCtx); !ok || id != forged {
		t.Fatalf("caller context changed: %v, %v", id, ok)
	}
}

func TestRequestCommitRetryKeepsSelectedRoute(t *testing.T) {
	f := newFixture(t, withBindingRoute("paused-route"))
	inv := streamer(func(_ context.Context, _ modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
		return modelexec.Outcome{Response: textResponse("ok"), Usage: mixedRouteUsage()}, nil
	})
	it := newInteraction(t, f, inv, stepInput())
	f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
		return history.Observation{}, errStorage
	})
	if _, err := it.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() = %v", err)
	}
	f.backend.setHook(nil)
	res, err := it.RetryCommit(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	if !lastUsage(t, f.loaded(t)).Report().MutableClone().Equal(withSelectedRoute(mixedRouteUsage(), "paused-route")) {
		t.Fatal("committed usage not attributed to the retried request's route")
	}
}

// policyStub is a ModelPolicy recording what the Interaction hands it.
type policyStub struct {
	normalizeErr, replayErr error
	params                  modelrequestformat.ParametersV1

	normalized []session.ModelBinding
	targets    []session.ModelBinding
	observed   [][]modelrequestformat.PrivateReplaySelector
}

func (p *policyStub) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	p.normalized = append(p.normalized, b.Clone())
	b.Route = "mutated" // the Interaction must not observe this
	return b, p.normalizeErr
}

func (p *policyStub) ReplayParameters(target session.ModelBindingView, observed []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	p.targets = append(p.targets, target.MutableClone())
	p.observed = append(p.observed, observed)
	return p.params, p.replayErr
}

// privateSelector matches the envelope seedPrivateRun stores under the
// fixture's binding.
var privateSelector = modelrequestformat.PrivateReplaySelector{
	SourceRoute: "test", SourceAPIFlavor: "test-api", SourceModel: "test-model", Adapter: "test", Kind: "blob", Version: 1,
}

// seedPrivateRun completes one run whose response retains a private envelope,
// so a following request has history to replay.
func seedPrivateRun(t *testing.T, f *fixture) {
	t.Helper()
	resp := textResponse("earlier")
	resp.Items[0].Private = &session.OpaqueProviderData{Adapter: "test", Kind: "blob", Version: 1, Data: []byte("private-bytes")}
	if res, err := newInteraction(t, f, returning(modelexec.Outcome{Response: resp}), stepInput()).Execute(context.Background()); err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("seed Execute() = %+v, %v", res, err)
	}
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error { return b.EndRun(session.RunEndedCompleted) }); err != nil {
		t.Fatalf("seed EndRun() = %v", err)
	}
	f.backend.appends.Store(0)
}

// replayInput returns a stepInput whose limits admit a request replaying
// earlier history, which nests deeper than a fresh conversation.
func replayInput() modelexec.StepInput {
	in := stepInput()
	in.Limits.MaxDepth, in.Limits.MaxNodes = 16, 2048
	return in
}

// invokedPrivateItems counts private envelopes replayed in req.
func invokedPrivateItems(req modelrequest.Request) int {
	n := 0
	for _, m := range req.MutableClone().Conversation {
		if m.Assistant == nil {
			continue
		}
		for _, item := range m.Assistant.Items {
			if item.Private != nil {
				n++
			}
		}
	}
	return n
}

func TestPolicyResolvesParametersFromHistory(t *testing.T) {
	f := newFixture(t)
	seedPrivateRun(t, f)
	policy := &policyStub{params: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{privateSelector}}}
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	in := replayInput()
	in.Policy = policy

	res, err := newInteraction(t, f, inv, in).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted || inv.calls != 1 {
		t.Fatalf("Execute() = %+v, %v (calls %d)", res, err, inv.calls)
	}
	want := session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"}
	if len(policy.normalized) != 1 || !policy.normalized[0].Equal(want) {
		t.Fatalf("NormalizeBinding inputs = %+v; want %+v", policy.normalized, want)
	}
	if len(policy.targets) != 1 || !policy.targets[0].Equal(want) {
		t.Fatalf("ReplayParameters targets = %+v; want %+v", policy.targets, want)
	}
	if len(policy.observed) != 1 || !slices.Equal(policy.observed[0], []modelrequestformat.PrivateReplaySelector{privateSelector}) {
		t.Fatalf("observed = %+v", policy.observed)
	}
	if got := invokedPrivateItems(inv.req); got != 1 {
		t.Fatalf("replayed private envelopes = %d; want 1", got)
	}
	// NormalizeBinding's result is discarded: history keeps the stored binding.
	for _, s := range []session.Snapshot{f.snapshot(t), f.loaded(t)} {
		if b, ok := s.ModelBinding(); !ok || !b.MutableClone().Equal(want) {
			t.Fatalf("stored binding = %+v, %v", b, ok)
		}
	}
	rebuilt, err := modelrequest.Reconstruct(f.snapshot(t), res.RequestID, in.Limits)
	if err != nil || rebuilt.CID() != inv.req.CID() {
		t.Fatalf("Reconstruct() = %v", err)
	}
}

func TestPolicyErrorsAbortBeforeCommit(t *testing.T) {
	errPolicy := errors.New("policy refused")
	for name, policy := range map[string]*policyStub{
		"normalize": {normalizeErr: errPolicy},
		"replay":    {replayErr: errPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			seedPrivateRun(t, f)
			before := f.snapshot(t)
			inv := returning(modelexec.Outcome{Response: textResponse("unreachable")})
			in := replayInput()
			in.Policy = policy

			res, err := newInteraction(t, f, inv, in).Execute(context.Background())
			if !errors.Is(err, errPolicy) || res.Stage != modelexec.StageRequestCommit || res.Invoked || inv.calls != 0 {
				t.Fatalf("Execute() = %+v, %v (calls %d)", res, err, inv.calls)
			}
			if res.RequestID != (session.ModelRequestID{}) || res.RequestCommit.Proposal != (history.CommitRef{}) {
				t.Fatalf("pre-append failure exposed provisional identities: %+v", res)
			}
			after := f.snapshot(t)
			if after.Head() != before.Head() || countRecords(after) != countRecords(before) || f.backend.appends.Load() != 0 {
				t.Fatal("policy failure committed or appended")
			}
			if (name == "replay") != (len(policy.targets) == 1) {
				t.Fatalf("ReplayParameters calls = %d", len(policy.targets))
			}
		})
	}
}

func TestNilPolicyFailsClosedOnPrivateReplay(t *testing.T) {
	f := newFixture(t)
	seedPrivateRun(t, f)
	before := f.snapshot(t)
	inv := returning(modelexec.Outcome{})
	res, err := newInteraction(t, f, inv, replayInput()).Execute(context.Background())
	if !errors.Is(err, modelrequest.ErrIncompatiblePrivateReplay) || res.Stage != modelexec.StageRequestCommit || res.Invoked || inv.calls != 0 {
		t.Fatalf("Execute() = %+v, %v (calls %d); want ErrIncompatiblePrivateReplay", res, err, inv.calls)
	}
	if f.snapshot(t).Head() != before.Head() || f.backend.appends.Load() != 0 {
		t.Fatal("nil-policy failure committed or appended")
	}
}

func TestOutcomeUsageDefaultsSelectedRoute(t *testing.T) {
	cases := map[string]struct {
		opts    []fixtureOption
		usage   func() *session.UsageReport
		route   string
		failure bool
	}{
		// Only the unlabeled bucket defaults; "fallback" is kept verbatim.
		"mixed labels":         {usage: mixedRouteUsage, route: "test"},
		"failure mixed labels": {usage: mixedRouteUsage, route: "test", failure: true},
		"all labeled":          {usage: usageReport, route: "test"},
		"unlabeled":            {usage: unlabeledUsage, route: "test"},
		// Defaulting pushes the batch over its limits: the outcome commits
		// alone rather than with a stripped route.
		"over limits after defaulting": {opts: []fixtureOption{withBindingRoute(longRoute)}, usage: unlabeledUsage},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			usage := tc.usage()
			before := usage.Clone()
			out := modelexec.Outcome{Usage: usage}
			if tc.failure {
				out.Failure = failure()
			} else {
				out.Response = textResponse("ok")
			}
			inv := returning(out)
			res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if !usage.Equal(before) {
				t.Fatal("Interaction mutated the Invoker's Outcome.Usage")
			}
			s := f.loaded(t)
			if tc.failure {
				if countRecords(s).failures != 1 {
					t.Fatalf("failures = %d; want 1", countRecords(s).failures)
				}
			} else {
				requireResponse(t, s, res.RequestID, *textResponse("ok"))
			}
			if tc.route == "" {
				if !errors.Is(res.UsageErr, codec.ErrLimitExceeded) || res.UsageID != (session.UsageID{}) || countRecords(s).usages != 0 {
					t.Fatalf("UsageErr = %v, UsageID = %v, usages = %d", res.UsageErr, res.UsageID, countRecords(s).usages)
				}
				return
			}
			if res.UsageErr != nil {
				t.Fatalf("UsageErr = %v", res.UsageErr)
			}
			if u := lastUsage(t, s); u.ID() != res.UsageID || !u.Report().MutableClone().Equal(withSelectedRoute(&before, tc.route)) {
				t.Fatalf("committed usage = %+v", u.Report().MutableClone())
			}
		})
	}
}

func TestEmitDropsRetryStatusesAfterSemanticDelta(t *testing.T) {
	status := func(phase modelexec.InvocationStatusPhase) modelexec.Progress {
		s := modelexec.InvocationStatus{Phase: phase}
		switch phase {
		case modelexec.InvocationStatusWaitingRetry, modelexec.InvocationStatusRetrying:
			s.Attempt, s.MaxAttempts = 2, 3
		case modelexec.InvocationStatusWaitingBreaker:
			s.Summary = "circuit open"
		}
		return modelexec.Progress{Status: &s}
	}
	content := func(kind session.ResponseContentKind) modelexec.Progress {
		return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: kind, Text: "x"}}
	}
	retry, retrying, breaker := status(modelexec.InvocationStatusWaitingRetry), status(modelexec.InvocationStatusRetrying), status(modelexec.InvocationStatusWaitingBreaker)
	upstream, cleared := status(modelexec.InvocationStatusWaitingUpstream), status(modelexec.InvocationStatusCleared)
	allStatuses := []modelexec.Progress{retry, retrying, breaker, upstream, cleared}
	cases := map[string]struct {
		trigger []modelexec.Progress
		locked  bool
	}{
		"pre-emission":          {},
		"usage snapshot only":   {trigger: []modelexec.Progress{{UsageSnapshot: usageReport()}}},
		"invalid content delta": {trigger: []modelexec.Progress{content("unknown")}},
		"output delta":          {trigger: []modelexec.Progress{content(session.ResponseContentOutput)}, locked: true},
		"reasoning delta":       {trigger: []modelexec.Progress{content(session.ResponseContentReasoning)}, locked: true},
		"refusal delta":         {trigger: []modelexec.Progress{content(session.ResponseContentRefusal)}, locked: true},
		"call delta":            {trigger: []modelexec.Progress{{CallDelta: &modelexec.RequestedCallDelta{ProviderCallID: "c", Name: "read"}}}, locked: true},
		"usage after output": {
			trigger: []modelexec.Progress{content(session.ResponseContentOutput), {UsageSnapshot: usageReport()}},
			locked:  true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var o observed
			// Pre-emission statuses always pass, then the trigger, then every phase.
			sent := append(append([]modelexec.Progress{retry, retrying, breaker}, tc.trigger...), allStatuses...)
			want := []modelexec.Progress{retry, retrying, breaker}
			for _, p := range tc.trigger {
				if p.ContentDelta == nil || p.ContentDelta.Kind != "unknown" {
					want = append(want, p)
				}
			}
			if tc.locked {
				want = append(want, upstream, cleared)
			} else {
				want = append(want, allStatuses...)
			}
			inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
				for _, p := range sent {
					emit(p)
				}
				return modelexec.Outcome{Response: textResponse("ok")}, nil
			})
			res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if len(o.progress) != len(want) {
				t.Fatalf("OnProgress calls = %d; want %d: %+v", len(o.progress), len(want), o.progress)
			}
			for i := range want {
				if want[i].Status != nil {
					if got := o.progress[i].Status; got == nil || !got.Equal(*want[i].Status) {
						t.Fatalf("progress[%d] = %+v; want status %+v", i, o.progress[i], *want[i].Status)
					}
					continue
				}
				if want[i].UsageSnapshot != nil {
					if got := o.progress[i].UsageSnapshot; got == nil || !got.Equal(*want[i].UsageSnapshot) {
						t.Fatalf("progress[%d] = %+v; want usage", i, o.progress[i])
					}
					continue
				}
				requireProgress(t, o.progress[i], want[i])
			}
		})
	}
}
