package runtimetest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/toolexec"
)

// FailInvoker is a modelexec.Invoker that fails every call, proving a cold
// reconstruction never reaches the model. The zero value is ready to use and
// safe for concurrent use.
type FailInvoker struct {
	calls atomic.Int32
}

// Invoke counts the call and returns an error.
func (f *FailInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	f.calls.Add(1)
	return modelexec.Outcome{}, errors.New("unexpected model invocation during cold reconstruction")
}

// Calls returns the number of Invoke calls.
func (f *FailInvoker) Calls() int32 { return f.calls.Load() }

// FailExecutor is a toolexec.Executor that fails Prepare and Execute, proving a
// cold reconstruction never reaches a tool. The zero value is ready to use and
// safe for concurrent use.
type FailExecutor struct {
	calls atomic.Int32
}

// Classify counts the call and reports toolexec.ConcurrencySerial.
func (f *FailExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	f.calls.Add(1)
	return toolexec.ConcurrencySerial
}

// Prepare counts the call and returns an error.
func (f *FailExecutor) Prepare(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
	f.calls.Add(1)
	return toolexec.Preparation{}, errors.New("unexpected tool prepare during cold reconstruction")
}

// Execute counts the call and returns an error.
func (f *FailExecutor) Execute(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
	f.calls.Add(1)
	return toolexec.Outcome{}, errors.New("unexpected tool execute during cold reconstruction")
}

// Calls returns the number of Classify, Prepare, and Execute calls combined.
func (f *FailExecutor) Calls() int32 { return f.calls.Load() }

// ObservingInvoker decorates a modelexec.Invoker, recording each call's request
// identity, logical request, and final Outcome. It is safe for concurrent use;
// construct it with [NewObservingInvoker].
type ObservingInvoker struct {
	inner modelexec.Invoker

	mu       sync.Mutex
	reqIDs   []session.ModelRequestID
	reqs     []modelrequest.Request
	outcomes []modelexec.Outcome
}

// NewObservingInvoker returns an ObservingInvoker delegating to inner.
func NewObservingInvoker(inner modelexec.Invoker) *ObservingInvoker {
	return &ObservingInvoker{inner: inner}
}

// Invoke delegates to the inner Invoker and records the call after it returns,
// whether or not it failed. The request identity is the zero value when ctx
// carries none.
func (o *ObservingInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	id, _ := modelexec.RequestIDFromContext(ctx)
	out, err := o.inner.Invoke(ctx, req, emit)
	o.mu.Lock()
	o.reqIDs = append(o.reqIDs, id)
	o.reqs = append(o.reqs, req)
	o.outcomes = append(o.outcomes, out)
	o.mu.Unlock()
	return out, err
}

// Unwrap returns the decorated Invoker, making o transparent to
// modelexec.PolicyOf.
func (o *ObservingInvoker) Unwrap() modelexec.Invoker { return o.inner }

// RequestIDs returns a copy of the recorded request identities in call order.
func (o *ObservingInvoker) RequestIDs() []session.ModelRequestID {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.reqIDs)
}

// Requests returns a copy of the recorded logical requests in call order. The
// elements alias the caller-supplied requests.
func (o *ObservingInvoker) Requests() []modelrequest.Request {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.reqs)
}

// Outcomes returns a copy of the recorded outcomes in call order. Elements
// shallow-copy the inner Invoker's returned Outcomes.
func (o *ObservingInvoker) Outcomes() []modelexec.Outcome {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.outcomes)
}
