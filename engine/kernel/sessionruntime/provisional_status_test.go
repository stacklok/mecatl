package sessionruntime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func statusProgress(s modelexec.InvocationStatus) modelexec.Progress {
	return modelexec.Progress{Status: &s}
}

func clearedProgress() modelexec.Progress {
	return statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared})
}

func TestProvisionalStatusLiveAndLateJoinHandoff(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	requireEvents(t, live, runStart...)

	headAfterRequest := p.snapshot(t).Head()
	nextAt := time.Date(2026, 12, 19, 14, 0, 5, 0, time.UTC)
	phases := []modelexec.InvocationStatus{
		{
			Phase:         modelexec.InvocationStatusWaitingRetry,
			Attempt:       1,
			MaxAttempts:   3,
			NextAttemptAt: nextAt,
			FailureClass:  session.InvocationFailureRateLimit,
			HTTPStatus:    429,
			Summary:       "rate limited",
		},
		{
			Phase:        modelexec.InvocationStatusRetrying,
			Attempt:      2,
			MaxAttempts:  3,
			FailureClass: session.InvocationFailureRateLimit,
			HTTPStatus:   429,
			Summary:      "retrying attempt 2",
		},
		{
			Phase:         modelexec.InvocationStatusWaitingBreaker,
			NextAttemptAt: nextAt.Add(10 * time.Second),
			FailureClass:  session.InvocationFailureUpstream,
			HTTPStatus:    503,
			Summary:       "circuit open",
		},
		{
			Phase:   modelexec.InvocationStatusWaitingUpstream,
			Summary: "slow first byte",
		},
	}

	for _, wantStatus := range phases {
		sc.emit(t, statusProgress(wantStatus))
		ev := requireEvents(t, live, progress)[0]
		if got := ev.ModelProgress.Progress.Status; got == nil || !got.Equal(wantStatus) {
			t.Fatalf("live status = %+v, want %+v", got, wantStatus)
		}
		st, late := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.ActiveRun != run || st.Provisional == nil {
			t.Fatalf("late SubscribeState = %+v", st)
		}
		if st.Provisional.Items != nil || st.Provisional.Usage != nil || st.Provisional.Truncated {
			t.Fatalf("unexpected non-status fields in Provisional: %+v", st.Provisional)
		}
		if st.Provisional.Status == nil || !st.Provisional.Status.Equal(wantStatus) {
			t.Fatalf("late Provisional.Status = %+v, want %+v", st.Provisional.Status, wantStatus)
		}
		// Zero durable commits written during provisional status updates.
		if st.Snapshot.Head() != headAfterRequest {
			t.Fatalf("durable head advanced from %v to %v during status progress", headAfterRequest, st.Snapshot.Head())
		}
		requireNoEvent(t, late)
	}

	sc.finish(t, modelexec.Outcome{Response: textResponse("ok")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
}

func TestProvisionalStatusClearingAndAutoClear(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	requireEvents(t, live, runStart...)

	// Leading redundant Cleared drops without allocating Provisional or emitting an event.
	sc.emit(t, clearedProgress())
	requireNoEvent(t, live)
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional != nil {
		t.Fatalf("Provisional after leading Cleared = %+v, want nil", st.Provisional)
	}

	// Trouble status -> explicit Cleared -> Provisional returns to nil and redundant Cleared drops.
	waiting := modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1, Summary: "retry"}
	sc.emit(t, statusProgress(waiting))
	requireEvents(t, live, progress)
	sc.emit(t, clearedProgress())
	ev := requireEvents(t, live, progress)[0]
	if got := ev.ModelProgress.Progress.Status; got == nil || got.Phase != modelexec.InvocationStatusCleared {
		t.Fatalf("clear event = %+v, want Cleared", got)
	}
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional != nil {
		t.Fatalf("Provisional after explicit Cleared = %+v, want nil", st.Provisional)
	}
	sc.emit(t, clearedProgress())
	requireNoEvent(t, live)

	// UsageSnapshot does NOT clear active trouble status.
	sc.emit(t, statusProgress(waiting))
	requireEvents(t, live, progress)
	sc.emit(t, modelexec.Progress{UsageSnapshot: usageReport()})
	requireEvents(t, live, progress)
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || st.Provisional.Status == nil || !st.Provisional.Status.Equal(waiting) || st.Provisional.Usage == nil {
		t.Fatalf("UsageSnapshot altered Status: %+v", st.Provisional)
	}

	// ContentDelta auto-clears Status to nil.
	sc.emit(t, delta(1))
	requireEvents(t, live, progress)
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || st.Provisional.Status != nil || provisionalText(st.Provisional) != deltaText(1, 1) {
		t.Fatalf("ContentDelta did not clear Status: %+v", st.Provisional)
	}

	// Mid-stream WaitingUpstream is legal after ContentDelta, and CallDelta auto-clears it.
	stall := modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "silent stall"}
	sc.emit(t, statusProgress(stall))
	requireEvents(t, live, progress)
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || st.Provisional.Status == nil || !st.Provisional.Status.Equal(stall) {
		t.Fatalf("mid-stream stall not reflected: %+v", st.Provisional)
	}
	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "c1", Name: "read", Arguments: []byte(`{}`)}})
	requireEvents(t, live, progress)
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || st.Provisional.Status != nil {
		t.Fatalf("CallDelta did not clear Status: %+v", st.Provisional)
	}

	sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
}

func TestProvisionalStatusCancelDiscardAndCommitPruning(t *testing.T) {
	t.Run("cancel with active trouble status emits EventProvisionalDiscarded", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, live, runStart...)

		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1}))
		// Leave the status event unread in live's queue so discard proves pruning too.
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, context.Canceled) || res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Unread status was pruned by EventProvisionalDiscarded.
		requireEvents(t, live, discarded, stage(sessionruntime.RunStageCloseout), committed, ended)
		if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional != nil {
			t.Fatalf("Provisional after cancel = %+v, want nil", st.Provisional)
		}
	})

	t.Run("cancel after status cleared emits no spurious EventProvisionalDiscarded", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, live, runStart...)

		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1}))
		requireEvents(t, live, progress)
		sc.emit(t, clearedProgress())
		requireEvents(t, live, progress)

		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, context.Canceled) || res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, live, stage(sessionruntime.RunStageCloseout), committed, ended)
	})

	t.Run("accepted ModelResponse clears Provisional and prunes unread status", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, live, runStart...)

		sc.emit(t, statusProgress(modelexec.InvocationStatus{
			Phase:        modelexec.InvocationStatusWaitingRetry,
			Attempt:      1,
			MaxAttempts:  3,
			FailureClass: session.InvocationFailureRateLimit,
			HTTPStatus:   429,
		}))
		// Leave status unread; committing ModelResponse must prune it and clear Provisional.
		sc.finish(t, modelexec.Outcome{Response: textResponse("recovered")}, nil)
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, live, runResolved...)
		if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional != nil {
			t.Fatalf("Provisional after ModelResponse commit = %+v, want nil", st.Provisional)
		}
	})

	t.Run("accepted InvocationFailure clears Provisional and prunes unread status", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, live, runStart...)

		sc.emit(t, statusProgress(modelexec.InvocationStatus{
			Phase:        modelexec.InvocationStatusWaitingRetry,
			Attempt:      3,
			MaxAttempts:  3,
			FailureClass: session.InvocationFailureUpstream,
			HTTPStatus:   503,
		}))
		// Leave status unread; committing InvocationFailure must prune it and clear Provisional.
		sc.finish(t, modelexec.Outcome{
			Failure: &session.InvocationFailure{Class: session.InvocationFailureUpstream},
		}, nil)
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedError {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, live, runResolved...)
		if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional != nil {
			t.Fatalf("Provisional after InvocationFailure commit = %+v, want nil", st.Provisional)
		}
	})
}

func TestProvisionalStatusTruncationInteraction(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	requireEvents(t, live, runStart...)

	// Emit content, then mid-stream WaitingUpstream, then a kind-conflict delta
	// that triggers truncation while status is active.
	sc.emit(t, delta(1))
	requireEvents(t, live, progress)
	stall1 := modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "stall 1"}
	sc.emit(t, statusProgress(stall1))
	requireEvents(t, live, progress)

	// Kind conflict triggers truncation AND clears active status first.
	sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "conflict"}})
	evs := requireEvents(t, live, progress, truncated)
	if got := evs[0].ModelProgress.Progress.Status; got == nil || got.Phase != modelexec.InvocationStatusCleared {
		t.Fatalf("first event on truncation-with-status = %+v, want Cleared", got)
	}
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || !st.Provisional.Truncated || st.Provisional.Status != nil {
		t.Fatalf("Provisional after truncation-with-status = %+v", st.Provisional)
	}

	// Post-truncation trouble status still updates Provisional and forwards live.
	stall2 := modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "stall 2"}
	sc.emit(t, statusProgress(stall2))
	ev := requireEvents(t, live, progress)[0]
	if got := ev.ModelProgress.Progress.Status; got == nil || !got.Equal(stall2) {
		t.Fatalf("post-truncation status = %+v, want %+v", got, stall2)
	}
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || !st.Provisional.Truncated || st.Provisional.Status == nil || !st.Provisional.Status.Equal(stall2) {
		t.Fatalf("Provisional after post-truncation status = %+v", st.Provisional)
	}

	// A suppressed post-truncation ContentDelta clears active status once,
	// publishing one Cleared; subsequent suppressed deltas publish nothing.
	sc.emit(t, delta(2))
	ev = requireEvents(t, live, progress)[0]
	if got := ev.ModelProgress.Progress.Status; got == nil || got.Phase != modelexec.InvocationStatusCleared {
		t.Fatalf("post-truncation suppressed delta event = %+v, want Cleared", got)
	}
	if st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st.Provisional == nil || !st.Provisional.Truncated || st.Provisional.Status != nil {
		t.Fatalf("Provisional after post-truncation auto-clear = %+v", st.Provisional)
	}
	sc.emit(t, delta(3))
	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 2, Name: "read", Arguments: []byte(`{}`)}})
	requireNoEvent(t, live)

	// Post-truncation trouble status followed by explicit Cleared also works.
	sc.emit(t, statusProgress(stall2))
	requireEvents(t, live, progress)
	sc.emit(t, clearedProgress())
	ev = requireEvents(t, live, progress)[0]
	if got := ev.ModelProgress.Progress.Status; got == nil || got.Phase != modelexec.InvocationStatusCleared {
		t.Fatalf("post-truncation explicit clear = %+v, want Cleared", got)
	}
	requireNoEvent(t, live)

	sc.finish(t, modelexec.Outcome{Response: textResponse("ok")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
}

func TestProvisionalStatusSlowSubscriberCoalescingAndOrdering(t *testing.T) {
	t.Run("status flood coalesces without lag on small buffer", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		// Drain runStart (4 events) first so Buffer: 4 is dedicated to progress events.
		_, slow := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 4})
		_, healthy := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, slow, runStart...)
		requireEvents(t, healthy, runStart...)

		for i := 1; i <= 200; i++ {
			sc.emit(t, statusProgress(modelexec.InvocationStatus{
				Phase:        modelexec.InvocationStatusWaitingRetry,
				Attempt:      i,
				MaxAttempts:  200,
				FailureClass: session.InvocationFailureRateLimit,
				HTTPStatus:   429,
			}))
		}
		ev := requireEvents(t, slow, progress)[0]
		if got := ev.ModelProgress.Progress.Status; got == nil || got.Attempt != 200 {
			t.Fatalf("coalesced status = %+v, want attempt 200", got)
		}
		requireNoEvent(t, slow)
		// Close slow before the 5-event runResolved burst exceeds Buffer: 4.
		slow.Close()

		sc.finish(t, modelexec.Outcome{Response: textResponse("ok")}, nil)
		if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, healthy, runResolved...)
	})

	t.Run("unread causal clear order never inverts", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, slow := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 4})
		_, healthy := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, slow, runStart...)
		requireEvents(t, healthy, runStart...)

		// Case 1: ContentDelta("a") -> WaitingUpstream -> ContentDelta("b")
		sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "a"}})
		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "stall"}))
		sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "b"}})
		ev := requireEvents(t, slow, progress)[0]
		if d := ev.ModelProgress.Progress.ContentDelta; d == nil || d.Text != "ab" {
			t.Fatalf("case 1 event = %+v, want ContentDelta(ab)", ev.ModelProgress.Progress)
		}
		requireNoEvent(t, slow)

		// Case 2: WaitingRetry -> ContentDelta("c") -> WaitingUpstream
		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1}))
		sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "c"}})
		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "stall 2"}))
		evs := requireEvents(t, slow, progress, progress)
		if d := evs[0].ModelProgress.Progress.ContentDelta; d == nil || d.Text != "c" {
			t.Fatalf("case 2 first event = %+v, want ContentDelta(c)", evs[0].ModelProgress.Progress)
		}
		if s := evs[1].ModelProgress.Progress.Status; s == nil || s.Phase != modelexec.InvocationStatusWaitingUpstream || s.Summary != "stall 2" {
			t.Fatalf("case 2 second event = %+v, want WaitingUpstream(stall 2)", evs[1].ModelProgress.Progress)
		}
		requireNoEvent(t, slow)

		// Case 3: WaitingRetry -> Cleared overwrites in place and delivers Cleared.
		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 2}))
		sc.emit(t, clearedProgress())
		ev = requireEvents(t, slow, progress)[0]
		if s := ev.ModelProgress.Progress.Status; s == nil || s.Phase != modelexec.InvocationStatusCleared {
			t.Fatalf("case 3 event = %+v, want Cleared", ev.ModelProgress.Progress)
		}
		requireNoEvent(t, slow)
		// Case 4: Unread WaitingUpstream + conflicting delta that triggers truncation
		// coalesces Cleared in place and delivers [Cleared, EventProvisionalTruncated].
		sc.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "pre-truncate stall"}))
		sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "conflict"}})
		evs = requireEvents(t, slow, progress, truncated)
		if s := evs[0].ModelProgress.Progress.Status; s == nil || s.Phase != modelexec.InvocationStatusCleared {
			t.Fatalf("case 4 first event = %+v, want Cleared", evs[0].ModelProgress.Progress)
		}
		requireNoEvent(t, slow)
		slow.Close()

		sc.finish(t, modelexec.Outcome{Response: textResponse("abc")}, nil)
		if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, healthy, runResolved...)
	})
}

func TestProvisionalStatusCrossSubscriberDetachment(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, subA := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	_, subB := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	requireEvents(t, subA, runStart...)
	requireEvents(t, subB, runStart...)

	want := modelexec.InvocationStatus{
		Phase:         modelexec.InvocationStatusWaitingRetry,
		Attempt:       1,
		MaxAttempts:   3,
		NextAttemptAt: time.Date(2026, 12, 19, 15, 0, 5, 0, time.UTC),
		FailureClass:  session.InvocationFailureRateLimit,
		HTTPStatus:    429,
		TransportKind: modelexec.TransportFailureConnectionReset,
		Summary:       "rate limited",
	}
	sc.emit(t, statusProgress(want))

	// Mutating subA's live event Status must not affect subB's event or the cache.
	evA := requireEvents(t, subA, progress)[0]
	evB := requireEvents(t, subB, progress)[0]
	evA.ModelProgress.Progress.Status.Summary = "mutated-A"
	evA.ModelProgress.Progress.Status.Attempt = 99
	if got := evB.ModelProgress.Progress.Status; got == nil || !got.Equal(want) {
		t.Fatalf("subB status aliased subA mutation: %+v, want %+v", got, want)
	}

	// Mutating one late-joiner's SubscribeState.Provisional.Status must not affect another.
	st1, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	st2, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st1.Provisional == nil || st1.Provisional.Status == nil || st2.Provisional == nil || st2.Provisional.Status == nil {
		t.Fatalf("missing late-join Provisional.Status: st1=%+v st2=%+v", st1.Provisional, st2.Provisional)
	}
	st1.Provisional.Status.Summary = "mutated-st1"
	st1.Provisional.Status.Phase = modelexec.InvocationStatusWaitingUpstream
	if !st2.Provisional.Status.Equal(want) {
		t.Fatalf("st2 Provisional.Status aliased st1 mutation: %+v, want %+v", st2.Provisional.Status, want)
	}
	if st3, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); st3.Provisional == nil || st3.Provisional.Status == nil || !st3.Provisional.Status.Equal(want) {
		t.Fatalf("cache Status aliased subscriber mutation: %+v, want %+v", st3.Provisional, want)
	}

	sc.finish(t, modelexec.Outcome{Response: textResponse("ok")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
}

func TestProvisionalStatusZeroDurableHistoryPollution(t *testing.T) {
	runScenario := func(t *testing.T, emitRetries bool, out modelexec.Outcome, wantEnd session.RunEndedReason) (session.Snapshot, session.Snapshot, []byte) {
		t.Helper()
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		run := startRun(t, p.rt, userRun("hello"))
		if emitRetries {
			sc.emit(t, statusProgress(modelexec.InvocationStatus{
				Phase:        modelexec.InvocationStatusWaitingRetry,
				Attempt:      1,
				MaxAttempts:  3,
				FailureClass: session.InvocationFailureRateLimit,
				HTTPStatus:   429,
				Summary:      "SECRET_RETRY_BANNER_429",
			}))
			sc.emit(t, statusProgress(modelexec.InvocationStatus{
				Phase:        modelexec.InvocationStatusWaitingBreaker,
				FailureClass: session.InvocationFailureUpstream,
				HTTPStatus:   503,
				Summary:      "SECRET_BREAKER_BANNER_503",
			}))
			sc.emit(t, statusProgress(modelexec.InvocationStatus{
				Phase:       modelexec.InvocationStatusRetrying,
				Attempt:     2,
				MaxAttempts: 3,
			}))
			sc.emit(t, clearedProgress())
		}
		sc.finish(t, out, nil)
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != wantEnd {
			t.Fatalf("run = %+v, %v; want %v", res, err, wantEnd)
		}
		return p.snapshot(t), p.loaded(t, p.sid), durableBytes(t, p)
	}

	for name, tc := range map[string]struct {
		out     modelexec.Outcome
		wantEnd session.RunEndedReason
		present []string
	}{
		"ModelResponse": {
			out:     modelexec.Outcome{Response: textResponse("final answer")},
			wantEnd: session.RunEndedCompleted,
			present: []string{"final answer"},
		},
		"InvocationFailure": {
			out:     modelexec.Outcome{Failure: &session.InvocationFailure{Class: session.InvocationFailureUpstream, Explanation: new("upstream failed")}},
			wantEnd: session.RunEndedError,
			present: []string{"upstream failed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			baseLive, baseLoaded, _ := runScenario(t, false, tc.out, tc.wantEnd)
			retryLive, retryLoaded, retryBytes := runScenario(t, true, tc.out, tc.wantEnd)

			if retryLive.Head().Sequence != baseLive.Head().Sequence || retryLive.RecordCount() != baseLive.RecordCount() {
				t.Fatalf("live history diverged: retry=(seq=%d records=%d) base=(seq=%d records=%d)",
					retryLive.Head().Sequence, retryLive.RecordCount(), baseLive.Head().Sequence, baseLive.RecordCount())
			}
			if retryLoaded.Head().Sequence != baseLoaded.Head().Sequence || retryLoaded.RecordCount() != baseLoaded.RecordCount() {
				t.Fatalf("reloaded history diverged: retry=(seq=%d records=%d) base=(seq=%d records=%d)",
					retryLoaded.Head().Sequence, retryLoaded.RecordCount(), baseLoaded.Head().Sequence, baseLoaded.RecordCount())
			}
			for i := range retryLoaded.RecordCount() {
				if retryLoaded.RecordAt(i).Kind() != baseLoaded.RecordAt(i).Kind() {
					t.Fatalf("record %d kind = %s, want %s", i, retryLoaded.RecordAt(i).Kind(), baseLoaded.RecordAt(i).Kind())
				}
			}
			requireContains(t, "durable history", retryBytes, tc.present, []string{"SECRET_RETRY_BANNER_429", "SECRET_BREAKER_BANNER_503"})
		})
	}
}
