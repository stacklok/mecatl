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
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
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
func provisionalText(p *sessionruntime.ProvisionalInvocation) string {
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
	truncated   = want{kind: sessionruntime.EventProvisionalTruncated}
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
		sessionruntime.EventProvisionalTruncated: ev.ProvisionalTruncated != nil,
		sessionruntime.EventProvisionalDiscarded: ev.ProvisionalDiscarded != nil,
		sessionruntime.EventRunStage:             ev.RunStage != nil,
		sessionruntime.EventRunPaused:            ev.RunPaused != nil,
		sessionruntime.EventRunEnded:             ev.RunEnded != nil,
		sessionruntime.EventCommitStatus:         ev.CommitStatus != nil,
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
		{Buffer: -100},
	} {
		if _, sub, err := p.rt.Subscribe(opts); !errors.Is(err, resourcegroup.ErrInvalid) || sub != nil {
			t.Errorf("Subscribe(%+v) = %v, %v; want resourcegroup.ErrInvalid", opts, sub, err)
		}
	}
	for _, opts := range []sessionruntime.SubscribeOptions{
		{}, {Buffer: 1}, {Buffer: 10},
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
		sessionruntime.EventProvisionalTruncated: "provisional-truncated",
		sessionruntime.EventProvisionalDiscarded: "provisional-discarded",
		sessionruntime.EventRunStage:             "run-stage",
		sessionruntime.EventRunPaused:            "run-paused",
		sessionruntime.EventRunEnded:             "run-ended",
		sessionruntime.EventCommitStatus:         "commit-status",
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
		sessionruntime.CommitSourceRecovery:  "recovery",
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
		if c.Source != sessionruntime.CommitSourceOutOfBand || c.Run != nil || c.ReloadRequired || recordsIn(t, c) != 1 {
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
	if !c.ReloadRequired || c.Source != sessionruntime.CommitSourceOutOfBand || c.Run != nil || c.PrevHead != st.Snapshot.Head() || recordsIn(t, c) != 1 {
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
		if ev.Run != run || !errors.Is(ev.Err, target) || !ev.Result.ReloadRequired || ev.Result.EndReason != "" ||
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
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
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
		if st.ActiveRun != run || prov == nil || prov.Run != run || prov.RunID == (session.RunID{}) ||
			prov.RequestID.RunID() != prov.RunID || prov.Truncated || provisionalText(prov) != deltaText(1, 2) {
			t.Fatalf("SubscribeState = %+v (provisional %+v)", st, prov)
		}
		if st.Snapshot.Head() != p.snapshot(t).Head() {
			t.Fatal("SubscribeState.Snapshot diverged")
		}
		requireNoEvent(t, sub) // nothing before attach is replayed
		text := provisionalText(prov)
		for _, i := range []int{3, 4} {
			sc.emit(t, delta(i))
			mp := requireEvents(t, sub, progress)[0].ModelProgress
			if mp.Run != run || mp.RunID != prov.RunID || mp.RequestID != prov.RequestID {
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
		evs := requireEvents(t, early, seq(runStart, []want{progress, stage(sessionruntime.RunStageOutcomeCommit)})...)
		if got := evs[4].ModelProgress.Progress.ContentDelta.Text; got != deltaText(1, 2) {
			t.Fatalf("coalesced progress = %q, want %q", got, deltaText(1, 2))
		}

		// The cache stays frozen while the outcome append is in flight.
		st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if st.ActiveRun != run || st.Provisional == nil || provisionalText(st.Provisional) != deltaText(1, 2) || st.Snapshot.Head() != p.snapshot(t).Head() {
			t.Fatalf("SubscribeState during outcome commit = %+v", st)
		}
		requireNoEvent(t, sub)
		bOutcome.open()
		c := requireEvents(t, sub, committed)[0].Committed
		if c.PrevHead != st.Snapshot.Head() || c.Source != sessionruntime.CommitSourceRun || c.Run != run {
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
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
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
		if pe := evs[5].RunPaused; pe.Run != run || pe.Stage != sessionruntime.RunStageOutcomeCommit || !errors.Is(pe.Err, session.ErrAcceptanceUnknown) || pe.RunID != res.RunID {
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
	oversized.Items[0].Private = &session.OpaqueProviderData{Producer: "test", Format: "blob", Version: 1, Data: bigBytes(5000)}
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
			events: seq(runStart, runDiscard), reason: session.RunEndedCancelled, err: context.Canceled,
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
			if !errors.Is(err, tc.err) || (tc.reason == session.RunEndedCancelled && errors.Is(err, resourcegroup.ErrGroupShuttingDown)) || res.EndReason != tc.reason {
				t.Fatalf("run = %+v, %v", res, err)
			}
			evs := requireEvents(t, sub, tc.events...)
			for _, ev := range evs {
				if d := ev.ProvisionalDiscarded; d != nil && (d.Run != run || d.RunID != res.RunID || d.RequestID != res.RequestID) {
					t.Fatalf("ProvisionalDiscarded = %+v", d)
				}
			}
			if e := evs[len(evs)-1].RunEnded; e.Result.EndReason != tc.reason || !errors.Is(e.Err, tc.err) || (tc.reason == session.RunEndedCancelled && errors.Is(e.Err, resourcegroup.ErrGroupShuttingDown)) || e.RunID != res.RunID {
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
	if out := wait(canceled); !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled {
		t.Fatalf("canceled run = %+v, %v", out.res, out.err)
	}
	if err := within(t, func() error { return p.rt.Shutdown(context.Background()) }); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if _, err := tiny.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriberLagged) {
		t.Fatalf("tiny Next() = %v", err)
	}
	// The stalled subscriber coalesced progress (pruned on commit/discard) and
	// kept every structural event.
	requireEvents(t, stalled, seq(runStart, runResolved, []want{committed}, runStart, runDiscard)...)
	if _, err := stalled.Next(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("stalled Next() after drain = %v", err)
	}
}

func TestProgressTailCoalescing(t *testing.T) {
	t.Run("coalesces unread content, call, and usage deltas", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, sub, runStart...)

		u1 := usageReport()
		*u1.Buckets[0].Counters.Input = 10
		u2 := usageReport()
		*u2.Buckets[0].Counters.Input = 42

		// Interleave deltas across two content parts, one call, and two usage
		// snapshots while the subscriber is not reading.
		for _, u := range []modelexec.Progress{
			delta(1),
			{UsageSnapshot: u1},
			{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 1, Kind: session.ResponseContentOutput, Text: "p1a"}},
			{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1", Name: "write", Arguments: []byte(`{"k":`)}},
			delta(2),
			delta(3),
			{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 1, Kind: session.ResponseContentOutput, Text: "p1b"}},
			{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1b", Arguments: []byte(`"v"}`)}},
			{UsageSnapshot: u2},
		} {
			sc.emit(t, u)
		}
		// Nine updates collapse to four distinct tail slots in first-seen order:
		// content(0,0), usage, content(0,1), call(1).
		evs := requireEvents(t, sub, progress, progress, progress, progress)
		if got := evs[0].ModelProgress; got.Run != run || got.Progress.ContentDelta == nil || got.Progress.ContentDelta.Text != deltaText(1, 3) {
			t.Fatalf("slot 0 = %+v", got)
		}
		if got := evs[1].ModelProgress.Progress.UsageSnapshot; got == nil || !got.Equal(*u2) {
			t.Fatalf("slot 1 usage = %+v, want %+v", got, u2)
		}
		if got := evs[2].ModelProgress.Progress.ContentDelta; got == nil || got.PartIndex != 1 || got.Text != "p1ap1b" {
			t.Fatalf("slot 2 = %+v", got)
		}
		if got := evs[3].ModelProgress.Progress.CallDelta; got == nil || got.ProviderCallID != "call-1b" || got.Name != "write" || string(got.Arguments) != `{"k":"v"}` {
			t.Fatalf("slot 3 = %+v", got)
		}
		requireNoEvent(t, sub)

		// Once drained, live deltas deliver individually as they are read.
		sc.emit(t, delta(4))
		if got := requireEvents(t, sub, progress)[0].ModelProgress.Progress.ContentDelta.Text; got != deltaText(4, 4) {
			t.Fatalf("delta 4 = %q", got)
		}
		sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 4))}, nil)
		if _, err := run.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireEvents(t, sub, runResolved...)
	})

	t.Run("truncation closes coalescing tail", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16})
		run := startRun(t, p.rt, userRun("hello"))
		requireEvents(t, sub, runStart...)

		u1 := usageReport()
		*u1.Buckets[0].Counters.Input = 10
		u2 := usageReport()
		*u2.Buckets[0].Counters.Input = 25
		u3 := usageReport()
		*u3.Buckets[0].Counters.Input = 50

		sc.emit(t, modelexec.Progress{UsageSnapshot: u1})
		sc.emit(t, delta(1))
		// Kind conflict truncates and closes the coalescing tail.
		sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "x"}})
		// Post-truncation usage updates coalesce with each other, not across the
		// ProvisionalTruncated boundary.
		sc.emit(t, modelexec.Progress{UsageSnapshot: u2})
		sc.emit(t, modelexec.Progress{UsageSnapshot: u3})

		evs := requireEvents(t, sub, progress, progress, truncated, progress)
		if got := evs[0].ModelProgress.Progress.UsageSnapshot; got == nil || !got.Equal(*u1) {
			t.Fatalf("pre-truncation usage = %+v", got)
		}
		if got := evs[1].ModelProgress.Progress.ContentDelta; got == nil || got.Text != deltaText(1, 1) {
			t.Fatalf("pre-truncation content = %+v", got)
		}
		if evs[2].ProvisionalTruncated.Run != run {
			t.Fatalf("ProvisionalTruncated = %+v", evs[2].ProvisionalTruncated)
		}
		if got := evs[3].ModelProgress.Progress.UsageSnapshot; got == nil || !got.Equal(*u3) {
			t.Fatalf("post-truncation usage = %+v", got)
		}
		sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
		if _, err := run.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireEvents(t, sub, runResolved...)
	})

	t.Run("distinct keys exceeding buffer lag only slow subscriber", func(t *testing.T) {
		sc := newScripted()
		p := newPrepared(t, sc, nil)
		// runStart uses 4 slots; Buffer 6 leaves room for 2 distinct unread keys.
		_, slow := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 6})
		_, healthy := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, p.rt, userRun("hello"))
		for i := range 3 {
			sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: i, Kind: session.ResponseContentOutput, Text: "x"}})
		}
		if _, err := slow.Next(context.Background()); !errors.Is(err, sessionruntime.ErrSubscriberLagged) {
			t.Fatalf("slow Next() = %v, want ErrSubscriberLagged", err)
		}
		requireEvents(t, healthy, seq(runStart, []want{progress, progress, progress})...)
		sc.finish(t, modelexec.Outcome{Response: textResponse("ok")}, nil)
		if _, err := run.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireEvents(t, healthy, runResolved...)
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
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16})
			run := startRun(t, p.rt, userRun("hello"))
			for i := 1; i <= 5; i++ {
				sc.emit(t, delta(i))
			}
			// Trigger ProvisionalTruncated and a post-truncation UsageSnapshot so
			// unread ModelProgress and ProvisionalTruncated are both pruned.
			sc.emit(t, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "x"}})
			sc.emit(t, modelexec.Progress{UsageSnapshot: usageReport()})
			sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 5))}, tc.err)
			if _, err := run.Wait(context.Background()); !errors.Is(err, tc.err) {
				t.Fatalf("run = %v", err)
			}
			requireEvents(t, sub, seq(runStart, tc.tail)...)
			requireNoEvent(t, sub)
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
	opts := sessionruntime.SubscribeOptions{Buffer: 32}
	_, a := subscribe(t, p.rt, opts)
	_, b := subscribe(t, p.rt, opts)
	// A one-step limit ends runs whose response requests tools after Turn 1,
	// so results keep their requested calls without scripting more turns.
	oneStep := func(text string) sessionruntime.RunInput {
		in := userRun(text)
		in.MaxModelSteps = 1
		return in
	}
	run := startRun(t, p.rt, oneStep("hello"))
	for _, s := range []*sessionruntime.Subscription{a, b} {
		requireEvents(t, s, runStart...)
	}

	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1", Name: "read", Arguments: []byte(`{"p":`)}})
	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, Arguments: []byte(`1}`)}})
	sc.emit(t, modelexec.Progress{UsageSnapshot: usageReport()})
	wantCall := modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1", Name: "read", Arguments: []byte(`{"p":1}`)}}
	evA := requireEvents(t, a, progress, progress)
	ca, ua := evA[0].ModelProgress.Progress.CallDelta, evA[1].ModelProgress.Progress.UsageSnapshot
	ca.Arguments[0], ca.ProviderCallID = 'X', "mutated"
	*ua.Buckets[0].Counters.Input, *ua.Buckets[0].SelectedModel, ua.Buckets[0].SelectedRoute = 999, "mutated", nil
	evB := requireEvents(t, b, progress, progress)
	if got := evB[0].ModelProgress.Progress; !reflect.DeepEqual(got, wantCall) {
		t.Fatalf("B CallDelta = %+v", got.CallDelta)
	}
	if got := evB[1].ModelProgress.Progress.UsageSnapshot; !got.Equal(*usageReport()) {
		t.Fatalf("B UsageSnapshot = %+v", got)
	}

	// Mutating SubscribeState.Provisional cannot alter the runtime's cache or
	// another subscriber's snapshot.
	st1, _ := subscribe(t, p.rt, opts)
	orig := st1.Provisional.Clone()
	mutateProvisional(st1.Provisional)
	if st2, _ := subscribe(t, p.rt, opts); !sameProvisional(*st2.Provisional, orig) {
		t.Fatalf("cache = %+v", st2.Provisional)
	}

	sc.finish(t, modelexec.Outcome{Response: richResponse()}, nil)
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedLimit || len(res.RequestedCalls) != 3 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	endA := requireEvents(t, a, runResolved...)[4].RunEnded
	endA.Result.RequestedCalls[0] = session.RequestedCallID{}
	endB := requireEvents(t, b, runResolved...)[4].RunEnded
	if !slices.Equal(endB.Result.RequestedCalls, res.RequestedCalls) {
		t.Fatalf("B RequestedCalls = %v, want %v", endB.Result.RequestedCalls, res.RequestedCalls)
	}

	again := userRun("again")
	again.Parameters = modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}
	failing := startRun(t, p.rt, again)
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
	third := oneStep("third")
	third.Parameters = modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}
	pausing := startRun(t, p.rt, third)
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
	if res, err := retryWait(t, pausing); err != nil || res.EndReason != session.RunEndedLimit {
		t.Fatalf("retried run = %+v, %v", res, err)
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
	if !shutdownErr(err) || res.EndReason != session.RunEndedInterrupted {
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
	if e := evs[len(evs)-1].RunEnded; e.Result.EndReason != session.RunEndedInterrupted || !shutdownErr(e.Err) {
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
	if run == first {
		t.Fatal("Run handle reused after Reload")
	}
	if _, err := run.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := requireEvents(t, sub, seq(runStart, runResolved)...)
	for _, ev := range evs {
		if ev.RunStage != nil && ev.RunStage.Run != run {
			t.Fatalf("RunStage = %+v", ev.RunStage)
		}
	}
	if requireChain(t, stored.Head(), evs) != p.snapshot(t).Head() {
		t.Fatal("events after Reload did not chain")
	}
}

func TestPausedOutcomePreservesCoalescedProgress(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	p.store.setHook(nth(2, lostAckAppend)) // the outcome append lands but its ack is lost
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 16})
	run := startRun(t, p.rt, userRun("hello"))
	// All five deltas coalesce into one unread progress slot while nothing is read.
	for i := 1; i <= 5; i++ {
		sc.emit(t, delta(i))
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse(deltaText(1, 5))}, nil)
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	evs := requireEvents(t, sub, seq(runStart, []want{progress, stage(sessionruntime.RunStageOutcomeCommit), paused})...)
	mp := evs[4].ModelProgress
	if mp.Run != run || mp.Progress.ContentDelta == nil || mp.Progress.ContentDelta.Text != deltaText(1, 5) {
		t.Fatalf("ModelProgress = %+v", mp)
	}
	if pe := evs[6].RunPaused; pe.Run != run || pe.Stage != sessionruntime.RunStageOutcomeCommit || !errors.Is(pe.Err, session.ErrAcceptanceUnknown) {
		t.Fatalf("RunPaused = %+v", pe)
	}
	requireNoEvent(t, sub)
	// A fresh subscriber sees the same frozen tip.
	st, fresh := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.ActiveRun != run || st.Provisional == nil || st.Provisional.Run != run || provisionalText(st.Provisional) != deltaText(1, 5) {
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
	if c := evs[5].Committed; c.Source != sessionruntime.CommitSourceRun || c.Run != run || countRecords(c.Snapshot).failures != 1 {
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
	requireEvents(t, sub, seq(runStart, []want{progress})...)
	sc.emit(t, delta(2))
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
		if ev.ModelProgress.Run != run || ev.ModelProgress.Progress.ContentDelta == nil || ev.ModelProgress.Progress.ContentDelta.Text != deltaText(2, 2) {
			t.Fatalf("drained ModelProgress = %+v", ev.ModelProgress)
		}
	case ev.RunEnded != nil:
		if e := ev.RunEnded; e.Run != run || e.Err == nil || e.Result.EndReason != "" || e.Result.OutcomeKind != modelexec.OutcomeNone {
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
		if c.Source != sessionruntime.CommitSourceRun || c.Run != run || c.ReloadRequired != (i == 9) {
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
