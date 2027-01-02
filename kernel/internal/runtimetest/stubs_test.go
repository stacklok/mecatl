package runtimetest

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/toolexec"
)

type stubInvoker struct {
	fn func(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error)
}

func (s stubInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return s.fn(ctx, req, emit)
}

func TestFailInvokerCountsAndErrors(t *testing.T) {
	var inv FailInvoker
	if inv.Calls() != 0 {
		t.Fatalf("initial Calls = %d, want 0", inv.Calls())
	}
	if _, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil); err == nil {
		t.Fatal("Invoke = nil error, want error")
	}
	if inv.Calls() != 1 {
		t.Fatalf("Calls after Invoke = %d, want 1", inv.Calls())
	}
}

func TestFailExecutorCountsAndErrors(t *testing.T) {
	var exec FailExecutor
	if got := exec.Classify(toolexec.ClassifyInput{}); got != toolexec.ConcurrencySerial {
		t.Fatalf("Classify = %v, want ConcurrencySerial", got)
	}
	if _, err := exec.Prepare(context.Background(), toolexec.PrepareInput{}); err == nil {
		t.Fatal("Prepare = nil error, want error")
	}
	if _, err := exec.Execute(context.Background(), toolexec.ExecuteInput{}); err == nil {
		t.Fatal("Execute = nil error, want error")
	}
	if exec.Calls() != 3 {
		t.Fatalf("Calls = %d, want 3", exec.Calls())
	}
}

func TestObservingInvokerRecordsSuccessAndError(t *testing.T) {
	wantErr := errors.New("boom")
	wantOut := modelexec.Outcome{Response: &session.ModelResponse{}}
	calls := 0
	obs := NewObservingInvoker(stubInvoker{fn: func(_ context.Context, _ modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
		calls++
		if calls == 1 {
			return wantOut, nil
		}
		return modelexec.Outcome{}, wantErr
	}})

	runID, err := session.NewRunID(sessionid.NewSessionID(), 1)
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	reqID, err := session.NewModelRequestID(runID, 1)
	if err != nil {
		t.Fatalf("NewModelRequestID: %v", err)
	}
	ctx := modelexec.WithRequestID(context.Background(), reqID)
	out, err := obs.Invoke(ctx, modelrequest.Request{}, nil)
	if err != nil || out.Response == nil {
		t.Fatalf("first Invoke = %+v, %v; want response", out, err)
	}
	if _, err := obs.Invoke(context.Background(), modelrequest.Request{}, nil); !errors.Is(err, wantErr) {
		t.Fatalf("second Invoke err = %v, want %v", err, wantErr)
	}

	ids := obs.RequestIDs()
	reqs := obs.Requests()
	outcomes := obs.Outcomes()
	if len(ids) != 2 || ids[0] != reqID || ids[1] != (session.ModelRequestID{}) {
		t.Fatalf("RequestIDs = %v, want [%v, zero]", ids, reqID)
	}
	if len(reqs) != 2 {
		t.Fatalf("len(Requests) = %d, want 2", len(reqs))
	}
	if len(outcomes) != 2 || outcomes[0].Response == nil || outcomes[1].Response != nil {
		t.Fatalf("Outcomes = %+v", outcomes)
	}

	// Mutating returned slices must not mutate recorded state.
	ids[0] = session.ModelRequestID{}
	outcomes[0] = modelexec.Outcome{}
	if obs.RequestIDs()[0] != reqID || obs.Outcomes()[0].Response == nil {
		t.Fatal("returned slices aliased ObservingInvoker internal state")
	}
}

func TestObservingInvokerUnwrap(t *testing.T) {
	inner := &FailInvoker{}
	if got := NewObservingInvoker(inner).Unwrap(); got != modelexec.Invoker(inner) {
		t.Fatalf("Unwrap = %v, want inner Invoker", got)
	}
}
