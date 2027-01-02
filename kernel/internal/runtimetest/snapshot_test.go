package runtimetest

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

// fixedPolicy is a ModelPolicy that passes bindings through and reports fixed
// replay parameters.
type fixedPolicy struct {
	modelexec.Invoker
	params modelrequestformat.ParametersV1
}

func (fixedPolicy) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	return b, nil
}

func (p fixedPolicy) ReplayParameters(session.ModelBindingView, []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	return p.params.Clone(), nil
}

// newBoundRuntime returns a runtime whose Invoker is inv and whose Session has
// binding authored.
func newBoundRuntime(t *testing.T, inv modelexec.Invoker, binding session.ModelBinding, opts ...func(*sessionruntime.Config)) *sessionruntime.SessionRuntime {
	t.Helper()
	ctx := context.Background()
	group, err := NewManager(t, NewRecordingStore(nil), nil).Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	cfg := sessionruntime.Config{Invoker: inv}
	for _, o := range opts {
		o(&cfg)
	}
	rt, _ := CreateRuntime(t, ctx, group, cfg)
	if _, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(binding) }); err != nil {
		t.Fatalf("bind Commit: %v", err)
	}
	return rt
}

func completeRun(t *testing.T, rt *sessionruntime.SessionRuntime) {
	t.Helper()
	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
		MaxTurns:  1,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v; want completed", res, err)
	}
}

func testBinding(route string) session.ModelBinding {
	return session.ModelBinding{Route: route, APIFlavor: "test-flavor", Model: "m", Settings: session.ModelSettings{MaxOutputTokens: new(int64(64))}}
}

func textInvoker() modelexec.Invoker {
	return stubInvoker{fn: func(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
		return modelexec.Outcome{Response: &session.ModelResponse{
			Terminal: session.ResponseTerminalNormal,
			Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("ok")}}}}},
		}}, nil
	}}
}

func TestSnapshotHelpersCountAndDecode(t *testing.T) {
	want := modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}
	rt := newBoundRuntime(t, fixedPolicy{Invoker: textInvoker(), params: want}, testBinding("r"))

	empty := MustSnapshot(t, rt)
	if requests, failures := RequestAndFailureCounts(empty); requests != 0 || failures != 0 {
		t.Fatalf("empty counts = %d/%d, want 0/0", requests, failures)
	}
	if got := RecipeParameters(t, empty, DefaultPolicies().Limits); len(got) != 0 {
		t.Fatalf("empty RecipeParameters = %+v, want none", got)
	}

	completeRun(t, rt)
	completeRun(t, rt)
	snap := MustSnapshot(t, rt)
	if requests, failures := RequestAndFailureCounts(snap); requests != 2 || failures != 0 {
		t.Fatalf("counts = %d/%d, want 2/0", requests, failures)
	}
	got := RecipeParameters(t, snap, DefaultPolicies().Limits)
	if len(got) != 2 || !got[0].OmitUnmatchedPrivate || !got[1].OmitUnmatchedPrivate {
		t.Fatalf("RecipeParameters = %+v, want two omit-unmatched recipes", got)
	}
}

func TestRequestAndFailureCountsCountsFailures(t *testing.T) {
	failing := stubInvoker{fn: func(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
		return modelexec.Outcome{Failure: &session.InvocationFailure{Class: session.InvocationFailureUpstream}}, nil
	}}
	rt := newBoundRuntime(t, failing, testBinding("r"))
	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
		MaxTurns:  1,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if _, err := run.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if requests, failures := RequestAndFailureCounts(MustSnapshot(t, rt)); requests != 1 || failures != 1 {
		t.Fatalf("counts = %d/%d, want 1/1", requests, failures)
	}
}

func TestSwitchBindingOnTurn1(t *testing.T) {
	var next atomic.Pointer[session.ModelBinding]
	rt := newBoundRuntime(t, textInvoker(), testBinding("first"), SwitchBindingOnTurn1(&next))

	route := func() string {
		mb, ok := MustSnapshot(t, rt).ModelBinding()
		if !ok {
			t.Fatal("no ModelBinding committed")
		}
		return mb.Route()
	}
	completeRun(t, rt)
	if got := route(); got != "first" {
		t.Fatalf("route with a nil next = %q, want first", got)
	}
	switched := testBinding("second")
	next.Store(&switched)
	completeRun(t, rt)
	if got := route(); got != "second" {
		t.Fatalf("route after storing next = %q, want second", got)
	}
}
