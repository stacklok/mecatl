package modelexec_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestNewValidation(t *testing.T) {
	f := newFixture(t)
	inv := returning(modelexec.Outcome{Response: textResponse("hi")})
	for name, call := range map[string]func() (*modelexec.Interaction, error){
		"nil gate":       func() (*modelexec.Interaction, error) { return modelexec.New(nil, inv, stepInput()) },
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
	resp.Private.Data[0] = 'X'
	*usage.Buckets[0].Counters.Output = 999
	usage.Raw.Data[0] = 'X'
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
			in.Parameters = modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{{}}}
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
				_, err := b.AddUsage(nil, nil, session.UsagePurposeMain, session.UsageReport{State: session.UsageReportActive, Raw: &session.OpaqueProviderData{Producer: "p", Format: "f", Version: 1, Data: bigBytes(2000)}})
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
	resp.Private.Data[0] = 'X'
	resp.Items = append(resp.Items[:1], resp.Items[2:]...)
	*usage.Buckets[0].Counters.Input = 999
	usage.Raw.Data[0] = 'X'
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
