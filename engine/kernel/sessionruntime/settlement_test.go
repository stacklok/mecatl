package sessionruntime_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// Static closeout diagnostics the runtime records for settlement-timeout
// abandonment.
const (
	modelAbandonedText = "model invocation abandoned after settlement timeout"
	toolAbandonedText  = "tool execution abandoned after settlement timeout"
	// tightStringBytes rejects both static diagnostics (49+ bytes) while
	// admitting every other string the settlement scenarios commit.
	tightStringBytes = 48
	// Sentinels a zombie returns or emits after abandonment; none may reach
	// history or subscribers.
	zombieOutput   = "ZOMBIE_LATE_OUTPUT"
	zombieProgress = "ZOMBIE_LATE_PROGRESS"
)

// invokeFunc adapts a function to modelexec.Invoker.
type invokeFunc func(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error)

func (f invokeFunc) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return f(ctx, req, emit)
}

// stuckCall is external work that ignores cancellation until released.
type stuckCall struct {
	entered, canceled, release chan struct{}
	once                       sync.Once
}

func newStuckCall() *stuckCall {
	return &stuckCall{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
}

// open releases the call; it is idempotent.
func (s *stuckCall) open() { s.once.Do(func() { close(s.release) }) }

// wait signals entry, signals when ctx ends, and returns only once released.
func (s *stuckCall) wait(ctx context.Context) {
	close(s.entered)
	select {
	case <-ctx.Done():
		close(s.canceled)
	case <-s.release:
	}
	<-s.release
}

// stuckInvoker returns an Invoker whose single call blocks on z.
func stuckInvoker(z *stuckCall) modelexec.Invoker {
	return invokeFunc(func(ctx context.Context, _ modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
		z.wait(ctx)
		return modelexec.Outcome{Response: textResponse(zombieOutput)}, nil
	})
}

// stuckExec returns a serial Executor whose calls block on z.
func stuckExec(z *stuckCall) *toolExec {
	return &toolExec{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
		z.wait(ctx)
		return textOutcome(session.ToolReturnSuccess, zombieOutput), nil
	}}
}

// readsParallel classifies "read" calls as parallel reads and others serial.
func readsParallel(in toolexec.ClassifyInput) toolexec.Concurrency {
	if in.Call.Name() == "read" {
		return toolexec.ConcurrencyParallelRead
	}
	return toolexec.ConcurrencySerial
}

// readWave requests two parallel reads and one serial write.
func readWave() *session.ModelResponse {
	return callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`), requested("c3", "write", `{}`))
}

// observedWork is one Observer callback.
type observedWork struct {
	exited bool
	work   sessionruntime.AbandonedWork
}

// observerLog records Observer callbacks in call order without blocking.
type observerLog struct {
	// onAbandoned, when set before use, runs inside OnWorkAbandoned.
	onAbandoned func(sessionruntime.AbandonedWork)

	mu      sync.Mutex
	entries []observedWork
	changed chan struct{} // closed and replaced on every callback
}

func newObserverLog() *observerLog { return &observerLog{changed: make(chan struct{})} }

func (o *observerLog) observer() sessionruntime.Observer {
	return sessionruntime.Observer{
		OnWorkAbandoned: func(w sessionruntime.AbandonedWork) {
			if o.onAbandoned != nil {
				o.onAbandoned(w)
			}
			o.add(observedWork{work: w})
		},
		OnAbandonedWorkExited: func(w sessionruntime.AbandonedWork) { o.add(observedWork{exited: true, work: w}) },
	}
}

func (o *observerLog) add(e observedWork) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.entries = append(o.entries, e)
	close(o.changed)
	o.changed = make(chan struct{})
}

func (o *observerLog) all() []observedWork {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]observedWork(nil), o.entries...)
}

// await waits for the nth (1-based) callback of the given kind and returns it.
func (o *observerLog) await(t *testing.T, exited bool, n int) sessionruntime.AbandonedWork {
	t.Helper()
	w, err := o.awaitCond(func(entries []observedWork) (sessionruntime.AbandonedWork, bool) {
		seen := 0
		for _, e := range entries {
			if e.exited == exited {
				if seen++; seen == n {
					return e.work, true
				}
			}
		}
		return sessionruntime.AbandonedWork{}, false
	})
	if err != nil {
		t.Fatalf("observer callback %d (exited=%t): %v", n, exited, err)
	}
	return w
}

// drained waits until every abandoned call's late exit has been observed.
func (o *observerLog) drained() error {
	_, err := o.awaitCond(func(entries []observedWork) (sessionruntime.AbandonedWork, bool) {
		n := 0
		for _, e := range entries {
			if e.exited {
				n--
			} else {
				n++
			}
		}
		return sessionruntime.AbandonedWork{}, n == 0
	})
	return err
}

func (o *observerLog) awaitCond(cond func([]observedWork) (sessionruntime.AbandonedWork, bool)) (sessionruntime.AbandonedWork, error) {
	timeout := time.After(testTimeout)
	for {
		o.mu.Lock()
		w, ok := cond(o.entries)
		ch := o.changed
		o.mu.Unlock()
		if ok {
			return w, nil
		}
		select {
		case <-ch:
		case <-timeout:
			return sessionruntime.AbandonedWork{}, errors.New("timed out waiting for observer")
		}
	}
}

// requireOrdered checks that every late exit follows its own abandonment.
func (o *observerLog) requireOrdered(t *testing.T) {
	t.Helper()
	entries := o.all()
	for i, e := range entries {
		if !e.exited {
			continue
		}
		found := false
		for _, prev := range entries[:i] {
			found = found || !prev.exited && sameWork(prev.work, e.work)
		}
		if !found {
			t.Fatalf("exit %+v not preceded by its abandonment in %+v", e.work, entries)
		}
	}
}

// sameWork compares the identity of two AbandonedWork values, ignoring
// Elapsed.
func sameWork(a, b sessionruntime.AbandonedWork) bool {
	a.Elapsed = b.Elapsed
	return a == b
}

// releaseAtCleanup registers, after p's Manager, a cleanup that runs each
// release and waits until every abandoned call's late exit is observed, so no
// stuck goroutine outlives the test or holds up Manager shutdown.
func releaseAtCleanup(t *testing.T, obs *observerLog, releases ...func()) {
	t.Helper()
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
		if err := obs.drained(); err != nil {
			t.Errorf("abandoned work still running at cleanup: %v (%+v)", err, obs.all())
		}
	})
}

// newSettlementRuntime is newPrepared with obs as Config.Observer and an
// optional executor and further tweak.
func newSettlementRuntime(t *testing.T, inv modelexec.Invoker, exec toolexec.Executor, obs *observerLog, tweak func(*sessionruntime.Config)) *prepared {
	t.Helper()
	return newPrepared(t, inv, func(c *sessionruntime.Config) {
		c.Observer = obs.observer()
		if exec != nil {
			c.ToolExecutor = exec
		}
		if tweak != nil {
			tweak(c)
		}
	})
}

// expireSettlement waits until a call canceled at cancelAt arms its settlement
// deadline, then advances the clock to it.
func expireSettlement(t *testing.T, c *fakeClock, cancelAt time.Time) {
	t.Helper()
	deadline := cancelAt.Add(settlementTimeout)
	c.WaitForDeadline(t, deadline)
	c.Advance(deadline.Sub(c.Now()))
}

// awaitDisposition waits until call's disposition is locally accepted, so a
// later clock advance cannot expire its commit attempt.
func awaitDisposition(t *testing.T, p *prepared, call session.RequestedCallID) {
	t.Helper()
	if err := spin(func() bool {
		s, err := p.rt.Snapshot()
		_, ok := dispositionOf(s, call)
		return err == nil && ok
	}); err != nil {
		t.Fatalf("disposition of %v: %v", call, err)
	}
}

// abandonedDisposition is the indeterminate disposition of a call abandoned
// on settlement timeout.
func abandonedDisposition(reason session.ToolIndeterminateReason) session.ToolDisposition {
	d := indeterminateDisposition(reason)
	d.Diagnostic = new(toolAbandonedText)
	return d
}

// requireExplanation checks end's explanation; an empty want requires none.
func requireExplanation(t *testing.T, end session.RunEndedView, want string) {
	t.Helper()
	got, ok := end.Explanation()
	if want == "" && ok || want != "" && (!ok || got != want) {
		t.Fatalf("Explanation() = %q, %t; want %q", got, ok, want)
	}
}

// requireTimedOut checks that err matches ErrSettlementTimeout and every
// want, and never leaks toolexec.ErrWorkAbandoned.
func requireTimedOut(t *testing.T, err error, want ...error) {
	t.Helper()
	if !errors.Is(err, sessionruntime.ErrSettlementTimeout) || errors.Is(err, toolexec.ErrWorkAbandoned) {
		t.Fatalf("err = %v; want ErrSettlementTimeout without ErrWorkAbandoned", err)
	}
	for _, w := range want {
		if !errors.Is(err, w) {
			t.Fatalf("err = %v; want it to match %v", err, w)
		}
	}
}

// requireWork checks an abandoned work item's identity, kind, reason, and
// elapsed time.
func requireWork(t *testing.T, got sessionruntime.AbandonedWork, p *prepared, runID session.RunID, reqID session.ModelRequestID, callID session.RequestedCallID,
	kind sessionruntime.AbandonedWorkKind, reason sessionruntime.AbandonReason, elapsed time.Duration,
) {
	t.Helper()
	want := sessionruntime.AbandonedWork{SessionID: p.sid, RunID: runID, RequestID: reqID, CallID: callID, Kind: kind, Reason: reason, Elapsed: elapsed}
	if got != want {
		t.Fatalf("AbandonedWork = %+v, want %+v", got, want)
	}
}

// eventsThroughRunEnded reads events up to and including EventRunEnded.
func eventsThroughRunEnded(t *testing.T, sub *sessionruntime.Subscription) []sessionruntime.Event {
	t.Helper()
	var evs []sessionruntime.Event
	for {
		ev := nextEvent(t, sub)
		evs = append(evs, ev)
		if ev.Kind == sessionruntime.EventRunEnded {
			return evs
		}
	}
}

// requireCausalOrder checks that evs hold exactly one EventWorkAbandoned,
// followed in order by each of then.
func requireCausalOrder(t *testing.T, evs []sessionruntime.Event, then ...sessionruntime.EventKind) {
	t.Helper()
	last, n := -1, 0
	for i, ev := range evs {
		if ev.Kind == sessionruntime.EventWorkAbandoned {
			last, n = i, n+1
		}
	}
	if n != 1 {
		t.Fatalf("%d EventWorkAbandoned in %v, want 1", n, kindsOf(evs))
	}
	for _, k := range then {
		at := last + 1
		for at < len(evs) && evs[at].Kind != k {
			at++
		}
		if at == len(evs) {
			t.Fatalf("no %v after index %d in %v", k, last, kindsOf(evs))
		}
		last = at
	}
}

func kindsOf(evs []sessionruntime.Event) []sessionruntime.EventKind {
	out := make([]sessionruntime.EventKind, len(evs))
	for i, ev := range evs {
		out[i] = ev.Kind
	}
	return out
}

// eventOf returns the only event of kind in evs.
func eventOf(t *testing.T, evs []sessionruntime.Event, kind sessionruntime.EventKind) sessionruntime.Event {
	t.Helper()
	for _, ev := range evs {
		if ev.Kind == kind {
			return ev
		}
	}
	t.Fatalf("no %v in %v", kind, kindsOf(evs))
	return sessionruntime.Event{}
}

// heldClock is a fakeClock whose Now blocks while held, so a test can pin
// settlement between observing cancellation and abandoning.
type heldClock struct {
	*fakeClock
	hold atomic.Pointer[chan struct{}]
}

func (c *heldClock) Now() time.Time {
	if h := c.hold.Load(); h != nil {
		<-*h
	}
	return c.fakeClock.Now()
}

func TestSettlementUncanceledWorkIsNeverAbandoned(t *testing.T) {
	obs := newObserverLog()
	invokeEntered, invokeHold := make(chan struct{}), make(chan struct{})
	execEntered, execHold := make(chan struct{}), make(chan struct{})
	var turn atomic.Int32
	inv := invokeFunc(func(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
		if turn.Add(1) == 1 {
			close(invokeEntered)
			<-invokeHold
			return modelexec.Outcome{Response: oneCall()}, nil
		}
		return modelexec.Outcome{Response: textResponse("done")}, nil
	})
	exec := &toolExec{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
		close(execEntered)
		<-execHold
		return textOutcome(session.ToolReturnSuccess, "slow"), nil
	}}
	p := newSettlementRuntime(t, inv, exec, obs, nil)
	var invokeOnce, execOnce sync.Once
	releaseInvoke := func() { invokeOnce.Do(func() { close(invokeHold) }) }
	releaseExec := func() { execOnce.Do(func() { close(execHold) }) }
	releaseAtCleanup(t, obs, releaseInvoke, releaseExec)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	clock := p.h.commitClock

	run := startRun(t, p.rt, userRun("hello"))
	// Long uncanceled execution never arms a settlement deadline.
	waitSignal(t, invokeEntered, "Invoke entry")
	clock.Advance(5 * settlementTimeout)
	releaseInvoke()
	waitSignal(t, execEntered, "Execute entry")
	clock.Advance(5 * settlementTimeout)
	releaseExec()

	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 2 || res.ToolCalls != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	for _, ev := range eventsThroughRunEnded(t, sub) {
		if ev.Kind == sessionruntime.EventWorkAbandoned {
			t.Fatalf("uncanceled work abandoned: %+v", ev.WorkAbandoned)
		}
	}
	if got := obs.all(); len(got) != 0 {
		t.Fatalf("Observer callbacks = %+v, want none", got)
	}
	s := p.loaded(t, p.sid)
	requireDisposition(t, s, requestedCalls(s)[0][0], textOutcome(session.ToolReturnSuccess, "slow"))
}

func TestSettlementStuckInvokeAbandonsOnCancel(t *testing.T) {
	obs := newObserverLog()
	zombie := newStuckCall()
	lateEmit, lateEmitted := make(chan struct{}), make(chan struct{})
	succEntered, succHold := make(chan struct{}), make(chan struct{})
	var turn atomic.Int32
	delta := func(text string) modelexec.Progress {
		return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: text}}
	}
	inv := invokeFunc(func(ctx context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
		if turn.Add(1) == 1 {
			emit(delta("early"))
			close(zombie.entered)
			select {
			case <-ctx.Done():
				close(zombie.canceled)
			case <-zombie.release:
			}
			select {
			case <-lateEmit:
				emit(delta(zombieProgress))
				close(lateEmitted)
			case <-zombie.release:
			}
			<-zombie.release
			return modelexec.Outcome{Response: textResponse(zombieOutput)}, nil
		}
		close(succEntered)
		<-succHold
		return modelexec.Outcome{Response: textResponse("successor")}, nil
	})
	p := newSettlementRuntime(t, inv, nil, obs, nil)
	var succOnce sync.Once
	releaseAtCleanup(t, obs, zombie.open, func() { succOnce.Do(func() { close(succHold) }) })
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	clock := p.h.commitClock

	run := startRun(t, p.rt, userRun("hello"))
	waitSignal(t, zombie.entered, "Invoke entry")
	if ev := nextOfKind(t, sub, sessionruntime.EventModelProgress); ev.ModelProgress.Run != run {
		t.Fatalf("early progress = %+v", ev.ModelProgress)
	}
	// Hold the closeout append so the zombie can emit while the run is still
	// closing out.
	closeout := newBarrier(t)
	p.store.setHook(closeout.hook())
	appends := p.store.appends.Load()
	cancelAt := clock.Now()
	if err := run.Cancel(); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	waitSignal(t, zombie.canceled, "Invoke cancellation")
	expireSettlement(t, clock, cancelAt)
	closeout.await(t)
	abandoned := obs.await(t, false, 1)

	// Late progress from the still-blocked zombie is fenced off.
	close(lateEmit)
	waitSignal(t, lateEmitted, "late emit")
	st, probe, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil || st.Provisional != nil {
		t.Fatalf("Subscribe() after late emit = %+v, %v", st.Provisional, err)
	}
	probe.Close()
	closeout.open()

	res, err := run.Wait(context.Background())
	p.store.setHook(nil)
	requireTimedOut(t, err, context.Canceled)
	if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if got := p.store.appends.Load() - appends; got != 1 {
		t.Fatalf("appends after Cancel = %d, want only the closeout", got)
	}
	requireWork(t, abandoned, p, res.RunID, res.RequestID, session.RequestedCallID{},
		sessionruntime.AbandonedWorkModel, sessionruntime.AbandonSettlementTimeout, settlementTimeout)

	evs := eventsThroughRunEnded(t, sub)
	requireCausalOrder(t, evs, sessionruntime.EventProvisionalDiscarded,
		sessionruntime.EventCommitted, sessionruntime.EventRunEnded)
	for _, ev := range evs {
		if ev.Kind == sessionruntime.EventModelProgress {
			t.Fatalf("late progress delivered: %+v", ev.ModelProgress)
		}
	}
	if wa := eventOf(t, evs, sessionruntime.EventWorkAbandoned).WorkAbandoned; wa.Run != run || wa.Work != abandoned {
		t.Fatalf("WorkAbandoned = %+v, want %+v", wa, abandoned)
	}
	requireTimedOut(t, eventOf(t, evs, sessionruntime.EventRunEnded).RunEnded.Err, context.Canceled)
	requireExplanation(t, requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCancelled), modelAbandonedText)

	// While the zombie stays blocked, Reload and a successor run proceed.
	p.commitBehind(t, p.sid)
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		return a.ReplaceRootInstructions(rootInstructions("stale"))
	}); !errors.Is(err, session.ErrConflict) {
		t.Fatalf("stale Commit() = %v, want ErrConflict", err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() with live zombie = %v", err)
	}
	successor := startRun(t, p.rt, userRun("next"))
	waitSignal(t, succEntered, "successor Invoke entry")

	// The zombie's late return is dropped without disturbing the successor.
	clock.Advance(2 * time.Minute)
	zombie.open()
	exited := obs.await(t, true, 1)
	if !sameWork(exited, abandoned) || exited.Elapsed != settlementTimeout+2*time.Minute {
		t.Fatalf("exited = %+v, abandoned = %+v", exited, abandoned)
	}
	obs.requireOrdered(t)
	succOnce.Do(func() { close(succHold) })
	next, err := successor.Wait(context.Background())
	if err != nil || next.EndReason != session.RunEndedCompleted || next.RunID == res.RunID {
		t.Fatalf("successor = %+v, %v", next, err)
	}
	requireContains(t, "durable history", durableBytes(t, p), []string{"successor"}, []string{zombieOutput, zombieProgress})
	if got := obs.all(); len(got) != 2 {
		t.Fatalf("Observer callbacks = %+v, want abandonment and exit", got)
	}
}

func TestSettlementStuckToolSerialAbandonsOnCancel(t *testing.T) {
	obs := newObserverLog()
	zombie := newStuckCall()
	inv, _ := turns(twoCalls(), textResponse("successor"))
	exec := stuckExec(zombie)
	p := newSettlementRuntime(t, inv, exec, obs, nil)
	releaseAtCleanup(t, obs, zombie.open)
	clock := p.h.commitClock

	run := startRun(t, p.rt, userRun("hello"))
	waitSignal(t, zombie.entered, "Execute entry")
	cancelAt := clock.Now()
	if err := run.Cancel(); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	waitSignal(t, zombie.canceled, "Execute cancellation")
	expireSettlement(t, clock, cancelAt)

	res, err := run.Wait(context.Background())
	requireTimedOut(t, err, context.Canceled)
	if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || exec.executes.Load() != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	calls := requestedCalls(s)[0]
	requireDisposition(t, s, calls[0], abandonedDisposition(session.ToolIndeterminateCancelled))
	requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
	requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), toolAbandonedText)
	requireWork(t, obs.await(t, false, 1), p, res.RunID, calls[0].RequestID(), calls[0],
		sessionruntime.AbandonedWorkTool, sessionruntime.AbandonSettlementTimeout, settlementTimeout)

	// A successor run completes while the serial zombie is still blocked.
	next, err := runWait(p.rt, userRun("next"))
	if err != nil || next.EndReason != session.RunEndedCompleted {
		t.Fatalf("successor = %+v, %v", next, err)
	}
	if got := obs.all(); len(got) != 1 {
		t.Fatalf("Observer callbacks while zombie blocked = %+v", got)
	}

	// The zombie's late, valid Returned outcome is dropped.
	before, head := durableBytes(t, p), p.snapshot(t).Head()
	zombie.open()
	obs.await(t, true, 1)
	if after := durableBytes(t, p); !bytes.Equal(after, before) || p.snapshot(t).Head() != head {
		t.Fatal("late tool return changed history")
	}
	requireContains(t, "durable history", before, nil, []string{zombieOutput})
}

func TestSettlementStuckToolParallelWave(t *testing.T) {
	for name, tc := range map[string]struct {
		// first runs call 1 after the zombie (call 2) entered.
		first func(ctx context.Context) (toolexec.Outcome, error)
		// cancel stops the run with Run.Cancel; otherwise call 1 stops the wave.
		cancel bool
		// committed reports that call 1 commits its own disposition.
		committed bool
		check     func(t *testing.T, p *prepared, res sessionruntime.RunResult, err error)
	}{
		"cooperative sibling on cancel": {
			first: func(ctx context.Context) (toolexec.Outcome, error) {
				<-ctx.Done()
				return toolexec.Outcome{}, ctx.Err()
			},
			cancel: true, committed: true,
			check: func(t *testing.T, p *prepared, res sessionruntime.RunResult, err error) {
				requireTimedOut(t, err, context.Canceled)
				if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
					t.Fatalf("run = %+v, %v", res, err)
				}
				s := p.loaded(t, p.sid)
				calls := requestedCalls(s)[0]
				requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateCancelled))
				requireDisposition(t, s, calls[1], abandonedDisposition(session.ToolIndeterminateCancelled))
				requireDisposition(t, s, calls[2], notInvokedDisposition(session.ToolNotInvokedCancelled))
				requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), toolAbandonedText)
			},
		},
		"sibling execute error": {
			first:     func(context.Context) (toolexec.Outcome, error) { return toolexec.Outcome{}, errExecute },
			committed: true,
			check: func(t *testing.T, p *prepared, res sessionruntime.RunResult, err error) {
				requireTimedOut(t, err, errExecute)
				if res.EndReason != session.RunEndedError {
					t.Fatalf("run = %+v, %v", res, err)
				}
				s := p.loaded(t, p.sid)
				calls := requestedCalls(s)[0]
				requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateOther))
				requireDisposition(t, s, calls[1], abandonedDisposition(session.ToolIndeterminateOther))
				requireDisposition(t, s, calls[2], notInvokedDisposition(session.ToolNotInvokedOther))
				requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedError), toolAbandonedText)
			},
		},
		"sibling capture failure": {
			first: func(context.Context) (toolexec.Outcome, error) { return toolexec.Outcome{}, nil }, // invalid
			check: func(t *testing.T, p *prepared, res sessionruntime.RunResult, err error) {
				requireTimedOut(t, err, toolexec.ErrCaptureFailed)
				if res.EndReason != session.RunEndedCaptureFailed {
					t.Fatalf("run = %+v, %v", res, err)
				}
				s := p.loaded(t, p.sid)
				end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed)
				if !end.BulkToolCloseout() {
					t.Fatal("capture failure is not a bulk closeout")
				}
				requireExplanation(t, end, toolAbandonedText)
				if invs, disps := toolFacts(s); invs != 2 || disps != 0 {
					t.Fatalf("tool facts = %d, %d", invs, disps)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			obs := newObserverLog()
			zombie := newStuckCall()
			inv, _ := turns(readWave())
			exec := newClassifyingToolExec(readsParallel)
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				switch in.Invocation.CallID().RequestRelative() {
				case 1:
					<-zombie.entered
					return tc.first(ctx)
				case 2:
					zombie.wait(ctx)
					return textOutcome(session.ToolReturnSuccess, zombieOutput), nil
				default:
					return toolexec.Outcome{}, errors.New("call 3 must not run")
				}
			}
			p := newSettlementRuntime(t, inv, exec, obs, nil)
			releaseAtCleanup(t, obs, zombie.open)
			clock := p.h.commitClock

			run := startRun(t, p.rt, userRun("hello"))
			waitSignal(t, zombie.entered, "call 2 entry")
			calls := requestedCalls(p.snapshot(t))[0]
			cancelAt := clock.Now()
			if tc.cancel {
				if err := run.Cancel(); err != nil {
					t.Fatalf("Cancel() = %v", err)
				}
			}
			waitSignal(t, zombie.canceled, "call 2 cancellation")
			if tc.committed {
				awaitDisposition(t, p, calls[0])
			}
			expireSettlement(t, clock, cancelAt)

			res, err := run.Wait(context.Background())
			tc.check(t, p, res, err)
			requireWork(t, obs.await(t, false, 1), p, res.RunID, calls[1].RequestID(), calls[1],
				sessionruntime.AbandonedWorkTool, sessionruntime.AbandonSettlementTimeout, settlementTimeout)
			if exec.preparesFor(calls[2]) != 0 {
				t.Fatal("call 3 prepared after abandonment")
			}
		})
	}
}

func TestSettlementLeaseLoss(t *testing.T) {
	for _, kind := range []sessionruntime.AbandonedWorkKind{sessionruntime.AbandonedWorkModel, sessionruntime.AbandonedWorkTool} {
		setup := func(t *testing.T, obs *observerLog) (*prepared, *stuckCall) {
			zombie := newStuckCall()
			var p *prepared
			if kind == sessionruntime.AbandonedWorkModel {
				p = newSettlementRuntime(t, stuckInvoker(zombie), nil, obs, nil)
			} else {
				inv, _ := turns(twoCalls())
				p = newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
			}
			releaseAtCleanup(t, obs, zombie.open)
			return p, zombie
		}
		// requireNoCloseout checks that nothing was written after appends and
		// that the run stays active in history.
		requireNoCloseout := func(t *testing.T, p *prepared, appends int32, res sessionruntime.RunResult) {
			t.Helper()
			if p.store.appends.Load() != appends || res.EndReason != "" {
				t.Fatalf("closeout written under lost ownership: %+v", res)
			}
			if s := p.loaded(t, p.sid); countRecords(s).ended != 0 || s.ActiveRun() != res.RunID {
				t.Fatalf("records = %+v, active = %v", countRecords(s), s.ActiveRun())
			}
		}

		// Involuntary teardown drains with an already-ended context, so the
		// stuck call is abandoned at once without ErrSettlementTimeout.
		t.Run(kind.String()+" stuck during lease loss", func(t *testing.T) {
			obs := newObserverLog()
			p, zombie := setup(t, obs)
			run := startRun(t, p.rt, userRun("hello"))
			waitSignal(t, zombie.entered, "call entry")
			appends := p.store.appends.Load()
			if err := p.loseLease(); err != nil {
				t.Fatal(err)
			}
			res, err := run.Wait(context.Background())
			lostErr := errors.Is(err, context.Canceled) || errors.Is(err, resourcegroup.ErrGroupShuttingDown)
			if !lostErr || errors.Is(err, sessionruntime.ErrSettlementTimeout) || errors.Is(err, toolexec.ErrWorkAbandoned) {
				t.Fatalf("run = %+v, %v", res, err)
			}
			requireNoCloseout(t, p, appends, res)
			if w := obs.await(t, false, 1); w.Kind != kind || w.Reason != sessionruntime.AbandonShutdownDrain || w.Elapsed != 0 {
				t.Fatalf("abandoned = %+v", w)
			}
		})

		// Ownership lost after settlement timeout abandoned the call still
		// writes nothing but keeps ErrSettlementTimeout.
		t.Run(kind.String()+" lease lost after settlement timeout", func(t *testing.T) {
			obs := newObserverLog()
			var p *prepared
			// Lease loss only cancels contexts and starts teardown that never
			// waits on this callback, so it cannot deadlock the runtime.
			obs.onAbandoned = func(sessionruntime.AbandonedWork) {
				if err := p.loseLease(); err != nil {
					t.Error(err)
				}
			}
			p, zombie := setup(t, obs)
			clock := p.h.commitClock
			run := startRun(t, p.rt, userRun("hello"))
			waitSignal(t, zombie.entered, "call entry")
			appends := p.store.appends.Load()
			cancelAt := clock.Now()
			if err := run.Cancel(); err != nil {
				t.Fatalf("Cancel() = %v", err)
			}
			waitSignal(t, zombie.canceled, "call cancellation")
			expireSettlement(t, clock, cancelAt)
			res, err := run.Wait(context.Background())
			requireTimedOut(t, err, context.Canceled)
			requireNoCloseout(t, p, appends, res)
			if w := obs.await(t, false, 1); w.Kind != kind || w.Reason != sessionruntime.AbandonSettlementTimeout || w.Elapsed != settlementTimeout {
				t.Fatalf("abandoned = %+v", w)
			}
		})
	}
}

// pausedParallelRuntime starts a run whose first parallel read pauses its
// disposition commit while the second, z, stays stuck.
func pausedParallelRuntime(t *testing.T, obs *observerLog, tweak func(*sessionruntime.Config)) (*prepared, *stuckCall, *sessionruntime.Run) {
	t.Helper()
	z := newStuckCall()
	var p *prepared
	inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
	exec := newClassifyingToolExec(readsParallel)
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		if in.Invocation.CallID().RequestRelative() == 1 {
			<-z.entered
			p.store.setHook(failAppend)
			return textOutcome(session.ToolReturnSuccess, "r1"), nil
		}
		z.wait(ctx)
		return textOutcome(session.ToolReturnSuccess, zombieOutput), nil
	}
	p = newSettlementRuntime(t, inv, exec, obs, tweak)
	releaseAtCleanup(t, obs, z.open)
	run := startRun(t, p.rt, userRun("hello"))
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
	}
	return p, z, run
}

func TestSettlementPausedWork(t *testing.T) {
	t.Run("paused batch cancel then retry", func(t *testing.T) {
		obs := newObserverLog()
		p, zombie, run := pausedParallelRuntime(t, obs, nil)
		clock := p.h.commitClock
		cancelAt := clock.Now()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, zombie.canceled, "call 2 cancellation")
		expireSettlement(t, clock, cancelAt)
		calls := requestedCalls(p.snapshot(t))[0]
		requireWork(t, obs.await(t, false, 1), p, calls[1].RequestID().RunID(), calls[1].RequestID(), calls[1],
			sessionruntime.AbandonedWorkTool, sessionruntime.AbandonSettlementTimeout, settlementTimeout)

		p.store.setHook(nil)
		res, err := retryWait(t, run)
		requireTimedOut(t, err, context.Canceled)
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
			t.Fatalf("retried run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		requireDisposition(t, s, calls[0], textOutcome(session.ToolReturnSuccess, "r1"))
		requireDisposition(t, s, calls[1], abandonedDisposition(session.ToolIndeterminateCancelled))
		requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), toolAbandonedText)
	})

	t.Run("paused batch shutdown drain expires first", func(t *testing.T) {
		obs := newObserverLog()
		p, zombie, _ := pausedParallelRuntime(t, obs, nil)
		clock := p.h.commitClock
		calls := requestedCalls(p.snapshot(t))[0]
		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		cancelAt := clock.Now()
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(drainCtx) }()
		waitSignal(t, zombie.canceled, "call 2 cancellation")
		// Call 2 is waiting out its grace period when the drain ends.
		clock.WaitForDeadline(t, cancelAt.Add(settlementTimeout))
		cancelDrain()
		err := receive(t, shut)
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() = %v", err)
		}
		requireWork(t, obs.await(t, false, 1), p, calls[1].RequestID().RunID(), calls[1].RequestID(), calls[1],
			sessionruntime.AbandonedWorkTool, sessionruntime.AbandonShutdownDrain, 0)
		zombie.open()
		obs.await(t, true, 1)
		obs.requireOrdered(t)
	})

	t.Run("paused closeout keeps settlement timeout across retry", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		p := newSettlementRuntime(t, stuckInvoker(zombie), nil, obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Invoke entry")
		p.store.setHook(failAppend) // the closeout is uncertain
		cancelAt := clock.Now()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, zombie.canceled, "Invoke cancellation")
		expireSettlement(t, clock, cancelAt)
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageCloseout {
			t.Fatalf("paused = %+v, %v", paused, err)
		}
		p.store.setHook(nil)
		res, err := retryWait(t, run)
		requireTimedOut(t, err, context.Canceled)
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
			t.Fatalf("retried run = %+v, %v", res, err)
		}
		requireExplanation(t, requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCancelled), modelAbandonedText)
	})

	// External head advances stop the closeout without pausing (conflict) or
	// after an uncertain closeout is retried (accepted with a newer head).
	for name, newer := range map[string]bool{"closeout conflict": false, "closeout accepted with newer head": true} {
		t.Run(name, func(t *testing.T) {
			obs := newObserverLog()
			zombie := newStuckCall()
			p := newSettlementRuntime(t, stuckInvoker(zombie), nil, obs, nil)
			releaseAtCleanup(t, obs, zombie.open)
			clock := p.h.commitClock
			run := startRun(t, p.rt, userRun("hello"))
			waitSignal(t, zombie.entered, "Invoke entry")
			if newer {
				p.store.setHook(lostAckAppend)
			} else {
				p.commitBehind(t, p.sid)
			}
			cancelAt := clock.Now()
			if err := run.Cancel(); err != nil {
				t.Fatalf("Cancel() = %v", err)
			}
			waitSignal(t, zombie.canceled, "Invoke cancellation")
			expireSettlement(t, clock, cancelAt)
			res, err := run.Wait(context.Background())
			want := session.ErrConflict
			if newer {
				if !errors.Is(err, session.ErrAcceptanceUnknown) {
					t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
				}
				p.store.setHook(nil)
				p.commitBehind(t, p.sid)
				res, err = retryWait(t, run)
				want = session.ErrReloadRequired
			}
			requireTimedOut(t, err, want)
			if !res.ReloadRequired {
				t.Fatalf("run = %+v, %v; want ReloadRequired", res, err)
			}
			// Reload proceeds while the zombie is still blocked.
			requireReloadIdle(t, p)
		})
	}
}

func TestSettlementCloseoutLimitFallback(t *testing.T) {
	tight := func(c *sessionruntime.Config) { c.Session.Policy.PayloadLimits.MaxStringBytes = tightStringBytes }
	for name, tc := range map[string]struct {
		tweak func(*sessionruntime.Config)
		check func(t *testing.T, s session.Snapshot, res sessionruntime.RunResult)
	}{
		// Diagnostics exceed the string limit; the honest per-call closeout fits.
		"without diagnostics": {
			tweak: tight,
			check: func(t *testing.T, s session.Snapshot, res sessionruntime.RunResult) {
				calls := requestedCalls(s)[0]
				requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateCancelled))
				requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
				requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), "")
			},
		},
		// Even the diagnostic-free per-call closeout exceeds the record limit.
		"minimal bulk limit ending": {
			tweak: func(c *sessionruntime.Config) {
				tight(c)
				c.Session.Policy.MaxRecordsPerCommit = 2
			},
			check: func(t *testing.T, s session.Snapshot, res sessionruntime.RunResult) {
				end := requireEnded(t, s, res.RunID, session.RunEndedLimit)
				if !end.BulkToolCloseout() {
					t.Fatal("ending is not the minimal bulk closeout")
				}
				requireExplanation(t, end, "")
				if c := countRecords(s); c.dispositions != 0 {
					t.Fatalf("records = %+v", c)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			obs := newObserverLog()
			zombie := newStuckCall()
			inv, _ := turns(twoCalls())
			p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, tc.tweak)
			releaseAtCleanup(t, obs, zombie.open)
			clock := p.h.commitClock
			// RunInput{} keeps the request commit within two records.
			run := startRun(t, p.rt, sessionruntime.RunInput{})
			waitSignal(t, zombie.entered, "Execute entry")
			cancelAt := clock.Now()
			if err := run.Cancel(); err != nil {
				t.Fatalf("Cancel() = %v", err)
			}
			waitSignal(t, zombie.canceled, "Execute cancellation")
			expireSettlement(t, clock, cancelAt)
			res, err := run.Wait(context.Background())
			requireTimedOut(t, err, context.Canceled)
			if !res.CloseoutCommit.Accepted {
				t.Fatalf("run = %+v, %v", res, err)
			}
			tc.check(t, p.loaded(t, p.sid), res)
		})
	}

	t.Run("bulk closeout strips explanation", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		inv, _ := turns(readWave())
		exec := newClassifyingToolExec(readsParallel)
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if in.Invocation.CallID().RequestRelative() == 1 {
				<-zombie.entered
				return toolexec.Outcome{}, nil // invalid -> ErrCaptureFailed
			}
			zombie.wait(ctx)
			return textOutcome(session.ToolReturnSuccess, zombieOutput), nil
		}
		p := newSettlementRuntime(t, inv, exec, obs, tight)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "call 2 entry")
		cancelAt := clock.Now()
		waitSignal(t, zombie.canceled, "call 2 cancellation")
		expireSettlement(t, clock, cancelAt)
		res, err := run.Wait(context.Background())
		requireTimedOut(t, err, toolexec.ErrCaptureFailed)
		end := requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCaptureFailed)
		if !end.BulkToolCloseout() {
			t.Fatal("capture failure is not a bulk closeout")
		}
		requireExplanation(t, end, "")
	})
}

func TestSettlementObserver(t *testing.T) {
	t.Run("fires without subscribers in order", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		inv, _ := turns(twoCalls())
		p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Execute entry")
		cancelAt := clock.Now()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, zombie.canceled, "Execute cancellation")
		expireSettlement(t, clock, cancelAt)
		if _, err := run.Wait(context.Background()); !errors.Is(err, sessionruntime.ErrSettlementTimeout) {
			t.Fatalf("Wait() = %v", err)
		}
		clock.Advance(90 * time.Second)
		zombie.open()
		obs.await(t, true, 1)
		got := obs.all()
		if len(got) != 2 || got[0].exited || !got[1].exited || !sameWork(got[0].work, got[1].work) ||
			got[0].work.Elapsed != settlementTimeout || got[1].work.Elapsed != settlementTimeout+90*time.Second {
			t.Fatalf("Observer callbacks = %+v", got)
		}
	})

	t.Run("drain callbacks fire after Shutdown returned", func(t *testing.T) {
		obs := newObserverLog()
		var clock *heldClock
		p, zombie, _ := pausedParallelRuntime(t, obs, func(c *sessionruntime.Config) {
			if clock == nil {
				clock = &heldClock{fakeClock: c.Clock.(*fakeClock)}
			}
			c.Clock = clock
		})
		// Pin call 2's settlement before it can observe its cancellation.
		hold := make(chan struct{})
		var holdOnce sync.Once
		unhold := func() { holdOnce.Do(func() { clock.hold.Store(nil); close(hold) }) }
		clock.hold.Store(&hold)
		releaseAtCleanup(t, obs, unhold)

		if err := p.rt.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) {
			t.Fatalf("Shutdown() = %v, want ErrUnresolvedWork", err)
		}
		if got := obs.all(); len(got) != 0 {
			t.Fatalf("Observer callbacks before Shutdown returned = %+v", got)
		}
		waitSignal(t, zombie.canceled, "call 2 cancellation")
		unhold()
		if w := obs.await(t, false, 1); w.Reason != sessionruntime.AbandonShutdownDrain || w.Kind != sessionruntime.AbandonedWorkTool {
			t.Fatalf("abandoned = %+v", w)
		}
		zombie.open()
		obs.await(t, true, 1)
		obs.requireOrdered(t)
	})
}

func TestSettlementShutdownRace(t *testing.T) {
	// Settlement timeout fires before the drain context ends.
	for name, exitsInTime := range map[string]bool{"zombie exits within drain": true, "zombie outlives drain": false} {
		t.Run(name, func(t *testing.T) {
			obs := newObserverLog()
			zombie := newStuckCall()
			inv, _ := turns(twoCalls())
			p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
			releaseAtCleanup(t, obs, zombie.open)
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			clock := p.h.commitClock
			run := startRun(t, p.rt, userRun("hello"))
			waitSignal(t, zombie.entered, "Execute entry")
			drainCtx, cancelDrain := context.WithCancel(context.Background())
			defer cancelDrain()
			cancelAt := clock.Now()
			shut := make(chan error, 1)
			go func() { shut <- p.rt.Shutdown(drainCtx) }()
			waitSignal(t, zombie.canceled, "Execute cancellation")
			expireSettlement(t, clock, cancelAt)

			res, err := run.Wait(context.Background())
			requireTimedOut(t, err)
			if !shutdownErr(err) || res.EndReason != session.RunEndedInterrupted {
				t.Fatalf("run = %+v, %v", res, err)
			}
			requireCausalOrder(t, eventsThroughRunEnded(t, sub),
				sessionruntime.EventCommitted, sessionruntime.EventRunEnded)
			s := p.loaded(t, p.sid)
			calls := requestedCalls(s)[0]
			requireDisposition(t, s, calls[0], abandonedDisposition(session.ToolIndeterminateExecutorLost))
			requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedInterrupted))
			requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedInterrupted), toolAbandonedText)
			select {
			case err := <-shut:
				t.Fatalf("Shutdown() = %v while abandoned work still runs", err)
			default:
			}

			if exitsInTime {
				zombie.open()
				obs.await(t, true, 1)
				if err := receive(t, shut); err != nil {
					t.Fatalf("Shutdown() = %v, want nil", err)
				}
				return
			}
			cancelDrain()
			if err := receive(t, shut); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
				t.Fatalf("Shutdown() = %v", err)
			}
			zombie.open()
			obs.await(t, true, 1)
			obs.requireOrdered(t)
		})
	}

	t.Run("drain ends before settlement timeout", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		inv, _ := turns(twoCalls())
		p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Execute entry")
		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		cancelAt := clock.Now()
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(drainCtx) }()
		waitSignal(t, zombie.canceled, "Execute cancellation")
		clock.WaitForDeadline(t, cancelAt.Add(settlementTimeout))
		cancelDrain()

		// Once the drain ends, no closeout commit starts, so the run stops
		// done with ErrGroupShuttingDown and no CloseoutCommit or EndReason.
		res, err := run.Wait(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) ||
			errors.Is(err, session.ErrAcceptanceUnknown) ||
			errors.Is(err, sessionruntime.ErrSettlementTimeout) ||
			errors.Is(err, toolexec.ErrWorkAbandoned) ||
			res.CloseoutCommit != (session.CommitResult{}) ||
			res.EndReason != "" {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStateDone {
			t.Fatalf("Status = %+v, want RunStateDone", st)
		}
		if err := receive(t, shut); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() = %v", err)
		}
		s := p.loaded(t, p.sid)
		if s.ActiveRun() != res.RunID {
			t.Fatalf("ActiveRun() = %v, want %v (no closeout after drain expiry)", s.ActiveRun(), res.RunID)
		}
		calls := requestedCalls(s)[0]
		requireWork(t, obs.await(t, false, 1), p, calls[0].RequestID().RunID(), calls[0].RequestID(), calls[0],
			sessionruntime.AbandonedWorkTool, sessionruntime.AbandonShutdownDrain, 0)
		zombie.open()
		obs.await(t, true, 1)
	})

	t.Run("drain ends before model settlement timeout", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		p := newSettlementRuntime(t, stuckInvoker(zombie), nil, obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Invoke entry")
		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		cancelAt := clock.Now()
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(drainCtx) }()
		waitSignal(t, zombie.canceled, "Invoke cancellation")
		clock.WaitForDeadline(t, cancelAt.Add(settlementTimeout))
		cancelDrain()

		res, err := run.Wait(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) ||
			errors.Is(err, session.ErrAcceptanceUnknown) ||
			errors.Is(err, sessionruntime.ErrSettlementTimeout) ||
			res.CloseoutCommit != (session.CommitResult{}) ||
			res.EndReason != "" {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStateDone {
			t.Fatalf("Status = %+v, want RunStateDone", st)
		}
		if err := receive(t, shut); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() = %v", err)
		}
		s := p.loaded(t, p.sid)
		if s.ActiveRun() != res.RunID {
			t.Fatalf("ActiveRun() = %v, want %v (no closeout after drain expiry)", s.ActiveRun(), res.RunID)
		}
		requireWork(t, obs.await(t, false, 1), p, res.RunID, res.RequestID, session.RequestedCallID{},
			sessionruntime.AbandonedWorkModel, sessionruntime.AbandonShutdownDrain, 0)
		zombie.open()
		obs.await(t, true, 1)
	})

	t.Run("cancel then drain ends before settlement timeout", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		inv, _ := turns(twoCalls())
		p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Execute entry")
		cancelAt := clock.Now()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, zombie.canceled, "Execute cancellation")
		clock.WaitForDeadline(t, cancelAt.Add(settlementTimeout))

		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(drainCtx) }()
		if err := awaitClosing(p.rt); err != nil {
			t.Fatal(err)
		}
		cancelDrain()

		res, err := run.Wait(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) ||
			errors.Is(err, session.ErrAcceptanceUnknown) ||
			errors.Is(err, sessionruntime.ErrSettlementTimeout) ||
			errors.Is(err, toolexec.ErrWorkAbandoned) ||
			res.CloseoutCommit != (session.CommitResult{}) ||
			res.EndReason != "" {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStateDone {
			t.Fatalf("Status = %+v, want RunStateDone", st)
		}
		if err := receive(t, shut); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() = %v", err)
		}
		s := p.loaded(t, p.sid)
		if s.ActiveRun() != res.RunID {
			t.Fatalf("ActiveRun() = %v, want %v (no closeout after drain expiry)", s.ActiveRun(), res.RunID)
		}
		calls := requestedCalls(s)[0]
		requireWork(t, obs.await(t, false, 1), p, calls[0].RequestID().RunID(), calls[0].RequestID(), calls[0],
			sessionruntime.AbandonedWorkTool, sessionruntime.AbandonShutdownDrain, 0)
		zombie.open()
		obs.await(t, true, 1)
	})

	t.Run("already-expired Shutdown does not start closeout commit", func(t *testing.T) {
		entered := make(chan struct{})
		inv := invokeFunc(func(ctx context.Context, _ modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
			close(entered)
			<-ctx.Done()
			return modelexec.Outcome{}, ctx.Err()
		})
		p := newPrepared(t, inv, nil)
		baseLog := len(p.store.appendLog())
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, entered, "Invoke entry")

		if err := p.rt.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(canceled) = %v; want ErrUnresolvedWork + Canceled", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) ||
			errors.Is(err, session.ErrAcceptanceUnknown) ||
			res.CloseoutCommit != (session.CommitResult{}) ||
			res.EndReason != "" {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStateDone {
			t.Fatalf("Status = %+v, want RunStateDone", st)
		}
		s := p.loaded(t, p.sid)
		if s.ActiveRun() != res.RunID {
			t.Fatalf("ActiveRun() = %v, want %v (no closeout after expired Shutdown)", s.ActiveRun(), res.RunID)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 1 {
			t.Fatalf("append count = %d; want 1 (request commit only, no closeout)", got)
		}
	})

	t.Run("idle runtime with live zombie", func(t *testing.T) {
		obs := newObserverLog()
		zombie := newStuckCall()
		inv, _ := turns(twoCalls())
		p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, nil)
		releaseAtCleanup(t, obs, zombie.open)
		clock := p.h.commitClock
		run := startRun(t, p.rt, userRun("hello"))
		waitSignal(t, zombie.entered, "Execute entry")
		cancelAt := clock.Now()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, zombie.canceled, "Execute cancellation")
		expireSettlement(t, clock, cancelAt)
		if _, err := run.Wait(context.Background()); !cancelledErr(err) || !errors.Is(err, sessionruntime.ErrSettlementTimeout) {
			t.Fatalf("Wait() = %v", err)
		}
		mustIdle(t, p.rt)

		drainCtx, cancelDrain := context.WithCancel(context.Background())
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(drainCtx) }()
		if err := awaitClosing(p.rt); err != nil {
			t.Fatal(err)
		}
		cancelDrain()
		if err := receive(t, shut); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() with live zombie = %v", err)
		}

		go func() { shut <- p.rt.Shutdown(context.Background()) }()
		zombie.open()
		obs.await(t, true, 1)
		if err := receive(t, shut); err != nil {
			t.Fatalf("second Shutdown() = %v, want nil", err)
		}
	})
}

func TestSettlementParallelWaveAbandonsEachCall(t *testing.T) {
	obs := newObserverLog()
	z1, z2 := newStuckCall(), newStuckCall()
	inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
	exec := newClassifyingToolExec(readsParallel)
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		z := z1
		if in.Invocation.CallID().RequestRelative() == 2 {
			z = z2
		}
		z.wait(ctx)
		return textOutcome(session.ToolReturnSuccess, zombieOutput), nil
	}
	p := newSettlementRuntime(t, inv, exec, obs, nil)
	releaseAtCleanup(t, obs, z1.open, z2.open)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	clock := p.h.commitClock

	run := startRun(t, p.rt, userRun("hello"))
	waitSignal(t, z1.entered, "call 1 entry")
	waitSignal(t, z2.entered, "call 2 entry")
	cancelAt := clock.Now()
	if err := run.Cancel(); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	waitSignal(t, z1.canceled, "call 1 cancellation")
	waitSignal(t, z2.canceled, "call 2 cancellation")
	clock.WaitForDeadlines(t, cancelAt.Add(settlementTimeout), 2)
	clock.Advance(settlementTimeout)

	res, err := run.Wait(context.Background())
	requireTimedOut(t, err, context.Canceled)
	if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	calls := requestedCalls(s)[0]
	for _, c := range calls {
		requireDisposition(t, s, c, abandonedDisposition(session.ToolIndeterminateCancelled))
	}
	requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), toolAbandonedText)

	// One EventWorkAbandoned and one OnWorkAbandoned per call, each published
	// before the closeout commit.
	evs := eventsThroughRunEnded(t, sub)
	closeout := -1
	for i, ev := range evs {
		if ev.Kind == sessionruntime.EventCommitted {
			closeout = i
		}
	}
	counts := map[session.RequestedCallID]int{}
	for i, ev := range evs {
		if ev.Kind != sessionruntime.EventWorkAbandoned {
			continue
		}
		if i > closeout {
			t.Fatalf("EventWorkAbandoned after the closeout commit in %v", kindsOf(evs))
		}
		counts[ev.WorkAbandoned.Work.CallID]++
	}
	if len(counts) != 2 || counts[calls[0]] != 1 || counts[calls[1]] != 1 {
		t.Fatalf("EventWorkAbandoned counts = %v, want 1 each for %v", counts, calls)
	}
	for n := 1; n <= 2; n++ {
		w := obs.await(t, false, n)
		requireWork(t, w, p, res.RunID, w.CallID.RequestID(), w.CallID,
			sessionruntime.AbandonedWorkTool, sessionruntime.AbandonSettlementTimeout, settlementTimeout)
	}

	// Shutdown waits for every abandoned call, not just the first to exit.
	z1.open()
	obs.await(t, true, 1)
	if err := p.rt.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() with call 2 live = %v", err)
	}
	shut := make(chan error, 1)
	go func() { shut <- p.rt.Shutdown(context.Background()) }()
	z2.open()
	obs.await(t, true, 2)
	if err := receive(t, shut); err != nil {
		t.Fatalf("second Shutdown() = %v, want nil", err)
	}
	if got := len(obs.all()); got != 4 {
		t.Fatalf("observer events = %d, want 4 (2 abandoned + 2 exited)", got)
	}
	obs.requireOrdered(t)
}

// collidingClock is a fakeClock whose settlement-deadline Wait releases the
// stuck call and reports the deadline reached only after the call's return
// canceled the wait, so deadline expiry and the return collide.
type collidingClock struct {
	*fakeClock
	deadline time.Time
	release  func()
	collided chan struct{}
}

func (c *collidingClock) Wait(ctx context.Context, until time.Time) error {
	if !until.Equal(c.deadline) {
		return c.fakeClock.Wait(ctx, until)
	}
	c.release()
	select {
	case <-ctx.Done():
		close(c.collided)
	case <-time.After(testTimeout):
	}
	return nil
}

func TestSettlementFinishWinsDeadlineCollision(t *testing.T) {
	obs := newObserverLog()
	zombie := newStuckCall()
	inv, _ := turns(twoCalls())
	var clock *collidingClock
	p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, func(c *sessionruntime.Config) {
		if clock == nil {
			fc := c.Clock.(*fakeClock)
			// The test never advances this clock, so every cancellation
			// observed during the run arms this deadline.
			clock = &collidingClock{fakeClock: fc, deadline: fc.Now().Add(settlementTimeout), release: zombie.open, collided: make(chan struct{})}
		}
		c.Clock = clock
	})
	releaseAtCleanup(t, obs, zombie.open)
	run := startRun(t, p.rt, userRun("hello"))
	waitSignal(t, zombie.entered, "Execute entry")
	if err := run.Cancel(); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	waitSignal(t, clock.collided, "deadline collision")

	res, err := run.Wait(context.Background())
	if !cancelledErr(err) || errors.Is(err, sessionruntime.ErrSettlementTimeout) || errors.Is(err, toolexec.ErrWorkAbandoned) ||
		res.EndReason != session.RunEndedCancelled || !res.CloseoutCommit.Accepted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if got := obs.all(); len(got) != 0 {
		t.Fatalf("Observer callbacks = %+v, want none", got)
	}
	s := p.loaded(t, p.sid)
	requireDisposition(t, s, requestedCalls(s)[0][0], textOutcome(session.ToolReturnSuccess, zombieOutput))
	requireExplanation(t, requireEnded(t, s, res.RunID, session.RunEndedCancelled), "")
	if err := p.rt.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v, want nil", err)
	}
}

// skewClock is a fakeClock whose Now runs back behind it by back.
type skewClock struct {
	*fakeClock
	back atomic.Int64 // time.Duration
}

func (c *skewClock) Now() time.Time {
	return c.fakeClock.Now().Add(-time.Duration(c.back.Load()))
}

func TestSettlementElapsedNeverNegative(t *testing.T) {
	obs := newObserverLog()
	zombie := newStuckCall()
	inv, _ := turns(twoCalls())
	var clock *skewClock
	// Undo the skew before the closeout commit, whose attempt timeout reads
	// the same clock.
	obs.onAbandoned = func(sessionruntime.AbandonedWork) { clock.back.Store(0) }
	p := newSettlementRuntime(t, inv, stuckExec(zombie), obs, func(c *sessionruntime.Config) {
		if clock == nil {
			clock = &skewClock{fakeClock: c.Clock.(*fakeClock)}
		}
		c.Clock = clock
	})
	releaseAtCleanup(t, obs, zombie.open)
	run := startRun(t, p.rt, userRun("hello"))
	waitSignal(t, zombie.entered, "Execute entry")
	cancelAt := clock.Now()
	if err := run.Cancel(); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	waitSignal(t, zombie.canceled, "Execute cancellation")
	clock.WaitForDeadline(t, cancelAt.Add(settlementTimeout))
	// Now jumps back before cancelAt as the deadline is reached.
	clock.back.Store(int64(2 * settlementTimeout))
	clock.Advance(settlementTimeout)

	if _, err := run.Wait(context.Background()); !cancelledErr(err) || !errors.Is(err, sessionruntime.ErrSettlementTimeout) {
		t.Fatalf("Wait() = %v", err)
	}
	if w := obs.await(t, false, 1); w.Elapsed != 0 {
		t.Fatalf("abandoned Elapsed = %v, want 0", w.Elapsed)
	}
	clock.back.Store(int64(2 * settlementTimeout))
	zombie.open()
	if w := obs.await(t, true, 1); w.Elapsed != 0 {
		t.Fatalf("exited Elapsed = %v, want 0", w.Elapsed)
	}
	clock.back.Store(0)
}
