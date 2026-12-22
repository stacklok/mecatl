package toolexec_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// These tests hold one History append at a deterministic barrier and prove
// that cancellation signaling and collection of already-admitted work stay
// responsive while storage waits, without implying acceptance or authorizing
// dependent work. Create every latch and held append after the fixture so its
// cleanup release runs before the fixture's Manager.Shutdown.

// latch is a test-owned barrier released at most once. newLatch registers the
// release as a cleanup so a failing test never strands a blocked goroutine.
type latch struct {
	ch   chan struct{}
	once sync.Once
}

func newLatch(t *testing.T) *latch {
	l := &latch{ch: make(chan struct{})}
	t.Cleanup(l.release)
	return l
}

func (l *latch) release() { l.once.Do(func() { close(l.ch) }) }

// heldMode selects whether a held append writes before or after its barrier.
type heldMode int

const (
	// holdThenWrite appends only when released; an attempt that ends first
	// fails before write.
	holdThenWrite heldMode = iota
	// writeThenHold appends on entry; an attempt that ends before release
	// loses the acknowledgement of an accepted write.
	writeThenHold
)

func (m heldMode) String() string {
	if m == writeThenHold {
		return "lost ack"
	}
	return "failed before write"
}

// heldAppend holds the first append it intercepts until released or until
// the attempt context ends (reporting that context's error); later appends
// pass through.
type heldAppend struct {
	*latch
	mode    heldMode
	entered chan struct{}
	fired   atomic.Bool
}

func newHeldAppend(t *testing.T, mode heldMode) *heldAppend {
	return &heldAppend{latch: newLatch(t), mode: mode, entered: make(chan struct{})}
}

func (h *heldAppend) hook(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error) {
	if !h.fired.CompareAndSwap(false, true) {
		return next()
	}
	var obs history.Observation
	if h.mode == writeThenHold {
		var err error
		if obs, err = next(); err != nil {
			return obs, err
		}
	}
	close(h.entered)
	select {
	case <-h.ch:
		if h.mode == writeThenHold {
			return obs, nil
		}
		return next()
	case <-ctx.Done():
		return history.Observation{}, ctx.Err()
	}
}

// expireCommit waits until the in-flight commit attempt waits on its
// CommitTimeout, then advances the gate clock past it.
func (f *fixture) expireCommit(t *testing.T) {
	t.Helper()
	deadline := f.gateClock.Now().Add(commitTimeout)
	if err := f.gateClock.waitForDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	f.gateClock.Advance(commitTimeout)
}

type batchOutcome struct {
	res toolexec.BatchResult
	err error
}

// goBatch runs fn off the test goroutine.
func goBatch(fn func() (toolexec.BatchResult, error)) <-chan batchOutcome {
	ch := make(chan batchOutcome, 1)
	go func() {
		res, err := fn()
		ch <- batchOutcome{res, err}
	}()
	return ch
}

func recvBatch(t *testing.T, ch <-chan batchOutcome, desc string) batchOutcome {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", desc)
		return batchOutcome{}
	}
}

// promptly runs fn off the test goroutine and fails unless it returns, proving
// fn does not wait for the held append.
func promptly(t *testing.T, desc string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	waitCh(t, done, desc)
}

// heldSnapshot reads the gate's accepted Snapshot without waiting for storage.
func heldSnapshot(t *testing.T, f *fixture) session.Snapshot {
	t.Helper()
	var snap session.Snapshot
	var err error
	promptly(t, "Gate.Snapshot during held append", func() { snap, err = f.gate.Snapshot() })
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	return snap
}

// requireGateRefuses checks that competing Commit and Admit fail fast with want.
func requireGateRefuses(t *testing.T, f *fixture, want error) {
	t.Helper()
	promptly(t, "competing Commit and Admit", func() {
		if _, err := f.gate.Commit(func(*session.SessionCommit) error { return nil }); !errors.Is(err, want) {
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

// classifyByName runs "read" calls in parallel and everything else serially.
func classifyByName(in toolexec.ClassifyInput) toolexec.Concurrency {
	if in.Call.Name() == "read" {
		return toolexec.ConcurrencyParallelRead
	}
	return toolexec.ConcurrencySerial
}

func invocationFor(in toolexec.PrepareInput) toolexec.Preparation {
	return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}
}

// callRecords counts accepted tool facts for calls, ignoring the fixture's
// earlier settled run.
func callRecords(s session.Snapshot, calls []session.RequestedCallID) (invocations, dispositions int) {
	for r := range s.Records() {
		if v, ok := r.ToolInvocation(); ok && slices.Contains(calls, v.CallID()) {
			invocations++
		}
		if v, ok := r.ToolDisposition(); ok && slices.Contains(calls, v.CallID()) {
			dispositions++
		}
	}
	return invocations, dispositions
}

func newTestBatch(t *testing.T, f *fixture, exec toolexec.Executor) *toolexec.Batch {
	t.Helper()
	b, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBatchCancelDuringHeldInvocationAppend(t *testing.T) {
	for _, clean := range []bool{false, true} {
		name := "sibling canceled mid-execution"
		if clean {
			name = "sibling returned before cancel"
		}
		t.Run(name, func(t *testing.T) {
			f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
			r1, r2 := f.calls[0], f.calls[1]
			held := newHeldAppend(t, holdThenWrite)
			finishR1 := newLatch(t)
			r1Entered, r1Exited := make(chan struct{}), make(chan struct{})
			var r1Ctx context.Context
			opCtx, cancel := context.WithCancel(context.Background())
			defer cancel()

			exec := newBatchExecutor()
			exec.classify = classifyByName
			exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				if in.Call.ID() == r2 {
					<-r1Entered
					f.backend.setHook(held.hook)
				}
				return invocationFor(in), nil
			}
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				if in.Invocation.CallID() != r1 {
					return toolexec.Outcome{}, errors.New("R2 must not execute after cancel")
				}
				r1Ctx = ctx
				defer close(r1Exited)
				close(r1Entered)
				if clean {
					<-finishR1.ch
					return returned(session.ToolReturnSuccess, "r1"), nil
				}
				<-ctx.Done()
				return toolexec.Outcome{}, ctx.Err()
			}

			batch := newTestBatch(t, f, exec)
			done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(opCtx) })
			waitCh(t, held.entered, "R2 invocation append")
			if clean {
				finishR1.release()
				waitCh(t, r1Exited, "R1 exit while R2's invocation append is held")
				waitCh(t, r1Ctx.Done(), "R1 Admission release")
			}
			promptly(t, "opCtx cancel", cancel)
			if !clean {
				waitCh(t, r1Exited, "R1 observes opCtx cancel before R2's invocation append is released")
			}
			if _, ok := invocationOf(heldSnapshot(t, f), r2); ok {
				t.Fatal("held R2 invocation visible before acceptance")
			}

			held.release()
			got := recvBatch(t, done, "Batch.Execute")
			if !errors.Is(got.err, context.Canceled) || got.res.Settled != 2 || len(got.res.UnsettledInvoked) != 0 || len(got.res.UnsettledUninvoked) != 0 {
				t.Fatalf("Execute() = %+v, %v; want Settled=2, context.Canceled", got.res, got.err)
			}
			if exec.executeCount(r2) != 0 {
				t.Fatalf("R2 executed %d times after cancel won admission", exec.executeCount(r2))
			}
			snaps := f.both(t)
			if _, ok := invocationOf(snaps[1], r2); !ok {
				t.Fatal("R2 invocation not accepted after release")
			}
			requireDisposition(t, snaps, r2, notInvoked(session.ToolNotInvokedInterrupted))
			if clean {
				requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
			} else {
				requireDisposition(t, snaps, r1, indeterminate(session.ToolIndeterminateExecutorLost))
			}
		})
	}
}

func TestBatchCancelDuringHeldDispositionAppend(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	r1, r2 := f.calls[0], f.calls[1]
	held := newHeldAppend(t, holdThenWrite)
	r2Entered, r2Exited := make(chan struct{}), make(chan struct{})
	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			<-r2Entered
			f.backend.setHook(held.hook) // the next append is R1's disposition
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			defer close(r2Exited)
			close(r2Entered)
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch := newTestBatch(t, f, exec)
	done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(opCtx) })
	waitCh(t, held.entered, "R1 disposition append")
	promptly(t, "opCtx cancel", cancel)
	waitCh(t, r2Exited, "R2 observes opCtx cancel before R1's disposition append is released")
	if _, ok := dispositionOf(heldSnapshot(t, f), r1); ok {
		t.Fatal("held R1 disposition visible before acceptance")
	}

	held.release()
	got := recvBatch(t, done, "Batch.Execute")
	if !errors.Is(got.err, context.Canceled) || got.res.Settled != 2 {
		t.Fatalf("Execute() = %+v, %v; want Settled=2, context.Canceled", got.res, got.err)
	}
	snaps := f.both(t)
	requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
	requireDisposition(t, snaps, r2, indeterminate(session.ToolIndeterminateExecutorLost))
}

func TestCallCancelDuringHeldInvocationAppend(t *testing.T) {
	f := newFixture(t)
	held := newHeldAppend(t, holdThenWrite)
	f.backend.setHook(held.hook) // Prepare appends nothing, so this holds the invocation
	exec := &executor{}
	c := newCall(t, f, exec, stepInput(f.calls[0]))
	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type callOutcome struct {
		res toolexec.Result
		err error
	}
	done := make(chan callOutcome, 1)
	go func() {
		res, err := c.Execute(opCtx)
		done <- callOutcome{res, err}
	}()
	waitCh(t, held.entered, "invocation append")
	promptly(t, "opCtx cancel", cancel)
	held.release()
	var got callOutcome
	select {
	case got = <-done:
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for Call.Execute")
	}
	if !errors.Is(got.err, context.Canceled) || got.res.Invoked || !got.res.InvocationCommit.Accepted || exec.prepares != 1 || exec.executes != 0 {
		t.Fatalf("Execute() = %+v, %v (prepares %d, executes %d)", got.res, got.err, exec.prepares, exec.executes)
	}
	requireDisposition(t, f.both(t), f.calls[0], notInvoked(session.ToolNotInvokedInterrupted))
}

func TestBatchCollectsSiblingOutcomeWhileAppendHeld(t *testing.T) {
	for _, holdDisposition := range []bool{true, false} {
		for _, pause := range []bool{false, true} {
			name := "R2 invocation held"
			if holdDisposition {
				name = "R1 disposition held"
			}
			if pause {
				name += " then paused by commit timeout"
			} else {
				name += " then released"
			}
			t.Run(name, func(t *testing.T) { testCollectWhileHeld(t, holdDisposition, pause) })
		}
	}
}

// testCollectWhileHeld holds R1's disposition (collecting R2) or R2's
// invocation (collecting R1) in [R1, R2, M3] and resolves the held append by
// release or by CommitTimeout followed by RetryCommit.
func testCollectWhileHeld(t *testing.T, holdDisposition, pause bool) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	held := newHeldAppend(t, holdThenWrite)
	finish := newLatch(t)
	collectedEntered, collectedExited := make(chan struct{}), make(chan struct{})
	var collectedCtx context.Context
	collected, text, wantAppends := r1, "r1", int32(2) // R1 and R2 invocations
	if holdDisposition {
		collected, text, wantAppends = r2, "r2", 3 // plus R1's disposition
	}

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		if !holdDisposition && in.Call.ID() == r2 {
			<-collectedEntered
			f.backend.setHook(held.hook)
		}
		return invocationFor(in), nil
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch id := in.Invocation.CallID(); {
		case id == collected:
			collectedCtx = ctx
			defer close(collectedExited)
			close(collectedEntered)
			<-finish.ch
			return returned(session.ToolReturnSuccess, text), nil
		case holdDisposition && id == r1:
			<-collectedEntered
			f.backend.setHook(held.hook) // the next append is R1's disposition
			return returned(session.ToolReturnSuccess, "r1"), nil
		default:
			return returned(session.ToolReturnSuccess, "ok"), nil
		}
	}

	batch := newTestBatch(t, f, exec)
	done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(context.Background()) })
	waitCh(t, held.entered, "held append")
	if got := f.backend.appends.Load(); got != wantAppends {
		t.Fatalf("appends at hold = %d, want %d", got, wantAppends)
	}

	// The admitted sibling finishes, releases its Admission, and hands off its
	// outcome while storage still waits.
	finish.release()
	waitCh(t, collectedExited, "collected sibling exits Execute")
	waitCh(t, collectedCtx.Done(), "collected sibling releases its Admission")

	snap := heldSnapshot(t, f)
	if _, ok := dispositionOf(snap, collected); ok {
		t.Fatal("collected outcome visible in Snapshot before its commit")
	}
	if !holdDisposition {
		if _, ok := invocationOf(snap, r2); ok {
			t.Fatal("held R2 invocation visible before acceptance")
		}
	}
	if got := f.backend.appends.Load(); got != wantAppends {
		t.Fatalf("appends while held = %d, want %d (a second append started)", got, wantAppends)
	}
	if exec.prepareCount(m3) != 0 || exec.executeCount(m3) != 0 {
		t.Fatalf("dependent M3 advanced while held: prepare=%d execute=%d", exec.prepareCount(m3), exec.executeCount(m3))
	}

	var got batchOutcome
	if !pause {
		held.release()
		got = recvBatch(t, done, "Batch.Execute")
	} else {
		f.expireCommit(t)
		paused := recvBatch(t, done, "paused Batch.Execute")
		wantInvoked := []session.RequestedCallID{r1}
		wantUninvoked := []session.RequestedCallID{r2, m3}
		if holdDisposition {
			wantInvoked, wantUninvoked = []session.RequestedCallID{r1, r2}, []session.RequestedCallID{m3}
		}
		if !errors.Is(paused.err, session.ErrAcceptanceUnknown) || paused.res.LastCommit.Proposal == (history.CommitRef{}) || paused.res.Settled != 0 ||
			!slices.Equal(paused.res.UnsettledInvoked, wantInvoked) || !slices.Equal(paused.res.UnsettledUninvoked, wantUninvoked) {
			t.Fatalf("paused Execute() = %+v, %v; want ErrAcceptanceUnknown, invoked %v, uninvoked %v", paused.res, paused.err, wantInvoked, wantUninvoked)
		}
		if _, ok := dispositionOf(f.snapshot(t), collected); ok {
			t.Fatal("collected outcome visible in Snapshot while paused")
		}
		if exec.prepareCount(m3) != 0 || exec.executeCount(m3) != 0 {
			t.Fatalf("dependent M3 advanced while paused: prepare=%d execute=%d", exec.prepareCount(m3), exec.executeCount(m3))
		}
		requireGateRefuses(t, f, sessiongate.ErrPendingCommit)
		res, err := batch.RetryCommit(context.Background())
		got = batchOutcome{res, err}
	}
	if got.err != nil || got.res.Settled != 3 || len(got.res.UnsettledInvoked) != 0 || len(got.res.UnsettledUninvoked) != 0 {
		t.Fatalf("final result = %+v, %v; want Settled=3", got.res, got.err)
	}
	for _, id := range f.calls {
		if exec.prepareCount(id) != 1 || exec.executeCount(id) != 1 {
			t.Errorf("call %v prepare=%d execute=%d, want 1/1", id, exec.prepareCount(id), exec.executeCount(id))
		}
	}
	requireDisposition(t, f.both(t), collected, returned(session.ToolReturnSuccess, text))
}

func TestBatchCommitTimeoutDuringHeldAppendKeepsProposal(t *testing.T) {
	for _, holdDisposition := range []bool{false, true} {
		for _, mode := range []heldMode{holdThenWrite, writeThenHold} {
			name := "invocation " + mode.String()
			if holdDisposition {
				name = "disposition " + mode.String()
			}
			t.Run(name, func(t *testing.T) {
				f := newBatchFixture(t, []callSpec{{name: "write"}, {name: "write"}})
				m1, m2 := f.calls[0], f.calls[1]
				held := newHeldAppend(t, mode)
				exec := newBatchExecutor()
				if holdDisposition {
					exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
						if in.Invocation.CallID() == m1 {
							f.backend.setHook(held.hook) // the next append is M1's disposition
						}
						return returned(session.ToolReturnSuccess, "ok"), nil
					}
				} else {
					f.backend.setHook(held.hook) // M1's invocation is the batch's first append
				}

				batch := newTestBatch(t, f, exec)
				done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(context.Background()) })
				waitCh(t, held.entered, "held append")
				requireGateRefuses(t, f, sessiongate.ErrBusy)

				f.expireCommit(t)
				paused := recvBatch(t, done, "paused Batch.Execute")
				proposal := paused.res.LastCommit.Proposal
				if !errors.Is(paused.err, session.ErrAcceptanceUnknown) || !errors.Is(paused.err, context.DeadlineExceeded) ||
					proposal == (history.CommitRef{}) || paused.res.LastCommit.Accepted {
					t.Fatalf("paused Execute() = %+v, %v; want ErrAcceptanceUnknown with a proposal", paused.res, paused.err)
				}
				refs := f.backend.proposals()
				if refs[len(refs)-1] != proposal {
					t.Fatalf("held append proposal = %v, want %v", refs[len(refs)-1], proposal)
				}
				requireGateRefuses(t, f, sessiongate.ErrPendingCommit)
				wantM1Executes := 0
				if holdDisposition {
					wantM1Executes = 1
				}
				if exec.executeCount(m1) != wantM1Executes || exec.prepareCount(m2) != 0 {
					t.Fatalf("work advanced while paused: m1 execute=%d m2 prepare=%d", exec.executeCount(m1), exec.prepareCount(m2))
				}

				retryAt := len(refs)
				res, err := batch.RetryCommit(context.Background())
				if err != nil || res.Settled != 2 {
					t.Fatalf("RetryCommit() = %+v, %v", res, err)
				}
				if refs := f.backend.proposals(); refs[retryAt] != proposal {
					t.Fatalf("retried proposal = %v, want exact %v", refs[retryAt], proposal)
				}
				for _, id := range f.calls {
					if exec.prepareCount(id) != 1 || exec.executeCount(id) != 1 {
						t.Errorf("call %v prepare=%d execute=%d, want 1/1", id, exec.prepareCount(id), exec.executeCount(id))
					}
				}
				for _, snap := range f.both(t) {
					if inv, disp := callRecords(snap, f.calls); inv != 2 || disp != 2 {
						t.Fatalf("tool records = %d invocations, %d dispositions; want 2, 2", inv, disp)
					}
				}
			})
		}
	}
}

func TestBatchSiblingExecuteErrorDuringHeldInvocationAppend(t *testing.T) {
	// Launch order: failing, running, then held, whose invocation append is
	// held while the other two execute.
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "read"}})
	failing, running, heldCall := f.calls[0], f.calls[1], f.calls[2]
	held := newHeldAppend(t, holdThenWrite)
	failNow := newLatch(t)
	failEntered, runEntered, runExited := make(chan struct{}), make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		if in.Call.ID() == heldCall {
			<-failEntered
			<-runEntered
			f.backend.setHook(held.hook)
		}
		return invocationFor(in), nil
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case failing:
			close(failEntered)
			<-failNow.ch
			return toolexec.Outcome{}, errExecute
		case running:
			defer close(runExited)
			close(runEntered)
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("held call must not execute after sibling failure")
		}
	}

	batch := newTestBatch(t, f, exec)
	done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(context.Background()) })
	waitCh(t, held.entered, "held invocation append")
	failNow.release()
	// Both workers buffer their results while the coordinator waits on
	// storage, so the canceled sibling may precede the failing worker in the
	// wave buffer; either order must report errExecute.
	waitCh(t, runExited, "running sibling observes failure before held append is released")

	held.release()
	got := recvBatch(t, done, "Batch.Execute")
	if !errors.Is(got.err, errExecute) || errors.Is(got.err, context.Canceled) || got.res.Settled != 3 {
		t.Fatalf("Execute() = %+v, %v; want Settled=3, errExecute", got.res, got.err)
	}
	if exec.executeCount(heldCall) != 0 {
		t.Fatal("held call executed after sibling failure")
	}
	snaps := f.both(t)
	requireDisposition(t, snaps, heldCall, notInvoked(session.ToolNotInvokedOther))
	requireDisposition(t, snaps, failing, indeterminate(session.ToolIndeterminateOther))
	requireDisposition(t, snaps, running, indeterminate(session.ToolIndeterminateCancelled))
}

func TestBatchSiblingCanceledArrivingFirstPreservesPrimaryError(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	failing, running := f.calls[0], f.calls[1]
	for _, id := range f.calls {
		if _, err := f.gate.Commit(func(sc *session.SessionCommit) error {
			return sc.AddToolInvocation(id, session.ToolInvocation{Name: "read", Arguments: value.Map{}})
		}); err != nil {
			t.Fatalf("AddToolInvocation(%v) = %v", id, err)
		}
	}

	batch := newTestBatch(t, f, newBatchExecutor())
	if err := toolexec.DeliverSiblingFirstForTest(context.Background(), batch, 0, 1, errExecute); !errors.Is(err, errExecute) {
		t.Fatalf("finalErr() = %v, want %v", err, errExecute)
	}
	snaps := f.both(t)
	requireDisposition(t, snaps, failing, indeterminate(session.ToolIndeterminateOther))
	requireDisposition(t, snaps, running, indeterminate(session.ToolIndeterminateCancelled))
}

func TestBatchSiblingFailureDuringPrepare(t *testing.T) {
	for _, captureFailed := range []bool{false, true} {
		for _, cooperative := range []bool{true, false} {
			name := "execute error"
			if captureFailed {
				name = "capture failure"
			}
			if cooperative {
				name += " / cooperative Prepare returns ctx error"
			} else {
				name += " / uncooperative Prepare returns invocation"
			}
			t.Run(name, func(t *testing.T) {
				f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
				failing, next := f.calls[0], f.calls[1]
				failNow := newLatch(t)
				failEntered := make(chan struct{})

				exec := newBatchExecutor()
				exec.classify = classifyByName
				exec.prepare = func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
					if in.Call.ID() == next {
						<-failEntered
						failNow.release()
						<-ctx.Done() // signaled by the failing sibling
						if cooperative {
							return toolexec.Preparation{}, ctx.Err()
						}
					}
					return invocationFor(in), nil
				}
				exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
					if in.Invocation.CallID() != failing {
						return toolexec.Outcome{}, errors.New("next must not execute")
					}
					close(failEntered)
					<-failNow.ch
					if captureFailed {
						return toolexec.Outcome{}, nil // invalid: capture failed
					}
					return toolexec.Outcome{}, errExecute
				}

				batch := newTestBatch(t, f, exec)
				got := recvBatch(t, goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(context.Background()) }), "Batch.Execute")
				if captureFailed {
					if !errors.Is(got.err, toolexec.ErrCaptureFailed) || got.res.Settled != 0 ||
						!slices.Equal(got.res.UnsettledInvoked, []session.RequestedCallID{failing}) ||
						!slices.Equal(got.res.UnsettledUninvoked, []session.RequestedCallID{next}) {
						t.Fatalf("Execute() = %+v, %v; want Settled=0, ErrCaptureFailed", got.res, got.err)
					}
				} else if !errors.Is(got.err, errExecute) || got.res.Settled != 1 || !slices.Equal(got.res.UnsettledUninvoked, []session.RequestedCallID{next}) {
					t.Fatalf("Execute() = %+v, %v; want Settled=1, errExecute", got.res, got.err)
				}
				if exec.executeCount(next) != 0 {
					t.Fatal("next executed")
				}
				snaps := f.both(t)
				for _, snap := range snaps {
					if _, ok := invocationOf(snap, next); ok {
						t.Fatal("next invocation committed after sibling failure")
					}
					if _, ok := dispositionOf(snap, next); ok {
						t.Fatal("next disposition committed after sibling failure")
					}
				}
				if captureFailed {
					for _, snap := range snaps {
						if _, ok := dispositionOf(snap, failing); ok {
							t.Fatal("failing disposition committed after capture failure")
						}
					}
				} else {
					requireDisposition(t, snaps, failing, indeterminate(session.ToolIndeterminateOther))
				}
			})
		}
	}
}

func TestBatchSiblingCaptureFailureDuringHeldInvocationAppend(t *testing.T) {
	// Launch order: bad, running, then held, whose invocation append is held
	// while the other two execute.
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "read"}})
	bad, running, heldCall := f.calls[0], f.calls[1], f.calls[2]
	held := newHeldAppend(t, holdThenWrite)
	badNow := newLatch(t)
	badEntered, runEntered, runExited := make(chan struct{}), make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		if in.Call.ID() == heldCall {
			<-badEntered
			<-runEntered
			f.backend.setHook(held.hook)
		}
		return invocationFor(in), nil
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case bad:
			close(badEntered)
			<-badNow.ch
			return toolexec.Outcome{}, nil // invalid: capture failed
		case running:
			defer close(runExited)
			close(runEntered)
			<-ctx.Done()
			return returned(session.ToolReturnSuccess, "clean"), nil
		default:
			return toolexec.Outcome{}, errors.New("held call must not execute after capture failure")
		}
	}

	batch := newTestBatch(t, f, exec)
	done := goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(context.Background()) })
	waitCh(t, held.entered, "held invocation append")
	badNow.release()
	waitCh(t, runExited, "running sibling observes capture failure before held append is released")
	appends := f.backend.appends.Load()

	held.release()
	got := recvBatch(t, done, "Batch.Execute")
	if !errors.Is(got.err, toolexec.ErrCaptureFailed) || got.res.Settled != 0 ||
		!slices.Equal(got.res.UnsettledInvoked, []session.RequestedCallID{bad, running}) ||
		!slices.Equal(got.res.UnsettledUninvoked, []session.RequestedCallID{heldCall}) {
		t.Fatalf("Execute() = %+v, %v; want ErrCaptureFailed", got.res, got.err)
	}
	if exec.executeCount(heldCall) != 0 {
		t.Fatal("held call executed after capture failure")
	}
	if got := f.backend.appends.Load(); got != appends {
		t.Fatalf("appends after release = %d, want %d (no commit after capture failure)", got, appends)
	}
	for _, snap := range f.both(t) {
		if inv, disp := callRecords(snap, f.calls); inv != 3 || disp != 0 {
			t.Fatalf("tool records = %d invocations, %d dispositions; want 3, 0", inv, disp)
		}
	}
}

func TestBatchRetryCtxCancelDuringHeldRetryIsSticky(t *testing.T) {
	for _, cc := range cancelCauses() {
		t.Run("paused at invocation/"+cc.name, func(t *testing.T) {
			// Launch order: r1 (finishes cleanly), r3 (observes retryCtx cancel),
			// then r2, whose invocation commit pauses. The sticky retryCtx cause
			// governs both r3's in-flight Admission and r2's later admission.
			f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "read"}})
			r1, r3, r2 := f.calls[0], f.calls[1], f.calls[2]
			held := newHeldAppend(t, holdThenWrite)
			finishR1 := newLatch(t)
			r1Entered, r1Exited, r3Entered, r3Exited := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			var r1Ctx context.Context
			var r3Cause error

			exec := newBatchExecutor()
			exec.classify = classifyByName
			exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				if in.Call.ID() == r2 {
					<-r1Entered
					<-r3Entered
					f.backend.setHook(failAppend)
				}
				return invocationFor(in), nil
			}
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				switch in.Invocation.CallID() {
				case r1:
					r1Ctx = ctx
					defer close(r1Exited)
					close(r1Entered)
					<-finishR1.ch
					if ctx.Err() != nil {
						t.Errorf("R1 canceled before it finished: %v", ctx.Err())
					}
					return returned(session.ToolReturnSuccess, "r1"), nil
				case r3:
					defer close(r3Exited)
					close(r3Entered)
					<-ctx.Done()
					r3Cause = context.Cause(ctx)
					return toolexec.Outcome{}, ctx.Err()
				default:
					return toolexec.Outcome{}, errors.New("r2 must not execute after retryCtx cancel")
				}
			}

			execCtx, cancelExec := context.WithCancel(context.Background())
			defer cancelExec()
			batch := newTestBatch(t, f, exec)
			first := recvBatch(t, goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(execCtx) }), "paused Batch.Execute")
			if !errors.Is(first.err, session.ErrAcceptanceUnknown) {
				t.Fatalf("Execute() = %+v, %v; want ErrAcceptanceUnknown", first.res, first.err)
			}

			f.backend.setHook(held.hook)
			retryCtx, cancelRetry := context.WithCancelCause(context.Background())
			defer cancelRetry(nil)
			retried := goBatch(func() (toolexec.BatchResult, error) { return batch.RetryCommit(retryCtx) })
			waitCh(t, held.entered, "held retry append")
			finishR1.release()
			waitCh(t, r1Exited, "R1 exit during held retry")
			waitCh(t, r1Ctx.Done(), "R1 Admission release")
			promptly(t, "retryCtx cancel", func() { cancelRetry(cc.cause) })
			waitCh(t, r3Exited, "R3 observes retryCtx cancel before held retry is released")
			cc.requireCause(t, r3Cause)

			f.expireCommit(t)
			second := recvBatch(t, retried, "second paused RetryCommit")
			if !errors.Is(second.err, session.ErrAcceptanceUnknown) || second.res.LastCommit.Proposal != first.res.LastCommit.Proposal {
				t.Fatalf("RetryCommit(retryCtx) = %+v, %v; want ErrAcceptanceUnknown with the same proposal", second.res, second.err)
			}

			res, err := batch.RetryCommit(execCtx)
			requireCanceledErr(t, err)
			if res.Settled != 3 || len(res.UnsettledInvoked) != 0 || len(res.UnsettledUninvoked) != 0 {
				t.Fatalf("RetryCommit(execCtx) = %+v, %v; want Settled=3, context.Canceled", res, err)
			}
			if exec.executeCount(r2) != 0 {
				t.Fatal("r2 executed after retryCtx cancel")
			}
			snaps := f.both(t)
			requireDisposition(t, snaps, r2, notInvoked(cc.notInvoked))
			requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
			requireDisposition(t, snaps, r3, indeterminate(cc.indeterminate))
		})
	}

	t.Run("paused at disposition", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
		r1, r2, r3 := f.calls[0], f.calls[1], f.calls[2]
		held := newHeldAppend(t, holdThenWrite)
		r2Entered, r2Exited := make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = classifyByName
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				<-r2Entered
				f.backend.setHook(failAppend) // R1's disposition commit pauses
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				defer close(r2Exited)
				close(r2Entered)
				<-ctx.Done()
				return returned(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("r3 must not execute after retryCtx cancel")
			}
		}

		execCtx, cancelExec := context.WithCancel(context.Background())
		defer cancelExec()
		batch := newTestBatch(t, f, exec)
		first := recvBatch(t, goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(execCtx) }), "paused Batch.Execute")
		if !errors.Is(first.err, session.ErrAcceptanceUnknown) || !slices.Equal(first.res.UnsettledInvoked, []session.RequestedCallID{r1, r2}) {
			t.Fatalf("Execute() = %+v, %v; want ErrAcceptanceUnknown", first.res, first.err)
		}

		f.backend.setHook(held.hook)
		retryCtx, cancelRetry := context.WithCancel(context.Background())
		defer cancelRetry()
		retried := goBatch(func() (toolexec.BatchResult, error) { return batch.RetryCommit(retryCtx) })
		waitCh(t, held.entered, "held retry append")
		promptly(t, "retryCtx cancel", cancelRetry)
		waitCh(t, r2Exited, "R2 observes retryCtx cancel before held retry is released")

		f.expireCommit(t)
		second := recvBatch(t, retried, "second paused RetryCommit")
		if !errors.Is(second.err, session.ErrAcceptanceUnknown) || second.res.LastCommit.Proposal != first.res.LastCommit.Proposal {
			t.Fatalf("RetryCommit(retryCtx) = %+v, %v; want ErrAcceptanceUnknown with the same proposal", second.res, second.err)
		}

		res, err := batch.RetryCommit(execCtx)
		if !errors.Is(err, context.Canceled) || res.Settled != 2 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{r3}) {
			t.Fatalf("RetryCommit(execCtx) = %+v, %v; want Settled=2, context.Canceled", res, err)
		}
		if exec.prepareCount(r3) != 0 {
			t.Fatal("r3 prepared after retryCtx cancel")
		}
		snaps := f.both(t)
		requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
		requireDisposition(t, snaps, r2, returned(session.ToolReturnSuccess, "r2"))
		for _, snap := range snaps {
			if _, ok := dispositionOf(snap, r3); ok {
				t.Fatal("r3 settled after retryCtx cancel")
			}
		}
	})

	t.Run("pre-canceled retryCtx stays sticky across second pause", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
		r1, r2, r3 := f.calls[0], f.calls[1], f.calls[2]
		r2Entered, r2Exited := make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = classifyByName
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				<-r2Entered
				f.backend.setHook(failAppend) // R1's disposition commit pauses
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				defer close(r2Exited)
				close(r2Entered)
				<-ctx.Done()
				return returned(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("r3 must not execute after pre-canceled retryCtx")
			}
		}

		execCtx := context.Background()
		batch := newTestBatch(t, f, exec)
		first := recvBatch(t, goBatch(func() (toolexec.BatchResult, error) { return batch.Execute(execCtx) }), "paused Batch.Execute")
		if !errors.Is(first.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() = %+v, %v; want ErrAcceptanceUnknown", first.res, first.err)
		}

		retryCtx, cancelRetry := context.WithCancel(context.Background())
		cancelRetry()
		// RetryCommit with already-canceled retryCtx fails again (paused); R2 observes
		// cancellation immediately and the cancellation remains sticky for later retries.
		second := recvBatch(t, goBatch(func() (toolexec.BatchResult, error) { return batch.RetryCommit(retryCtx) }), "second paused RetryCommit")
		if !errors.Is(second.err, session.ErrAcceptanceUnknown) || second.res.LastCommit.Proposal != first.res.LastCommit.Proposal {
			t.Fatalf("RetryCommit(pre-canceled) = %+v, %v; want ErrAcceptanceUnknown with same proposal", second.res, second.err)
		}
		waitCh(t, r2Exited, "R2 observes pre-canceled retryCtx")

		f.backend.setHook(nil)
		res, err := batch.RetryCommit(execCtx)
		if !errors.Is(err, context.Canceled) || res.Settled != 2 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{r3}) {
			t.Fatalf("RetryCommit(execCtx) = %+v, %v; want Settled=2, context.Canceled", res, err)
		}
		if exec.prepareCount(r3) != 0 {
			t.Fatal("r3 prepared after pre-canceled retryCtx")
		}
		snaps := f.both(t)
		requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
		requireDisposition(t, snaps, r2, returned(session.ToolReturnSuccess, "r2"))
	})
}
