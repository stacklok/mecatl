package toolexec_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// batchExecutor is a concurrency-safe Executor test double for Batch.
type batchExecutor struct {
	mu       sync.Mutex
	classify func(toolexec.ClassifyInput) toolexec.Concurrency
	prepare  func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error)
	execute  func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error)

	prepares map[session.RequestedCallID]int
	executes map[session.RequestedCallID]int
}

func newBatchExecutor() *batchExecutor {
	return &batchExecutor{
		prepares: map[session.RequestedCallID]int{},
		executes: map[session.RequestedCallID]int{},
	}
}

func (e *batchExecutor) Classify(in toolexec.ClassifyInput) toolexec.Concurrency {
	if e.classify != nil {
		return e.classify(in)
	}
	return toolexec.ConcurrencySerial
}

func (e *batchExecutor) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.mu.Lock()
	e.prepares[in.Call.ID()]++
	e.mu.Unlock()
	if e.prepare != nil {
		return e.prepare(ctx, in)
	}
	return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
}

func (e *batchExecutor) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	e.mu.Lock()
	e.executes[in.Invocation.CallID()]++
	e.mu.Unlock()
	if e.execute != nil {
		return e.execute(ctx, in)
	}
	return returned(session.ToolReturnSuccess, "ok:"+in.Invocation.Name()), nil
}

func (e *batchExecutor) prepareCount(id session.RequestedCallID) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prepares[id]
}

func (e *batchExecutor) executeCount(id session.RequestedCallID) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executes[id]
}

// batchFixture builds a fixture whose active response requests calls with the
// given specs.
type callSpec struct {
	name string
	args string
}

func newBatchFixture(t *testing.T, specs []callSpec, opts ...fixtureOption) *fixture {
	t.Helper()
	f := newFixture(t, opts...)
	// Settle the default fixture's 3 calls and end that run so we can start a
	// fresh run with the exact requested calls we want.
	for _, c := range f.calls {
		f.settle(t, c, notInvoked(session.ToolNotInvokedOther))
	}
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error {
		return b.EndRun(session.RunEndedCompleted)
	}); err != nil {
		t.Fatalf("EndRun() = %v", err)
	}
	items := make([]session.ResponseItem, len(specs))
	for i, s := range specs {
		args := s.args
		if args == "" {
			args = `{}`
		}
		items[i] = session.ResponseItem{Call: &session.RequestedCall{
			ProviderCallID: "call-" + string(rune('a'+i)),
			Name:           s.name,
			Arguments:      []byte(args),
		}}
	}
	f.calls = f.respond(t, prepareRun, &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    items,
	})
	f.backend.appends.Store(0)
	return f
}

func invocationPrereqs(snap session.Snapshot, id session.RequestedCallID) ([]uint64, bool) {
	inv, ok := invocationOf(snap, id)
	if !ok {
		return nil, false
	}
	var out []uint64
	for _, p := range inv.Prerequisites().All() {
		out = append(out, p.RequestRelative())
	}
	return out, true
}

func waitCh(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestBatchValidationAndLifecycleErrors(t *testing.T) {
	f := newFixture(t)
	exec := newBatchExecutor()
	validIn := toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()}

	// NewBatch argument validation.
	for name, fn := range map[string]func() (*toolexec.Batch, error){
		"nil gate":       func() (*toolexec.Batch, error) { return toolexec.NewBatch(nil, exec, validIn) },
		"typed nil gate": func() (*toolexec.Batch, error) { return toolexec.NewBatch((*sessiongate.Gate)(nil), exec, validIn) },
		"nil exec":       func() (*toolexec.Batch, error) { return toolexec.NewBatch(f.gate, nil, validIn) },
		"empty calls": func() (*toolexec.Batch, error) {
			return toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Limits: commitLimits()})
		},
		"invalid limits": func() (*toolexec.Batch, error) {
			return toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls})
		},
		"invalid call": func() (*toolexec.Batch, error) {
			return toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: []session.RequestedCallID{{}}, Limits: commitLimits()})
		},
		"duplicate call": func() (*toolexec.Batch, error) {
			return toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: []session.RequestedCallID{f.calls[0], f.calls[0]}, Limits: commitLimits()})
		},
		"out of order": func() (*toolexec.Batch, error) {
			return toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: []session.RequestedCallID{f.calls[1], f.calls[0]}, Limits: commitLimits()})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if b, err := fn(); b != nil || !errors.Is(err, toolexec.ErrInvalid) {
				t.Fatalf("NewBatch(%s) = %v, %v; want nil, ErrInvalid", name, b, err)
			}
		})
	}

	// Mismatched RequestID across calls.
	t.Run("mismatched request id", func(t *testing.T) {
		f2 := newFixture(t)
		in := toolexec.BatchInput{Calls: []session.RequestedCallID{f.calls[0], f2.calls[1]}, Limits: commitLimits()}
		if b, err := toolexec.NewBatch(f.gate, exec, in); b != nil || !errors.Is(err, toolexec.ErrInvalid) {
			t.Fatalf("NewBatch(mismatched RequestID) = %v, %v; want nil, ErrInvalid", b, err)
		}
	})

	// Nil / zero receiver and nil context.
	var nilBatch *toolexec.Batch
	var zeroBatch toolexec.Batch
	var nilCtx context.Context
	for _, b := range []*toolexec.Batch{nilBatch, &zeroBatch} {
		if _, err := b.Execute(context.Background()); !errors.Is(err, toolexec.ErrInvalid) {
			t.Fatalf("invalid Batch.Execute() = %v; want ErrInvalid", err)
		}
		if _, err := b.RetryCommit(context.Background()); !errors.Is(err, toolexec.ErrInvalid) {
			t.Fatalf("invalid Batch.RetryCommit() = %v; want ErrInvalid", err)
		}
	}
	b, err := toolexec.NewBatch(f.gate, exec, validIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(nilCtx); !errors.Is(err, toolexec.ErrInvalid) {
		t.Fatalf("Execute(nil) = %v; want ErrInvalid", err)
	}
	if _, err := b.RetryCommit(nilCtx); !errors.Is(err, toolexec.ErrInvalid) {
		t.Fatalf("RetryCommit(nil) = %v; want ErrInvalid", err)
	}
	if _, err := b.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("RetryCommit(idle) = %v; want ErrNoPendingCommit", err)
	}

	// Complete once, then Execute returns ErrCallComplete and RetryCommit returns ErrNoPendingCommit.
	res, err := b.Execute(context.Background())
	if err != nil || res.Settled != len(f.calls) || len(res.UnsettledInvoked) != 0 || len(res.UnsettledUninvoked) != 0 {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if _, err := b.Execute(context.Background()); !errors.Is(err, toolexec.ErrCallComplete) {
		t.Fatalf("second Execute() = %v; want ErrCallComplete", err)
	}
	if _, err := b.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("RetryCommit(done) = %v; want ErrNoPendingCommit", err)
	}

	// Already-settled call returns session.ErrTransition before Prepare.
	b2, err := toolexec.NewBatch(f.gate, exec, validIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b2.Execute(context.Background()); !errors.Is(err, session.ErrTransition) {
		t.Fatalf("Execute(already settled) = %v; want ErrTransition", err)
	}
}

func TestBatchConcurrentReadOverlapAndIndependentCommit(t *testing.T) {
	r2Committed := make(chan struct{})
	var r2ID atomic.Pointer[session.RequestedCallID]
	var r2DoneOnce sync.Once
	f := newBatchFixture(t, []callSpec{
		{name: "read-1", args: `{"id":1}`},
		{name: "read-2", args: `{"id":2}`},
	}, withOnCommit(func(_, next session.Snapshot, _ session.CommitResult) {
		if id := r2ID.Load(); id != nil {
			if _, ok := dispositionOf(next, *id); ok {
				r2DoneOnce.Do(func() { close(r2Committed) })
			}
		}
	}))
	r1, r2 := f.calls[0], f.calls[1]
	r2ID.Store(&r2)

	// 2-party deterministic barrier: both R1 and R2 must enter Execute before
	// either can proceed. After overlap is proven, R2 finishes immediately while
	// R1 blocks until the test observes R2's committed disposition in Snapshot
	// and fresh storage-backed Load.
	r1Entered := make(chan struct{})
	r2Entered := make(chan struct{})
	releaseR1 := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseR1) }) })

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency {
		return toolexec.ConcurrencyParallelRead
	}
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered // proves R2 is simultaneously inside Execute
			<-releaseR1
			return returned(session.ToolReturnSuccess, "r1-done"), nil
		case r2:
			close(r2Entered)
			<-r1Entered // proves R1 is simultaneously inside Execute
			return returned(session.ToolReturnSuccess, "r2-done"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected call")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct {
		res toolexec.BatchResult
		err error
	}, 1)
	go func() {
		res, err := batch.Execute(context.Background())
		done <- struct {
			res toolexec.BatchResult
			err error
		}{res, err}
	}()

	// Wait for R2's ToolDisposition to be accepted into Gate.Snapshot() while R1 is still blocked.
	waitCh(t, r2Committed, "R2 independent disposition commit while R1 runs")

	for _, snap := range f.both(t) {
		if _, ok := dispositionOf(snap, r2); !ok {
			t.Fatal("expected R2 ToolDisposition to be accepted before R1 finished")
		}
		if _, ok := invocationOf(snap, r1); !ok {
			t.Fatal("expected R1 ToolInvocation to be accepted while R1 is running")
		}
		if _, ok := dispositionOf(snap, r1); ok {
			t.Fatal("expected R1 ToolDisposition NOT to exist while R1 is blocked")
		}
	}

	// Now unblock R1 and verify clean completion.
	releaseOnce.Do(func() { close(releaseR1) })
	got := <-done
	if got.err != nil || got.res.Settled != 2 || len(got.res.UnsettledInvoked) != 0 || len(got.res.UnsettledUninvoked) != 0 {
		t.Fatalf("Batch.Execute() = %+v, %v", got.res, got.err)
	}
	for _, snap := range f.both(t) {
		for _, id := range f.calls {
			if _, ok := dispositionOf(snap, id); !ok {
				t.Fatalf("missing disposition for %v", id)
			}
			prereqs, ok := invocationPrereqs(snap, id)
			if !ok || len(prereqs) != 0 {
				t.Fatalf("call %v prerequisites = %v (%v), want empty", id, prereqs, ok)
			}
		}
	}
}

func TestBatchMixedWavesBarriersAndArgumentClassification(t *testing.T) {
	// Single tool name "op" whose Classify inspects arguments to choose
	// ConcurrencyParallelRead vs ConcurrencySerial.
	// Sequence: [R1, R2, M3, R4, R5, M6, R7].
	f := newBatchFixture(t, []callSpec{
		{name: "op", args: `{"mode":"read","n":1}`},
		{name: "op", args: `{"mode":"read","n":2}`},
		{name: "op", args: `{"mode":"write","n":3}`},
		{name: "op", args: `{"mode":"read","n":4}`},
		{name: "op", args: `{"mode":"read","n":5}`},
		{name: "op", args: `{"mode":"write","n":6}`},
		{name: "op", args: `{"mode":"read","n":7}`},
	})
	c := f.calls

	// Overlap barriers for Wave 0 [R1, R2] and Wave 2 [R4, R5].
	w0a, w0b := make(chan struct{}), make(chan struct{})
	w2a, w2b := make(chan struct{}), make(chan struct{})
	var active atomic.Int32
	var m3SawBothReads bool

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if bytes.Contains(in.Call.Arguments().Copy(), []byte(`"mode":"read"`)) {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		// Prepare receives the concurrency Classify scheduled the call under.
		wantConcurrency := toolexec.ConcurrencySerial
		if in.Call.ID() != c[2] && in.Call.ID() != c[5] {
			wantConcurrency = toolexec.ConcurrencyParallelRead
		}
		if in.Concurrency != wantConcurrency {
			t.Errorf("call %v PrepareInput.Concurrency = %v, want %v", in.Call.ID(), in.Concurrency, wantConcurrency)
		}
		switch in.Call.ID() {
		case c[2]: // M3 must see R1 and R2 settled and zero active workers
			if active.Load() != 0 {
				t.Errorf("M3.Prepare ran with %d active workers", active.Load())
			}
			_, ok1 := dispositionOf(in.Snapshot, c[0])
			_, ok2 := dispositionOf(in.Snapshot, c[1])
			m3SawBothReads = ok1 && ok2
		case c[3], c[4]: // R4, R5 must see M3 settled
			if _, ok := dispositionOf(in.Snapshot, c[2]); !ok {
				t.Errorf("call %v Prepare ran before M3 settled", in.Call.ID())
			}
		case c[5]: // M6 must see R4 and R5 settled and zero active workers
			if active.Load() != 0 {
				t.Errorf("M6.Prepare ran with %d active workers", active.Load())
			}
			_, ok4 := dispositionOf(in.Snapshot, c[3])
			_, ok5 := dispositionOf(in.Snapshot, c[4])
			if !ok4 || !ok5 {
				t.Errorf("M6.Prepare ran before R4/R5 settled (%v, %v)", ok4, ok5)
			}
		case c[6]: // R7 must see M6 settled
			if _, ok := dispositionOf(in.Snapshot, c[5]); !ok {
				t.Errorf("R7.Prepare ran before M6 settled")
			}
		}
		return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
	}
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		switch in.Invocation.CallID() {
		case c[0]:
			close(w0a)
			<-w0b
		case c[1]:
			close(w0b)
			<-w0a
		case c[2], c[5]:
			if cur != 1 {
				t.Errorf("serial call %v overlapped with another call (active=%d)", in.Invocation.CallID(), cur)
			}
		case c[3]:
			close(w2a)
			<-w2b
		case c[4]:
			close(w2b)
			<-w2a
		}
		return returned(session.ToolReturnSuccess, "ok"), nil
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: c, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err != nil || res.Settled != len(c) {
		t.Fatalf("Batch.Execute() = %+v, %v", res, err)
	}
	if !m3SawBothReads {
		t.Fatal("M3.Prepare did not observe both R1 and R2 dispositions in Snapshot")
	}

	wantPrereqs := map[session.RequestedCallID][]uint64{
		c[0]: nil,
		c[1]: nil,
		c[2]: {1, 2},
		c[3]: {3},
		c[4]: {3},
		c[5]: {4, 5},
		c[6]: {6},
	}
	for _, snap := range f.both(t) {
		for _, id := range c {
			got, ok := invocationPrereqs(snap, id)
			if !ok {
				t.Fatalf("missing invocation for %v", id)
			}
			if !slices.Equal(got, wantPrereqs[id]) {
				t.Errorf("call %v prerequisites = %v, want %v", id, got, wantPrereqs[id])
			}
		}
	}
}

func TestBatchDefaultExecutorSerializesAllCalls(t *testing.T) {
	f := newFixture(t) // 3 calls, using plain *executor whose Classify returns ConcurrencySerial
	var active atomic.Int32
	var maxActive atomic.Int32
	exec := &executor{
		execute: func(_ context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
			cur := active.Add(1)
			defer active.Add(-1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			return returned(session.ToolReturnSuccess, "ok"), nil
		},
	}
	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err != nil || res.Settled != 3 {
		t.Fatalf("Batch.Execute() = %+v, %v", res, err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("serial-classifying executor maxActive = %d, want 1", maxActive.Load())
	}
	want := [][]uint64{nil, {1}, {2}}
	for _, snap := range f.both(t) {
		for i, id := range f.calls {
			got, ok := invocationPrereqs(snap, id)
			if !ok || !slices.Equal(got, want[i]) {
				t.Errorf("call[%d] prereqs = %v (%v), want %v", i, got, ok, want[i])
			}
		}
	}
}

func TestBatchNotInvokedSerialBarrierAndEscalationReject(t *testing.T) {
	// [R1, R2, M3 (Prepare -> NotInvoked), R4 (Prepare rejects escalating rewrite -> NotInvoked), R5]
	f := newBatchFixture(t, []callSpec{
		{name: "read", args: `{"n":1}`},
		{name: "read", args: `{"n":2}`},
		{name: "write", args: `{"n":3}`},
		{name: "read", args: `{"escalate":true}`},
		{name: "read", args: `{"n":5}`},
	})
	c := f.calls
	var m3SawReads bool

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		switch in.Call.ID() {
		case c[2]:
			_, ok1 := dispositionOf(in.Snapshot, c[0])
			_, ok2 := dispositionOf(in.Snapshot, c[1])
			m3SawReads = ok1 && ok2
			d := notInvoked(session.ToolNotInvokedPolicyRejected)
			return toolexec.Preparation{NotInvoked: &d}, nil
		case c[3]:
			// Reject classification-escalating rewrite as NotInvoked.
			d := notInvoked(session.ToolNotInvokedPreparationFailed)
			return toolexec.Preparation{NotInvoked: &d}, nil
		default:
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: c, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err != nil || res.Settled != 5 {
		t.Fatalf("Batch.Execute() = %+v, %v", res, err)
	}
	if !m3SawReads {
		t.Fatal("M3 NotInvoked barrier did not wait for prior reads")
	}
	if exec.executeCount(c[2]) != 0 || exec.executeCount(c[3]) != 0 {
		t.Fatalf("NotInvoked calls were executed: M3=%d, R4=%d", exec.executeCount(c[2]), exec.executeCount(c[3]))
	}
	// R5 must carry M3 ([3]) as its prerequisite barrier.
	for _, snap := range f.both(t) {
		got, ok := invocationPrereqs(snap, c[4])
		if !ok || !slices.Equal(got, []uint64{3}) {
			t.Errorf("R5 prerequisites = %v (%v), want [3]", got, ok)
		}
	}
}

func TestBatchNormalDispositionsContinueRun(t *testing.T) {
	// R1: ToolReturnError, R2: Execute returns NotInvoked (err==nil),
	// R3: invocation exceeds commitLimits -> ToolNotInvokedPreparationFailed,
	// R4: concurrent read sibling held until R1, R2, R3 are all accepted, proving
	// normal dispositions neither cancel sibling reads nor stop the run,
	// M5: succeeds cleanly after the read wave.
	var r123Settled = make(chan struct{})
	var ids atomic.Pointer[[]session.RequestedCallID]
	var settledOnce sync.Once

	f := newBatchFixture(t, []callSpec{
		{name: "read"}, {name: "read"}, {name: "read"}, {name: "read"}, {name: "write"},
	}, withOnCommit(func(_, next session.Snapshot, _ session.CommitResult) {
		p := ids.Load()
		if p == nil {
			return
		}
		c := *p
		_, ok0 := dispositionOf(next, c[0])
		_, ok1 := dispositionOf(next, c[1])
		_, ok2 := dispositionOf(next, c[2])
		if ok0 && ok1 && ok2 {
			settledOnce.Do(func() { close(r123Settled) })
		}
	}))
	c := f.calls
	ids.Store(&c)

	var r4CtxLive atomic.Bool
	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		if in.Call.ID() == c[2] {
			return toolexec.Preparation{Invocation: &session.ToolInvocation{
				Name:      "read",
				Arguments: value.Map{"path": value.String(bigText(200))},
			}}, nil
		}
		return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case c[0]:
			return returned(session.ToolReturnError, "tool-err"), nil
		case c[1]:
			return notInvoked(session.ToolNotInvokedPolicyRejected), nil
		case c[3]:
			<-r123Settled
			r4CtxLive.Store(ctx.Err() == nil)
			return returned(session.ToolReturnSuccess, "r4-ok"), nil
		default:
			return returned(session.ToolReturnSuccess, "ok"), nil
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: c, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err != nil || res.Settled != 5 {
		t.Fatalf("Batch.Execute() = %+v, %v", res, err)
	}
	if !r4CtxLive.Load() {
		t.Fatal("normal dispositions on R1/R2/R3 unexpectedly canceled sibling R4")
	}
	snap := f.loaded(t)
	d0, ok := dispositionOf(snap, c[0])
	if !ok {
		t.Fatal("missing R1 disposition")
	}
	if ret, ok := d0.Returned(); !ok || ret.Status() != session.ToolReturnError {
		t.Fatalf("R1 disposition = %v (%v), want ToolReturnError", ret.Status(), ok)
	}
	d1, ok := dispositionOf(snap, c[1])
	if !ok {
		t.Fatal("missing R2 disposition")
	}
	if ni, ok := d1.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedPolicyRejected {
		t.Fatalf("R2 disposition = %v (%v), want ToolNotInvokedPolicyRejected", ni.Reason(), ok)
	}
	d2, ok := dispositionOf(snap, c[2])
	if !ok {
		t.Fatal("missing R3 disposition")
	}
	if ni, ok := d2.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedPreparationFailed {
		t.Fatalf("R3 disposition = %v (%v), want ToolNotInvokedPreparationFailed", ni.Reason(), ok)
	}
}

func TestBatchInvalidConcurrencyFailsClosedWithZeroCommits(t *testing.T) {
	f := newFixture(t)
	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.ID() == f.calls[1] {
			return toolexec.Concurrency(99)
		}
		return toolexec.ConcurrencyParallelRead
	}
	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if !errors.Is(err, toolexec.ErrCaptureFailed) {
		t.Fatalf("Execute() err = %v, want ErrCaptureFailed", err)
	}
	if res.Settled != 0 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, f.calls) {
		t.Fatalf("Execute() res = %+v", res)
	}
	if f.backend.appends.Load() != 0 {
		t.Fatalf("appends = %d, want 0", f.backend.appends.Load())
	}
	for _, id := range f.calls {
		if exec.prepareCount(id) != 0 || exec.executeCount(id) != 0 {
			t.Fatalf("call %v prepared=%d executed=%d, want 0/0", id, exec.prepareCount(id), exec.executeCount(id))
		}
	}
}

func TestBatchPrepareErrorCancelsRunningSiblingAndPreservesCleanOutcome(t *testing.T) {
	for _, siblingClean := range []bool{true, false} {
		name := "sibling-cancelled"
		if siblingClean {
			name = "sibling-clean"
		}
		t.Run(name, func(t *testing.T) {
			f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
			r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
			r1Entered := make(chan struct{})

			exec := newBatchExecutor()
			exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
				if in.Call.Name() == "read" {
					return toolexec.ConcurrencyParallelRead
				}
				return toolexec.ConcurrencySerial
			}
			exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				if in.Call.ID() == r2 {
					<-r1Entered
					return toolexec.Preparation{}, errPrepare
				}
				return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
			}
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				if in.Invocation.CallID() == r1 {
					close(r1Entered)
					<-ctx.Done() // must be signaled by R2's Prepare error
					if siblingClean {
						return returned(session.ToolReturnSuccess, "r1-clean"), nil
					}
					return toolexec.Outcome{}, ctx.Err()
				}
				return returned(session.ToolReturnSuccess, "ok"), nil
			}

			batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
			if err != nil {
				t.Fatal(err)
			}
			res, err := batch.Execute(context.Background())
			if !errors.Is(err, errPrepare) {
				t.Fatalf("Execute() err = %v, want errPrepare", err)
			}
			if res.Settled != 2 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
				t.Fatalf("Execute() res = %+v", res)
			}
			if exec.prepareCount(m3) != 0 {
				t.Fatal("M3 should not have been prepared")
			}

			snap := f.loaded(t)
			d2, ok := dispositionOf(snap, r2)
			if !ok {
				t.Fatal("missing R2 disposition")
			}
			if ni, ok := d2.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedInfrastructureFailed {
				t.Fatalf("R2 disposition = %v (%v), want InfrastructureFailed", ni.Reason(), ok)
			}
			d1, ok := dispositionOf(snap, r1)
			if !ok {
				t.Fatal("missing R1 disposition")
			}
			if siblingClean {
				if _, ok := d1.Returned(); !ok {
					t.Fatal("expected R1 clean Returned disposition")
				}
			} else {
				if ind, ok := d1.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateOther {
					t.Fatalf("R1 disposition = %v (%v), want ToolIndeterminateOther", ind.Reason(), ok)
				}
			}
		})
	}
}

func TestBatchExecuteErrorSignalsSiblingAndDrains(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			return toolexec.Outcome{}, errExecute
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done() // signaled by waveCancel after R1 fails
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if !errors.Is(err, errExecute) {
		t.Fatalf("Execute() err = %v, want errExecute", err)
	}
	if res.Settled != 2 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("Execute() res = %+v", res)
	}
	snap := f.loaded(t)
	d1, _ := dispositionOf(snap, r1)
	if ind, ok := d1.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateOther {
		t.Fatalf("R1 indeterminate = %v (%v), want Other", ind.Reason(), ok)
	}
	d2, _ := dispositionOf(snap, r2)
	if ind, ok := d2.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateOther {
		t.Fatalf("R2 indeterminate = %v (%v), want Other", ind.Reason(), ok)
	}
}

func TestBatchCaptureFailedDrainsSiblingWithoutFurtherCommits(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r1Entered, r2Entered, r2Exited := make(chan struct{}), make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			return toolexec.Outcome{}, nil // invalid empty Outcome -> ErrCaptureFailed
		case r2:
			close(r2Entered)
			<-r1Entered
			defer close(r2Exited)
			<-ctx.Done()
			return returned(session.ToolReturnSuccess, "r2-clean"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if !errors.Is(err, toolexec.ErrCaptureFailed) {
		t.Fatalf("Execute() err = %v, want ErrCaptureFailed", err)
	}
	select {
	case <-r2Exited:
	default:
		t.Fatal("Execute returned ErrCaptureFailed before sibling R2 finished draining")
	}
	if res.Settled != 0 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r1, r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("Execute() res = %+v", res)
	}
	snap := f.loaded(t)
	if _, ok := dispositionOf(snap, r1); ok {
		t.Fatal("R1 should not have a committed disposition on capture failure")
	}
	if _, ok := dispositionOf(snap, r2); ok {
		t.Fatal("R2 should not have a committed disposition after R1 capture failure")
	}
}

func TestBatchReloadRequiredDrainsAdmissionsForImmediateReload(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	r1, r2 := f.calls[0], f.calls[1]
	r1Entered, r2Entered, r2Exited := make(chan struct{}), make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			// Commit behind the gate so R1's disposition commit conflicts (ReloadRequired).
			f.commitBehind(t)
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			close(r2Entered)
			<-r1Entered
			defer close(r2Exited)
			<-ctx.Done() // canceled when R1 hits ReloadRequired
			return returned(session.ToolReturnSuccess, "r2"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err == nil || !res.ReloadRequired {
		t.Fatalf("Execute() = %+v, %v; want ReloadRequired error", res, err)
	}
	select {
	case <-r2Exited:
	default:
		t.Fatal("Execute returned ReloadRequired before sibling R2 finished draining")
	}
	// Reload must succeed immediately (ErrBusy would mean a leaked Admission).
	if err := f.gate.Reload(context.Background()); err != nil {
		t.Fatalf("immediate gate.Reload() after ReloadRequired = %v; want nil", err)
	}
}

func TestBatchOwnershipLossDrainsWithoutSyntheticCommits(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}}, withShutdownHold)
	r1, r2 := f.calls[0], f.calls[1]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			if err := f.loseLease(); err != nil {
				t.Errorf("loseLease: %v", err)
			}
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(context.Background())
	if err == nil || res.Settled != 0 {
		t.Fatalf("Execute() under lease loss = %+v, %v", res, err)
	}
	snap := f.loaded(t)
	if _, ok := dispositionOf(snap, r1); ok {
		t.Fatal("synthetic disposition written for R1 after lease loss")
	}
	if _, ok := dispositionOf(snap, r2); ok {
		t.Fatal("synthetic disposition written for R2 after lease loss")
	}
}

func TestBatchOpCtxCancelSignalsWaveAndPreservesCleanSibling(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			cancel()
			<-ctx.Done()
			return returned(session.ToolReturnSuccess, "r1-finished-cleanly"), nil
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := batch.Execute(opCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() err = %v, want context.Canceled", err)
	}
	if res.Settled != 2 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("Execute() res = %+v", res)
	}
	snap := f.loaded(t)
	d1, ok := dispositionOf(snap, r1)
	if !ok {
		t.Fatal("missing R1 disposition")
	}
	if _, ok := d1.Returned(); !ok {
		t.Fatal("expected R1 clean Returned outcome to be preserved on cancel")
	}
	d2, ok := dispositionOf(snap, r2)
	if !ok {
		t.Fatal("missing R2 disposition")
	}
	if ind, ok := d2.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateExecutorLost {
		t.Fatalf("R2 disposition = %v (%v), want ExecutorLost", ind.Reason(), ok)
	}
}

func TestBatchPauseAndRetryResumesWithoutDuplicateWork(t *testing.T) {
	t.Run("pause on disposition commit", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
		r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		releaseR2, r2Exited := make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "read" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		}
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				close(r1Entered)
				<-r2Entered
				f.backend.setHook(lostAckAppend)
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				close(r2Entered)
				<-r1Entered
				defer close(r2Exited)
				<-releaseR2
				if ctx.Err() != nil {
					t.Errorf("R2 canceled while paused: %v", ctx.Err())
				}
				return returned(session.ToolReturnSuccess, "r2"), nil
			default:
				return returned(session.ToolReturnSuccess, "m3"), nil
			}
		}

		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		pausedRes, err := batch.Execute(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || pausedRes.Settled != 0 {
			t.Fatalf("Execute() = %+v, %v; want Settled=0, ErrAcceptanceUnknown", pausedRes, err)
		}
		if _, err := batch.Execute(context.Background()); !errors.Is(err, sessiongate.ErrPendingCommit) {
			t.Fatalf("Execute() while paused = %v, want ErrPendingCommit", err)
		}
		close(releaseR2)
		waitCh(t, r2Exited, "R2 exit while paused")

		f.backend.setHook(nil)
		res, err := batch.RetryCommit(context.Background())
		if err != nil || res.Settled != 3 || len(res.UnsettledInvoked) != 0 || len(res.UnsettledUninvoked) != 0 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		for _, id := range []session.RequestedCallID{r1, r2, m3} {
			if exec.prepareCount(id) != 1 || exec.executeCount(id) != 1 {
				t.Errorf("call %v counts prepare=%d execute=%d, want 1/1", id, exec.prepareCount(id), exec.executeCount(id))
			}
		}
	})

	t.Run("pause on invocation commit", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
		r1, r2 := f.calls[0], f.calls[1]
		r1Entered, releaseR1, r1Exited := make(chan struct{}), make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
		exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			if in.Call.ID() == r2 {
				<-r1Entered
				f.backend.setHook(failAppend)
			}
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
		}
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if in.Invocation.CallID() == r1 {
				close(r1Entered)
				defer close(r1Exited)
				<-releaseR1
				if ctx.Err() != nil {
					t.Errorf("R1 canceled during R2 invocation pause: %v", ctx.Err())
				}
				return returned(session.ToolReturnSuccess, "r1"), nil
			}
			return returned(session.ToolReturnSuccess, "r2"), nil
		}

		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batch.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
		}
		close(releaseR1)
		waitCh(t, r1Exited, "R1 exit during R2 invocation pause")

		f.backend.setHook(nil)
		res, err := batch.RetryCommit(context.Background())
		if err != nil || res.Settled != 2 {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		for _, id := range []session.RequestedCallID{r1, r2} {
			if exec.prepareCount(id) != 1 || exec.executeCount(id) != 1 {
				t.Errorf("call %v counts prepare=%d execute=%d, want 1/1", id, exec.prepareCount(id), exec.executeCount(id))
			}
		}
	})
}

func TestBatchStoppingPreservedAcrossPause(t *testing.T) {
	// [R1, R2, M3, R4]: R1 fails with Execute error (stopping = true) and
	// commits ToolIndeterminateOther; then R2's clean disposition commit pauses
	// on ErrAcceptanceUnknown. RetryCommit must resolve R2 and return R1's
	// errExecute WITHOUT preparing or executing M3 or R4.
	r1Settled := make(chan struct{})
	var r1ID atomic.Pointer[session.RequestedCallID]
	var r1Once sync.Once
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}, {name: "read"}},
		withOnCommit(func(_, next session.Snapshot, _ session.CommitResult) {
			if id := r1ID.Load(); id != nil {
				if _, ok := dispositionOf(next, *id); ok {
					r1Once.Do(func() { close(r1Settled) })
				}
			}
		}))
	r1, r2, m3, r4 := f.calls[0], f.calls[1], f.calls[2], f.calls[3]
	r1ID.Store(&r1)
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			return toolexec.Outcome{}, errExecute
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done() // R1 failed and canceled waveCtx
			<-r1Settled  // wait until R1's disposition commit has already succeeded
			f.backend.setHook(failAppend)
			return returned(session.ToolReturnSuccess, "r2-clean"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected execution after stopping")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	pausedRes, err := batch.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
	}
	if pausedRes.Settled != 1 {
		t.Fatalf("pausedRes.Settled = %d, want 1 (R1 settled, R2 paused)", pausedRes.Settled)
	}

	f.backend.setHook(nil)
	res, err := batch.RetryCommit(context.Background())
	if !errors.Is(err, errExecute) {
		t.Fatalf("RetryCommit() err = %v, want errExecute", err)
	}
	if res.Settled != 2 || len(res.UnsettledInvoked) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3, r4}) {
		t.Fatalf("RetryCommit() res = %+v", res)
	}
	if exec.prepareCount(m3) != 0 || exec.prepareCount(r4) != 0 {
		t.Fatalf("post-stop calls were prepared: %d, %d", exec.prepareCount(m3), exec.prepareCount(r4))
	}
}

func TestBatchCancelOpCtxWhilePausedCancelsRunningSibling(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	r1, r2 := f.calls[0], f.calls[1]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
	r2Canceled := make(chan struct{})

	opCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			f.backend.setHook(failAppend)
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done()
			close(r2Canceled)
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := batch.Execute(opCtx); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
	}

	// Canceling Execute's sticky opCtx while paused MUST immediately cancel R2's
	// Admission.Context() BEFORE RetryCommit or Shutdown is called.
	cancel()
	waitCh(t, r2Canceled, "R2 Admission.Context cancellation while paused")

	// RetryCommit resolves R1's disposition, commits R2's ToolIndeterminateExecutorLost,
	// and reports context.Canceled.
	f.backend.setHook(nil)
	res, err := batch.RetryCommit(opCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() err = %v, want context.Canceled", err)
	}
	if res.Settled != 2 {
		t.Fatalf("RetryCommit() Settled = %d, want 2", res.Settled)
	}
	snap := f.loaded(t)
	d2, ok := dispositionOf(snap, r2)
	if !ok {
		t.Fatal("missing R2 disposition")
	}
	if ind, ok := d2.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateExecutorLost {
		t.Fatalf("R2 disposition = %v (%v), want ToolIndeterminateExecutorLost", ind.Reason(), ok)
	}
}

func TestBatchShutdownDrainsWhilePausedAndRetryReportsShutdown(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	r1, r2 := f.calls[0], f.calls[1]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			f.backend.setHook(failAppend)
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := batch.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
	}

	// Gate.Shutdown cancels R2 and waits until R2 releases its Admission.
	if err := f.gate.Shutdown(context.Background()); err != nil {
		t.Fatalf("gate.Shutdown() = %v, want nil", err)
	}
	// RetryCommit reports ErrGroupShuttingDown without writing synthetic endings.
	res, err := batch.RetryCommit(context.Background())
	if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("RetryCommit() after Shutdown = %+v, %v; want ErrGroupShuttingDown", res, err)
	}
}

func TestBatchCancelDuringPrepareAndAdmit(t *testing.T) {
	t.Run("cancel during Prepare commits nothing for failing call", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
		r2 := f.calls[1]
		r1Entered := make(chan struct{})
		opCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exec := newBatchExecutor()
		exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
		exec.prepare = func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			if in.Call.ID() == r2 {
				<-r1Entered
				cancel()
				return toolexec.Preparation{}, ctx.Err()
			}
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
		}
		exec.execute = func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
			close(r1Entered)
			<-ctx.Done()
			return toolexec.Outcome{}, ctx.Err()
		}

		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		res, err := batch.Execute(opCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Execute() err = %v, want context.Canceled", err)
		}
		if res.Settled != 1 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{r2}) {
			t.Fatalf("Execute() res = %+v", res)
		}
		snap := f.loaded(t)
		if _, ok := dispositionOf(snap, r2); ok {
			t.Fatal("canceled Prepare must not commit disposition for R2")
		}
	})

	t.Run("unmarked cancel before Admit commits ToolNotInvokedInterrupted", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "write"}})
		c0 := f.calls[0]
		opCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Cancel opCtx right after ToolInvocation is appended so Admit sees canceled opCtx.
		f.backend.setHook(afterAppend(func() {
			cancel()
			f.backend.setHook(nil)
		}))

		exec := newBatchExecutor()
		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		res, err := batch.Execute(opCtx)
		if !errors.Is(err, context.Canceled) || res.Settled != 1 || exec.executeCount(c0) != 0 {
			t.Fatalf("Execute() = %+v, %v (executes=%d)", res, err, exec.executeCount(c0))
		}
		snap := f.loaded(t)
		d, ok := dispositionOf(snap, c0)
		if !ok {
			t.Fatal("missing disposition")
		}
		if ni, ok := d.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedInterrupted {
			t.Fatalf("disposition = %v (%v), want ToolNotInvokedInterrupted", ni.Reason(), ok)
		}
	})
}

func TestBatchCancelCauseSelectsReason(t *testing.T) {
	for _, cc := range cancelCauses() {
		t.Run(cc.name, func(t *testing.T) {
			t.Run("single refused admission", func(t *testing.T) {
				f := newBatchFixture(t, []callSpec{{name: "write"}})
				c0 := f.calls[0]
				opCtx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				f.backend.setHook(afterAppend(func() { cancel(cc.cause) }))
				exec := newBatchExecutor()
				res, err := newTestBatch(t, f, exec).Execute(opCtx)
				requireCanceledErr(t, err)
				if res.Settled != 1 || exec.executeCount(c0) != 0 {
					t.Fatalf("Execute() = %+v (executes=%d)", res, exec.executeCount(c0))
				}
				requireDisposition(t, f.both(t), c0, notInvoked(cc.notInvoked))
			})
			t.Run("single execute error", func(t *testing.T) {
				f := newBatchFixture(t, []callSpec{{name: "write"}})
				c0 := f.calls[0]
				opCtx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				var seen error
				exec := newBatchExecutor()
				exec.execute = func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
					cancel(cc.cause)
					<-ctx.Done()
					seen = context.Cause(ctx)
					return toolexec.Outcome{}, ctx.Err()
				}
				res, err := newTestBatch(t, f, exec).Execute(opCtx)
				requireCanceledErr(t, err)
				if res.Settled != 1 {
					t.Fatalf("Execute() = %+v", res)
				}
				cc.requireCause(t, seen)
				requireDisposition(t, f.both(t), c0, indeterminate(cc.indeterminate))
			})
			t.Run("read wave", func(t *testing.T) {
				// R1 is in flight when opCtx cancels right after R2's invocation
				// append, so R2's admission is refused.
				f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
				r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
				opCtx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				var appends atomic.Int32
				f.backend.setHook(afterAppend(func() {
					if appends.Add(1) == 2 {
						cancel(cc.cause)
					}
				}))
				r1Cause := make(chan error, 1)
				exec := newBatchExecutor()
				exec.classify = classifyByName
				exec.execute = func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
					<-ctx.Done()
					r1Cause <- context.Cause(ctx)
					return toolexec.Outcome{}, ctx.Err()
				}
				res, err := newTestBatch(t, f, exec).Execute(opCtx)
				requireCanceledErr(t, err)
				if res.Settled != 2 || exec.executeCount(r2) != 0 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
					t.Fatalf("Execute() = %+v (R2 executes=%d)", res, exec.executeCount(r2))
				}
				cc.requireCause(t, <-r1Cause)
				snaps := f.both(t)
				requireDisposition(t, snaps, r1, indeterminate(cc.indeterminate))
				requireDisposition(t, snaps, r2, notInvoked(cc.notInvoked))
			})
		})
	}
}

// TestBatchRetryCommitCausePrecedence checks that a canceled Execute opCtx's
// cause wins over a distinct, also-canceled RetryCommit opCtx's cause, as
// opCtxState's error precedence does.
func TestBatchRetryCommitCausePrecedence(t *testing.T) {
	for name, tc := range map[string]struct {
		execCause, retryCause error
		want                  session.ToolIndeterminateReason
	}{
		"exec cancelled wins":   {toolexec.ErrCancelled, errOtherCause, session.ToolIndeterminateCancelled},
		"exec interrupted wins": {errOtherCause, toolexec.ErrCancelled, session.ToolIndeterminateExecutorLost},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
			r1, r2 := f.calls[0], f.calls[1]
			r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
			r2Cause := make(chan error, 1)
			exec := newBatchExecutor()
			exec.classify = classifyByName
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				switch in.Invocation.CallID() {
				case r1:
					close(r1Entered)
					<-r2Entered
					f.backend.setHook(failAppend) // R1's disposition commit pauses
					return returned(session.ToolReturnSuccess, "r1"), nil
				case r2:
					close(r2Entered)
					<-r1Entered
					<-ctx.Done()
					r2Cause <- context.Cause(ctx)
					return toolexec.Outcome{}, ctx.Err()
				default:
					return toolexec.Outcome{}, errors.New("unexpected")
				}
			}
			execCtx, cancelExec := context.WithCancelCause(context.Background())
			defer cancelExec(nil)
			batch := newTestBatch(t, f, exec)
			if _, err := batch.Execute(execCtx); !errors.Is(err, session.ErrAcceptanceUnknown) {
				t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
			}
			cancelExec(tc.execCause)
			if got := <-r2Cause; got != tc.execCause {
				t.Fatalf("R2 Admission cause = %v, want %v", got, tc.execCause)
			}
			retryCtx, cancelRetry := context.WithCancelCause(context.Background())
			cancelRetry(tc.retryCause)
			f.backend.setHook(nil)
			res, err := batch.RetryCommit(retryCtx)
			requireCanceledErr(t, err)
			if res.Settled != 2 {
				t.Fatalf("RetryCommit() = %+v", res)
			}
			snaps := f.both(t)
			requireDisposition(t, snaps, r1, returned(session.ToolReturnSuccess, "r1"))
			requireDisposition(t, snaps, r2, indeterminate(tc.want))
		})
	}
}

func TestBatchRetryCommitBusyStaysPausedThenSucceeds(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
	r1, r2 := f.calls[0], f.calls[1]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
	releaseR2, r2Exited := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			f.backend.setHook(failAppend)
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			close(r2Entered)
			<-r1Entered
			defer close(r2Exited)
			<-releaseR2
			return returned(session.ToolReturnSuccess, "r2"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected")
		}
	}

	batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := batch.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
	}

	// Competing Retry fails with errStorage while blocked so batch still owns the retry.
	entered, releaseOther := make(chan struct{}), make(chan struct{})
	f.backend.setHook(func(_ context.Context, _ func() (history.Observation, error)) (history.Observation, error) {
		close(entered)
		<-releaseOther
		return history.Observation{}, errStorage
	})
	other := make(chan error, 1)
	go func() { _, err := f.gate.Retry(); other <- err }()
	waitCh(t, entered, "competing retry entry")

	if _, err := batch.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("busy RetryCommit() = %v, want ErrBusy", err)
	}
	close(releaseOther)
	if err := <-other; !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("competing Retry() = %v, want ErrAcceptanceUnknown", err)
	}

	// R2 finishes cleanly and batch.RetryCommit succeeds without duplicate work.
	close(releaseR2)
	waitCh(t, r2Exited, "R2 exit")
	f.backend.setHook(nil)
	res, err := batch.RetryCommit(context.Background())
	if err != nil || res.Settled != 2 {
		t.Fatalf("final RetryCommit() = %+v, %v", res, err)
	}
	if exec.executeCount(r1) != 1 || exec.executeCount(r2) != 1 {
		t.Fatalf("duplicate execute: r1=%d r2=%d", exec.executeCount(r1), exec.executeCount(r2))
	}
}

func TestBatchRetryCommitDistinctOpCtx(t *testing.T) {
	t.Run("distinct retryCtx canceled across wave boundary has no race and cancels later wave", func(t *testing.T) {
		// Regression test for AfterFunc reading b.waveCancel across wave
		// transitions: pause on M1's disposition commit, then resume with a
		// distinct cancellable retryCtx that M2 cancels during Execute.
		f := newBatchFixture(t, []callSpec{{name: "write"}, {name: "write"}, {name: "write"}, {name: "write"}})
		m1, m2, m3, m4 := f.calls[0], f.calls[1], f.calls[2], f.calls[3]
		retryCtx, cancelRetry := context.WithCancel(context.Background())
		defer cancelRetry()

		exec := newBatchExecutor()
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case m1:
				f.backend.setHook(failAppend)
				return returned(session.ToolReturnSuccess, "m1"), nil
			case m2:
				cancelRetry()
				<-ctx.Done() // proves retryCtx cancellation reaches Wave 1's Admission.Context
				return toolexec.Outcome{}, ctx.Err()
			default:
				return toolexec.Outcome{}, errors.New("M3/M4 must not execute after retryCtx cancel")
			}
		}

		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batch.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
		}

		f.backend.setHook(nil)
		res, err := batch.RetryCommit(retryCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RetryCommit(retryCtx) err = %v, want context.Canceled", err)
		}
		if res.Settled != 2 || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3, m4}) {
			t.Fatalf("RetryCommit(retryCtx) res = %+v", res)
		}
		if exec.prepareCount(m3) != 0 || exec.prepareCount(m4) != 0 {
			t.Fatalf("post-cancel waves prepared: m3=%d m4=%d", exec.prepareCount(m3), exec.prepareCount(m4))
		}
	})

	t.Run("distinct retryCtx detaches on second pause without canceling running sibling", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
		r1, r2 := f.calls[0], f.calls[1]
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		releaseR2, r2Exited := make(chan struct{}), make(chan struct{})
		var r2Live atomic.Bool

		exec := newBatchExecutor()
		exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				close(r1Entered)
				<-r2Entered
				f.backend.setHook(failAppend)
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				close(r2Entered)
				<-r1Entered
				defer close(r2Exited)
				<-releaseR2
				r2Live.Store(ctx.Err() == nil)
				return returned(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		execCtx := context.Background()
		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batch.Execute(execCtx); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
		}

		// Second pause with a distinct retryCtx; canceling retryCtx AFTER
		// RetryCommit returns must NOT cancel R2 because detachRetryCtx ran.
		retryCtx, cancelRetry := context.WithCancel(context.Background())
		if _, err := batch.RetryCommit(retryCtx); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("second pause RetryCommit() = %v, want ErrAcceptanceUnknown", err)
		}
		cancelRetry()

		close(releaseR2)
		waitCh(t, r2Exited, "R2 exit after detached retryCtx cancel")
		if !r2Live.Load() {
			t.Fatal("canceling detached retryCtx unexpectedly canceled R2")
		}

		f.backend.setHook(nil)
		res, err := batch.RetryCommit(execCtx)
		if err != nil || res.Settled != 2 {
			t.Fatalf("final RetryCommit() = %+v, %v", res, err)
		}
	})

	t.Run("already-canceled distinct retryCtx cancels running sibling", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}})
		r1, r2 := f.calls[0], f.calls[1]
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = func(toolexec.ClassifyInput) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				close(r1Entered)
				<-r2Entered
				f.backend.setHook(failAppend)
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				return toolexec.Outcome{}, ctx.Err()
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		batch, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: f.calls, Limits: commitLimits()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batch.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() err = %v, want ErrAcceptanceUnknown", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		f.backend.setHook(nil)
		res, err := batch.RetryCommit(canceledCtx)
		if !errors.Is(err, context.Canceled) || res.Settled != 2 {
			t.Fatalf("RetryCommit(canceledCtx) = %+v, %v; want Settled=2, context.Canceled", res, err)
		}
	})
}

// requireAbandoned checks that call has an accepted ToolInvocation but no
// ToolDisposition in both the gate Snapshot and a fresh storage Load.
func requireAbandoned(t *testing.T, f *fixture, call session.RequestedCallID) {
	t.Helper()
	for _, snap := range f.both(t) {
		if _, ok := invocationOf(snap, call); !ok {
			t.Fatalf("abandoned call %v has no accepted ToolInvocation", call)
		}
		if d, ok := dispositionOf(snap, call); ok {
			t.Fatalf("abandoned call %v committed disposition %+v", call, d)
		}
	}
}

func TestBatchWorkAbandonedSerialLeavesCallUnsettled(t *testing.T) {
	errUser := errors.New("user stop")
	for name, tc := range map[string]struct {
		cancel  bool
		wantErr error
	}{
		"after opCtx cancel": {cancel: true, wantErr: context.Canceled},
		"live opCtx":         {wantErr: toolexec.ErrWorkAbandoned},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBatchFixture(t, []callSpec{{name: "write"}, {name: "write"}})
			m1, m2 := f.calls[0], f.calls[1]
			opCtx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			exec := newBatchExecutor()
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				if in.Invocation.CallID() != m1 {
					return toolexec.Outcome{}, errors.New("unexpected execution after abandonment")
				}
				if tc.cancel {
					cancel(errUser)
					<-ctx.Done()
				}
				return toolexec.Outcome{}, fmt.Errorf("settlement wrapper: %w", toolexec.ErrWorkAbandoned)
			}

			res, err := newTestBatch(t, f, exec).Execute(opCtx)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Execute() err = %v, want %v", err, tc.wantErr)
			}
			if res.Settled != 0 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{m1}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m2}) {
				t.Fatalf("Execute() res = %+v", res)
			}
			if exec.prepareCount(m2) != 0 {
				t.Fatal("next call prepared after abandonment")
			}
			requireAbandoned(t, f, m1)
		})
	}
}

func TestBatchWorkAbandonedParallelCooperativeSibling(t *testing.T) {
	t.Run("live opCtx", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
		r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
		r1Exited, r2Entered := make(chan struct{}), make(chan struct{})

		exec := newBatchExecutor()
		exec.classify = classifyByName
		exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				defer close(r1Exited)
				<-r2Entered
				return returned(session.ToolReturnSuccess, "r1"), nil
			case r2:
				close(r2Entered)
				<-r1Exited
				return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
			default:
				return toolexec.Outcome{}, errors.New("unexpected execution after abandonment")
			}
		}

		res, err := newTestBatch(t, f, exec).Execute(context.Background())
		if !errors.Is(err, toolexec.ErrWorkAbandoned) {
			t.Fatalf("Execute() err = %v, want ErrWorkAbandoned", err)
		}
		if res.Settled != 1 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
			t.Fatalf("Execute() res = %+v", res)
		}
		requireDisposition(t, f.both(t), r1, returned(session.ToolReturnSuccess, "r1"))
		requireAbandoned(t, f, r2)
	})

	t.Run("after opCtx cancel", func(t *testing.T) {
		f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
		r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		opCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exec := newBatchExecutor()
		exec.classify = classifyByName
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID() {
			case r1:
				close(r1Entered)
				<-r2Entered
				<-ctx.Done()
				return toolexec.Outcome{}, ctx.Err()
			case r2:
				close(r2Entered)
				<-r1Entered
				cancel()
				<-ctx.Done()
				return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
			default:
				return toolexec.Outcome{}, errors.New("unexpected execution after abandonment")
			}
		}

		res, err := newTestBatch(t, f, exec).Execute(opCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Execute() err = %v, want context.Canceled", err)
		}
		if res.Settled != 1 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
			t.Fatalf("Execute() res = %+v", res)
		}
		requireDisposition(t, f.both(t), r1, indeterminate(session.ToolIndeterminateExecutorLost))
		requireAbandoned(t, f, r2)
	})
}

func TestBatchWorkAbandonedPreservesSiblingExecuteError(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			return toolexec.Outcome{}, errExecute
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done() // R1 failed and canceled waveCtx
			return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
		default:
			return toolexec.Outcome{}, errors.New("unexpected execution after stopping")
		}
	}

	// Either worker result may reach the coordinator first; both orders must
	// keep errExecute primary.
	res, err := newTestBatch(t, f, exec).Execute(context.Background())
	if !errors.Is(err, errExecute) || errors.Is(err, toolexec.ErrWorkAbandoned) {
		t.Fatalf("Execute() err = %v, want errExecute", err)
	}
	if res.Settled != 1 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("Execute() res = %+v", res)
	}
	requireDisposition(t, f.both(t), r1, indeterminate(session.ToolIndeterminateOther))
	requireAbandoned(t, f, r2)
}

func TestBatchWorkAbandonedAfterSiblingCaptureFailure(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			close(r1Entered)
			<-r2Entered
			return toolexec.Outcome{}, nil // invalid empty Outcome -> ErrCaptureFailed
		case r2:
			close(r2Entered)
			<-r1Entered
			<-ctx.Done() // R1 capture failure canceled waveCtx
			return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
		default:
			return toolexec.Outcome{}, errors.New("unexpected execution after stopping")
		}
	}

	res, err := newTestBatch(t, f, exec).Execute(context.Background())
	if !errors.Is(err, toolexec.ErrCaptureFailed) {
		t.Fatalf("Execute() err = %v, want ErrCaptureFailed", err)
	}
	if res.Settled != 0 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r1, r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("Execute() res = %+v", res)
	}
	requireAbandoned(t, f, r1)
	requireAbandoned(t, f, r2)
}

func TestBatchWorkAbandonedDrainedAfterSiblingPause(t *testing.T) {
	f := newBatchFixture(t, []callSpec{{name: "read"}, {name: "read"}, {name: "write"}})
	r1, r2, m3 := f.calls[0], f.calls[1], f.calls[2]
	r2Entered, releaseR2 := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseR2) }) })

	exec := newBatchExecutor()
	exec.classify = classifyByName
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.CallID() {
		case r1:
			<-r2Entered
			f.backend.setHook(failAppend) // R1's disposition commit pauses
			return returned(session.ToolReturnSuccess, "r1"), nil
		case r2:
			close(r2Entered)
			<-releaseR2
			return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
		default:
			return toolexec.Outcome{}, errors.New("unexpected execution after abandonment")
		}
	}

	batch := newTestBatch(t, f, exec)
	paused, err := batch.Execute(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || !slices.Equal(paused.UnsettledInvoked, []session.RequestedCallID{r1, r2}) {
		t.Fatalf("Execute() = %+v, %v; want ErrAcceptanceUnknown", paused, err)
	}

	// R2 abandons while paused; RetryCommit settles R1 and then drains R2.
	releaseOnce.Do(func() { close(releaseR2) })
	f.backend.setHook(nil)
	res, err := batch.RetryCommit(context.Background())
	if !errors.Is(err, toolexec.ErrWorkAbandoned) {
		t.Fatalf("RetryCommit() err = %v, want ErrWorkAbandoned", err)
	}
	if res.Settled != 1 || !slices.Equal(res.UnsettledInvoked, []session.RequestedCallID{r2}) || !slices.Equal(res.UnsettledUninvoked, []session.RequestedCallID{m3}) {
		t.Fatalf("RetryCommit() res = %+v", res)
	}
	requireDisposition(t, f.both(t), r1, returned(session.ToolReturnSuccess, "r1"))
	requireAbandoned(t, f, r2)
	if exec.prepareCount(m3) != 0 {
		t.Fatal("m3 prepared after abandonment")
	}
}

func TestBatchWorkAbandonedAttributesAdmissionCause(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parallel bool
		trigger  func(*fixture) error
		wantErr  error
	}{
		{
			name:    "serial gate shutdown",
			trigger: func(f *fixture) error { return f.shutdown() },
			wantErr: resourcegroup.ErrGroupShuttingDown,
		},
		{
			name:     "parallel gate shutdown",
			parallel: true,
			trigger:  func(f *fixture) error { return f.shutdown() },
			wantErr:  resourcegroup.ErrGroupShuttingDown,
		},
		{
			name:    "serial lease loss",
			trigger: func(f *fixture) error { return f.loseLease() },
			wantErr: context.Canceled,
		},
		{
			name:     "parallel lease loss",
			parallel: true,
			trigger:  func(f *fixture) error { return f.loseLease() },
			wantErr:  context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			specs := []callSpec{{name: "write"}, {name: "write"}}
			if tc.parallel {
				specs = []callSpec{{name: "read"}, {name: "read"}, {name: "write"}}
			}
			f := newBatchFixture(t, specs)
			entered := make(chan struct{}, 2)
			triggerReady := make(chan struct{})

			exec := newBatchExecutor()
			if tc.parallel {
				exec.classify = classifyByName
			}
			exec.execute = func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
				entered <- struct{}{}
				<-triggerReady
				<-ctx.Done()
				return toolexec.Outcome{}, toolexec.ErrWorkAbandoned
			}

			type result struct {
				res toolexec.BatchResult
				err error
			}
			done := make(chan result, 1)
			go func() {
				res, err := newTestBatch(t, f, exec).Execute(context.Background())
				done <- result{res: res, err: err}
			}()

			wantEntered := 1
			if tc.parallel {
				wantEntered = 2
			}
			for range wantEntered {
				waitCh(t, entered, "worker entry")
			}
			close(triggerReady)
			if err := tc.trigger(f); err != nil {
				t.Fatal(err)
			}

			got := <-done
			if !errors.Is(got.err, tc.wantErr) || errors.Is(got.err, toolexec.ErrWorkAbandoned) {
				t.Fatalf("Execute() err = %v; want %v without ErrWorkAbandoned", got.err, tc.wantErr)
			}
			wantInvoked := f.calls[:wantEntered]
			wantUninvoked := f.calls[wantEntered:]
			if got.res.Settled != 0 || !slices.Equal(got.res.UnsettledInvoked, wantInvoked) || !slices.Equal(got.res.UnsettledUninvoked, wantUninvoked) {
				t.Fatalf("Execute() res = %+v; want invoked=%v uninvoked=%v", got.res, wantInvoked, wantUninvoked)
			}
			if exec.prepareCount(wantUninvoked[0]) != 0 {
				t.Fatal("subsequent call prepared after abandonment")
			}
		})
	}
}
