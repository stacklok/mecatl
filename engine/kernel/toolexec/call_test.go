package toolexec_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

func TestNewValidation(t *testing.T) {
	f := newFixture(t)
	call := f.calls[2]
	other, err := session.NewModelRequestID(call.RequestID().RunID(), call.RequestID().RunRelative()+1)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := session.NewRequestedCallID(other, 1)
	if err != nil {
		t.Fatal(err)
	}
	withPrereqs := func(p ...session.RequestedCallID) toolexec.StepInput {
		in := stepInput(call)
		in.Prerequisites = p
		return in
	}
	exec := &executor{}
	for name, tc := range map[string]struct {
		gate sessiongate.Access
		exec toolexec.Executor
		in   toolexec.StepInput
	}{
		"nil gate":               {exec: exec, in: stepInput(call)},
		"typed nil gate":         {gate: (*sessiongate.Gate)(nil), exec: exec, in: stepInput(call)},
		"nil executor":           {gate: f.gate, in: stepInput(call)},
		"zero call":              {gate: f.gate, exec: exec, in: toolexec.StepInput{Limits: commitLimits()}},
		"invalid limits":         {gate: f.gate, exec: exec, in: toolexec.StepInput{CallID: call}},
		"zero prerequisite":      {gate: f.gate, exec: exec, in: withPrereqs(session.RequestedCallID{})},
		"foreign prerequisite":   {gate: f.gate, exec: exec, in: withPrereqs(foreign)},
		"self prerequisite":      {gate: f.gate, exec: exec, in: withPrereqs(call)},
		"later prerequisite":     {gate: f.gate, exec: exec, in: toolexec.StepInput{CallID: f.calls[0], Limits: commitLimits(), Prerequisites: []session.RequestedCallID{f.calls[1]}}},
		"duplicate prerequisite": {gate: f.gate, exec: exec, in: withPrereqs(f.calls[0], f.calls[1], f.calls[0])},
		"too many prerequisites": {gate: f.gate, exec: exec, in: withPrereqs(make([]session.RequestedCallID, 4097)...)},
		"later after valid":      {gate: f.gate, exec: exec, in: withPrereqs(f.calls[0], call)},
		"foreign after valid":    {gate: f.gate, exec: exec, in: withPrereqs(f.calls[1], foreign)},
		"zero after valid":       {gate: f.gate, exec: exec, in: withPrereqs(f.calls[1], session.RequestedCallID{})},
	} {
		t.Run(name, func(t *testing.T) {
			if c, err := toolexec.New(tc.gate, tc.exec, tc.in); c != nil || !errors.Is(err, toolexec.ErrInvalid) {
				t.Fatalf("New() = %v, %v; want ErrInvalid", c, err)
			}
		})
	}
	if f.backend.appends.Load() != 0 || exec.prepares != 0 {
		t.Fatal("New performed work")
	}
}

func TestExecuteRetryValidation(t *testing.T) {
	var zero toolexec.Call
	var nilCall *toolexec.Call
	for name, call := range map[string]func() (toolexec.Result, error){
		"zero Execute":     func() (toolexec.Result, error) { return zero.Execute(context.Background()) },
		"nil Execute":      func() (toolexec.Result, error) { return nilCall.Execute(context.Background()) },
		"zero RetryCommit": func() (toolexec.Result, error) { return zero.RetryCommit(context.Background()) },
		"nil RetryCommit":  func() (toolexec.Result, error) { return nilCall.RetryCommit(context.Background()) },
	} {
		if _, err := call(); !errors.Is(err, toolexec.ErrInvalid) {
			t.Fatalf("%s = %v; want ErrInvalid", name, err)
		}
	}
	f := newFixture(t)
	exec := &executor{}
	c := newCall(t, f, exec, stepInput(f.calls[0]))
	//nolint:staticcheck // SA1012: nil context is the rejected input under test.
	if _, err := c.Execute(nil); !errors.Is(err, toolexec.ErrInvalid) {
		t.Fatalf("Execute(nil) = %v", err)
	}
	//nolint:staticcheck // SA1012: nil context is the rejected input under test.
	if _, err := c.RetryCommit(nil); !errors.Is(err, toolexec.ErrInvalid) {
		t.Fatalf("RetryCommit(nil) = %v", err)
	}
	if res, err := c.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) || res.Stage != toolexec.StageInitial || res.CallID != f.calls[0] {
		t.Fatalf("idle RetryCommit() = %+v, %v", res, err)
	}
	if _, err := c.Execute(context.Background()); err != nil {
		t.Fatalf("Execute() = %v", err)
	}
	if res, err := c.Execute(context.Background()); !errors.Is(err, toolexec.ErrCallComplete) || res.Stage != toolexec.StageCompleted {
		t.Fatalf("second Execute() = %+v, %v", res, err)
	}
	if _, err := c.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("terminal RetryCommit() = %v", err)
	}
	if exec.prepares != 1 || exec.executes != 1 || f.backend.appends.Load() != 2 {
		t.Fatalf("prepares = %d, executes = %d, appends = %d", exec.prepares, exec.executes, f.backend.appends.Load())
	}
}

func TestExecuteReturnedEffectiveIntent(t *testing.T) {
	for _, status := range []session.ToolReturnStatus{session.ToolReturnSuccess, session.ToolReturnError} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			call := f.calls[1]
			// Effective intent differs from the requested name and argument bytes.
			inv := &session.ToolInvocation{Name: "fs.write_file", Arguments: value.Map{
				"path":    value.String("/workspace/b"),
				"content": value.String("hi"),
				"opts":    value.Object(value.Map{"mode": value.Int64(420)}),
			}}
			wantInv := inv.Clone()
			out := returned(status, "wrote 2 bytes")
			out.Diagnostic = new("scrubbed note")
			wantOut := out.Clone()
			exec := &executor{
				prepare: func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
					if in.Call.Name() != "write" || !bytes.Equal(in.Call.Arguments().Copy(), []byte(`{"path":"b","text":"hi"}`)) || in.Limits != commitLimits() || in.Snapshot.Head() == (history.CommitRef{}) || in.Concurrency != toolexec.ConcurrencySerial {
						t.Errorf("PrepareInput = %+v", in)
					}
					return toolexec.Preparation{Invocation: inv}, nil
				},
				execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
					if in.Invocation.CallID() != call || in.Invocation.Name() != "fs.write_file" || in.Limits != commitLimits() {
						t.Errorf("ExecuteInput = %+v", in)
					}
					args := in.Invocation.Arguments()
					if p, ok := args.Get("path"); !ok {
						t.Error("accepted arguments missing path")
					} else if s, _ := p.String(); s != "/workspace/b" {
						t.Errorf("path = %q", s)
					}
					return out, nil
				},
			}
			var seen stages
			checkedRelease := false
			in := stepInput(call)
			in.Observer = toolexec.Observer{OnStage: func(s toolexec.Stage) {
				seen = append(seen, s)
				if s == toolexec.StageDispositionCommit {
					// Admission must already be released before authoring/submitting
					// the disposition commit, not only after Execute returns.
					if exec.executeCtx.Err() == nil {
						t.Error("admission context still live at StageDispositionCommit")
					}
					checkedRelease = true
				}
			}}
			res, err := newCall(t, f, exec, in).Execute(context.Background())
			if !checkedRelease {
				t.Fatal("StageDispositionCommit observer did not run")
			}
			if err != nil || res.Stage != toolexec.StageCompleted || !res.Invoked || res.DispositionKind != toolexec.DispositionReturned || res.CallID != call {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if !res.InvocationCommit.Accepted || res.InvocationCommit.ReloadRequired || !res.DispositionCommit.Accepted || res.DispositionCommit.ReloadRequired {
				t.Fatalf("commits = %+v / %+v", res.InvocationCommit, res.DispositionCommit)
			}
			if exec.prepares != 1 || exec.executes != 1 || !exec.liveCtx || exec.executeCtx.Err() == nil {
				t.Fatalf("prepares = %d, executes = %d, live = %t, released = %t", exec.prepares, exec.executes, exec.liveCtx, exec.executeCtx.Err() != nil)
			}
			want := []toolexec.Stage{toolexec.StagePrepare, toolexec.StageInvocationCommit, toolexec.StageAdmission, toolexec.StageInvoke, toolexec.StageDispositionCommit, toolexec.StageCompleted}
			if !slices.Equal(seen, want) {
				t.Fatalf("stages = %v, want %v", seen, want)
			}
			// The Executor reusing its buffers afterward cannot alter history.
			inv.Name = "mutated"
			inv.Arguments["path"] = value.String("/mutated")
			out.Returned.Output.Parts[0].Content.Text = new("mutated")
			*out.Diagnostic = "mutated"
			snaps := f.both(t)
			requireInvocation(t, snaps, call, wantInv)
			requireDisposition(t, snaps, call, wantOut)
			for _, s := range snaps {
				// History retains the original requested bytes separately.
				var requested session.RequestedCallView
				for r := range s.Records() {
					if resp, ok := r.ModelResponse(); ok {
						requested = resp.CallAt(1)
					}
				}
				if requested.ID() != call || requested.Name() != "write" || !bytes.Equal(requested.Arguments().Copy(), []byte(`{"path":"b","text":"hi"}`)) {
					t.Fatal("requested call altered")
				}
				if i, d := toolRecords(s); i != 1 || d != 1 {
					t.Fatalf("tool records = %d/%d", i, d)
				}
			}
			if f.backend.appends.Load() != 2 {
				t.Fatalf("appends = %d", f.backend.appends.Load())
			}
		})
	}
}

func TestExecuteOutcomeBranches(t *testing.T) {
	for name, out := range map[string]toolexec.Outcome{
		"indeterminate": {Indeterminate: &session.ToolIndeterminate{Reason: session.ToolIndeterminateTimeout, Output: textOutput(session.ToolCaptureTruncated, "partial")}, Diagnostic: new("timed out")},
		"not invoked":   notInvoked(session.ToolNotInvokedPolicyRejected),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			want := out.Clone()
			exec := executing(out)
			res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
			kind := toolexec.DispositionIndeterminate
			if out.NotInvoked != nil {
				kind = toolexec.DispositionNotInvoked
			}
			if err != nil || res.Stage != toolexec.StageCompleted || !res.Invoked || res.DispositionKind != kind || exec.executes != 1 {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			snaps := f.both(t)
			requireDisposition(t, snaps, f.calls[0], want)
			if _, ok := invocationOf(snaps[1], f.calls[0]); !ok {
				t.Fatal("invocation not retained")
			}
		})
	}
}

func TestTruncatedOutputWithinLimits(t *testing.T) {
	f := newFixture(t)
	exec := &executor{execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		// Keep only whole parts that fit the string limit, as an Executor would.
		raw := []string{"short", bigText(in.Limits.MaxStringBytes + 1), "tail"}
		output := session.ToolOutput{Capture: session.ToolCaptureComplete}
		for _, s := range raw {
			if len(s) > in.Limits.MaxStringBytes {
				output.Capture = session.ToolCaptureTruncated
				continue
			}
			output.Parts = append(output.Parts, session.ToolOutputPart{Content: &session.ContentPart{Text: new(s)}})
		}
		return toolexec.Outcome{Returned: &session.ToolReturned{Status: session.ToolReturnSuccess, Output: output}}, nil
	}}
	res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
	if err != nil || res.Stage != toolexec.StageCompleted || res.DispositionKind != toolexec.DispositionReturned {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	v, _ := dispositionOf(f.loaded(t), f.calls[0])
	got := v.MutableClone()
	if got.Returned.Output.Capture != session.ToolCaptureTruncated || len(got.Returned.Output.Parts) != 2 {
		t.Fatalf("output = %+v", got.Returned.Output)
	}
}

func TestPrepareNotInvoked(t *testing.T) {
	f := newFixture(t)
	d := notInvoked(session.ToolNotInvokedUserDenied)
	d.Diagnostic = new("user declined")
	want := d.Clone()
	exec := preparing(toolexec.Preparation{NotInvoked: &d})
	var seen stages
	in := stepInput(f.calls[2])
	in.Observer = seen.observer()
	res, err := newCall(t, f, exec, in).Execute(context.Background())
	if err != nil || res.Stage != toolexec.StageCompleted || res.Invoked || res.DispositionKind != toolexec.DispositionNotInvoked || exec.executes != 0 {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if res.InvocationCommit != (session.CommitResult{}) {
		t.Fatalf("InvocationCommit = %+v", res.InvocationCommit)
	}
	if want := []toolexec.Stage{toolexec.StagePrepare, toolexec.StageDispositionCommit, toolexec.StageCompleted}; !slices.Equal(seen, want) {
		t.Fatalf("stages = %v", seen)
	}
	d.NotInvoked.Reason = session.ToolNotInvokedOther
	*d.Diagnostic = "mutated"
	snaps := f.both(t)
	requireDisposition(t, snaps, f.calls[2], want)
	if i, _ := toolRecords(snaps[1]); i != 0 || f.backend.appends.Load() != 1 {
		t.Fatalf("invocations = %d, appends = %d", i, f.backend.appends.Load())
	}
}

func TestRequestedCallTransition(t *testing.T) {
	cases := map[string]func(t *testing.T, f *fixture) session.RequestedCallID{
		"unaccepted ordinal": func(t *testing.T, f *fixture) session.RequestedCallID {
			id, err := session.NewRequestedCallID(f.calls[0].RequestID(), 4)
			if err != nil {
				t.Fatal(err)
			}
			return id
		},
		"foreign request": func(t *testing.T, f *fixture) session.RequestedCallID {
			req, err := session.NewModelRequestID(f.calls[0].RequestID().RunID(), 7)
			if err != nil {
				t.Fatal(err)
			}
			id, err := session.NewRequestedCallID(req, 1)
			if err != nil {
				t.Fatal(err)
			}
			return id
		},
		"foreign run": func(t *testing.T, f *fixture) session.RequestedCallID {
			run, err := session.NewRunID(f.sid, 9)
			if err != nil {
				t.Fatal(err)
			}
			req, err := session.NewModelRequestID(run, 1)
			if err != nil {
				t.Fatal(err)
			}
			id, err := session.NewRequestedCallID(req, 1)
			if err != nil {
				t.Fatal(err)
			}
			return id
		},
		"already invoked": func(t *testing.T, f *fixture) session.RequestedCallID {
			if _, err := f.gate.Commit(func(b *session.SessionCommit) error {
				return b.AddToolInvocation(f.calls[1], session.ToolInvocation{Name: "write"})
			}); err != nil {
				t.Fatal(err)
			}
			return f.calls[1]
		},
		"already settled": func(t *testing.T, f *fixture) session.RequestedCallID {
			f.settle(t, f.calls[2], notInvoked(session.ToolNotInvokedUnavailable))
			return f.calls[2]
		},
		"earlier turn": func(t *testing.T, f *fixture) session.RequestedCallID {
			for _, call := range f.calls {
				f.settle(t, call, notInvoked(session.ToolNotInvokedUnavailable))
			}
			f.respond(t, nil, toolResponse())
			return f.calls[0]
		},
		"after invocation failure": func(t *testing.T, f *fixture) session.RequestedCallID {
			for _, call := range f.calls {
				f.settle(t, call, notInvoked(session.ToolNotInvokedUnavailable))
			}
			inv := modelInvoker(func() (modelexec.Outcome, error) {
				return modelexec.Outcome{Failure: &session.InvocationFailure{Class: session.InvocationFailureTransport}}, nil
			})
			it, err := modelexec.New(f.gate, inv, modelexec.StepInput{Limits: modelLimits()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := it.Execute(context.Background()); err != nil {
				t.Fatal(err)
			}
			return f.calls[0]
		},
		"ended run": func(t *testing.T, f *fixture) session.RequestedCallID {
			if _, err := f.gate.Commit(func(b *session.SessionCommit) error {
				return b.AddRunEnded(f.calls[0].RequestID().RunID(), session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true})
			}); err != nil {
				t.Fatal(err)
			}
			return f.calls[0]
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			call := setup(t, f)
			before := f.backend.appends.Load()
			exec := &executor{}
			res, err := newCall(t, f, exec, stepInput(call)).Execute(context.Background())
			if !errors.Is(err, session.ErrTransition) || res.Stage != toolexec.StagePrepare || res.Invoked || exec.prepares != 0 || exec.executes != 0 {
				t.Fatalf("Execute() = %+v, %v (prepares %d)", res, err, exec.prepares)
			}
			if f.backend.appends.Load() != before {
				t.Fatal("rejected call appended")
			}
		})
	}
}

func TestPrerequisitesRecorded(t *testing.T) {
	f := newFixture(t)
	for _, call := range f.calls[:2] {
		exec := preparing(toolexec.Preparation{NotInvoked: new(notInvoked(session.ToolNotInvokedPolicyRejected))})
		if _, err := newCall(t, f, exec, stepInput(call)).Execute(context.Background()); err != nil {
			t.Fatalf("settle prerequisite: %v", err)
		}
	}
	in := stepInput(f.calls[2])
	in.Prerequisites = []session.RequestedCallID{f.calls[1], f.calls[0]}
	c := newCall(t, f, &executor{}, in)
	in.Prerequisites[0] = f.calls[2] // caller mutation after New has no effect
	res, err := c.Execute(context.Background())
	if err != nil || res.Stage != toolexec.StageCompleted || res.DispositionKind != toolexec.DispositionReturned {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	for _, s := range f.both(t) {
		v, ok := invocationOf(s, f.calls[2])
		if !ok {
			t.Fatal("no invocation")
		}
		var got []session.RequestedCallID
		for _, p := range v.Prerequisites().All() {
			got = append(got, p)
		}
		if !slices.Equal(got, []session.RequestedCallID{f.calls[1], f.calls[0]}) {
			t.Fatalf("prerequisites = %v", got)
		}
	}
}

func TestInvocationLimitSettlesPreparationFailed(t *testing.T) {
	f := newFixture(t)
	// Valid intent whose argument exceeds the payload string limit.
	exec := preparing(toolexec.Preparation{Invocation: &session.ToolInvocation{Name: "read", Arguments: value.Map{"path": value.String(bigText(200))}}})
	res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
	if err != nil || res.Stage != toolexec.StageCompleted || res.Invoked || res.DispositionKind != toolexec.DispositionNotInvoked || exec.executes != 0 {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if res.InvocationCommit.Proposal != (history.CommitRef{}) || res.InvocationCommit.Accepted {
		t.Fatalf("InvocationCommit = %+v", res.InvocationCommit)
	}
	snaps := f.both(t)
	requireDisposition(t, snaps, f.calls[0], notInvoked(session.ToolNotInvokedPreparationFailed))
	if i, _ := toolRecords(snaps[1]); i != 0 || f.backend.appends.Load() != 1 {
		t.Fatalf("invocations = %d, appends = %d", i, f.backend.appends.Load())
	}
}

func TestPrepareError(t *testing.T) {
	t.Run("live context settles infrastructure failure", func(t *testing.T) {
		f := newFixture(t)
		exec := &executor{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: "SECRET"}}, errPrepare
		}}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
		if !errors.Is(err, errPrepare) || res.Stage != toolexec.StageCompleted || res.Invoked || res.DispositionKind != toolexec.DispositionNotInvoked || !res.DispositionCommit.Accepted {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		snaps := f.both(t)
		requireDisposition(t, snaps, f.calls[0], notInvoked(session.ToolNotInvokedInfrastructureFailed))
		if i, _ := toolRecords(snaps[1]); i != 0 || f.backend.appends.Load() != 1 {
			t.Fatal("invocation committed or extra append")
		}
	})
	t.Run("canceled context commits nothing", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		exec := &executor{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			cancel()
			return toolexec.Preparation{}, errPrepare
		}}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(ctx)
		if !errors.Is(err, context.Canceled) || errors.Is(err, errPrepare) || res.Stage != toolexec.StagePrepare || res.DispositionKind != toolexec.DispositionNone {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		if f.backend.appends.Load() != 0 {
			t.Fatal("canceled Prepare appended")
		}
	})
	t.Run("canceled before Prepare", func(t *testing.T) {
		f := newFixture(t)
		exec := &executor{}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(canceledContext())
		if !errors.Is(err, context.Canceled) || res.Stage != toolexec.StagePrepare || exec.prepares != 0 || f.backend.appends.Load() != 0 {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
}

func TestExecuteError(t *testing.T) {
	t.Run("error settles indeterminate", func(t *testing.T) {
		f := newFixture(t)
		exec := &executor{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			return returned(session.ToolReturnSuccess, "SECRET partial"), errExecute
		}}
		c := newCall(t, f, exec, stepInput(f.calls[0]))
		res, err := c.Execute(context.Background())
		if !errors.Is(err, errExecute) || res.Stage != toolexec.StageCompleted || !res.Invoked || res.DispositionKind != toolexec.DispositionIndeterminate {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		requireDisposition(t, f.both(t), f.calls[0], indeterminate(session.ToolIndeterminateOther))
		if _, err := c.Execute(context.Background()); !errors.Is(err, toolexec.ErrCallComplete) || exec.executes != 1 {
			t.Fatal("re-entered execution")
		}
	})
	t.Run("unmarked cancellation settles executor lost", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		exec := &executor{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
			cancel()
			<-ctx.Done() // the admission context follows opCtx
			return toolexec.Outcome{}, ctx.Err()
		}}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(ctx)
		if !errors.Is(err, context.Canceled) || res.Stage != toolexec.StageCompleted || !res.Invoked || res.DispositionKind != toolexec.DispositionIndeterminate {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		requireDisposition(t, f.both(t), f.calls[0], indeterminate(session.ToolIndeterminateExecutorLost))
	})
	// Only Batch leaves an abandoned call unsettled; Call settles it like any
	// other Execute error.
	t.Run("work abandoned is not special-cased", func(t *testing.T) {
		f := newFixture(t)
		exec := &executor{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
		}}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
		if !errors.Is(err, toolexec.ErrWorkAbandoned) || res.Stage != toolexec.StageCompleted || !res.Invoked || res.DispositionKind != toolexec.DispositionIndeterminate {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		requireDisposition(t, f.both(t), f.calls[0], indeterminate(session.ToolIndeterminateOther))
	})
}

func TestExecutePanicReleasesAdmission(t *testing.T) {
	f := newFixture(t)
	exec := &executor{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) { panic("executor bug") }}
	c := newCall(t, f, exec, stepInput(f.calls[0]))
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		_, _ = c.Execute(context.Background())
	}()
	if exec.executeCtx.Err() == nil {
		t.Fatal("admission not released")
	}
	if _, err := c.Execute(context.Background()); !errors.Is(err, toolexec.ErrCallComplete) || exec.executes != 1 {
		t.Fatalf("Execute after panic = %v", err)
	}
	// Reload waits for no admissions; an unreleased one would report ErrBusy.
	if err := f.gate.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
		t.Fatalf("Reload() = %v", err)
	}
}

func TestAdmissionCanceledAfterInvocationCommit(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.backend.setHook(afterAppend(cancel))
	exec := &executor{}
	var seen stages
	in := stepInput(f.calls[0])
	in.Observer = seen.observer()
	res, err := newCall(t, f, exec, in).Execute(ctx)
	if !errors.Is(err, context.Canceled) || res.Stage != toolexec.StageCompleted || res.Invoked || exec.executes != 0 || res.DispositionKind != toolexec.DispositionNotInvoked || !res.InvocationCommit.Accepted {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if want := []toolexec.Stage{toolexec.StagePrepare, toolexec.StageInvocationCommit, toolexec.StageAdmission, toolexec.StageDispositionCommit, toolexec.StageCompleted}; !slices.Equal(seen, want) {
		t.Fatalf("stages = %v", seen)
	}
	requireDisposition(t, f.both(t), f.calls[0], notInvoked(session.ToolNotInvokedInterrupted))
}

func TestCallCancelCauseSelectsReason(t *testing.T) {
	for _, cc := range cancelCauses() {
		t.Run(cc.name, func(t *testing.T) {
			t.Run("refused admission", func(t *testing.T) {
				f := newFixture(t)
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				f.backend.setHook(afterAppend(func() { cancel(cc.cause) }))
				exec := &executor{}
				res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(ctx)
				requireCanceledErr(t, err)
				if res.Invoked || exec.executes != 0 || res.DispositionKind != toolexec.DispositionNotInvoked {
					t.Fatalf("Execute() = %+v", res)
				}
				requireDisposition(t, f.both(t), f.calls[0], notInvoked(cc.notInvoked))
			})
			t.Run("execute error", func(t *testing.T) {
				f := newFixture(t)
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				var seen error
				exec := &executor{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
					cancel(cc.cause)
					<-ctx.Done()
					seen = context.Cause(ctx)
					return toolexec.Outcome{}, ctx.Err()
				}}
				res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(ctx)
				requireCanceledErr(t, err)
				if !res.Invoked || res.DispositionKind != toolexec.DispositionIndeterminate {
					t.Fatalf("Execute() = %+v", res)
				}
				cc.requireCause(t, seen)
				requireDisposition(t, f.both(t), f.calls[0], indeterminate(cc.indeterminate))
			})
		})
	}
}

func TestInvocationCommitUnknownRetry(t *testing.T) {
	for name, hook := range map[string]appendHook{"not appended": failAppend, "lost ack": lostAckAppend} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			inv := &session.ToolInvocation{Name: "read", Arguments: value.Map{"path": value.String("/a")}}
			wantInv := inv.Clone()
			exec := preparing(toolexec.Preparation{Invocation: inv})
			exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				if p, _ := in.Invocation.Arguments().Get("path"); func() string { s, _ := p.String(); return s }() != "/a" {
					t.Error("Execute saw mutated intent")
				}
				return returned(session.ToolReturnSuccess, "ok"), nil
			}
			var seen stages
			in := stepInput(f.calls[0])
			in.Observer = seen.observer()
			c := newCall(t, f, exec, in)
			f.backend.setHook(hook)
			paused, err := c.Execute(context.Background())
			if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != toolexec.StageInvocationCommit || paused.Invoked || exec.executes != 0 || paused.InvocationCommit.Proposal == (history.CommitRef{}) {
				t.Fatalf("Execute() = %+v, %v", paused, err)
			}
			// Mutating Prepare's buffers cannot alter the frozen batch.
			inv.Name = "mutated"
			inv.Arguments["path"] = value.String("/mutated")
			if res, err := c.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) || res.Stage != toolexec.StageInvocationCommit {
				t.Fatalf("paused Execute() = %+v, %v", res, err)
			}
			// A second uncertain attempt stays paused.
			f.backend.setHook(failAppend)
			if res, err := c.RetryCommit(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != toolexec.StageInvocationCommit || exec.executes != 0 {
				t.Fatalf("uncertain RetryCommit() = %+v, %v", res, err)
			}
			f.backend.setHook(nil)
			res, err := c.RetryCommit(context.Background())
			if err != nil || res.Stage != toolexec.StageCompleted || !res.Invoked || exec.prepares != 1 || exec.executes != 1 {
				t.Fatalf("RetryCommit() = %+v, %v (prepares %d, executes %d)", res, err, exec.prepares, exec.executes)
			}
			if res.InvocationCommit.Proposal != paused.InvocationCommit.Proposal || !res.InvocationCommit.Accepted {
				t.Fatal("RetryCommit did not resubmit the frozen proposal")
			}
			want := []toolexec.Stage{
				toolexec.StagePrepare, toolexec.StageInvocationCommit, toolexec.StageInvocationCommit, toolexec.StageInvocationCommit,
				toolexec.StageAdmission, toolexec.StageInvoke, toolexec.StageDispositionCommit, toolexec.StageCompleted,
			}
			if !slices.Equal(seen, want) {
				t.Fatalf("stages = %v", seen)
			}
			snaps := f.both(t)
			requireInvocation(t, snaps, f.calls[0], wantInv)
			if i, d := toolRecords(snaps[1]); i != 1 || d != 1 {
				t.Fatalf("tool records = %d/%d", i, d)
			}
		})
	}
}

// pauseDisposition executes until the disposition commit's acceptance is
// unknown, with Execute returning out and execErr.
func pauseDisposition(t *testing.T, f *fixture, hook appendHook, out toolexec.Outcome, execErr error) (*toolexec.Call, *executor, toolexec.Result) {
	t.Helper()
	exec := &executor{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
		f.backend.setHook(hook)
		return out, execErr
	}}
	checkedRelease := false
	in := stepInput(f.calls[0])
	in.Observer = toolexec.Observer{OnStage: func(s toolexec.Stage) {
		if s == toolexec.StageDispositionCommit && !checkedRelease {
			if exec.executeCtx.Err() == nil {
				t.Error("admission context still live at paused StageDispositionCommit")
			}
			checkedRelease = true
		}
	}}
	c := newCall(t, f, exec, in)
	paused, err := c.Execute(context.Background())
	if !checkedRelease {
		t.Fatal("StageDispositionCommit observer did not run")
	}
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != toolexec.StageDispositionCommit || !paused.Invoked || exec.executes != 1 {
		t.Fatalf("Execute() = %+v, %v", paused, err)
	}
	if exec.executeCtx.Err() == nil {
		t.Fatal("admission held while paused")
	}
	return c, exec, paused
}

func TestDispositionCommitUnknownRetry(t *testing.T) {
	t.Run("returned", func(t *testing.T) {
		f := newFixture(t)
		out := returned(session.ToolReturnSuccess, "ok")
		out.Diagnostic = new("note")
		want := out.Clone()
		c, exec, paused := pauseDisposition(t, f, failAppend, out, nil)
		if paused.DispositionKind != toolexec.DispositionReturned {
			t.Fatalf("paused = %+v", paused)
		}
		out.Returned.Output.Parts[0].Content.Text = new("mutated")
		out.Returned.Status = session.ToolReturnError
		*out.Diagnostic = "mutated"
		if _, err := c.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) {
			t.Fatalf("paused Execute() = %v", err)
		}
		if res, err := c.RetryCommit(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != toolexec.StageDispositionCommit {
			t.Fatalf("uncertain RetryCommit() = %+v, %v", res, err)
		}
		f.backend.setHook(nil)
		res, err := c.RetryCommit(context.Background())
		if err != nil || res.Stage != toolexec.StageCompleted || exec.executes != 1 || res.DispositionCommit.Proposal != paused.DispositionCommit.Proposal {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		requireDisposition(t, f.both(t), f.calls[0], want)
	})
	t.Run("execute error preserved", func(t *testing.T) {
		f := newFixture(t)
		c, exec, paused := pauseDisposition(t, f, lostAckAppend, toolexec.Outcome{}, errExecute)
		if paused.DispositionKind != toolexec.DispositionIndeterminate {
			t.Fatalf("paused = %+v", paused)
		}
		f.backend.setHook(nil)
		res, err := c.RetryCommit(context.Background())
		if !errors.Is(err, errExecute) || res.Stage != toolexec.StageCompleted || exec.executes != 1 || res.DispositionKind != toolexec.DispositionIndeterminate {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		snaps := f.both(t)
		requireDisposition(t, snaps, f.calls[0], indeterminate(session.ToolIndeterminateOther))
		if _, d := toolRecords(snaps[1]); d != 1 {
			t.Fatal("duplicate disposition")
		}
	})
	t.Run("paused call does not block shutdown", func(t *testing.T) {
		f := newFixture(t)
		c, _, _ := pauseDisposition(t, f, failAppend, returned(session.ToolReturnSuccess, "ok"), nil)
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if err := f.gate.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		res, err := c.RetryCommit(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res.Stage != toolexec.StageDispositionCommit {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		if _, err := c.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
			t.Fatalf("terminal RetryCommit() = %v", err)
		}
	})
}

func TestReloadRequired(t *testing.T) {
	t.Run("invocation conflict", func(t *testing.T) {
		f := newFixture(t)
		f.commitBehind(t)
		exec := &executor{}
		res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(context.Background())
		if !errors.Is(err, session.ErrConflict) || res.Stage != toolexec.StageInvocationCommit || !res.InvocationCommit.ReloadRequired || res.Invoked || exec.executes != 0 {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
	})
	t.Run("invocation accepted newer head", func(t *testing.T) {
		f := newFixture(t)
		exec := &executor{}
		c := newCall(t, f, exec, stepInput(f.calls[0]))
		f.backend.setHook(lostAckAppend)
		if _, err := c.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() = %v", err)
		}
		f.commitBehind(t)
		res, err := c.RetryCommit(context.Background())
		if !errors.Is(err, session.ErrReloadRequired) || res.Stage != toolexec.StageInvocationCommit || !res.InvocationCommit.Accepted || !res.InvocationCommit.ReloadRequired || res.Invoked || exec.executes != 0 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		if _, err := c.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
			t.Fatalf("terminal RetryCommit() = %v", err)
		}
	})
	t.Run("invocation retry expired", func(t *testing.T) {
		f := newFixture(t, withRetryWindow(1))
		exec := &executor{}
		c := newCall(t, f, exec, stepInput(f.calls[0]))
		f.backend.setHook(lostAckAppend)
		if _, err := c.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() = %v", err)
		}
		f.commitBehind(t)
		res, err := c.RetryCommit(context.Background())
		if !errors.Is(err, session.ErrRetryExpired) || res.Stage != toolexec.StageInvocationCommit || res.Invoked || exec.executes != 0 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
	})
	t.Run("disposition accepted newer head", func(t *testing.T) {
		f := newFixture(t)
		c, exec, _ := pauseDisposition(t, f, lostAckAppend, returned(session.ToolReturnSuccess, "ok"), nil)
		f.commitBehind(t)
		res, err := c.RetryCommit(context.Background())
		if !errors.Is(err, session.ErrReloadRequired) || res.Stage != toolexec.StageDispositionCommit || !res.DispositionCommit.Accepted || !res.DispositionCommit.ReloadRequired || exec.executes != 1 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
	})
}

func TestOwnershipLoss(t *testing.T) {
	type tc struct {
		opts    []fixtureOption
		arm     func(t *testing.T, f *fixture, exec *executor, cancel context.CancelFunc)
		stage   toolexec.Stage
		invoked bool
		appends int32
		kind    toolexec.DispositionKind
	}
	lose := func(t *testing.T, f *fixture) func() {
		return func() {
			if err := f.loseLease(); err != nil {
				t.Error(err)
			}
		}
	}
	closeGate := func(t *testing.T, f *fixture) func() {
		return func() {
			if err := f.shutdown(); err != nil {
				t.Error(err)
			}
		}
	}
	cases := map[string]tc{
		"lease lost before prepare": {
			opts:  []fixtureOption{withShutdownHold},
			arm:   func(t *testing.T, f *fixture, _ *executor, _ context.CancelFunc) { lose(t, f)() },
			stage: toolexec.StagePrepare,
		},
		"shutdown before prepare": {
			arm:   func(t *testing.T, f *fixture, _ *executor, _ context.CancelFunc) { closeGate(t, f)() },
			stage: toolexec.StagePrepare,
		},
		"lease lost at invocation commit": {
			opts: []fixtureOption{withShutdownHold},
			arm: func(t *testing.T, f *fixture, exec *executor, _ context.CancelFunc) {
				exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
					lose(t, f)()
					return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name()}}, nil
				}
			},
			stage: toolexec.StageInvocationCommit,
		},
		"shutdown at invocation commit": {
			arm: func(t *testing.T, f *fixture, exec *executor, _ context.CancelFunc) {
				exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
					closeGate(t, f)()
					return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name()}}, nil
				}
			},
			stage: toolexec.StageInvocationCommit,
		},
		"lease lost at admission": {
			opts: []fixtureOption{withShutdownHold},
			arm: func(t *testing.T, f *fixture, _ *executor, _ context.CancelFunc) {
				f.backend.setHook(afterAppend(lose(t, f)))
			},
			stage:   toolexec.StageAdmission,
			appends: 1,
		},
		"shutdown at admission": {
			arm: func(t *testing.T, f *fixture, _ *executor, _ context.CancelFunc) {
				f.backend.setHook(afterAppend(closeGate(t, f)))
			},
			stage:   toolexec.StageAdmission,
			appends: 1,
		},
		"lease lost with canceled opCtx at admission": {
			opts: []fixtureOption{withShutdownHold},
			arm: func(t *testing.T, f *fixture, _ *executor, cancel context.CancelFunc) {
				f.backend.setHook(afterAppend(func() { lose(t, f)(); cancel() }))
			},
			// Ownership loss wins over cancellation: no synthetic disposition.
			stage:   toolexec.StageAdmission,
			appends: 1,
		},
		"lease lost at disposition commit": {
			opts: []fixtureOption{withShutdownHold},
			arm: func(t *testing.T, f *fixture, exec *executor, _ context.CancelFunc) {
				exec.execute = func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
					lose(t, f)()
					return returned(session.ToolReturnSuccess, "ok"), nil
				}
			},
			stage:   toolexec.StageDispositionCommit,
			invoked: true,
			appends: 1,
			kind:    toolexec.DispositionReturned,
		},
		"shutdown at disposition commit": {
			arm: func(_ *testing.T, f *fixture, exec *executor, _ context.CancelFunc) {
				exec.execute = func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
					done := make(chan error, 1)
					go func() { done <- f.gate.Shutdown(context.Background()) }()
					<-ctx.Done() // Shutdown cancels the admission after closing the gate.
					return returned(session.ToolReturnSuccess, "ok"), nil
				}
			},
			stage:   toolexec.StageDispositionCommit,
			invoked: true,
			appends: 1,
			kind:    toolexec.DispositionReturned,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			exec := &executor{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.arm(t, f, exec, cancel)
			res, err := newCall(t, f, exec, stepInput(f.calls[0])).Execute(ctx)
			want := resourcegroup.ErrGroupShuttingDown
			if f.armed.Load() {
				want = f.handle.Context().Err()
			}
			if !errors.Is(err, want) || errors.Is(err, toolexec.ErrCaptureFailed) || res.Stage != tc.stage || res.Invoked != tc.invoked || res.DispositionKind != tc.kind {
				t.Fatalf("Execute() = %+v, %v; want %v", res, err, want)
			}
			if exec.executes != map[bool]int{false: 0, true: 1}[tc.invoked] || f.backend.appends.Load() != tc.appends {
				t.Fatalf("executes = %d, appends = %d", exec.executes, f.backend.appends.Load())
			}
		})
	}
}

// TestFollowUpTurnCall checks lookup against the latest response after an
// earlier turn's calls were settled, skipping intervening usage.
func TestFollowUpTurnCall(t *testing.T) {
	f := newFixture(t)
	for _, call := range f.calls {
		f.settle(t, call, notInvoked(session.ToolNotInvokedUnavailable))
	}
	inv := modelInvoker(func() (modelexec.Outcome, error) {
		return modelexec.Outcome{Response: toolResponse(), Usage: &session.UsageReport{State: session.UsageReportActive}}, nil
	})
	it, err := modelexec.New(f.gate, inv, modelexec.StepInput{Limits: modelLimits()})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := it.Execute(context.Background())
	if err != nil || turn.UsageID == (session.UsageID{}) {
		t.Fatalf("model Execute() = %+v, %v", turn, err)
	}
	// An intervening non-boundary record (e.g. a tool-catalog replacement) after
	// the ModelResponse must be skipped cleanly by requestedCall's backward scan.
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error {
		return b.ReplaceToolCatalog(f.sid, session.ToolCatalog{})
	}); err != nil {
		t.Fatal(err)
	}
	exec := &executor{}
	res, err := newCall(t, f, exec, stepInput(turn.RequestedCalls[2])).Execute(context.Background())
	if err != nil || res.Stage != toolexec.StageCompleted || exec.prepareIn.Call.Name() != "list" {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
}

func TestAdmissionBusyWritesNothing(t *testing.T) {
	f := newFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	other := make(chan error, 1)
	exec := &executor{}
	in := stepInput(f.calls[0])
	in.Observer = toolexec.Observer{OnStage: func(s toolexec.Stage) {
		if s != toolexec.StageAdmission {
			return
		}
		// Another caller holds the gate's storage slot during admission.
		f.backend.setHook(func(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
			close(entered)
			<-release
			return next()
		})
		go func() {
			_, err := f.gate.Commit(func(b *session.SessionCommit) error {
				return b.AddToolDisposition(f.calls[1], notInvoked(session.ToolNotInvokedUnavailable))
			})
			other <- err
		}()
		<-entered
	}}
	res, err := newCall(t, f, exec, in).Execute(context.Background())
	close(release)
	if !errors.Is(err, sessiongate.ErrBusy) || res.Stage != toolexec.StageAdmission || res.Invoked || exec.executes != 0 || res.DispositionKind != toolexec.DispositionNone {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if err := <-other; err != nil {
		t.Fatalf("competing Commit() = %v", err)
	}
	if _, ok := dispositionOf(f.loaded(t), f.calls[0]); ok || f.backend.appends.Load() != 2 {
		t.Fatalf("busy admission wrote a disposition (appends %d)", f.backend.appends.Load())
	}
}

func TestRetryBusyStaysPaused(t *testing.T) {
	f := newFixture(t)
	c, exec, paused := pauseDisposition(t, f, failAppend, returned(session.ToolReturnSuccess, "ok"), nil)
	entered, release := make(chan struct{}), make(chan struct{})
	f.backend.setHook(func(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
		close(entered)
		<-release
		return next()
	})
	other := make(chan error, 1)
	go func() { _, err := f.gate.Retry(); other <- err }()
	<-entered
	res, err := c.RetryCommit(context.Background())
	if !errors.Is(err, sessiongate.ErrBusy) || res.Stage != toolexec.StageDispositionCommit || res.DispositionCommit != paused.DispositionCommit {
		t.Fatalf("busy RetryCommit() = %+v, %v", res, err)
	}
	if _, err := c.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Execute() after busy RetryCommit = %v", err)
	}
	close(release)
	if err := <-other; err != nil {
		t.Fatalf("competing Retry() = %v", err)
	}
	if exec.executes != 1 {
		t.Fatal("re-executed")
	}
}
