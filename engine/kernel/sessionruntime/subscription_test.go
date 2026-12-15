package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// scripted is an Invoker the test drives step by step: each update is emitted,
// and Invoke returns, only when the test asks, so every interleaving of
// progress with subscriber reads is deterministic. Invoke returns ctx.Err()
// if its context ends first.
type scripted struct {
	calls atomic.Int32
	steps chan scriptStep
}

type scriptStep struct {
	progress *modelexec.Progress
	out      modelexec.Outcome
	err      error
	done     chan struct{}
}

func newScripted() *scripted { return &scripted{steps: make(chan scriptStep)} }

func (s *scripted) Invoke(ctx context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	s.calls.Add(1)
	for {
		select {
		case st := <-s.steps:
			if st.progress != nil {
				emit(*st.progress)
				close(st.done)
				continue
			}
			close(st.done)
			return st.out, st.err
		case <-ctx.Done():
			return modelexec.Outcome{}, ctx.Err()
		}
	}
}

// send hands st to the active Invoke and waits until it has been applied; an
// emitted update has then been published to every subscription.
func (s *scripted) send(t *testing.T, st scriptStep) {
	t.Helper()
	st.done = make(chan struct{})
	select {
	case s.steps <- st:
	case <-time.After(testTimeout):
		t.Fatal("Invoke not active")
	}
	receive[struct{}](t, st.done)
}

func (s *scripted) emit(t *testing.T, p modelexec.Progress) {
	t.Helper()
	s.send(t, scriptStep{progress: &p})
}

// finish makes Invoke return out and err.
func (s *scripted) finish(t *testing.T, out modelexec.Outcome, err error) {
	t.Helper()
	s.send(t, scriptStep{out: out, err: err})
}

// delta returns the ith content fragment of item 0, part 0.
func delta(i int) modelexec.Progress {
	return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: deltaText(i, i)}}
}

// deltaText returns the concatenated text of deltas from through through.
func deltaText(from, through int) string {
	var b strings.Builder
	for i := from; i <= through; i++ {
		fmt.Fprintf(&b, "d%02d;", i)
	}
	return b.String()
}

// provisionalText concatenates p's content text in item and part order.
func provisionalText(p *sessionruntime.ProvisionalResponse) string {
	var b strings.Builder
	for _, it := range p.Items {
		if it.Content != nil {
			for _, part := range it.Content.Parts {
				b.WriteString(part.Text)
			}
		}
	}
	return b.String()
}

// onAppends applies hooks keyed by the 1-based append count after
// installation and passes other appends through.
func onAppends(hooks map[int32]appendHook) appendHook {
	var seen atomic.Int32
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		if h, ok := hooks[seen.Add(1)]; ok {
			return h(ctx, next)
		}
		return next(ctx)
	}
}

// subscribe registers a subscription that is closed when the test ends.
func subscribe(t *testing.T, rt *sessionruntime.SessionRuntime, opts sessionruntime.SubscribeOptions) (sessionruntime.SubscribeState, *sessionruntime.Subscription) {
	t.Helper()
	st, sub, err := rt.Subscribe(opts)
	if err != nil || sub == nil {
		t.Fatalf("Subscribe(%+v) = %v", opts, err)
	}
	t.Cleanup(sub.Close)
	return st, sub
}

// requireNoEvent proves sub's queue is empty: Next with an ended context
// returns a queued event first if there is one.
func requireNoEvent(t *testing.T, sub *sessionruntime.Subscription) {
	t.Helper()
	if ev, err := sub.Next(canceledContext()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() = %v %+v, %v; want no queued event", ev.Kind, ev, err)
	}
}

// want describes one expected event.
type want struct {
	kind  sessionruntime.EventKind
	stage sessionruntime.RunStage
}

func stage(s sessionruntime.RunStage) want { return want{kind: sessionruntime.EventRunStage, stage: s} }

var (
	committed   = want{kind: sessionruntime.EventCommitted}
	reloaded    = want{kind: sessionruntime.EventReloaded}
	progress    = want{kind: sessionruntime.EventModelProgress}
	dropped     = want{kind: sessionruntime.EventProgressDropped}
	discarded   = want{kind: sessionruntime.EventProvisionalDiscarded}
	paused      = want{kind: sessionruntime.EventRunPaused}
	ended       = want{kind: sessionruntime.EventRunEnded}
	runStart    = []want{stage(sessionruntime.RunStageRequestCommit), committed, stage(sessionruntime.RunStageAdmission), stage(sessionruntime.RunStageInvoke)}
	runResolved = []want{stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout), committed, ended}
	runDiscard  = []want{discarded, stage(sessionruntime.RunStageCloseout), committed, ended}
)

// seq concatenates expected event lists.
func seq(parts ...[]want) []want { return slices.Concat(parts...) }

// payloadKind returns the kind selected by ev's only non-nil payload.
func payloadKind(ev sessionruntime.Event) (sessionruntime.EventKind, int) {
	var k sessionruntime.EventKind
	n := 0
	for kind, set := range map[sessionruntime.EventKind]bool{
		sessionruntime.EventCommitted:            ev.Committed != nil,
		sessionruntime.EventReloaded:             ev.Reloaded != nil,
		sessionruntime.EventModelProgress:        ev.ModelProgress != nil,
		sessionruntime.EventProgressDropped:      ev.ProgressDropped != nil,
		sessionruntime.EventProvisionalDiscarded: ev.ProvisionalDiscarded != nil,
		sessionruntime.EventRunStage:             ev.RunStage != nil,
		sessionruntime.EventRunPaused:            ev.RunPaused != nil,
		sessionruntime.EventRunEnded:             ev.RunEnded != nil,
	} {
		if set {
			k, n = kind, n+1
		}
	}
	return k, n
}

// requireEvents reads exactly len(wants) events matching wants in order.
func requireEvents(t *testing.T, sub *sessionruntime.Subscription, wants ...want) []sessionruntime.Event {
	t.Helper()
	evs := make([]sessionruntime.Event, len(wants))
	for i, w := range wants {
		ev := nextEvent(t, sub)
		if k, n := payloadKind(ev); n != 1 || k != ev.Kind {
			t.Fatalf("event %d has kind %v but %d payloads (%v)", i, ev.Kind, n, k)
		}
		if ev.Kind != w.kind || (ev.RunStage != nil && ev.RunStage.Stage != w.stage) {
			t.Fatalf("event %d = %v %+v, want %v %v", i, ev.Kind, ev.RunStage, w.kind, w.stage)
		}
		evs[i] = ev
	}
	return evs
}

// requireChain checks that the Committed events in evs chain from head
// without gaps or duplicates and returns the final head; Reloaded restarts
// the chain at its snapshot.
func requireChain(t *testing.T, head history.CommitRef, evs []sessionruntime.Event) history.CommitRef {
	t.Helper()
	for i, ev := range evs {
		switch {
		case ev.Committed != nil:
			if ev.Committed.PrevHead != head {
				t.Fatalf("event %d PrevHead = %v, want %v", i, ev.Committed.PrevHead, head)
			}
			if _, err := ev.Committed.Snapshot.RecordsBetween(head, ev.Committed.Snapshot.Head()); err != nil {
				t.Fatalf("event %d RecordsBetween() = %v", i, err)
			}
			head = ev.Committed.Snapshot.Head()
		case ev.Reloaded != nil:
			head = ev.Reloaded.Snapshot.Head()
		}
	}
	return head
}

// recordsIn counts the records a Committed event added.
func recordsIn(t *testing.T, c *sessionruntime.CommittedEvent) int {
	t.Helper()
	recs, err := c.Snapshot.RecordsBetween(c.PrevHead, c.Snapshot.Head())
	if err != nil {
		t.Fatalf("RecordsBetween() = %v", err)
	}
	n := 0
	for range recs {
		n++
	}
	return n
}

// commitRoot commits one out-of-band record.
func commitRoot(rt *sessionruntime.SessionRuntime, text string) (session.CommitResult, error) {
	return rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		return a.ReplaceRootInstructions(rootInstructions(text))
	})
}

func TestSubscribeOptionsValidation(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	for _, opts := range []sessionruntime.SubscribeOptions{
		{Buffer: -1},
		{MaxPendingProgress: -1},
		{Buffer: 4, MaxPendingProgress: 4},
		{Buffer: 4, MaxPendingProgress: 5},
		{MaxPendingProgress: 256}, // default Buffer is 256
		{MaxPendingProgress: 1000},
	} {
		if _, sub, err := p.rt.Subscribe(opts); !errors.Is(err, resourcegroup.ErrInvalid) || sub != nil {
			t.Errorf("Subscribe(%+v) = %v, %v; want resourcegroup.ErrInvalid", opts, sub, err)
		}
	}
	for _, opts := range []sessionruntime.SubscribeOptions{
		{}, {Buffer: 1}, {Buffer: 10}, {Buffer: 10, MaxPendingProgress: 9}, {MaxPendingProgress: 255},
	} {
		subscribe(t, p.rt, opts)
	}

	var nilSub *sessionruntime.Subscription
	for name, sub := range map[string]*sessionruntime.Subscription{"nil": nilSub, "zero": {}} {
		sub.Close() // inert
		if _, err := sub.Next(context.Background()); !errors.Is(err, resourcegroup.ErrInvalid) {
			t.Errorf("%s Next() = %v, want resourcegroup.ErrInvalid", name, err)
		}
	}
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	var nilCtx context.Context
	if _, err := sub.Next(nilCtx); !errors.Is(err, resourcegroup.ErrInvalid) {
		t.Fatalf("Next(nil) = %v", err)
	}
}

func TestEventKindString(t *testing.T) {
	for k, want := range map[sessionruntime.EventKind]string{
		sessionruntime.EventCommitted:            "committed",
		sessionruntime.EventReloaded:             "reloaded",
		sessionruntime.EventModelProgress:        "model-progress",
		sessionruntime.EventProgressDropped:      "progress-dropped",
		sessionruntime.EventProvisionalDiscarded: "provisional-discarded",
		sessionruntime.EventRunStage:             "run-stage",
		sessionruntime.EventRunPaused:            "run-paused",
		sessionruntime.EventRunEnded:             "run-ended",
		sessionruntime.EventKind(42):             "EventKind(42)",
		sessionruntime.EventKind(-1):             "EventKind(-1)",
	} {
		if got := k.String(); got != want {
			t.Errorf("EventKind(%d).String() = %q, want %q", int(k), got, want)
		}
	}
}

func TestCommitSourceString(t *testing.T) {
	for s, want := range map[sessionruntime.CommitSource]string{
		sessionruntime.CommitSourceOutOfBand: "out-of-band",
		sessionruntime.CommitSourceRun:       "run",
		sessionruntime.CommitSource(7):       "CommitSource(7)",
	} {
		if got := s.String(); got != want {
			t.Errorf("CommitSource(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

func TestOutOfBandCommitsPublish(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.Snapshot.Head() != p.snapshot(t).Head() || st.ActiveRun != nil || st.Provisional != nil {
		t.Fatalf("SubscribeState = %+v", st)
	}
	if _, err := commitRoot(p.rt, "one"); err != nil {
		t.Fatal(err)
	}
	p.store.setHook(lostAckAppend)
	if _, err := commitRoot(p.rt, "two"); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	evs := requireEvents(t, sub, committed)
	requireNoEvent(t, sub) // an uncertain commit publishes nothing
	p.store.setHook(nil)
	if res, err := p.rt.RetryCommit(context.Background()); err != nil || !res.Accepted || res.ReloadRequired {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	evs = append(evs, requireEvents(t, sub, committed)...)
	for i, ev := range evs {
		c := ev.Committed
		if c.Source != sessionruntime.CommitSourceOutOfBand || c.LaunchID != 0 || c.ReloadRequired || recordsIn(t, c) != 1 {
			t.Fatalf("event %d = %+v", i, c)
		}
	}
	if root, ok := evs[1].Committed.Snapshot.RootInstructions(); !ok || !root.MutableClone().Equal(rootInstructions("two")) {
		t.Fatal("retried commit's snapshot lacks its record")
	}
	head := requireChain(t, st.Snapshot.Head(), evs)
	if head != p.snapshot(t).Head() || head != p.loaded(t, p.sid).Head() {
		t.Fatal("published head diverged from Snapshot()")
	}
	requireNoEvent(t, sub)
}

func TestAcceptedWithNewerHeadPublishes(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	p.store.setHook(lostAckAppend)
	if _, err := commitRoot(p.rt, "ours"); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	p.store.setHook(nil)
	p.commitBehind(t, p.sid)
	res, err := p.rt.RetryCommit(context.Background())
	if err != nil || !res.Accepted || !res.ReloadRequired {
		t.Fatalf("RetryCommit() = %+v, %v; want accepted with newer head", res, err)
	}
	c := requireEvents(t, sub, committed)[0].Committed
	if !c.ReloadRequired || c.Source != sessionruntime.CommitSourceOutOfBand || c.LaunchID != 0 || c.PrevHead != st.Snapshot.Head() || recordsIn(t, c) != 1 {
		t.Fatalf("Committed = %+v", c)
	}
	// The locally applied head is what Snapshot and new subscriptions see,
	// even though storage is newer.
	if p.snapshot(t).Head() != c.Snapshot.Head() {
		t.Fatal("Snapshot() diverged from the published commit")
	}
	st2, sub2 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st2.Snapshot.Head() != c.Snapshot.Head() {
		t.Fatal("SubscribeState diverged from the published commit")
	}
	stored := p.loaded(t, p.sid)
	if stored.Head() == c.Snapshot.Head() {
		t.Fatal("storage head is not newer")
	}
	if _, err := commitRoot(p.rt, "refused"); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Commit() before Reload = %v", err)
	}
	requireNoEvent(t, sub)
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	for _, s := range []*sessionruntime.Subscription{sub, sub2} {
		if ev := requireEvents(t, s, reloaded)[0]; ev.Reloaded.Snapshot.Head() != stored.Head() {
			t.Fatalf("Reloaded head = %v, want %v", ev.Reloaded.Snapshot.Head(), stored.Head())
		}
	}
	if p.snapshot(t).Head() != stored.Head() {
		t.Fatal("Snapshot() not reloaded")
	}
	// Subscriptions stay open; the chain continues from the reloaded head.
	if _, err := commitRoot(p.rt, "after"); err != nil {
		t.Fatal(err)
	}
	if c := requireEvents(t, sub, committed)[0].Committed; c.PrevHead != stored.Head() || c.ReloadRequired {
		t.Fatalf("Committed after Reload = %+v", c)
	}
}

func TestOutcomeReloadRequiredNeverClaimsDiscard(t *testing.T) {
	requireReconciled := func(t *testing.T, p *prepared, responses int, subs ...*sessionruntime.Subscription) {
		t.Helper()
		st, late := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.Provisional != nil || st.ActiveRun != nil {
			t.Fatalf("SubscribeState after run = %+v", st)
		}
		if err := p.rt.Reload(context.Background()); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
		stored := p.loaded(t, p.sid)
		for _, s := range append(subs, late) {
			ev := requireEvents(t, s, reloaded)[0]
			if ev.Reloaded.Snapshot.Head() != stored.Head() || countRecords(ev.Reloaded.Snapshot).responses != responses {
				t.Fatalf("Reloaded = %+v", ev.Reloaded)
			}
			requireNoEvent(t, s)
		}
		if p.snapshot(t).Head() != stored.Head() {
			t.Fatal("Snapshot() not reloaded")
		}
	}
	requireStopped := func(t *testing.T, ev *sessionruntime.RunEndedEvent, run *sessionruntime.Run, target error) {
		t.Helper()
		if ev.LaunchID != run.LaunchID() || !errors.Is(ev.Err, target) || !ev.Result.ReloadRequired || ev.Result.EndReason != "" ||
			ev.Result.Stage != sessionruntime.RunStageOutcomeCommit {
			t.Fatalf("RunEnded = %+v", ev)
		}
	}

	t.Run("conflict", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		sc.emit(t, delta(1))
		sc.emit(t, delta(2))
		p.commitBehind(t, p.sid) // a concurrent writer wins the next position
		sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 2))}, nil)
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired || res.OutcomeCommit.Accepted || res.OutcomeCommit.Proposal == (history.CommitRef{}) {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Neither Committed nor ProvisionalDiscarded; RunEnded prunes the
		// unread progress.
		evs := requireEvents(t, sub, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), ended})...)
		requireStopped(t, evs[5].RunEnded, run, session.ErrConflict)
		requireNoEvent(t, sub)
		requireReconciled(t, p, 0, sub)
	})
	t.Run("retry expired", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, func(c *sessionruntime.Config) { c.History.RetryWindow = 1 })
		p.store.setHook(nth(2, lostAckAppend)) // the outcome append lands but its ack is lost
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		sc.emit(t, delta(1))
		sc.emit(t, delta(2))
		sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 2))}, nil)
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v", err)
		}
		st, mid := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.ActiveRun != run || st.Provisional == nil || provisionalText(st.Provisional) != deltaText(1, 2) {
			t.Fatalf("paused SubscribeState = %+v", st)
		}
		p.store.setHook(nil)
		p.commitBehind(t, p.sid)
		if err := run.Retry(); err != nil {
			t.Fatalf("Retry() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrRetryExpired) || !res.ReloadRequired {
			t.Fatalf("retried run = %+v, %v", res, err)
		}
		evs := requireEvents(t, sub, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), paused, stage(sessionruntime.RunStageOutcomeCommit), ended})...)
		requireStopped(t, evs[7].RunEnded, run, session.ErrRetryExpired)
		requireStopped(t, requireEvents(t, mid, stage(sessionruntime.RunStageOutcomeCommit), ended)[1].RunEnded, run, session.ErrRetryExpired)
		// The outcome was in fact persisted: a discard would have lied.
		requireReconciled(t, p, 1, sub, mid)
	})
}

func TestSubscribeZeroGap(t *testing.T) {
	t.Run("concurrent out-of-band commits", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
		const commits = 24
		start, done := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			for i := range commits {
				if _, err := commitRoot(p.rt, fmt.Sprint("commit ", i)); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		type attached struct {
			st  sessionruntime.SubscribeState
			sub *sessionruntime.Subscription
		}
		var subs []attached
		attach := func() {
			st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			subs = append(subs, attached{st, sub})
		}
		attach()
		close(start)
		var err error
	attaching:
		for len(subs) < 256 {
			select {
			case err = <-done:
				break attaching
			default:
				attach()
			}
		}
		if len(subs) == 256 {
			err = receive(t, done)
		}
		if err != nil {
			t.Fatalf("Commit() = %v", err)
		}
		attach()
		final := p.snapshot(t).Head()
		for i, a := range subs {
			head := a.st.Snapshot.Head()
			for head != final {
				c := requireEvents(t, a.sub, committed)[0].Committed
				if c.PrevHead != head || c.Source != sessionruntime.CommitSourceOutOfBand || recordsIn(t, c) != 1 {
					t.Fatalf("subscriber %d: Committed = %+v after %v", i, c, head)
				}
				head = c.Snapshot.Head()
			}
			requireNoEvent(t, a.sub)
		}
	})

	t.Run("mid invoke", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		run := startRun(t, p.rt, userRun("hello"))
		sc.emit(t, delta(1))
		sc.emit(t, delta(2))
		st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		prov := st.Provisional
		if st.ActiveRun != run || prov == nil || prov.LaunchID != run.LaunchID() || prov.RunID == (session.RunID{}) ||
			prov.RequestID.RunID() != prov.RunID || prov.Truncated || provisionalText(prov) != deltaText(1, 2) {
			t.Fatalf("SubscribeState = %+v (provisional %+v)", st, prov)
		}
		if st.Snapshot.Head() != p.snapshot(t).Head() {
			t.Fatal("SubscribeState.Snapshot diverged")
		}
		requireNoEvent(t, sub) // nothing before attach is replayed
		sc.emit(t, delta(3))
		sc.emit(t, delta(4))
		text := provisionalText(prov)
		for _, ev := range requireEvents(t, sub, progress, progress) {
			mp := ev.ModelProgress
			if mp.LaunchID != run.LaunchID() || mp.RunID != prov.RunID || mp.RequestID != prov.RequestID {
				t.Fatalf("ModelProgress = %+v", mp)
			}
			text += mp.Progress.ContentDelta.Text
		}
		requireNoEvent(t, sub)
		if text != deltaText(1, 4) {
			t.Fatalf("reconstructed %q", text)
		}
		sc.finish(t, modelexec.Outcome{Response: textResponse(text)}, nil)
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedCompleted || res.RequestID != prov.RequestID {
			t.Fatalf("run = %+v, %v", res, err)
		}
		head := requireChain(t, st.Snapshot.Head(), requireEvents(t, sub, runResolved...))
		if head != p.snapshot(t).Head() {
			t.Fatal("committed events did not reach the published head")
		}
		requireResponse(t, p.snapshot(t), res.RequestID, *textResponse(text))
	})

	t.Run("blocked outcome commit", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		bOutcome, bCloseout := newBarrier(t), newBarrier(t)
		p.store.setHook(onAppends(map[int32]appendHook{2: bOutcome.hook(), 3: bCloseout.hook()}))
		st0, early := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		sc.emit(t, delta(1))
		sc.emit(t, delta(2))
		sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 2))}, nil)
		bOutcome.await(t)
		evs := requireEvents(t, early, seq(runStart, []want{progress, progress, stage(sessionruntime.RunStageOutcomeCommit)})...)

		// The cache stays frozen while the outcome append is in flight.
		st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.ActiveRun != run || st.Provisional == nil || provisionalText(st.Provisional) != deltaText(1, 2) || st.Snapshot.Head() != p.snapshot(t).Head() {
			t.Fatalf("SubscribeState during outcome commit = %+v", st)
		}
		requireNoEvent(t, sub)
		bOutcome.open()
		c := requireEvents(t, sub, committed)[0].Committed
		if c.PrevHead != st.Snapshot.Head() || c.Source != sessionruntime.CommitSourceRun || c.LaunchID != run.LaunchID() {
			t.Fatalf("outcome Committed = %+v", c)
		}
		// Accepting the outcome cleared the cache atomically with publishing it.
		bCloseout.await(t)
		st2, sub2 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st2.Provisional != nil || st2.ActiveRun != run || st2.Snapshot.Head() != c.Snapshot.Head() {
			t.Fatalf("SubscribeState after outcome commit = %+v", st2)
		}
		bCloseout.open()
		if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		final := p.snapshot(t).Head()
		if requireChain(t, st.Snapshot.Head(), append([]sessionruntime.Event{{Kind: sessionruntime.EventCommitted, Committed: c}},
			requireEvents(t, sub, stage(sessionruntime.RunStageCloseout), committed, ended)...)) != final {
			t.Fatal("late subscriber missed commits")
		}
		if requireChain(t, st2.Snapshot.Head(), requireEvents(t, sub2, committed, ended)) != final {
			t.Fatal("post-commit subscriber missed commits")
		}
		evs = append(evs, requireEvents(t, early, committed, stage(sessionruntime.RunStageCloseout), committed, ended)...)
		if requireChain(t, st0.Snapshot.Head(), evs) != final {
			t.Fatal("early subscriber missed commits")
		}
	})

	t.Run("paused outcome commit", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		p.store.setHook(nth(2, lostAckAppend))
		st0, early := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		sc.emit(t, delta(1))
		sc.emit(t, delta(2))
		sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 2))}, nil)
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v", err)
		}
		st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		status := run.Status()
		if st.ActiveRun != run || status.State != sessionruntime.RunStatePaused || !errors.Is(status.Err, session.ErrAcceptanceUnknown) ||
			st.Provisional == nil || provisionalText(st.Provisional) != deltaText(1, 2) || st.Snapshot.Head() != p.snapshot(t).Head() {
			t.Fatalf("paused SubscribeState = %+v, Status = %+v", st, status)
		}
		requireNoEvent(t, sub)
		p.store.setHook(nil)
		if err := run.Retry(); err != nil {
			t.Fatalf("Retry() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedCompleted || sc.calls.Load() != 1 {
			t.Fatalf("retried run = %+v, %v", res, err)
		}
		final := p.snapshot(t).Head()
		if requireChain(t, st.Snapshot.Head(), requireEvents(t, sub, runResolved...)) != final {
			t.Fatal("paused-attach subscriber missed commits")
		}
		// The early subscriber saw the pause; its unread progress was pruned
		// once the retried outcome was accepted.
		evs := requireEvents(t, early, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), paused}, runResolved)...)
		if pe := evs[5].RunPaused; pe.LaunchID != run.LaunchID() || pe.Stage != sessionruntime.RunStageOutcomeCommit || !errors.Is(pe.Err, session.ErrAcceptanceUnknown) || pe.RunID != res.RunID {
			t.Fatalf("RunPaused = %+v", pe)
		}
		if requireChain(t, st0.Snapshot.Head(), evs) != final {
			t.Fatal("early subscriber missed commits")
		}
	})
}

func TestProvisionalDiscardedOnProvenNonPersistence(t *testing.T) {
	errInvoke := errors.New("provider aborted")
	oversized := textResponse("x")
	oversized.Private = &session.OpaqueProviderData{Producer: "test", Format: "blob", Version: 1, Data: bigBytes(5000)}
	captureFailed := []want{stage(sessionruntime.RunStageOutcomeCommit), stage(sessionruntime.RunStageCaptureFailed)}
	cases := map[string]struct {
		stop   func(t *testing.T, sc *scripted, run *sessionruntime.Run)
		events []want
		reason session.RunEndedReason
		err    error
	}{
		"local cancel": {
			stop: func(t *testing.T, _ *scripted, run *sessionruntime.Run) {
				if err := run.Cancel(); err != nil {
					t.Fatalf("Cancel() = %v", err)
				}
			},
			events: seq(runStart, runDiscard), reason: session.RunEndedInterrupted, err: context.Canceled,
		},
		"invoke error": {
			stop: func(t *testing.T, sc *scripted, _ *sessionruntime.Run) {
				// The partial Outcome is ignored because the error wins.
				sc.finish(t, modelexec.Outcome{Response: textResponse("partial")}, errInvoke)
			},
			events: seq(runStart, runDiscard), reason: session.RunEndedError, err: errInvoke,
		},
		"invalid outcome": {
			stop:   func(t *testing.T, sc *scripted, _ *sessionruntime.Run) { sc.finish(t, modelexec.Outcome{}, nil) },
			events: seq(runStart, captureFailed, runDiscard), reason: session.RunEndedCaptureFailed, err: modelexec.ErrCaptureFailed,
		},
		"over-limit outcome": {
			stop: func(t *testing.T, sc *scripted, _ *sessionruntime.Run) {
				sc.finish(t, modelexec.Outcome{Response: oversized}, nil)
			},
			events: seq(runStart, captureFailed, runDiscard), reason: session.RunEndedCaptureFailed, err: modelexec.ErrCaptureFailed,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sc := newScripted()
			p := newPrepared(t, sc, nil)
			st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
			run := startRun(t, p.rt, userRun("hello"))
			sc.emit(t, delta(1))
			sc.emit(t, delta(2))
			if mid, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); mid.Provisional == nil {
				t.Fatal("no provisional cache while streaming")
			}
			tc.stop(t, sc, run)
			res, err := run.Wait(context.Background())
			if !errors.Is(err, tc.err) || res.EndReason != tc.reason {
				t.Fatalf("run = %+v, %v", res, err)
			}
			evs := requireEvents(t, sub, tc.events...)
			for _, ev := range evs {
				if d := ev.ProvisionalDiscarded; d != nil && (d.LaunchID != run.LaunchID() || d.RunID != res.RunID || d.RequestID != res.RequestID) {
					t.Fatalf("ProvisionalDiscarded = %+v", d)
				}
			}
			if e := evs[len(evs)-1].RunEnded; e.Result.EndReason != tc.reason || !errors.Is(e.Err, tc.err) || e.RunID != res.RunID {
				t.Fatalf("RunEnded = %+v", e)
			}
			requireNoEvent(t, sub)
			if requireChain(t, st.Snapshot.Head(), evs) != p.snapshot(t).Head() {
				t.Fatal("committed events did not reach the published head")
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, tc.reason)
			if c := countRecords(s); c.responses != 0 {
				t.Fatalf("records = %+v; want no ModelResponse", c)
			}
			if after, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); after.Provisional != nil || after.ActiveRun != nil {
				t.Fatalf("SubscribeState after discard = %+v", after)
			}
		})
	}
}

func TestStalledSubscriberNeverBlocks(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, tiny := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 2})
	_, stalled := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	// Every runtime operation runs via within, so blocking on a stalled
	// subscriber fails the test rather than hanging it.
	start := func(text string) *sessionruntime.Run {
		var run *sessionruntime.Run
		if err := within(t, func() (err error) { run, err = p.rt.StartRun(userRun(text)); return err }); err != nil {
			t.Fatalf("StartRun() = %v", err)
		}
		return run
	}
	wait := func(run *sessionruntime.Run) runOutcome {
		return within(t, func() runOutcome {
			res, err := run.Wait(context.Background())
			return runOutcome{res, err}
		})
	}
	run := start("hello")
	for i := range 300 {
		sc.emit(t, delta(i%100))
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
	if out := wait(run); out.err != nil {
		t.Fatalf("run = %v", out.err)
	}
	if err := within(t, func() error { _, err := commitRoot(p.rt, "out of band"); return err }); err != nil {
		t.Fatalf("Commit() = %v", err)
	}
	canceled := start("again")
	sc.emit(t, delta(1))
	if err := within(t, canceled.Cancel); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}
	if out := wait(canceled); !errors.Is(out.err, context.Canceled) || out.res.EndReason != session.RunEndedInterrupted {
		t.Fatalf("canceled run = %+v, %v", out.res, out.err)
	}
	if err := within(t, func() error { return p.rt.Shutdown(context.Background()) }); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if _, err := tiny.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriberLagged) {
		t.Fatalf("tiny Next() = %v", err)
	}
	// The stalled subscriber shed all progress and kept every structural event.
	requireEvents(t, stalled, seq(runStart, runResolved, []want{committed}, runStart, runDiscard)...)
	if _, err := stalled.Next(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("stalled Next() after drain = %v", err)
	}
}

// progressModel is a subscriber's provisional display: it appends each
// ModelProgress and replaces itself with each ProgressDropped snapshot.
type progressModel struct {
	text       string
	individual uint64
	dropped    uint64
}

func (m *progressModel) apply(t *testing.T, run *sessionruntime.Run, evs ...sessionruntime.Event) {
	t.Helper()
	for _, ev := range evs {
		switch {
		case ev.ModelProgress != nil:
			m.text += ev.ModelProgress.Progress.ContentDelta.Text
			m.individual++
		case ev.ProgressDropped != nil:
			d := ev.ProgressDropped
			if d.LaunchID != run.LaunchID() || d.Provisional == nil || d.Provisional.RequestID != d.RequestID || d.Provisional.Truncated || d.Count == 0 {
				t.Fatalf("ProgressDropped = %+v", d)
			}
			m.text = provisionalText(d.Provisional)
			m.dropped += d.Count
		}
	}
}

func TestProgressSheddingResync(t *testing.T) {
	opts := sessionruntime.SubscribeOptions{Buffer: 16, MaxPendingProgress: 4}
	start := func(t *testing.T) (*scripted, *prepared, *sessionruntime.Subscription, *sessionruntime.Run) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, sub := subscribe(t, p.rt, opts)
		return sc, p, sub, startRun(t, p.rt, userRun("hello"))
	}
	emit := func(t *testing.T, sc *scripted, from, through int) {
		for i := from; i <= through; i++ {
			sc.emit(t, delta(i))
		}
	}
	end := func(t *testing.T, sc *scripted, sub *sessionruntime.Subscription, run *sessionruntime.Run, m *progressModel, total int) {
		t.Helper()
		requireNoEvent(t, sub)
		if m.text != deltaText(1, total) || m.individual+m.dropped != uint64(total) {
			t.Fatalf("model = %+v; want %q covering %d updates", m, deltaText(1, total), total)
		}
		sc.finish(t, modelexec.Outcome{Response: textResponse(m.text)}, nil)
		if _, err := run.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireEvents(t, sub, runResolved...)
	}

	t.Run("resync after lag", func(t *testing.T) {
		sc, _, sub, run := start(t)
		var m progressModel
		// Four updates queue; the fifth overflows MaxPendingProgress, pruning
		// them; later ones shed in O(1).
		emit(t, sc, 1, 7)
		// Reading makes headroom; the next update resynchronizes with one
		// snapshot covering everything shed through it.
		requireEvents(t, sub, runStart[0])
		emit(t, sc, 8, 10)
		evs := requireEvents(t, sub, seq(runStart[1:], []want{dropped, progress, progress})...)
		if d := evs[3].ProgressDropped; d.Count != 8 || provisionalText(d.Provisional) != deltaText(1, 8) {
			t.Fatalf("ProgressDropped = %+v", d)
		}
		m.apply(t, run, evs...)
		// Falling behind again with an empty queue: an idle Next re-arms
		// delivery before the next update.
		emit(t, sc, 11, 15)
		requireNoEvent(t, sub)
		emit(t, sc, 16, 17)
		evs = requireEvents(t, sub, dropped, progress)
		if d := evs[0].ProgressDropped; d.Count != 6 || provisionalText(d.Provisional) != deltaText(1, 16) {
			t.Fatalf("second ProgressDropped = %+v", d)
		}
		m.apply(t, run, evs...)
		end(t, sc, sub, run, &m, 17)
	})

	t.Run("lag again while resync queued", func(t *testing.T) {
		sc, _, sub, run := start(t)
		var m progressModel
		emit(t, sc, 1, 7)
		requireEvents(t, sub, runStart[0])
		emit(t, sc, 8, 10) // ProgressDropped(8), then two updates, all unread
		requireEvents(t, sub, runStart[1])
		// The queued resync counts toward MaxPendingProgress; overflowing
		// prunes it too and carries its count forward.
		emit(t, sc, 11, 13)
		requireEvents(t, sub, runStart[2])
		emit(t, sc, 14, 15)
		evs := requireEvents(t, sub, runStart[3], dropped, progress)
		if d := evs[1].ProgressDropped; d.Count != 14 || provisionalText(d.Provisional) != deltaText(1, 14) {
			t.Fatalf("ProgressDropped = %+v", d)
		}
		m.apply(t, run, evs...)
		end(t, sc, sub, run, &m, 15)
	})
}

func TestCommitAndDiscardPruneProgress(t *testing.T) {
	errInvoke := errors.New("provider aborted")
	for name, tc := range map[string]struct {
		err  error
		tail []want
	}{
		"outcome committed": {tail: runResolved},
		"invoke error":      {err: errInvoke, tail: runDiscard},
	} {
		t.Run(name, func(t *testing.T) {
			sc := newScripted()
			p := newPrepared(t, sc, nil)
			_, queued := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16, MaxPendingProgress: 4})
			_, shedding := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16, MaxPendingProgress: 2})
			run := startRun(t, p.rt, userRun("hello"))
			for i := 1; i <= 5; i++ {
				sc.emit(t, delta(i))
			}
			requireEvents(t, queued, runStart[0])
			for i := 6; i <= 8; i++ {
				sc.emit(t, delta(i))
			}
			// queued now holds ProgressDropped(6) and two updates; shedding is
			// still shedding. Neither reads before the request resolves.
			sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 8))}, tc.err)
			if _, err := run.Wait(context.Background()); !errors.Is(err, tc.err) {
				t.Fatalf("run = %v", err)
			}
			requireEvents(t, queued, seq(runStart[1:], tc.tail)...)
			requireEvents(t, shedding, seq(runStart, tc.tail)...)
			requireNoEvent(t, queued)
			requireNoEvent(t, shedding)
		})
	}
}

func TestStructuralOverflowLagsOnlySlowSubscriber(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("hello")})
	inv.stream = func(emit func(modelexec.Progress)) { emit(delta(1)) }
	p := newPrepared(t, inv, nil)
	_, slow := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 2})
	st, healthy := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if _, err := runWait(p.rt, userRun("hello")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := slow.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriberLagged) {
			t.Fatalf("slow Next() = %v", err)
		}
	}
	if _, err := commitRoot(p.rt, "later"); err != nil {
		t.Fatal(err)
	}
	evs := requireEvents(t, healthy, seq(runStart, runResolved, []want{committed})...)
	if requireChain(t, st.Snapshot.Head(), evs) != p.snapshot(t).Head() {
		t.Fatal("healthy subscriber missed commits")
	}
	requireNoEvent(t, healthy)
	if _, err := slow.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriberLagged) {
		t.Fatalf("slow Next() after later commit = %v", err)
	}
	slow.Close()
	if _, err := slow.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriptionClosed) {
		t.Fatalf("Next() after Close = %v", err)
	}
}

func TestSubscribersDoNotAlias(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	opts := sessionruntime.SubscribeOptions{Buffer: 32, MaxPendingProgress: 4}
	_, a := subscribe(t, p.rt, opts)
	_, b := subscribe(t, p.rt, opts)
	run := startRun(t, p.rt, userRun("hello"))
	for _, s := range []*sessionruntime.Subscription{a, b} {
		requireEvents(t, s, runStart...)
	}

	callDelta := func() modelexec.Progress {
		return modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1", Name: "read", Arguments: []byte(`{"p":1}`)}}
	}
	sc.emit(t, callDelta())
	sc.emit(t, modelexec.Progress{UsageSnapshot: usageReport()})
	evA := requireEvents(t, a, progress, progress)
	ca, ua := evA[0].ModelProgress.Progress.CallDelta, evA[1].ModelProgress.Progress.UsageSnapshot
	ca.Arguments[0], ca.ProviderCallID = 'X', "mutated"
	*ua.Buckets[0].Counters.Input, *ua.Buckets[0].SelectedModel, ua.Raw.Data[0] = 999, "mutated", 'X'
	evB := requireEvents(t, b, progress, progress)
	if got := evB[0].ModelProgress.Progress; !reflect.DeepEqual(got, callDelta()) {
		t.Fatalf("B CallDelta = %+v", got.CallDelta)
	}
	if got := evB[1].ModelProgress.Progress.UsageSnapshot; !got.Equal(*usageReport()) {
		t.Fatalf("B UsageSnapshot = %+v", got)
	}

	// Both lag and resynchronize with their own snapshots.
	for i := 1; i <= 5; i++ {
		sc.emit(t, delta(i))
	}
	requireNoEvent(t, a)
	requireNoEvent(t, b)
	sc.emit(t, delta(6))
	da := requireEvents(t, a, dropped)[0].ProgressDropped
	orig := da.Provisional.Clone()
	if len(orig.Items) != 2 || orig.Items[1].Call == nil || orig.Usage == nil || provisionalText(&orig) != deltaText(1, 6) {
		t.Fatalf("Provisional = %+v", orig)
	}
	mutateProvisional(da.Provisional)
	da.Count = 0
	db := requireEvents(t, b, dropped)[0].ProgressDropped
	if db.Count != 6 || !sameProvisional(*db.Provisional, orig) {
		t.Fatalf("B ProgressDropped = %+v (provisional %+v)", db, db.Provisional)
	}
	// The runtime's cache is untouched too.
	if st, _ := subscribe(t, p.rt, opts); !sameProvisional(*st.Provisional, orig) {
		t.Fatalf("cache = %+v", st.Provisional)
	}

	sc.finish(t, modelexec.Outcome{Response: richResponse()}, nil)
	res, err := run.Wait(context.Background())
	if !errors.Is(err, sessionruntime.ErrToolsNotImplemented) || len(res.RequestedCalls) != 3 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	endA := requireEvents(t, a, runResolved...)[4].RunEnded
	endA.Result.RequestedCalls[0] = session.RequestedCallID{}
	endB := requireEvents(t, b, runResolved...)[4].RunEnded
	if !slices.Equal(endB.Result.RequestedCalls, res.RequestedCalls) {
		t.Fatalf("B RequestedCalls = %v, want %v", endB.Result.RequestedCalls, res.RequestedCalls)
	}

	failing := startRun(t, p.rt, userRun("again"))
	sc.finish(t, modelexec.Outcome{}, nil)
	res, err = failing.Wait(context.Background())
	if !errors.Is(err, modelexec.ErrCaptureFailed) || res.CaptureFailure == nil || res.CaptureFailure.Evidence == nil {
		t.Fatalf("run = %+v, %v", res, err)
	}
	// Without streamed progress there is nothing to discard.
	captureRun := seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), stage(sessionruntime.RunStageCaptureFailed),
		stage(sessionruntime.RunStageCloseout), committed, ended})
	endA = requireEvents(t, a, captureRun...)[8].RunEnded
	endA.Result.CaptureFailure.RequestID = 0
	*endA.Result.CaptureFailure.Evidence.Detail = "mutated"
	endB = requireEvents(t, b, captureRun...)[8].RunEnded
	if endB.Result.CaptureFailure == nil || !endB.Result.CaptureFailure.Equal(*res.CaptureFailure) {
		t.Fatalf("B CaptureFailure = %+v", endB.Result.CaptureFailure)
	}

	// A paused result is detached per subscriber too.
	p.store.setHook(nth(3, lostAckAppend)) // the closeout's ack is lost
	pausing := startRun(t, p.rt, userRun("third"))
	sc.finish(t, modelexec.Outcome{Response: richResponse()}, nil)
	res, err = pausing.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageCloseout || len(res.RequestedCalls) != 3 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	pausedRun := seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout), paused})
	pa := requireEvents(t, a, pausedRun...)[7].RunPaused
	pa.Result.RequestedCalls[0] = session.RequestedCallID{}
	pb := requireEvents(t, b, pausedRun...)[7].RunPaused
	if !slices.Equal(pb.Result.RequestedCalls, res.RequestedCalls) {
		t.Fatalf("B paused RequestedCalls = %v, want %v", pb.Result.RequestedCalls, res.RequestedCalls)
	}
	if st := pausing.Status(); !slices.Equal(st.Result.RequestedCalls, res.RequestedCalls) {
		t.Fatalf("Status() RequestedCalls = %v, want %v", st.Result.RequestedCalls, res.RequestedCalls)
	}
	p.store.setHook(nil)
	if _, err := retryWait(t, pausing); !errors.Is(err, sessionruntime.ErrToolsNotImplemented) {
		t.Fatalf("retried run = %v", err)
	}
	for _, s := range []*sessionruntime.Subscription{a, b} {
		requireEvents(t, s, stage(sessionruntime.RunStageCloseout), committed, ended)
	}
}

func TestNextContextCancellation(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := sub.Next(ctx)
		got <- err
	}()
	cancel()
	if err := receive(t, got); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() = %v", err)
	}
	// The subscription stays open.
	mustIdle(t, p.rt)
	if c := requireEvents(t, sub, committed)[0].Committed; c.PrevHead != st.Snapshot.Head() {
		t.Fatalf("Committed = %+v", c)
	}
}

func TestSubscriptionClose(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	_, blocked := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	got := make(chan error, 1)
	go func() {
		_, err := blocked.Next(context.Background())
		got <- err
	}()
	blocked.Close()
	if err := receive(t, got); !errors.Is(err, sessionruntime.ErrSubscriptionClosed) {
		t.Fatalf("blocked Next() = %v", err)
	}
	blocked.Close() // idempotent

	_, queued := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	_, other := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	mustIdle(t, p.rt)
	queued.Close()
	mustIdle(t, p.rt)
	for range 2 {
		if _, err := queued.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriptionClosed) {
			t.Fatalf("Next() after Close = %v", err)
		}
	}
	requireEvents(t, other, committed, committed)
}

func TestShutdownDrainsSubscriptions(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	sc.emit(t, delta(1))
	shut := make(chan error, 1)
	go func() { shut <- p.rt.Shutdown(context.Background()) }()
	res, err := run.Wait(context.Background())
	if !errors.Is(err, context.Canceled) || res.EndReason != session.RunEndedInterrupted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if err := receive(t, shut); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if _, _, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{}); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Subscribe() after Shutdown = %v", err)
	}
	// Queued drain events are delivered before the shutdown error.
	evs := requireEvents(t, sub, seq(runStart, runDiscard)...)
	if e := evs[len(evs)-1].RunEnded; e.Result.EndReason != session.RunEndedInterrupted || !errors.Is(e.Err, context.Canceled) {
		t.Fatalf("RunEnded = %+v", e)
	}
	final := requireChain(t, st.Snapshot.Head(), evs)
	for range 2 {
		if _, err := sub.Next(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Next() after drain = %v", err)
		}
	}
	s := p.loaded(t, p.sid)
	if s.Head() != final {
		t.Fatal("events did not reach the stored head")
	}
	requireEnded(t, s, res.RunID, session.RunEndedInterrupted)
	if c := countRecords(s); c.responses != 0 {
		t.Fatalf("records = %+v", c)
	}
}

func TestLeaseLossEndsSubscriptions(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	_, queued := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	mustIdle(t, p.rt)
	_, idle := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	got := make(chan error, 1)
	go func() {
		_, err := idle.Next(context.Background())
		got <- err
	}()
	if err := p.loseLease(); err != nil {
		t.Fatal(err)
	}
	// Lease loss cancels the ownership context; involuntary teardown then
	// shuts the runtime down, so either terminal error may win the race.
	requireOwnershipEnded := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("%s = %v; want the ownership error", what, err)
		}
	}
	requireOwnershipEnded("idle Next()", receive(t, got))
	requireEvents(t, queued, committed) // queued events drain first
	_, err := queued.Next(context.Background())
	requireOwnershipEnded("drained Next()", err)
	_, _, err = p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	requireOwnershipEnded("Subscribe()", err)
}

func TestReloadKeepsSubscriptions(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	first := startRun(t, p.rt, userRun("first"))
	if _, err := first.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	p.commitBehind(t, p.sid)
	if _, err := commitRoot(p.rt, "stale"); !errors.Is(err, session.ErrConflict) {
		t.Fatalf("Commit() = %v", err)
	}
	requireNoEvent(t, sub)
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	stored := p.loaded(t, p.sid)
	ev := requireEvents(t, sub, reloaded)[0]
	if ev.Reloaded.Snapshot.Head() != stored.Head() || p.snapshot(t).Head() != stored.Head() {
		t.Fatal("Reloaded snapshot is not the stored head")
	}
	run := startRun(t, p.rt, userRun("second"))
	if run.LaunchID() == first.LaunchID() {
		t.Fatal("LaunchID reused after Reload")
	}
	if _, err := run.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := requireEvents(t, sub, seq(runStart, runResolved)...)
	for _, ev := range evs {
		if ev.RunStage != nil && ev.RunStage.LaunchID != run.LaunchID() {
			t.Fatalf("RunStage = %+v", ev.RunStage)
		}
	}
	if requireChain(t, stored.Head(), evs) != p.snapshot(t).Head() {
		t.Fatal("events after Reload did not chain")
	}
}

func TestPausedOutcomeFlushesSheddingSubscriber(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	p.store.setHook(nth(2, lostAckAppend)) // the outcome append lands but its ack is lost
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16, MaxPendingProgress: 2})
	run := startRun(t, p.rt, userRun("hello"))
	// The third update overflows MaxPendingProgress, pruning the first two;
	// the rest are shed while nothing is read.
	for i := 1; i <= 5; i++ {
		sc.emit(t, delta(i))
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 5))}, nil)
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	// Pausing resynchronizes the shedding subscriber before RunPaused.
	evs := requireEvents(t, sub, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), dropped, paused})...)
	d := evs[5].ProgressDropped
	if d.LaunchID != run.LaunchID() || d.Count != 5 || d.Provisional == nil || d.Provisional.RequestID != d.RequestID ||
		d.Provisional.Truncated || provisionalText(d.Provisional) != deltaText(1, 5) {
		t.Fatalf("ProgressDropped = %+v (provisional %+v)", d, d.Provisional)
	}
	if pe := evs[6].RunPaused; pe.Stage != sessionruntime.RunStageOutcomeCommit || !errors.Is(pe.Err, session.ErrAcceptanceUnknown) {
		t.Fatalf("RunPaused = %+v", pe)
	}
	requireNoEvent(t, sub)
	// A fresh subscriber sees the same frozen tip.
	st, fresh := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.ActiveRun != run || st.Provisional == nil || !sameProvisional(*st.Provisional, *d.Provisional) {
		t.Fatalf("paused SubscribeState = %+v (provisional %+v)", st, st.Provisional)
	}
	p.store.setHook(nil)
	res, err := retryWait(t, run)
	if err != nil || res.EndReason != session.RunEndedCompleted || sc.calls.Load() != 1 {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	for _, s := range []*sessionruntime.Subscription{sub, fresh} {
		requireEvents(t, s, runResolved...)
		requireNoEvent(t, s)
	}
	requireResponse(t, p.snapshot(t), res.RequestID, *textResponse(deltaText(1, 5)))
}

func TestInvocationFailureOutcomeClearsProvisional(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	bCloseout := newBarrier(t)
	p.store.setHook(onAppends(map[int32]appendHook{3: bCloseout.hook()}))
	st0, streaming := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	sc.emit(t, delta(1))
	sc.emit(t, delta(2))
	sc.finish(t, modelexec.Outcome{Failure: failure()}, nil)
	bCloseout.await(t)
	// The accepted InvocationFailure pruned the unread progress and cleared
	// the cache before closeout; nothing claims a discard.
	evs := requireEvents(t, streaming, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout)})...)
	if c := evs[5].Committed; c.Source != sessionruntime.CommitSourceRun || c.LaunchID != run.LaunchID() || countRecords(c.Snapshot).failures != 1 {
		t.Fatalf("outcome Committed = %+v", c)
	}
	requireNoEvent(t, streaming)
	st, late := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.Provisional != nil || st.ActiveRun != run || st.Snapshot.Head() != evs[5].Committed.Snapshot.Head() {
		t.Fatalf("SubscribeState before closeout = %+v (provisional %+v)", st, st.Provisional)
	}
	bCloseout.open()
	res, err := run.Wait(context.Background())
	if err != nil || res.OutcomeKind != modelexec.OutcomeFailure || res.EndReason != session.RunEndedError {
		t.Fatalf("run = %+v, %v", res, err)
	}
	final := p.snapshot(t).Head()
	if requireChain(t, st0.Snapshot.Head(), append(evs, requireEvents(t, streaming, committed, ended)...)) != final {
		t.Fatal("streaming subscriber missed commits")
	}
	if requireChain(t, st.Snapshot.Head(), requireEvents(t, late, committed, ended)) != final {
		t.Fatal("late subscriber missed commits")
	}
	requireNoEvent(t, streaming)
	requireNoEvent(t, late)
}

func TestLeaseLossMidInvokeDrainsWithoutDiscard(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	appends := p.store.appends.Load()
	run := startRun(t, p.rt, userRun("hello"))
	sc.emit(t, delta(1))
	sc.emit(t, delta(2))
	requireEvents(t, sub, seq(runStart, []want{progress})...)
	// delta(2) stays queued. Lease loss ends the invocation's context, so the
	// scripted Invoke returns ctx.Err() while still active.
	done := waitAsync(context.Background(), run)
	if err := p.loseLease(); err != nil {
		t.Fatal(err)
	}
	out := receive(t, done)
	if out.err == nil || !out.res.Invoked || out.res.OutcomeKind != modelexec.OutcomeNone || out.res.EndReason != "" {
		t.Fatalf("run = %+v, %v", out.res, out.err)
	}
	if p.store.appends.Load() != appends+1 {
		t.Fatal("outcome or closeout written under lost ownership")
	}
	// Involuntary teardown races the driver: either RunEnded is published
	// (pruning the queued progress) or the subscription is shut down first
	// (keeping it). Exactly one queued event drains either way, and never a
	// commit or a discard claim.
	ev := nextEvent(t, sub)
	switch {
	case ev.ModelProgress != nil:
		if ev.ModelProgress.Progress.ContentDelta == nil || ev.ModelProgress.Progress.ContentDelta.Text != deltaText(2, 2) {
			t.Fatalf("drained ModelProgress = %+v", ev.ModelProgress)
		}
	case ev.RunEnded != nil:
		if e := ev.RunEnded; e.LaunchID != run.LaunchID() || e.Err == nil || e.Result.EndReason != "" || e.Result.OutcomeKind != modelexec.OutcomeNone {
			t.Fatalf("RunEnded = %+v", e)
		}
	default:
		t.Fatalf("drained %v %+v; want the queued progress or RunEnded", ev.Kind, ev)
	}
	for range 2 {
		if _, err := sub.Next(context.Background()); !errors.Is(err, context.Canceled) && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Next() after drain = %v; want the ownership error", err)
		}
	}
}

func TestRunCommitAcceptedWithNewerHeadPublishes(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	p.store.setHook(nth(3, lostAckAppend)) // the closeout lands but its ack is lost
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	p.store.setHook(nil)
	p.commitBehind(t, p.sid)
	res, err := retryWait(t, run)
	if !errors.Is(err, session.ErrReloadRequired) || !res.ReloadRequired || !res.CloseoutCommit.Accepted || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	evs := requireEvents(t, sub, seq(runStart, []want{stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout), paused,
		stage(sessionruntime.RunStageCloseout), committed, ended})...)
	for i, ev := range evs {
		c := ev.Committed
		if c == nil {
			continue
		}
		if c.Source != sessionruntime.CommitSourceRun || c.LaunchID != run.LaunchID() || c.ReloadRequired != (i == 9) {
			t.Fatalf("event %d Committed = %+v", i, c)
		}
	}
	if e := evs[10].RunEnded; !errors.Is(e.Err, session.ErrReloadRequired) || !e.Result.ReloadRequired {
		t.Fatalf("RunEnded = %+v", e)
	}
	if requireChain(t, st.Snapshot.Head(), evs) != p.snapshot(t).Head() {
		t.Fatal("committed events did not reach the published head")
	}
	if p.loaded(t, p.sid).Head() == p.snapshot(t).Head() {
		t.Fatal("storage head is not newer")
	}
	requireNoEvent(t, sub)
}
