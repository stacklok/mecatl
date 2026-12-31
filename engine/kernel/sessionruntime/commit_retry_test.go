package sessionruntime_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

func TestCommitRetryPolicyValidate(t *testing.T) {
	var randCalled atomic.Bool
	goodRand := func() float64 {
		randCalled.Store(true)
		return 0.5
	}

	valid := map[string]sessionruntime.CommitRetryPolicy{
		"zero manual mode": {},
		"minimal enabled":  {BaseBackoff: 10 * time.Millisecond, MaxBackoff: 10 * time.Millisecond},
		"exponential":      {BaseBackoff: 10 * time.Millisecond, MaxBackoff: time.Second},
		"bounded attempts": {BaseBackoff: 10 * time.Millisecond, MaxBackoff: time.Second, MaxAttempts: 2},
		"bounded budget":   {BaseBackoff: 10 * time.Millisecond, MaxBackoff: time.Second, RecoveryBudget: 5 * time.Second},
		"all fields": {
			BaseBackoff:    10 * time.Millisecond,
			MaxBackoff:     time.Second,
			MaxAttempts:    5,
			RecoveryBudget: 30 * time.Second,
			Rand:           goodRand,
		},
	}
	for name, p := range valid {
		t.Run("valid/"+name, func(t *testing.T) {
			if err := p.Validate(); err != nil {
				t.Fatalf("Validate() = %v; want nil", err)
			}
			cfg := newHost().config()
			cfg.CommitRetry = p
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Config.Validate() = %v; want nil", err)
			}
		})
	}
	if randCalled.Load() {
		t.Fatal("Validate() called Rand")
	}

	invalid := map[string]sessionruntime.CommitRetryPolicy{
		"negative base":              {BaseBackoff: -time.Millisecond, MaxBackoff: time.Second},
		"negative max":               {BaseBackoff: time.Millisecond, MaxBackoff: -time.Second},
		"negative budget":            {BaseBackoff: time.Millisecond, MaxBackoff: time.Second, RecoveryBudget: -time.Second},
		"negative attempts":          {BaseBackoff: time.Millisecond, MaxBackoff: time.Second, MaxAttempts: -1},
		"zero base with max":         {MaxBackoff: time.Second},
		"zero base with attempts":    {MaxAttempts: 3},
		"zero base with budget":      {RecoveryBudget: time.Second},
		"zero base with rand":        {Rand: goodRand},
		"enabled missing max":        {BaseBackoff: time.Millisecond},
		"base exceeds max":           {BaseBackoff: 2 * time.Second, MaxBackoff: time.Second},
		"enabled max attempts == 1":  {BaseBackoff: time.Millisecond, MaxBackoff: time.Second, MaxAttempts: 1},
		"zero base max attempts ==1": {MaxAttempts: 1},
	}
	for name, p := range invalid {
		t.Run("invalid/"+name, func(t *testing.T) {
			if err := p.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Fatalf("Validate() = %v; want sessiongate.ErrInvalid", err)
			}
			cfg := newHost().config()
			cfg.CommitRetry = p
			if err := cfg.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Fatalf("Config.Validate() = %v; want sessiongate.ErrInvalid", err)
			}
		})
	}
	if randCalled.Load() {
		t.Fatal("Validate() called Rand on invalid policies")
	}
}

func TestCommitStatusPhaseAndValue(t *testing.T) {
	for p, want := range map[sessionruntime.CommitStatusPhase]struct {
		valid bool
		str   string
	}{
		sessionruntime.CommitStatusPhase(0):     {false, "CommitStatusPhase(0)"},
		sessionruntime.CommitStatusCleared:      {true, "cleared"},
		sessionruntime.CommitStatusWaitingRetry: {true, "waiting-retry"},
		sessionruntime.CommitStatusRetrying:     {true, "retrying"},
		sessionruntime.CommitStatusPhase(99):    {false, "CommitStatusPhase(99)"},
		sessionruntime.CommitStatusPhase(-1):    {false, "CommitStatusPhase(-1)"},
	} {
		if got := p.Valid(); got != want.valid {
			t.Errorf("CommitStatusPhase(%d).Valid() = %v; want %v", int(p), got, want.valid)
		}
		if got := p.String(); got != want.str {
			t.Errorf("CommitStatusPhase(%d).String() = %q; want %q", int(p), got, want.str)
		}
	}

	tsUTC := time.Date(2026, 5, 6, 7, 8, 9, 123, time.UTC)
	tsLoc := tsUTC.In(time.FixedZone("UTC+2", 2*3600))
	a := sessionruntime.CommitStatus{
		Phase:         sessionruntime.CommitStatusWaitingRetry,
		Attempt:       2,
		MaxAttempts:   5,
		NextAttemptAt: tsUTC,
		Proposal:      history.CommitRef{Sequence: 7},
	}
	b := a.Clone()
	b.NextAttemptAt = tsLoc
	if !a.Equal(b) {
		t.Fatalf("Equal() = false for same instant in different zones: %+v vs %+v", a, b)
	}
	b.Attempt = 3
	if a.Equal(b) {
		t.Fatal("Equal() = true for different Attempt")
	}
}

// fixedRand returns a deterministic jitter function always yielding u.
func fixedRand(u float64) func() float64 { return func() float64 { return u } }

// failFirstN fails the first n appends using h, then delegates to next.
func failFirstN(n int32, h appendHook) appendHook {
	var seen atomic.Int32
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		if seen.Add(1) <= n {
			return h(ctx, next)
		}
		return next(ctx)
	}
}

// failWithErr returns an appendHook that fails without appending using err.
func failWithErr(err error) appendHook {
	return func(context.Context, func(context.Context) (history.Observation, error)) (history.Observation, error) {
		return history.Observation{}, err
	}
}

// commitAsync runs an out-of-band root-instructions commit on a goroutine and
// returns its result channel.
func commitAsync(rt *sessionruntime.SessionRuntime, text string) <-chan struct {
	res session.CommitResult
	err error
} {
	ch := make(chan struct {
		res session.CommitResult
		err error
	}, 1)
	go func() {
		res, err := commitRoot(rt, text)
		ch <- struct {
			res session.CommitResult
			err error
		}{res, err}
	}()
	return ch
}

// doneNotifyContext is a non-canceling context.Context that closes entered on
// its first Done call. WaitCommit evaluates waitCtx.Done() only inside
// awaitCommit after locking r.mu and capturing the running commitOp, so waiting
// on entered deterministically synchronizes attachment to that attempt.
type doneNotifyContext struct {
	once    sync.Once
	entered chan struct{}
}

func (*doneNotifyContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*doneNotifyContext) Err() error                  { return nil }
func (*doneNotifyContext) Value(any) any               { return nil }
func (c *doneNotifyContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return nil
}

// waitCommitAsync starts WaitCommit on a goroutine and waits until it has
// attached to the currently running commit attempt before returning its result
// channel.
func waitCommitAsync(t *testing.T, rt *sessionruntime.SessionRuntime) <-chan struct {
	res session.CommitResult
	err error
} {
	t.Helper()
	ctx := &doneNotifyContext{entered: make(chan struct{})}
	ch := make(chan struct {
		res session.CommitResult
		err error
	}, 1)
	go func() {
		res, err := rt.WaitCommit(ctx)
		ch <- struct {
			res session.CommitResult
			err error
		}{res, err}
	}()
	select {
	case <-ctx.entered:
	case out := <-ch:
		t.Fatalf("WaitCommit returned before attaching = %+v, %v", out.res, out.err)
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for WaitCommit to attach")
	}
	return ch
}

// requireCommitStatusEvent reads the next event from sub and verifies it is
// EventCommitStatus with the expected phase and attempt.
func requireCommitStatusEvent(t *testing.T, sub *sessionruntime.Subscription, phase sessionruntime.CommitStatusPhase, attempt int) *sessionruntime.CommitStatusEvent {
	t.Helper()
	ev := nextEvent(t, sub)
	if ev.Kind != sessionruntime.EventCommitStatus || ev.CommitStatus == nil {
		t.Fatalf("event = %v (%+v); want EventCommitStatus", ev.Kind, ev)
	}
	if ev.CommitStatus.Status.Phase != phase || ev.CommitStatus.Status.Attempt != attempt {
		t.Fatalf("CommitStatus = %+v; want phase=%v attempt=%d", ev.CommitStatus, phase, attempt)
	}
	return ev.CommitStatus
}

// requireNoCommitStatus verifies a fresh SubscribeState reports no active
// commit retry status.
func requireNoCommitStatus(t *testing.T, rt *sessionruntime.SessionRuntime, when string) {
	t.Helper()
	st, sub := subscribe(t, rt, sessionruntime.SubscribeOptions{})
	sub.Close()
	if st.CommitStatus != nil {
		t.Fatalf("SubscribeState.CommitStatus %s = %+v; want nil", when, st.CommitStatus)
	}
}

// TestCommitRetryCreateStaysSingleAttempt verifies SessionRuntime.Create never
// retries its root commit even when Config.CommitRetry is enabled.
func TestCommitRetryCreateStaysSingleAttempt(t *testing.T) {
	h := newHost()
	st := h.instrument()
	st.setHook(failAppend)
	h.tweak = func(c *sessionruntime.Config) {
		c.CommitRetry = sessionruntime.CommitRetryPolicy{
			BaseBackoff: 100 * time.Millisecond,
			MaxBackoff:  time.Second,
			Rand:        fixedRand(0.5),
		}
	}
	_, g := h.group(t)
	rt, sid, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(h.config()))
	if !errors.Is(err, session.ErrAcceptanceUnknown) || rt != nil || sid == (session.RunID{}).SessionID() {
		t.Fatalf("Create() = %v, %v, %v; want nil, non-zero sid, ErrAcceptanceUnknown", rt, sid, err)
	}
	if got := st.appends.Load(); got != 1 {
		t.Fatalf("Create appends = %d; want 1 (single-attempt)", got)
	}
}

// TestCommitRetryOutOfBandBackoffAndBusy exercises deterministic fake-clock
// exponential backoff, identical frozen proposal resubmission, commitOp.running
// busy/WaitCommit semantics, late SubscribeState.CommitStatus, and resolution.
func TestCommitRetryOutOfBandBackoffAndBusy(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: 100 * time.Millisecond,
		MaxBackoff:  250 * time.Millisecond,
		Rand:        fixedRand(0.5), // delays: 50ms, 100ms, 125ms, 125ms
	}
	for name, hook := range map[string]appendHook{
		"fail before append": failFirstN(3, failAppend),
		"lost ack":           failFirstN(3, lostAckAppend),
	} {
		t.Run(name, func(t *testing.T) {
			p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
				c.CommitRetry = policy
			})
			beforeRecords := p.snapshot(t).RecordCount()
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			p.store.setHook(hook)
			baseLog := len(p.store.appendLog())

			// Both the synchronous Commit waiter and a detached WaitCommit caller
			// observe the recovered result.
			done := commitAsync(p.rt, "retry-me")

			// Attempt 1 failed -> waiting for attempt 2 at +50ms.
			t0 := p.h.commitClock.Now()
			d1 := t0.Add(50 * time.Millisecond)
			p.h.commitClock.WaitForDeadline(t, d1)

			// Verify live subscriber event and late SubscribeState.CommitStatus.
			w1 := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)
			if w1.Source != sessionruntime.CommitSourceOutOfBand || w1.Stage != sessionruntime.RunStageInitial || !w1.Status.NextAttemptAt.Equal(d1) || w1.Status.Proposal == (history.CommitRef{}) {
				t.Fatalf("WaitingRetry(2) = %+v", w1)
			}
			if next := w1.Status.NextAttemptAt; next.Location() != time.UTC || strings.Contains(next.String(), "m=") {
				t.Fatalf("NextAttemptAt = %v; want UTC without monotonic reading", next)
			}
			lateState, lateSub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			if lateState.CommitStatus == nil || !lateState.CommitStatus.Status.Equal(w1.Status) {
				t.Fatalf("late SubscribeState.CommitStatus = %+v; want %+v", lateState.CommitStatus, w1.Status)
			}

			// While backing off, commitOp.running == true -> Commit and RetryCommit
			// return ErrBusy (never ErrPendingCommit), and WaitCommit waits.
			if _, err := commitRoot(p.rt, "competing"); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("Commit during backoff = %v; want ErrBusy", err)
			}
			if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("RetryCommit during backoff = %v; want ErrBusy", err)
			}
			waitDone := waitCommitAsync(t, p.rt)

			// Advance to attempt 2 (+50ms) -> fails -> waits +100ms for attempt 3.
			// Retrying(2) and WaitingRetry(3) coalesce in the unread tail into WaitingRetry(3).
			p.h.commitClock.Advance(50 * time.Millisecond)
			d2 := p.h.commitClock.Now().Add(100 * time.Millisecond)
			p.h.commitClock.WaitForDeadline(t, d2)
			w2 := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 3)
			if !w2.Status.NextAttemptAt.Equal(d2) || w2.Status.Proposal != w1.Status.Proposal {
				t.Fatalf("WaitingRetry(3) = %+v", w2)
			}

			// Advance to attempt 3 (+100ms) -> fails -> capped ceiling 250ms * 0.5 = 125ms.
			p.h.commitClock.Advance(100 * time.Millisecond)
			d3 := p.h.commitClock.Now().Add(125 * time.Millisecond)
			p.h.commitClock.WaitForDeadline(t, d3)
			w3 := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 4)
			if !w3.Status.NextAttemptAt.Equal(d3) {
				t.Fatalf("WaitingRetry(4) = %+v; want next=%v", w3, d3)
			}

			// Advance to attempt 4 (+125ms) -> succeeds! EventCommitted prunes the
			// unread Retrying(4) slot for both subscribers.
			p.h.commitClock.Advance(125 * time.Millisecond)
			out := receive(t, done)
			if out.err != nil || !out.res.Accepted {
				t.Fatalf("Commit() = %+v, %v; want accepted", out.res, out.err)
			}
			wout := receive(t, waitDone)
			if wout.err != nil || !wout.res.Accepted || wout.res.Head != out.res.Head {
				t.Fatalf("WaitCommit() = %+v, %v; want matching accepted result", wout.res, wout.err)
			}

			requireEvents(t, sub, committed)
			requireEvents(t, lateSub, committed)

			// SubscribeState.CommitStatus is cleared.
			afterState, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			if afterState.CommitStatus != nil {
				t.Fatalf("SubscribeState.CommitStatus after commit = %+v; want nil", afterState.CommitStatus)
			}

			// Exact same frozen Proposal was submitted on all 4 attempts, and only 1
			// durable record was added.
			log := p.store.appendLog()[baseLog:]
			if len(log) != 4 {
				t.Fatalf("append count = %d; want 4", len(log))
			}
			for i, rec := range log {
				if rec.proposal != w1.Status.Proposal {
					t.Fatalf("attempt %d proposal = %v; want %v", i+1, rec.proposal, w1.Status.Proposal)
				}
			}
			if got := p.snapshot(t).RecordCount(); got != beforeRecords+1 {
				t.Fatalf("RecordCount = %d; want %d", got, beforeRecords+1)
			}
		})
	}
}

// TestCommitRetryOutOfBandCanceledWaiter verifies that canceling Commit's
// waitCtx during backoff detaches only that caller: automatic retry continues
// and a later WaitCommit receives the recovered result.
func TestCommitRetryOutOfBandCanceledWaiter(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
		c.CommitRetry = sessionruntime.CommitRetryPolicy{
			BaseBackoff: 100 * time.Millisecond,
			MaxBackoff:  time.Second,
			Rand:        fixedRand(0.5),
		}
	})
	p.store.setHook(failFirstN(1, failAppend))
	baseLog := len(p.store.appendLog())

	waitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	commitErr := make(chan error, 1)
	go func() {
		_, err := p.rt.Commit(waitCtx, func(a *sessionruntime.Authoring) error {
			return a.ReplaceRootInstructions(rootInstructions("detached"))
		})
		commitErr <- err
	}()
	p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
	cancel()
	if err := receive(t, commitErr); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit() after waitCtx cancel = %v; want context.Canceled", err)
	}

	waitDone := waitCommitAsync(t, p.rt)
	p.h.commitClock.Advance(50 * time.Millisecond)
	out := receive(t, waitDone)
	if out.err != nil || !out.res.Accepted {
		t.Fatalf("WaitCommit() = %+v, %v; want recovered accepted result", out.res, out.err)
	}
	if got := len(p.store.appendLog()) - baseLog; got != 2 {
		t.Fatalf("append count = %d; want 2", got)
	}
}

// TestCommitRetryOutOfBandCapsAndManualRetry verifies MaxAttempts,
// RecoveryBudget, non-transient ErrCorrupt/ErrLimitExceeded short-circuits,
// CommitStatusCleared emission, and strictly single-attempt manual RetryCommit.
func TestCommitRetryOutOfBandCapsAndManualRetry(t *testing.T) {
	t.Run("MaxAttempts falls back to paused and manual RetryCommit is single-attempt", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: 100 * time.Millisecond,
				MaxBackoff:  time.Second,
				MaxAttempts: 2,
				Rand:        fixedRand(0.5),
			}
		})
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		p.store.setHook(failAppend)
		baseLog := len(p.store.appendLog())

		done := commitAsync(p.rt, "capped")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		w := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)
		if w.Status.MaxAttempts != 2 {
			t.Fatalf("MaxAttempts = %d; want 2", w.Status.MaxAttempts)
		}

		p.h.commitClock.Advance(50 * time.Millisecond)
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Commit() = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 2 {
			t.Fatalf("append count = %d; want 2", got)
		}
		// Cleared coalesces over unread Retrying(2) in the tail.
		cleared := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusCleared, 0)
		if cleared.Status != (sessionruntime.CommitStatus{Phase: sessionruntime.CommitStatusCleared}) {
			t.Fatalf("cleared status has non-zero metadata: %+v", cleared.Status)
		}
		st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.CommitStatus != nil {
			t.Fatalf("SubscribeState.CommitStatus after cap pause = %+v; want nil", st.CommitStatus)
		}

		// Now paused: Commit returns ErrPendingCommit, and manual RetryCommit
		// executes strictly 1 attempt (not 2!).
		if _, err := commitRoot(p.rt, "blocked"); !errors.Is(err, sessiongate.ErrPendingCommit) {
			t.Fatalf("Commit while paused = %v; want ErrPendingCommit", err)
		}
		if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("manual RetryCommit = %v; want ErrAcceptanceUnknown", err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 3 {
			t.Fatalf("append count after manual RetryCommit = %d; want 3 (single attempt)", got)
		}
		p.store.setHook(nil)
		res, err := p.rt.RetryCommit(context.Background())
		if err != nil || !res.Accepted {
			t.Fatalf("manual RetryCommit after recovery = %+v, %v", res, err)
		}
	})

	t.Run("RecoveryBudget stops without sleeping when delay exceeds remaining", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff:    100 * time.Millisecond,
				MaxBackoff:     time.Second,
				RecoveryBudget: 80 * time.Millisecond, // attempt 1->2 delay 50ms fits; 2->3 delay 100ms > 30ms remaining!
				Rand:           fixedRand(0.5),
			}
		})
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		p.store.setHook(failAppend)
		baseLog := len(p.store.appendLog())

		done := commitAsync(p.rt, "budget")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)
		p.h.commitClock.Advance(50 * time.Millisecond)

		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Commit() = %v; want ErrAcceptanceUnknown", out.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 2 {
			t.Fatalf("append count = %d; want 2", got)
		}
		requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusCleared, 0)
	})

	for name, injected := range map[string]error{
		"history.ErrCorrupt":     history.ErrCorrupt,
		"codec.ErrLimitExceeded": codec.ErrLimitExceeded,
	} {
		t.Run("non-transient short-circuit/"+name, func(t *testing.T) {
			p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
				c.CommitRetry = sessionruntime.CommitRetryPolicy{
					BaseBackoff: 100 * time.Millisecond,
					MaxBackoff:  time.Second,
					Rand:        fixedRand(0.5),
				}
			})
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			p.store.setHook(failWithErr(injected))
			baseLog := len(p.store.appendLog())

			_, err := commitRoot(p.rt, "non-transient")
			if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, injected) {
				t.Fatalf("Commit() = %v; want ErrAcceptanceUnknown wrapping %v", err, injected)
			}
			if got := len(p.store.appendLog()) - baseLog; got != 1 {
				t.Fatalf("append count = %d; want 1 (no retry)", got)
			}
			// No WaitingRetry or spurious Cleared event was emitted.
			checkCtx, cancel := context.WithCancel(context.Background())
			cancel()
			if ev, err := sub.Next(checkCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected subscriber event = %+v, %v", ev, err)
			}
		})
	}
}

// TestCommitRetryOutOfBandNonUncertainStops verifies ErrConflict and
// ErrRetryExpired exit the retry loop immediately and emit CommitStatusCleared.
func TestCommitRetryOutOfBandNonUncertainStops(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window int64
		hook   appendHook
		want   error
	}{
		{"ErrConflict", 16, failFirstN(1, failAppend), session.ErrConflict},
		{"ErrRetryExpired", 1, failFirstN(1, lostAckAppend), session.ErrRetryExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
				c.History.RetryWindow = tc.window
				c.CommitRetry = sessionruntime.CommitRetryPolicy{
					BaseBackoff: 100 * time.Millisecond,
					MaxBackoff:  time.Second,
					Rand:        fixedRand(0.5),
				}
			})
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			p.store.setHook(tc.hook)

			done := commitAsync(p.rt, "racing")
			p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
			requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)

			// An external writer advances storage while we back off.
			p.store.setHook(nil)
			p.commitBehind(t, p.sid)
			p.h.commitClock.Advance(50 * time.Millisecond)

			out := receive(t, done)
			if !errors.Is(out.err, tc.want) {
				t.Fatalf("Commit() = %+v, %v; want %v", out.res, out.err, tc.want)
			}
			cleared := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusCleared, 0)
			if cleared.Status != (sessionruntime.CommitStatus{Phase: sessionruntime.CommitStatusCleared}) {
				t.Fatalf("cleared = %+v", cleared)
			}
			st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			if st.CommitStatus != nil {
				t.Fatalf("SubscribeState.CommitStatus = %+v; want nil", st.CommitStatus)
			}
		})
	}
}

// TestCommitRetryOutOfBandShutdownAndLeaseLoss covers graceful long Shutdown
// drain (including single-shot early wakeup without busy-looping), forced
// Shutdown abort, and lease loss during backoff.
func TestCommitRetryOutOfBandShutdownAndLeaseLoss(t *testing.T) {
	t.Run("graceful Shutdown wakes early once then drains long simulated outage", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: 10 * time.Minute,
				MaxBackoff:  30 * time.Minute,
				Rand:        fixedRand(0.5), // delays: 5m, 10m, 15m
			}
		})
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		p.store.setHook(failFirstN(2, failAppend))
		baseLog := len(p.store.appendLog())

		done := commitAsync(p.rt, "flush-on-shutdown")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(5*time.Minute))
		requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)

		// Start graceful Shutdown with generous drainCtx: wakes attempt 2 early!
		shutDone := make(chan error, 1)
		go func() { shutDone <- p.rt.Shutdown(context.Background()) }()

		// Attempt 2 runs immediately (still fails) and schedules attempt 3 at +10m
		// WITHOUT busy-looping (shutdownWake was already closed).
		d3 := p.h.commitClock.Now().Add(10 * time.Minute)
		p.h.commitClock.WaitForDeadline(t, d3)
		if got := len(p.store.appendLog()) - baseLog; got != 2 {
			t.Fatalf("append count before clock advance = %d; want 2 (no busy loop)", got)
		}
		select {
		case err := <-shutDone:
			t.Fatalf("Shutdown returned early: %v", err)
		default:
		}

		// Advance 10 minutes on commitClock (lease remains alive on host.clock) ->
		// attempt 3 succeeds and Shutdown completes cleanly!
		p.h.commitClock.Advance(10 * time.Minute)
		out := receive(t, done)
		if out.err != nil || !out.res.Accepted {
			t.Fatalf("Commit() = %+v, %v; want accepted", out.res, out.err)
		}
		if err := receive(t, shutDone); err != nil {
			t.Fatalf("Shutdown() = %v; want nil", err)
		}
		// Unread Retrying/WaitingRetry slots were pruned by EventCommitted.
		requireEvents(t, sub, committed)
		if _, err := sub.Next(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("sub.Next() after Shutdown = %v; want ErrGroupShuttingDown", err)
		}
	})

	t.Run("forced Shutdown drain expiry aborts backoff immediately", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: time.Hour,
				MaxBackoff:  time.Hour,
				Rand:        fixedRand(0.5),
			}
		})
		p.store.setHook(failAppend)
		done := commitAsync(p.rt, "abort-me")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))

		// Shutdown with already-canceled drainCtx aborts backoff immediately.
		err := p.rt.Shutdown(canceledContext())
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(canceled) = %v; want ErrUnresolvedWork + context.Canceled", err)
		}
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Commit() after forced Shutdown = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
	})

	t.Run("lease loss aborts backoff immediately", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: time.Hour,
				MaxBackoff:  time.Hour,
				Rand:        fixedRand(0.5),
			}
		})
		p.store.setHook(failAppend)
		baseLog := len(p.store.appendLog())

		done := commitAsync(p.rt, "lose-lease")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))

		// Supersede lease and advance group clock past renewal to trigger lease loss.
		p.store.superseded.Store(true)
		p.h.clock.Advance(renewInterval)

		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Commit() after lease loss = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 1 {
			t.Fatalf("append count = %d; want 1", got)
		}
	})

	t.Run("CommitStatusRetrying is live while retry storage call is in flight", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: 100 * time.Millisecond,
				MaxBackoff:  time.Second,
				Rand:        fixedRand(0.5),
			}
		})
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		b := newBarrier(t)
		var calls atomic.Int32
		p.store.setHook(func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
			if calls.Add(1) == 1 {
				return history.Observation{}, errStorage
			}
			return b.hook()(ctx, next)
		})

		done := commitAsync(p.rt, "retrying-phase")
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		w := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)

		p.h.commitClock.Advance(50 * time.Millisecond)
		b.await(t)

		// While attempt 2 is blocked in storage, subscribers see Retrying(2) and
		// late SubscribeState.CommitStatus reports Retrying(2) with zero NextAttemptAt.
		rEv := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusRetrying, 2)
		if !rEv.Status.NextAttemptAt.IsZero() || rEv.Status.Proposal != w.Status.Proposal {
			t.Fatalf("Retrying(2) = %+v", rEv)
		}
		midState, midSub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if midState.CommitStatus == nil || !midState.CommitStatus.Status.Equal(rEv.Status) {
			t.Fatalf("mid SubscribeState.CommitStatus = %+v; want %+v", midState.CommitStatus, rEv.Status)
		}
		b.open()
		out := receive(t, done)
		if out.err != nil || !out.res.Accepted {
			t.Fatalf("Commit() = %+v, %v", out.res, out.err)
		}
		requireEvents(t, sub, committed)
		requireEvents(t, midSub, committed)
	})
}

// failNthAppends applies h to every append whose 1-based ordinal is in fails.
func failNthAppends(h appendHook, fails ...int32) appendHook {
	set := make(map[int32]bool, len(fails))
	for _, n := range fails {
		set[n] = true
	}
	var seen atomic.Int32
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		if set[seen.Add(1)] {
			return h(ctx, next)
		}
		return next(ctx)
	}
}

// TestCommitRetryRunEveryStage verifies automatic commit retry across every run
// commit point (RequestCommit turn 1 & 2, OutcomeCommit, ToolInvocation,
// ToolDisposition with concurrent read wave, and normal/bulk/capture-failed
// Closeout), checking frozen proposal reuse, single-effect counts, and live
// status clearance before Invoke/tools run.
func TestCommitRetryRunEveryStage(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: 100 * time.Millisecond,
		MaxBackoff:  time.Second,
		Rand:        fixedRand(0.5), // first retry delay = 50ms
	}

	t.Run("RequestCommit OutcomeCommit ToolInvocation ToolDisposition Turn2Request Closeout", func(t *testing.T) {
		// Two-turn tool run commits in order:
		// 1: Turn 1 RequestCommit (fails once)
		// 2: Turn 1 OutcomeCommit (fails once)
		// 3: Parallel read R1 ToolInvocation (fails once)
		// 4: Parallel read R2 ToolInvocation (succeeds; R1 may finish during R2 or disposition backoff)
		// 5: First ToolDisposition (fails once)
		// 6: Second ToolDisposition (succeeds)
		// 7: Turn 2 RequestCommit (fails once)
		// 8: Turn 2 OutcomeCommit (succeeds)
		// 9: Closeout (fails once)
		// With 1 failure at each of those 6 distinct commits, failed ordinals are:
		//   1 (req1 fail), 2 (req1 ok),
		//   3 (out1 fail), 4 (out1 ok),
		//   5 (inv1 fail), 6 (inv1 ok),
		//   7 (inv2 ok),
		//   8 (dispA fail), 9 (dispA ok),
		//   10 (dispB ok),
		//   11 (req2 fail), 12 (req2 ok),
		//   13 (out2 ok),
		//   14 (close fail), 15 (close ok).
		r1Entered := make(chan struct{})
		r1Release := make(chan struct{})
		r1Done := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-r1Release:
			default:
				close(r1Release)
			}
		})
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if in.Invocation.Name() == "read1" {
				close(r1Entered)
				<-r1Release
				defer close(r1Done)
			}
			return textOutcome(session.ToolReturnSuccess, "ok:"+in.Invocation.Name()), nil
		}

		// Verify SubscribeState.CommitStatus is ALREADY nil inside Invoke (cleared
		// synchronously by onCommit after RequestCommit recovered).
		var statusDuringInvoke atomic.Bool
		var rtRef atomic.Pointer[sessionruntime.SessionRuntime]
		invCalls := atomic.Int32{}
		inv := &invoker{fn: func(_ context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
			n := invCalls.Add(1)
			if st, s, err := rtRef.Load().Subscribe(sessionruntime.SubscribeOptions{}); err == nil {
				if st.CommitStatus != nil {
					statusDuringInvoke.Store(true)
				}
				s.Close()
			}
			if n == 1 {
				return modelexec.Outcome{Response: callsResponse(
					requested("c1", "read1", `{}`),
					requested("c2", "read2", `{}`),
				)}, nil
			}
			return modelexec.Outcome{Response: textResponse("done")}, nil
		}}

		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.CommitRetry = policy
			c.ToolExecutor = exec
		})
		rtRef.Store(p.rt)
		baseLog := len(p.store.appendLog())
		p.store.setHook(failNthAppends(failAppend, 1, 3, 5, 8, 11, 14))

		run := startRun(t, p.rt, userRun("go"))
		done := waitAsync(context.Background(), run)

		// 1. RequestCommit turn 1 backoff: check Run.Status().CommitStatus & SubscribeState.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		st := run.Status()
		if st.State != sessionruntime.RunStateRunning || st.CommitStatus == nil || st.CommitStatus.Phase != sessionruntime.CommitStatusWaitingRetry || st.CommitStatus.Attempt != 2 {
			t.Fatalf("Run.Status during RequestCommit backoff = %+v", st)
		}
		subState, s1 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if subState.CommitStatus == nil || subState.CommitStatus.Source != sessionruntime.CommitSourceRun || subState.CommitStatus.Stage != sessionruntime.RunStageRequestCommit {
			t.Fatalf("SubscribeState during RequestCommit backoff = %+v", subState.CommitStatus)
		}
		s1.Close()
		p.h.commitClock.Advance(50 * time.Millisecond)

		// 2. OutcomeCommit turn 1 backoff.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		subState, s2 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if subState.CommitStatus == nil || subState.CommitStatus.Stage != sessionruntime.RunStageOutcomeCommit || subState.CommitStatus.RequestID == (session.ModelRequestID{}) {
			t.Fatalf("SubscribeState during OutcomeCommit backoff = %+v", subState.CommitStatus)
		}
		s2.Close()
		p.h.commitClock.Advance(50 * time.Millisecond)

		// 3. ToolInvocation (read1) backoff.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		subState, s3 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if subState.CommitStatus == nil || subState.CommitStatus.Stage != sessionruntime.RunStageTools {
			t.Fatalf("SubscribeState during ToolInvocation backoff = %+v", subState.CommitStatus)
		}
		s3.Close()
		p.h.commitClock.Advance(50 * time.Millisecond)

		// Wait until read1 worker is running, then let read2 finish into doneCh
		// and hit the ToolDisposition failure while read1 is released during backoff!
		receive(t, r1Entered)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		subState, sDisp := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if cs := subState.CommitStatus; cs == nil || cs.Stage != sessionruntime.RunStageTools || cs.Status.Phase != sessionruntime.CommitStatusWaitingRetry {
			t.Fatalf("SubscribeState during ToolDisposition backoff = %+v", cs)
		}
		sDisp.Close()
		// Release read1 WHILE read2's disposition is backing off and wait until
		// it has finished executing, so it settles into the wave's doneCh
		// during this backoff rather than after the retry.
		close(r1Release)
		receive(t, r1Done)
		p.h.commitClock.Advance(50 * time.Millisecond)

		// 5. Turn 2 RequestCommit backoff.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		subState, s4 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if subState.CommitStatus == nil || subState.CommitStatus.Stage != sessionruntime.RunStageRequestCommit || subState.CommitStatus.RunID == (session.RunID{}) || subState.CommitStatus.RequestID != (session.ModelRequestID{}) {
			t.Fatalf("SubscribeState during Turn 2 RequestCommit backoff = %+v", subState.CommitStatus)
		}
		s4.Close()
		p.h.commitClock.Advance(50 * time.Millisecond)

		// 6. Closeout backoff.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		subState, s5 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if subState.CommitStatus == nil || subState.CommitStatus.Stage != sessionruntime.RunStageCloseout {
			t.Fatalf("SubscribeState during Closeout backoff = %+v", subState.CommitStatus)
		}
		s5.Close()
		p.h.commitClock.Advance(50 * time.Millisecond)

		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted || out.res.Turns != 2 || out.res.ToolCalls != 2 {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		if statusDuringInvoke.Load() {
			t.Fatal("SubscribeState.CommitStatus was non-nil during Invoke")
		}
		if got := invCalls.Load(); got != 2 {
			t.Fatalf("Invoker calls = %d; want 2", got)
		}
		if exec.prepares.Load() != 2 || exec.executes.Load() != 2 {
			t.Fatalf("tool prepares=%d executes=%d; want 2, 2", exec.prepares.Load(), exec.executes.Load())
		}
		if st := run.Status(); st.State != sessionruntime.RunStateDone || st.CommitStatus != nil {
			t.Fatalf("final Run.Status = %+v; want Done with nil CommitStatus", st)
		}
		// Verify each retried commit resubmitted its exact frozen Proposal.
		log := p.store.appendLog()[baseLog:]
		if len(log) != 15 {
			t.Fatalf("append count = %d; want 15", len(log))
		}
		for _, pairStart := range []int{0, 2, 4, 7, 10, 13} {
			if log[pairStart].proposal != log[pairStart+1].proposal {
				t.Fatalf("retry pair at %d changed proposal: %v vs %v", pairStart, log[pairStart].proposal, log[pairStart+1].proposal)
			}
		}
	})

	t.Run("bulk closeout and capture-failed closeout retry", func(t *testing.T) {
		// Bulk closeout (MaxTurns: 1 on response requesting tools):
		// appends: 1=req1, 2=out1, 3=bulk closeout fail, 4=bulk closeout ok.
		inv, _ := turns(oneCall())
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.CommitRetry = policy })
		p.store.setHook(failNthAppends(failAppend, 3))
		in := userRun("limit")
		in.MaxTurns = 1
		run := startRun(t, p.rt, in)
		done := waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)
		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedLimit {
			t.Fatalf("bulk closeout run = %+v, %v", out.res, out.err)
		}

		// Capture-failed closeout (response exceeds PayloadLimits):
		// appends: 1=req1, 2=capture-failed closeout fail, 3=capture-failed closeout ok.
		oversized := textResponse(strings.Repeat("x", 2048))
		p2 := newPrepared(t, returning(modelexec.Outcome{Response: oversized}), func(c *sessionruntime.Config) {
			c.CommitRetry = policy
		})
		p2.store.setHook(failNthAppends(failAppend, 2))
		run2 := startRun(t, p2.rt, userRun("capture-fail"))
		done2 := waitAsync(context.Background(), run2)
		p2.h.commitClock.WaitForDeadline(t, p2.h.commitClock.Now().Add(50*time.Millisecond))
		p2.h.commitClock.Advance(50 * time.Millisecond)
		out2 := receive(t, done2)
		if !errors.Is(out2.err, modelexec.ErrCaptureFailed) || out2.res.EndReason != session.RunEndedCaptureFailed {
			t.Fatalf("capture-failed run = %+v, %v", out2.res, out2.err)
		}
	})
}

// TestCommitRetryRunCoalescingSmallBuffer proves that 105 failed attempts of
// one real StartRun commit (RequestCommit and OutcomeCommit via
// Interaction.RetryCommit, ToolInvocation via toolexec.Batch, and Closeout)
// coalesce into a single unread EventCommitStatus slot, so a completely
// unread Buffer: 2 subscriber opened while that commit is failing never lags.
// A default-buffered subscriber left unread for the whole run proves that
// EventCommitted prunes the coalesced status and that retries never emit a
// duplicate consecutive EventRunStage.
func TestCommitRetryRunCoalescingSmallBuffer(t *testing.T) {
	const retries = 105
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: time.Millisecond,
		MaxBackoff:  time.Millisecond,
		Rand:        fixedRand(0), // zero delay: retries run without clock advances
	}
	for _, tc := range []struct {
		name      string
		failStart int32 // 1-based append ordinal of the target commit's first attempt
		stage     sessionruntime.RunStage
		withTools bool
	}{
		{"RequestCommit", 1, sessionruntime.RunStageRequestCommit, false},
		{"OutcomeCommit", 2, sessionruntime.RunStageOutcomeCommit, false},
		{"ToolInvocation", 3, sessionruntime.RunStageTools, true},
		{"Closeout", 3, sessionruntime.RunStageCloseout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inv modelexec.Invoker
			if tc.withTools {
				inv, _ = turns(oneCall(), textResponse("done"))
			} else {
				inv = returning(modelexec.Outcome{Response: textResponse("ok")})
			}
			p := newPrepared(t, inv, func(c *sessionruntime.Config) {
				c.CommitRetry = policy
				if tc.withTools {
					c.ToolExecutor = &toolExec{}
				}
			})
			// full stays unread until the run ends.
			_, full := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})

			// first holds the target commit's first (failing) attempt so the
			// Buffer: 2 subscriber can open with an empty queue; last holds the
			// final (succeeding) attempt so the queue can be inspected after
			// every failure but before EventCommitted.
			first, last := newBarrier(t), newBarrier(t)
			var seen atomic.Int32
			p.store.setHook(func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
				switch n := seen.Add(1); {
				case n == tc.failStart:
					close(first.entered)
					<-first.release
					return history.Observation{}, errStorage
				case n > tc.failStart && n < tc.failStart+retries:
					return history.Observation{}, errStorage
				case n == tc.failStart+retries:
					return last.hook()(ctx, next)
				}
				return next(ctx)
			})

			run := startRun(t, p.rt, userRun("coalesce"))
			done := waitAsync(context.Background(), run)

			first.await(t)
			st, small := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 2})
			if st.CommitStatus != nil {
				t.Fatalf("SubscribeState.CommitStatus before first failure = %+v; want nil", st.CommitStatus)
			}
			first.open()
			last.await(t)

			// All 105 failures ran with small unread: its queue holds exactly
			// one coalesced Retrying(106) slot for the target stage.
			cs := requireCommitStatusEvent(t, small, sessionruntime.CommitStatusRetrying, retries+1)
			if cs.Source != sessionruntime.CommitSourceRun || cs.Stage != tc.stage {
				t.Fatalf("CommitStatus = %+v; want run source at stage %v", cs, tc.stage)
			}
			requireNoEvent(t, small)
			// The rest of the run publishes more structural events than two
			// slots hold; small has proven what it was opened for.
			small.Close()
			last.open()

			out := receive(t, done)
			if out.err != nil || out.res.EndReason != session.RunEndedCompleted {
				t.Fatalf("run = %+v, %v", out.res, out.err)
			}
			if got := seen.Load(); got < tc.failStart+retries {
				t.Fatalf("appends = %d; want at least %d", got, tc.failStart+retries)
			}

			var evs []sessionruntime.Event
			for len(evs) == 0 || evs[len(evs)-1].Kind != sessionruntime.EventRunEnded {
				evs = append(evs, nextEvent(t, full))
			}
			requireNoEvent(t, full)
			for i, ev := range evs {
				if ev.Kind == sessionruntime.EventCommitStatus {
					t.Fatalf("event %d = unread %+v; want pruned by EventCommitted", i, ev.CommitStatus)
				}
				if i > 0 && ev.Kind == sessionruntime.EventRunStage && evs[i-1].Kind == sessionruntime.EventRunStage &&
					evs[i-1].RunStage.Stage == ev.RunStage.Stage {
					t.Fatalf("duplicate consecutive EventRunStage(%v) at index %d", ev.RunStage.Stage, i)
				}
			}
		})
	}
}

// TestCommitRetryPerProposalBudgetReset verifies that distinct frozen proposals
// within a single Interaction or toolexec.Batch each receive a fresh attempt
// counter and fresh RecoveryBudget.
func TestCommitRetryPerProposalBudgetReset(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff:    100 * time.Millisecond,
		MaxBackoff:     time.Second,
		MaxAttempts:    3,                      // allows 2 retries per proposal
		RecoveryBudget: 160 * time.Millisecond, // allows 50ms + 100ms = 150ms per proposal
		Rand:           fixedRand(0.5),
	}

	t.Run("Interaction RequestCommit then OutcomeCommit", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = policy
		})
		// RequestCommit: fail #1, #2, succeed #3.
		// OutcomeCommit: fail #4, #5, succeed #6.
		// Closeout: succeed #7.
		p.store.setHook(failNthAppends(failAppend, 1, 2, 4, 5))

		run := startRun(t, p.rt, userRun("reset-model"))
		done := waitAsync(context.Background(), run)

		// RequestCommit retries (50ms, then 100ms).
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(100*time.Millisecond))
		p.h.commitClock.Advance(100 * time.Millisecond)

		// OutcomeCommit resets to Attempt 2 with fresh 50ms delay & 160ms budget!
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		st := run.Status()
		if st.CommitStatus == nil || st.CommitStatus.Attempt != 2 {
			t.Fatalf("OutcomeCommit Attempt = %+v; want reset to 2", st.CommitStatus)
		}
		p.h.commitClock.Advance(50 * time.Millisecond)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(100*time.Millisecond))
		p.h.commitClock.Advance(100 * time.Millisecond)

		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
	})

	t.Run("toolexec.Batch ToolInvocation then ToolDisposition", func(t *testing.T) {
		inv, _ := turns(oneCall(), textResponse("done"))
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.CommitRetry = policy
			c.ToolExecutor = &toolExec{}
		})
		// 1: req1 ok, 2: out1 ok,
		// 3,4: tool inv fail, 5: tool inv ok,
		// 6,7: tool disp fail, 8: tool disp ok,
		// 9: req2 ok, 10: out2 ok, 11: closeout ok.
		p.store.setHook(failNthAppends(failAppend, 3, 4, 6, 7))

		run := startRun(t, p.rt, userRun("reset-tools"))
		done := waitAsync(context.Background(), run)

		// ToolInvocation retries (50ms, 100ms).
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(100*time.Millisecond))
		p.h.commitClock.Advance(100 * time.Millisecond)

		// ToolDisposition resets to Attempt 2 with fresh 50ms delay & 160ms budget!
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		st := run.Status()
		if st.CommitStatus == nil || st.CommitStatus.Attempt != 2 {
			t.Fatalf("ToolDisposition Attempt = %+v; want reset to 2", st.CommitStatus)
		}
		p.h.commitClock.Advance(50 * time.Millisecond)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(100*time.Millisecond))
		p.h.commitClock.Advance(100 * time.Millisecond)

		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted || out.res.ToolCalls != 1 {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
	})
}

// TestCommitRetryRunCapsCorruptAndManualResume verifies MaxAttempts fallback to
// RunStatePaused, strictly single-attempt manual Run.RetryCommit (keeping
// EventRunStage), resumption of automatic retries on later proposals, and
// non-transient ErrCorrupt/ErrLimitExceeded short-circuits.
func TestCommitRetryRunCapsCorruptAndManualResume(t *testing.T) {
	t.Run("MaxAttempts pause -> manual single-attempt RetryCommit -> subsequent proposal auto-retries", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: 100 * time.Millisecond,
				MaxBackoff:  time.Second,
				MaxAttempts: 2,
				Rand:        fixedRand(0.5),
			}
		})
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		// Fail attempts 1, 2 (auto-retry exhausted -> pause), 3 (manual RetryCommit
		// single-attempt -> pause again!), succeed 4 (manual RetryCommit succeeds on
		// RequestCommit), then fail 5 (OutcomeCommit -> auto-retries and succeeds on 6!).
		p.store.setHook(failNthAppends(failAppend, 1, 2, 3, 5))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("cap-then-manual"))
		done1 := waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)

		out1 := receive(t, done1)
		if !errors.Is(out1.err, session.ErrAcceptanceUnknown) || out1.res.Stage != sessionruntime.RunStageRequestCommit {
			t.Fatalf("step 1 = %+v, %v; want paused at RequestCommit", out1.res, out1.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 2 {
			t.Fatalf("appends after step 1 = %d; want 2", got)
		}
		if st := run.Status(); st.State != sessionruntime.RunStatePaused || st.CommitStatus != nil {
			t.Fatalf("Status after pause = %+v; want Paused with nil CommitStatus", st)
		}
		requireNoCommitStatus(t, p.rt, "after pause")
		// EventRunPaused pruned unread EventCommitStatus!
		requireEvents(t, sub, stage(sessionruntime.RunStageRequestCommit), paused)

		// Manual RetryCommit #1 fails on the same paused proposal -> strictly 1
		// attempt (no auto-retry!) and emits EventRunStage(RequestCommit).
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit #1 = %v", err)
		}
		out2, err2 := run.Wait(context.Background())
		if !errors.Is(err2, session.ErrAcceptanceUnknown) || out2.Stage != sessionruntime.RunStageRequestCommit {
			t.Fatalf("manual retry #1 = %+v, %v", out2, err2)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 3 {
			t.Fatalf("appends after manual retry #1 = %d; want 3 (strictly 1 attempt)", got)
		}
		requireEvents(t, sub, stage(sessionruntime.RunStageRequestCommit), paused)

		// Manual RetryCommit #2 resolves RequestCommit (attempt 4); then
		// OutcomeCommit (attempt 5) fails and AUTOMATICALLY retries (attempt 6)!
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit #2 = %v", err)
		}
		done3 := waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		if st := run.Status(); st.State != sessionruntime.RunStateRunning || st.CommitStatus == nil || st.CommitStatus.Attempt != 2 {
			t.Fatalf("Status during resumed OutcomeCommit auto-retry = %+v", st)
		}
		p.h.commitClock.Advance(50 * time.Millisecond)

		out3 := receive(t, done3)
		if out3.err != nil || out3.res.EndReason != session.RunEndedCompleted {
			t.Fatalf("final run = %+v, %v", out3.res, out3.err)
		}
		requireNoCommitStatus(t, p.rt, "after run end")
	})

	for name, injected := range map[string]error{
		"history.ErrCorrupt":     history.ErrCorrupt,
		"codec.ErrLimitExceeded": codec.ErrLimitExceeded,
	} {
		t.Run("non-transient short-circuit/"+name, func(t *testing.T) {
			p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
				c.CommitRetry = sessionruntime.CommitRetryPolicy{
					BaseBackoff: 100 * time.Millisecond,
					MaxBackoff:  time.Second,
					Rand:        fixedRand(0.5),
				}
			})
			p.store.setHook(failWithErr(injected))
			baseLog := len(p.store.appendLog())

			run := startRun(t, p.rt, userRun("corrupt"))
			res, err := run.Wait(context.Background())
			if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, injected) {
				t.Fatalf("run = %+v, %v; want ErrAcceptanceUnknown wrapping %v", res, err, injected)
			}
			if got := len(p.store.appendLog()) - baseLog; got != 1 {
				t.Fatalf("appends = %d; want 1 (immediate short-circuit)", got)
			}
			if st := run.Status(); st.State != sessionruntime.RunStatePaused {
				t.Fatalf("Status = %+v; want Paused", st)
			}
		})
	}
}

// TestCommitRetryRunCancelDuringBackoff covers Run.Cancel() waking backoff
// early once across RequestCommit, OutcomeCommit, parallel tool commits, and
// frozen Closeout, plus a negative control proving already-canceled run.ctx
// does not busy-loop.
func TestCommitRetryRunCancelDuringBackoff(t *testing.T) {
	// Every backoff delay differs from commitTimeout (5s): WaitForDeadline
	// matches any waiter at that exact instant, so an equal delay would match
	// the in-flight attempt's CommitTimeout waiter instead of the backoff.
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: 20 * time.Second,
		MaxBackoff:  time.Minute,
		Rand:        fixedRand(0.5), // delays: 10s, 20s, 30s
	}
	const firstDelay, secondDelay = 10 * time.Second, 20 * time.Second

	t.Run("RequestCommit cancel wakes early once, does not busy-loop, and retries flaky closeout", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("should-not-run")})
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.CommitRetry = policy })
		// Attempt 1 (req) fails -> backoff 10s -> Cancel wakes early -> Attempt 2 (req)
		// STILL fails -> backoff 20s (NO busy-loop!) -> advance 20s -> Attempt 3 (req)
		// succeeds -> Admission refuses -> Closeout attempt 4 fails -> backoff 10s
		// (NO busy-loop!) -> advance 10s -> Attempt 5 (closeout) succeeds!
		p.store.setHook(failNthAppends(failAppend, 1, 2, 4))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("cancel-req"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(firstDelay))
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		// Early wake ran attempt 2 immediately, which failed and scheduled attempt 3
		// at +20s without busy-looping.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(secondDelay))
		if got := len(p.store.appendLog()) - baseLog; got != 2 {
			t.Fatalf("appends before advancing after Cancel = %d; want 2 (no busy loop)", got)
		}
		p.h.commitClock.Advance(secondDelay)

		// RequestCommit accepted -> Admission canceled -> Closeout attempt 4 failed ->
		// closeout waits 10s without busy-looping (run.ctx was already canceled!).
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(firstDelay))
		if got := len(p.store.appendLog()) - baseLog; got != 4 {
			t.Fatalf("appends at closeout backoff = %d; want 4", got)
		}
		p.h.commitClock.Advance(firstDelay)

		out := receive(t, done)
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled {
			t.Fatalf("run = %+v, %v; want RunEndedCancelled + Canceled", out.res, out.err)
		}
		if inv.calls.Load() != 0 {
			t.Fatalf("Invoker called %d times; want 0", inv.calls.Load())
		}
	})

	t.Run("OutcomeCommit cancel wakes early once, does not busy-loop, and closes out cancelled", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("ok")})
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.CommitRetry = policy })
		// 1=req ok, 2=out fail -> backoff 10s -> Cancel wakes early -> 3=out STILL
		// fails -> backoff 20s (NO busy-loop!) -> advance 20s -> 4=out ok ->
		// 5=closeout(RunEndedCancelled) ok.
		p.store.setHook(failNthAppends(failAppend, 2, 3))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("cancel-outcome"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(firstDelay))
		if st := run.Status(); st.CommitStatus == nil || st.CommitStatus.Phase != sessionruntime.CommitStatusWaitingRetry {
			t.Fatalf("Run.Status during OutcomeCommit backoff = %+v", st)
		}
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(secondDelay))
		if got := len(p.store.appendLog()) - baseLog; got != 3 {
			t.Fatalf("appends before advancing after Cancel = %d; want 3 (no busy loop)", got)
		}
		p.h.commitClock.Advance(secondDelay)

		out := receive(t, done)
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled {
			t.Fatalf("run = %+v, %v; want RunEndedCancelled + Canceled", out.res, out.err)
		}
		if !out.res.OutcomeCommit.Accepted {
			t.Fatalf("OutcomeCommit = %+v; want accepted frozen outcome", out.res.OutcomeCommit)
		}
		if inv.calls.Load() != 1 {
			t.Fatalf("Invoker called %d times; want 1", inv.calls.Load())
		}
		log := p.store.appendLog()[baseLog:]
		if len(log) != 5 || log[1].proposal != log[2].proposal || log[2].proposal != log[3].proposal {
			t.Fatalf("outcome proposals = %+v; want 5 appends with identical frozen outcome proposal", log)
		}
	})

	for _, signal := range []string{"cancel", "shutdown"} {
		t.Run("parallel tool commit "+signal+" cancels running sibling worker immediately", func(t *testing.T) {
			r1Started := make(chan struct{})
			r1Canceled := make(chan struct{})
			var r1Cause error
			exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
				if in.Call.Name() == "write3" {
					return toolexec.ConcurrencySerial
				}
				return toolexec.ConcurrencyParallelRead
			})
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				if in.Invocation.Name() == "read1" {
					close(r1Started)
					<-ctx.Done()
					r1Cause = context.Cause(ctx)
					close(r1Canceled)
					return toolexec.Outcome{}, r1Cause
				}
				return textOutcome(session.ToolReturnSuccess, "ok"), nil
			}
			inv, _ := turns(callsResponse(
				requested("c1", "read1", `{}`),
				requested("c2", "read2", `{}`),
				requested("c3", "write3", `{}`),
			), textResponse("never"))
			p := newPrepared(t, inv, func(c *sessionruntime.Config) {
				c.CommitRetry = policy
				c.ToolExecutor = exec
			})
			// 1=req1 ok, 2=out1 ok, 3=read1 inv ok (launches worker!), 4=read2 inv fail!
			p.store.setHook(failNthAppends(failAppend, 4))

			run := startRun(t, p.rt, userRun("signal-tool-"+signal))
			done := waitAsync(context.Background(), run)

			receive(t, r1Started)
			p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(firstDelay))

			// Signal while read2's invocation commit is backing off:
			// 1) read1 worker's ctx cancels immediately with the signal's cause,
			// 2) read2's backoff wakes early once and commits,
			// 3) run closes out without needing clock advance, settling read1,
			//    read2 (admit refused), and write3 (never started) with matching
			//    cancelled or interrupted dispositions.
			shutdown := signal == "shutdown"
			wantReason, wantIndeterminate, wantNotInvoked, wantErr := session.RunEndedCancelled, session.ToolIndeterminateCancelled, session.ToolNotInvokedCancelled, cancelledErr
			shutDone := make(chan error, 1)
			if shutdown {
				wantReason, wantIndeterminate, wantNotInvoked, wantErr = session.RunEndedInterrupted, session.ToolIndeterminateExecutorLost, session.ToolNotInvokedInterrupted, shutdownErr
				go func() { shutDone <- p.rt.Shutdown(context.Background()) }()
			} else if err := run.Cancel(); err != nil {
				t.Fatalf("Cancel() = %v", err)
			}
			receive(t, r1Canceled)
			out := receive(t, done)
			if !wantErr(out.err) || out.res.EndReason != wantReason {
				t.Fatalf("run = %+v, %v; want %s", out.res, out.err, wantReason)
			}
			if shutdown {
				if err := receive(t, shutDone); err != nil {
					t.Fatalf("Shutdown() = %v; want nil", err)
				}
			}
			requireSignalCause(t, r1Cause, shutdown)
			loaded := p.loaded(t, p.sid)
			calls := requestedCalls(loaded)[0]
			requireDisposition(t, loaded, calls[0], indeterminateDisposition(wantIndeterminate))
			requireDisposition(t, loaded, calls[1], notInvokedDisposition(wantNotInvoked))
			requireDisposition(t, loaded, calls[2], notInvokedDisposition(wantNotInvoked))
			requireEnded(t, loaded, out.res.RunID, wantReason)
		})
	}

	t.Run("Closeout cancel wakes early once and resolves frozen batch without re-authoring", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = policy
		})
		// 1=req1 ok, 2=out1 ok, 3=closeout(RunEndedCompleted) fail!
		p.store.setHook(failNthAppends(failAppend, 3))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("cancel-closeout"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(firstDelay))
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		// Woke early and resolved the exact frozen RunEndedCompleted closeout!
		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v; want frozen RunEndedCompleted with nil err", out.res, out.err)
		}
		log := p.store.appendLog()[baseLog:]
		if len(log) != 4 || log[2].proposal != log[3].proposal {
			t.Fatalf("closeout proposals = %+v; want identical frozen proposal", log)
		}
	})
}

// TestCommitRetryRunShutdownGracefulAndForced verifies long graceful Shutdown
// drains across simulated multi-minute outages, forced Shutdown aborts
// immediately with ErrUnresolvedWork, and lease loss exits truthfully.
func TestCommitRetryRunShutdownGracefulAndForced(t *testing.T) {
	t.Run("graceful Shutdown drains multi-minute commit backoff and RunEndedInterrupted closeout", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: 10 * time.Minute,
				MaxBackoff:  30 * time.Minute,
				Rand:        fixedRand(0.5), // 5m, 10m, 15m
			}
		})
		// 1=req1 ok, 2=out1 fail, 3=out1 fail (early wake on Shutdown), 4=out1 ok,
		// 5=closeout(RunEndedInterrupted) fail, 6=closeout ok!
		p.store.setHook(failNthAppends(failAppend, 2, 3, 5))

		run := startRun(t, p.rt, userRun("graceful-shutdown"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(5*time.Minute))

		shutDone := make(chan error, 1)
		go func() { shutDone <- p.rt.Shutdown(context.Background()) }()

		// Early wake ran attempt 3 (failed), scheduling attempt 4 at +10m without busy-loop.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(10*time.Minute))
		p.h.commitClock.Advance(10 * time.Minute)

		// OutcomeCommit accepted -> run sees canceled run.ctx -> Closeout attempt 5
		// failed -> waits 5m without busy-loop.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(5*time.Minute))
		p.h.commitClock.Advance(5 * time.Minute)

		if err := receive(t, shutDone); err != nil {
			t.Fatalf("Shutdown() = %v; want nil", err)
		}
		out := receive(t, done)
		if !shutdownErr(out.err) || out.res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("run = %+v, %v; want RunEndedInterrupted + Canceled + ErrGroupShuttingDown", out.res, out.err)
		}
		requireEnded(t, p.loaded(t, p.sid), out.res.RunID, session.RunEndedInterrupted)
	})

	t.Run("forced Shutdown aborts run commit backoff immediately", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: time.Hour,
				MaxBackoff:  time.Hour,
				Rand:        fixedRand(0.5),
			}
		})
		p.store.setHook(failAppend)
		run := startRun(t, p.rt, userRun("forced-shutdown"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))
		drainCtx, cancelDrain := context.WithCancel(context.Background())
		shutDone := make(chan error, 1)
		go func() { shutDone <- p.rt.Shutdown(drainCtx) }()

		// Shutdown woke attempt 2 early (still fails) -> enters backoff 2 (+30m).
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))
		cancelDrain()

		err := receive(t, shutDone)
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(canceled) = %v; want ErrUnresolvedWork + Canceled", err)
		}
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("run = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStatePaused {
			t.Fatalf("Status = %+v; want Paused", st)
		}
	})

	t.Run("already-expired Shutdown aborts run commit backoff without extra attempt", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: time.Hour,
				MaxBackoff:  time.Hour,
				Rand:        fixedRand(0.5),
			}
		})
		baseLog := len(p.store.appendLog())
		p.store.setHook(failAppend)
		run := startRun(t, p.rt, userRun("expired-shutdown"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))
		err := p.rt.Shutdown(canceledContext())
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(canceled) = %v; want ErrUnresolvedWork + Canceled", err)
		}
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("run = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStatePaused {
			t.Fatalf("Status = %+v; want Paused", st)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 1 {
			t.Fatalf("append count = %d; want 1 (no extra retry after expired Shutdown)", got)
		}
	})

	t.Run("lease loss aborts run commit backoff immediately without synthetic records", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{
				BaseBackoff: time.Hour,
				MaxBackoff:  time.Hour,
				Rand:        fixedRand(0.5),
			}
		})
		beforeRecords := p.loaded(t, p.sid).RecordCount()
		baseLog := len(p.store.appendLog())
		p.store.setHook(failAppend)
		run := startRun(t, p.rt, userRun("lease-loss"))
		done := waitAsync(context.Background(), run)

		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(30*time.Minute))
		p.store.superseded.Store(true)
		p.h.clock.Advance(renewInterval)

		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) {
			t.Fatalf("run = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
		}
		if st := run.Status(); st.State != sessionruntime.RunStatePaused {
			t.Fatalf("Status = %+v; want Paused", st)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 1 {
			t.Fatalf("append count = %d; want 1 (no retry or synthetic closeout)", got)
		}
		if got := p.loaded(t, p.sid).RecordCount(); got != beforeRecords {
			t.Fatalf("durable RecordCount = %d; want %d (no synthetic records)", got, beforeRecords)
		}
	})
}

// TestCommitRetryRunStopsMidRetry verifies that a run commit retry ending in
// ErrConflict, ErrRetryExpired, or an accepted ReloadRequired outcome after an
// external writer advanced storage clears live CommitStatus, and that unread
// EventCommitStatus never survives in a subscriber's queue.
func TestCommitRetryRunStopsMidRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		window   int64
		hook     appendHook
		want     error
		accepted bool
	}{
		{"ErrConflict", 16, failAppend, session.ErrConflict, false},
		{"ErrRetryExpired", 1, lostAckAppend, session.ErrRetryExpired, false},
		{"accepted ReloadRequired", 16, lostAckAppend, session.ErrReloadRequired, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
				c.History.RetryWindow = tc.window
				c.CommitRetry = sessionruntime.CommitRetryPolicy{
					BaseBackoff: 100 * time.Millisecond,
					MaxBackoff:  time.Second,
					Rand:        fixedRand(0.5),
				}
			})
			// full stays unread until the run ends.
			_, full := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			// 1=req ok, 2=outcome uncertain -> backoff.
			p.store.setHook(failNthAppends(tc.hook, 2))

			run := startRun(t, p.rt, userRun("stop-mid-retry"))
			done := waitAsync(context.Background(), run)
			p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
			if st := run.Status(); st.CommitStatus == nil || st.CommitStatus.Phase != sessionruntime.CommitStatusWaitingRetry {
				t.Fatalf("Run.Status during OutcomeCommit backoff = %+v", st)
			}

			// An external writer advances storage while the outcome backs off.
			p.commitBehind(t, p.sid)
			p.h.commitClock.Advance(50 * time.Millisecond)

			out := receive(t, done)
			if !errors.Is(out.err, tc.want) || errors.Is(out.err, session.ErrAcceptanceUnknown) ||
				!out.res.ReloadRequired || out.res.OutcomeCommit.Accepted != tc.accepted {
				t.Fatalf("run = %+v, %v; want %v with ReloadRequired and OutcomeCommit.Accepted=%v", out.res, out.err, tc.want, tc.accepted)
			}
			if st := run.Status(); st.State != sessionruntime.RunStateDone || st.CommitStatus != nil {
				t.Fatalf("Run.Status() = %+v; want Done with nil CommitStatus", st)
			}
			requireNoCommitStatus(t, p.rt, "after mid-retry stop")
			var evs []sessionruntime.Event
			for len(evs) == 0 || evs[len(evs)-1].Kind != sessionruntime.EventRunEnded {
				evs = append(evs, nextEvent(t, full))
			}
			requireNoEvent(t, full)
			for i, ev := range evs {
				if ev.Kind == sessionruntime.EventCommitStatus {
					t.Fatalf("event %d = unread %+v; want pruned", i, ev.CommitStatus)
				}
			}
		})
	}
}

// TestCommitRetryRunManualRetryAtToolsAndCloseout verifies Run.RetryCommit is
// strictly single-attempt when paused at RunStageTools or RunStageCloseout,
// and that automatic retry resumes on the next distinct tool commit.
func TestCommitRetryRunManualRetryAtToolsAndCloseout(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: 100 * time.Millisecond,
		MaxBackoff:  time.Second,
		MaxAttempts: 2,
		Rand:        fixedRand(0.5),
	}
	retryOnce := func(t *testing.T, p *prepared, run *sessionruntime.Run, baseLog, wantAppends int, wantStage sessionruntime.RunStage) {
		t.Helper()
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != wantStage {
			t.Fatalf("manual retry = %+v, %v; want paused at %v", res, err, wantStage)
		}
		if got := len(p.store.appendLog()) - baseLog; got != wantAppends {
			t.Fatalf("appends after manual retry = %d; want %d (strictly 1 attempt)", got, wantAppends)
		}
	}

	t.Run("tools", func(t *testing.T) {
		inv, _ := turns(oneCall(), textResponse("done"))
		exec := &toolExec{}
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.CommitRetry = policy
			c.ToolExecutor = exec
		})
		// 1=req1, 2=out1, 3,4=inv fail (cap -> pause), 5=manual inv fail,
		// 6=manual inv ok, 7=disp fail (auto), 8=disp ok, 9=req2, 10=out2,
		// 11=closeout.
		p.store.setHook(failNthAppends(failAppend, 3, 4, 5, 7))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("manual-tools"))
		done := waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) || out.res.Stage != sessionruntime.RunStageTools {
			t.Fatalf("run = %+v, %v; want paused at tools", out.res, out.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 4 {
			t.Fatalf("appends at pause = %d; want 4", got)
		}

		retryOnce(t, p, run, baseLog, 5, sessionruntime.RunStageTools)

		// Resolving the paused invocation commit resumes automatic retry on the
		// distinct disposition proposal.
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		done = waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		if st := run.Status(); st.State != sessionruntime.RunStateRunning || st.CommitStatus == nil ||
			st.CommitStatus.Attempt != 2 || st.Result.Stage != sessionruntime.RunStageTools {
			t.Fatalf("Status during disposition auto-retry = %+v", st)
		}
		p.h.commitClock.Advance(50 * time.Millisecond)
		out = receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted || out.res.ToolCalls != 1 {
			t.Fatalf("run = %+v, %v; want completed", out.res, out.err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 11 {
			t.Fatalf("appends = %d; want 11", got)
		}
		if exec.executes.Load() != 1 {
			t.Fatalf("tool executes = %d; want 1", exec.executes.Load())
		}
	})

	t.Run("closeout", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), func(c *sessionruntime.Config) {
			c.CommitRetry = policy
		})
		// 1=req, 2=out, 3,4=closeout fail (cap -> pause), 5=manual fail, 6=manual ok.
		p.store.setHook(failNthAppends(failAppend, 3, 4, 5))
		baseLog := len(p.store.appendLog())

		run := startRun(t, p.rt, userRun("manual-closeout"))
		done := waitAsync(context.Background(), run)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		p.h.commitClock.Advance(50 * time.Millisecond)
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) || out.res.Stage != sessionruntime.RunStageCloseout {
			t.Fatalf("run = %+v, %v; want paused at closeout", out.res, out.err)
		}

		retryOnce(t, p, run, baseLog, 5, sessionruntime.RunStageCloseout)

		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v; want completed", res, err)
		}
		if got := len(p.store.appendLog()) - baseLog; got != 6 {
			t.Fatalf("appends = %d; want 6", got)
		}
	})
}

// TestCommitRetryRunLostAckNoDuplicates verifies that automatically retried
// lost-ack OutcomeCommit and ToolDisposition attempts, whose first append
// landed, add no duplicate durable records.
func TestCommitRetryRunLostAckNoDuplicates(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{
		BaseBackoff: 100 * time.Millisecond,
		MaxBackoff:  time.Second,
		Rand:        fixedRand(0.5),
	}
	runOnce := func(t *testing.T, hook appendHook, retries int) (records, appends int) {
		t.Helper()
		inv, _ := turns(oneCall(), textResponse("done"))
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.CommitRetry = policy
			c.ToolExecutor = &toolExec{}
		})
		before := p.loaded(t, p.sid).RecordCount()
		baseLog := len(p.store.appendLog())
		p.store.setHook(hook)
		run := startRun(t, p.rt, userRun("lost-ack"))
		done := waitAsync(context.Background(), run)
		for range retries {
			p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
			p.h.commitClock.Advance(50 * time.Millisecond)
		}
		out := receive(t, done)
		if out.err != nil || out.res.EndReason != session.RunEndedCompleted || out.res.ToolCalls != 1 {
			t.Fatalf("run = %+v, %v; want completed", out.res, out.err)
		}
		return p.loaded(t, p.sid).RecordCount() - before, len(p.store.appendLog()) - baseLog
	}

	wantRecords, wantAppends := runOnce(t, nil, 0)
	// 1=req1, 2=out1 (lost ack), 3=out1 retry, 4=inv, 5=disp (lost ack),
	// 6=disp retry, 7=req2, 8=out2, 9=closeout.
	gotRecords, gotAppends := runOnce(t, failNthAppends(lostAckAppend, 2, 5), 2)
	if gotRecords != wantRecords {
		t.Fatalf("durable records added = %d; want %d (no duplicates)", gotRecords, wantRecords)
	}
	if gotAppends != wantAppends+2 {
		t.Fatalf("appends = %d; want %d", gotAppends, wantAppends+2)
	}
}
