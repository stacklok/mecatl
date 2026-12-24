package sessionruntime

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// Observer receives host-level notifications about abandoned external work
// (see Config.SettlementTimeout). The zero value is a no-op, and nil callbacks
// are skipped.
//
// Callbacks fire even with zero subscribers. OnWorkAbandoned also fires when
// abandonment is triggered by a Shutdown drain (including involuntary lease
// loss, where resourcegroup passes an already-canceled drainCtx so even
// cooperative calls still unwinding at lease loss may emit
// AbandonShutdownDrain followed by OnAbandonedWorkExited) or occurs after
// subscriptions close, and both callbacks may fire after Shutdown has returned
// sessiongate.ErrUnresolvedWork.
//
// Callbacks are never invoked under SessionRuntime locks and may run
// concurrently on different goroutines, notably late-exiting abandoned calls.
// Panics are not recovered. OnWorkAbandoned runs synchronously before the
// call's sessiongate.Admission is released, so callbacks must be fast and
// non-blocking: they must not wait for OnAbandonedWorkExited or call blocking
// SessionRuntime methods such as Shutdown or Run.Wait. For one AbandonedWork,
// OnWorkAbandoned happens before OnAbandonedWorkExited.
type Observer struct {
	// OnWorkAbandoned is called once when the runtime stops waiting for work.
	// Elapsed is the post-cancellation wait until abandonment.
	OnWorkAbandoned func(AbandonedWork)
	// OnAbandonedWorkExited is called when an abandoned call finally returns.
	// Elapsed is the total post-cancellation duration until that return.
	OnAbandonedWorkExited func(AbandonedWork)
}

// AbandonedWorkKind discriminates AbandonedWork. It is a closed in-memory
// vocabulary.
type AbandonedWorkKind int

const (
	// AbandonedWorkModel is an Invoker.Invoke call.
	AbandonedWorkModel AbandonedWorkKind = iota
	// AbandonedWorkTool is a ToolExecutor.Execute call.
	AbandonedWorkTool
)

// String returns a stable lowercase label, or AbandonedWorkKind(n) for unknown
// values.
func (k AbandonedWorkKind) String() string {
	switch k {
	case AbandonedWorkModel:
		return "model"
	case AbandonedWorkTool:
		return "tool"
	}
	return "AbandonedWorkKind(" + strconv.Itoa(int(k)) + ")"
}

// AbandonReason says why the runtime stopped waiting for external work. It is
// a closed in-memory vocabulary.
type AbandonReason int

const (
	// AbandonSettlementTimeout means Config.SettlementTimeout expired after
	// cancellation. The run's error matches ErrSettlementTimeout.
	AbandonSettlementTimeout AbandonReason = iota
	// AbandonShutdownDrain means Shutdown's drain context expired before
	// Config.SettlementTimeout; ErrSettlementTimeout is not joined. On
	// involuntary lease loss, resourcegroup invokes Shutdown with an
	// already-canceled drain context as an emergency stop, so in-flight calls
	// that have not already exited abandon immediately with this reason.
	AbandonShutdownDrain
)

// String returns a stable lowercase label, or AbandonReason(n) for unknown
// values.
func (r AbandonReason) String() string {
	switch r {
	case AbandonSettlementTimeout:
		return "settlement-timeout"
	case AbandonShutdownDrain:
		return "shutdown-drain"
	}
	return "AbandonReason(" + strconv.Itoa(int(r)) + ")"
}

// AbandonedWork describes one Invoker.Invoke or ToolExecutor.Execute call the
// runtime stopped waiting for. The abandoned goroutine may still be running
// and, for a serial tool, still mutating the workspace; Config.SettlementTimeout
// describes the resulting loss of mutate-serial exclusivity.
type AbandonedWork struct {
	// SessionID is the Session the work belongs to.
	SessionID sessionid.SessionID
	// RunID is the run that launched the work.
	RunID session.RunID
	// RequestID is the accepted model request, set for both model and tool work.
	RequestID session.ModelRequestID
	// CallID is the requested call for tool work, and zero for model work.
	CallID session.RequestedCallID
	// Kind selects model or tool work.
	Kind AbandonedWorkKind
	// Reason says why the work was abandoned.
	Reason AbandonReason
	// Elapsed is measured on Config.Clock from the moment the call's admission
	// context was observed canceled, and is never negative. It is the wait until
	// abandonment for OnWorkAbandoned and EventWorkAbandoned, and the total time
	// until the call returned for OnAbandonedWorkExited.
	Elapsed time.Duration
}

// --- Package-internal caller surface ---

// newSettlementInvoker wraps run's Invoker so that, once the admission context
// is canceled, the call is abandoned after Config.SettlementTimeout (or when
// Shutdown's drain ends) instead of holding the admission indefinitely.
// Progress emitted after abandonment is dropped.
func newSettlementInvoker(r *SessionRuntime, run *Run, inner modelexec.Invoker) modelexec.Invoker {
	return &settlementInvoker{r: r, run: run, inner: inner}
}

// newSettlementToolExecutor wraps inner's Execute with the same bounded
// post-cancellation settlement as newSettlementInvoker; an abandoned call
// returns toolexec.ErrWorkAbandoned. reqID is the batch's accepted request.
// Classify and Prepare pass through unbounded. Safe for concurrent Execute
// calls.
func newSettlementToolExecutor(r *SessionRuntime, run *Run, reqID session.ModelRequestID, inner toolexec.Executor) toolexec.Executor {
	return &settlementToolExecutor{r: r, run: run, reqID: reqID, inner: inner}
}

// --- File-private helpers ---

type settlementInvoker struct {
	r     *SessionRuntime
	run   *Run
	inner modelexec.Invoker
}

// Invoke runs the inner Invoke under settle, returning ctx.Err() on
// abandonment so the caller releases the admission only after the abandonment
// was counted and observed.
func (s *settlementInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	reqID, _ := modelexec.RequestIDFromContext(ctx)
	out, abandoned, err := settle(ctx, s.r, s.run, reqID, session.RequestedCallID{}, AbandonedWorkModel,
		func(c *settlementCall) (modelexec.Outcome, error) {
			fenced := emit
			if emit != nil {
				fenced = func(p modelexec.Progress) {
					// Holding fenceMu across emit makes every in-flight update
					// finish before abandonment is published, and drops later ones.
					c.fenceMu.Lock()
					defer c.fenceMu.Unlock()
					if !c.fenced {
						emit(p)
					}
				}
			}
			return s.inner.Invoke(ctx, req, fenced)
		})
	if abandoned {
		return modelexec.Outcome{}, ctx.Err()
	}
	return out, err
}

type settlementToolExecutor struct {
	r     *SessionRuntime
	run   *Run
	reqID session.ModelRequestID
	inner toolexec.Executor
}

func (s *settlementToolExecutor) Classify(in toolexec.ClassifyInput) toolexec.Concurrency {
	return s.inner.Classify(in)
}

func (s *settlementToolExecutor) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	return s.inner.Prepare(ctx, in)
}

// Execute runs the inner Execute under settle; all per-call state is local, so
// concurrent parallel-read calls are independent.
func (s *settlementToolExecutor) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	out, abandoned, err := settle(ctx, s.r, s.run, s.reqID, in.Invocation.CallID(), AbandonedWorkTool,
		func(*settlementCall) (toolexec.Outcome, error) { return s.inner.Execute(ctx, in) })
	if abandoned {
		return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
	}
	return out, err
}

// settlementCall is one wrapped call's fence and abandonment handoff.
//
// Lock order: fenceMu, then modelexec's emit barrier, then SessionRuntime.mu,
// then Subscription.mu. fenceMu is always released before SessionRuntime.mu
// is taken by the settlement path, and Clock calls and Observer callbacks
// never run under any lock.
type settlementCall struct {
	fenceMu sync.Mutex
	// fenced (under fenceMu) marks the call abandoned; finished (under
	// fenceMu) marks the inner call returned. Whichever is set first decides
	// between a clean return and abandonment.
	fenced, finished bool
	// done closes after the inner call returns and its results are written.
	done chan struct{}
	// registered closes after work is recorded and OnWorkAbandoned returns, so
	// the late exit is counted and observed strictly after abandonment.
	registered chan struct{}
	// cancelAt and work are written by the waiting goroutine before fenced and
	// registered respectively, and read by the exiting goroutine after them.
	cancelAt time.Time
	work     AbandonedWork
}

// settle runs call on a child goroutine that receives only ctx. While ctx is
// live it waits without any timer. After ctx ends it waits up to
// Config.SettlementTimeout on Clock, or until Shutdown's drain ends, then
// abandons the call: it records and publishes the abandonment, calls
// Observer.OnWorkAbandoned, and reports abandoned. The child later records its
// exit and calls Observer.OnAbandonedWorkExited.
func settle[T any](ctx context.Context, r *SessionRuntime, run *Run, reqID session.ModelRequestID, callID session.RequestedCallID, kind AbandonedWorkKind, call func(*settlementCall) (T, error)) (out T, abandoned bool, err error) {
	c := &settlementCall{done: make(chan struct{}), registered: make(chan struct{})}
	var res T
	var resErr error
	go func() {
		defer c.exit(r)
		res, resErr = call(c)
	}()

	select {
	case <-c.done:
		return res, false, resErr
	case <-ctx.Done():
	}
	select {
	case <-c.done:
		return res, false, resErr
	default:
	}

	c.cancelAt = r.cfg.Clock.Now()
	reason := AbandonShutdownDrain
	select {
	case <-r.drainStop:
	default:
		if c.waitGrace(r) == nil {
			reason = AbandonSettlementTimeout
		}
	}

	c.fenceMu.Lock()
	if c.finished {
		c.fenceMu.Unlock()
		<-c.done
		return res, false, resErr
	}
	c.fenced = true
	c.fenceMu.Unlock()

	elapsed := max(0, r.cfg.Clock.Now().Sub(c.cancelAt))
	func() {
		// Closing in a defer keeps a panicking Observer from wedging exit.
		defer close(c.registered)
		c.work = r.recordAbandonment(run, reqID, callID, kind, reason, elapsed)
		if f := r.cfg.Observer.OnWorkAbandoned; f != nil {
			f(c.work)
		}
	}()
	var zero T
	return zero, true, nil
}

// waitGrace waits on Clock until the settlement deadline, returning nil when
// it is reached, or an error once the call returns or Shutdown's drain ends.
// The watcher goroutine always exits before waitGrace returns.
func (c *settlementCall) waitGrace(r *SessionRuntime) error {
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-c.done:
		case <-r.drainStop:
		case <-waitCtx.Done():
		}
		cancelWait()
	}()
	err := r.cfg.Clock.Wait(waitCtx, c.cancelAt.Add(r.cfg.SettlementTimeout))
	cancelWait()
	<-watchDone
	return err
}

// exit runs on the child goroutine after the inner call returns. For an
// abandoned call it waits for the abandonment handoff, then records the late
// exit and notifies Observer.OnAbandonedWorkExited.
func (c *settlementCall) exit(r *SessionRuntime) {
	c.fenceMu.Lock()
	c.finished = true
	wasFenced := c.fenced
	c.fenceMu.Unlock()
	close(c.done)
	if !wasFenced {
		return
	}
	<-c.registered
	exited := c.work
	exited.Elapsed = max(0, r.cfg.Clock.Now().Sub(c.cancelAt))
	r.recordAbandonedExit()
	if f := r.cfg.Observer.OnAbandonedWorkExited; f != nil {
		f(exited)
	}
}

// recordAbandonment counts live abandoned work, records timeout state on run
// for closeout, and publishes EventWorkAbandoned to open subscriptions.
func (r *SessionRuntime) recordAbandonment(run *Run, reqID session.ModelRequestID, callID session.RequestedCallID, kind AbandonedWorkKind, reason AbandonReason, elapsed time.Duration) AbandonedWork {
	r.mu.Lock()
	defer r.mu.Unlock()
	work := AbandonedWork{
		SessionID: r.sessionID, RunID: run.acceptedRunID, RequestID: reqID, CallID: callID,
		Kind: kind, Reason: reason, Elapsed: elapsed,
	}
	r.abandonedCount++
	if reason == AbandonSettlementTimeout {
		if kind == AbandonedWorkModel {
			run.abandonedModel = true
		} else {
			if run.abandonedCalls == nil {
				run.abandonedCalls = map[session.RequestedCallID]struct{}{}
			}
			run.abandonedCalls[callID] = struct{}{}
		}
	}
	r.publishLocked(Event{Kind: EventWorkAbandoned, WorkAbandoned: &WorkAbandonedEvent{Run: run, Work: work}}, pruneNone, session.ModelRequestID{})
	return work
}

// recordAbandonedExit uncounts one abandoned call that finally returned,
// waking Shutdown when none remain.
func (r *SessionRuntime) recordAbandonedExit() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abandonedCount--
	if r.abandonedCount == 0 {
		r.broadcastLocked()
	}
}
