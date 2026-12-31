package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// inlineInput returns an effective input with one inline contribution.
func inlineInput(text string) session.InputItem {
	return session.InputItem{Inline: &session.AttributedInput{
		Parts:   []session.ContentPart{{Text: new(text)}},
		Actor:   "test",
		Purpose: session.PromptContext,
		Source:  session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "notes.md"}},
	}}
}

// requireCompleted checks a cleanly completed single-turn run against
// accepted history.
func requireCompleted(t *testing.T, p *prepared, inv *invoker, res sessionruntime.RunResult, err error) session.Snapshot {
	t.Helper()
	if err != nil || res.Stage != sessionruntime.RunStageCompleted || !res.Invoked || res.EndReason != session.RunEndedCompleted ||
		res.OutcomeKind != modelexec.OutcomeResponse || res.ReloadRequired || inv.calls.Load() != 1 {
		t.Fatalf("run = %+v, %v (calls %d)", res, err, inv.calls.Load())
	}
	if !res.RequestCommit.Accepted || !res.OutcomeCommit.Accepted || !res.CloseoutCommit.Accepted {
		t.Fatalf("commits = %+v / %+v / %+v", res.RequestCommit, res.OutcomeCommit, res.CloseoutCommit)
	}
	snap := p.snapshot(t)
	requireEnded(t, snap, res.RunID, session.RunEndedCompleted)
	req, _ := inv.last()
	rebuilt, err := modelrequest.Reconstruct(snap, res.RequestID, testLimits())
	if err != nil || rebuilt.CID() != req.CID() || res.Request.CID() != req.CID() {
		t.Fatalf("Reconstruct() = %v; invoked request does not match the accepted commitment", err)
	}
	return snap
}

func TestRunHappyPath(t *testing.T) {
	cases := map[string]struct {
		in    func() sessionruntime.RunInput
		users int
	}{
		"user input authors effective input": {in: func() sessionruntime.RunInput { return userRun("hello model") }, users: 1},
		"explicit effective input": {in: func() sessionruntime.RunInput {
			in := userRun("hello model")
			in.EffectiveInput = &session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uint64(1))}, inlineInput("context")}}
			return in
		}, users: 1},
		"effective input without user input": {in: func() sessionruntime.RunInput {
			return sessionruntime.RunInput{EffectiveInput: &session.EffectiveInput{Inputs: []session.InputItem{inlineInput("context")}}}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp, usage := textResponse("hi"), usageReport()
			wantResp, wantUsage := resp.Clone(), usage.Clone()
			inv := returning(modelexec.Outcome{Response: resp, Usage: usage})
			p := newPrepared(t, inv, nil)
			run := startRun(t, p.rt, tc.in())
			res, err := run.Wait(context.Background())
			snap := requireCompleted(t, p, inv, res, err)
			if (res.UserInputID != session.UserInputID{}) != (tc.users == 1) || res.RequestID.RunID() != res.RunID {
				t.Fatalf("identities = %+v", res)
			}
			for _, s := range []session.Snapshot{snap, p.loaded(t, p.sid)} {
				requireResponse(t, s, res.RequestID, wantResp)
				u := lastUsage(t, s)
				if u.ID() != res.UsageID || !u.Report().MutableClone().Equal(wantUsage) {
					t.Fatal("accepted usage mismatch")
				}
				if c := countRecords(s); c.runs != 1 || c.inputs != tc.users || c.requests != 1 || c.responses != 1 || c.usages != 1 || c.ended != 1 {
					t.Fatalf("records = %+v", c)
				}
			}
			// The finished run stays observable, and its control methods
			// report that it ended.
			requireRunDone(t, p.rt, run)
			if again, err := run.Wait(context.Background()); err != nil || again.RunID != res.RunID || again.EndReason != res.EndReason {
				t.Fatalf("repeated Wait() = %+v, %v", again, err)
			}
			if st := run.Status(); st.Err != nil || st.Result.RunID != res.RunID || st.Result.Stage != sessionruntime.RunStageCompleted {
				t.Fatalf("Status() = %+v", st)
			}
			// The Session is idle for another run with a distinct handle.
			next := startRun(t, p.rt, userRun("again"))
			if next == run {
				t.Fatal("Run handle reused")
			}
			if _, err := next.Wait(context.Background()); err != nil || inv.calls.Load() != 2 {
				t.Fatalf("second run = %v", err)
			}
		})
	}
}

func TestRunInvocationFailureWithUsage(t *testing.T) {
	fail := failure()
	want := fail.Clone()
	inv := returning(modelexec.Outcome{Failure: fail, Usage: usageReport()})
	p := newPrepared(t, inv, nil)
	in := userRun("hello")
	in.UsagePurpose = "custom"
	res, err := runWait(p.rt, in)
	if err != nil || res.Stage != sessionruntime.RunStageCompleted || res.OutcomeKind != modelexec.OutcomeFailure || res.EndReason != session.RunEndedError || inv.calls.Load() != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	requireEnded(t, s, res.RunID, session.RunEndedError)
	var got session.InvocationFailureView
	for r := range s.Records() {
		if v, ok := r.InvocationFailure(); ok {
			got = v
		}
	}
	clone := got.MutableClone()
	clone.RunID, clone.RequestID = 0, 0
	if got.RequestID() != res.RequestID || !clone.Equal(want) {
		t.Fatalf("accepted failure = %+v", clone)
	}
	if def, _ := lastUsage(t, s).Definition(); def.Purpose() != "custom" {
		t.Fatal("usage purpose not applied")
	}
	if c := countRecords(s); c.failures != 1 || c.usages != 1 || c.responses != 0 {
		t.Fatalf("records = %+v", c)
	}
}

func TestRunRejectsBeforeAnyWork(t *testing.T) {
	invalidSelector := modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{{}}}
	cases := map[string]struct {
		in   sessionruntime.RunInput
		want error
	}{
		"invalid parameters":     {in: sessionruntime.RunInput{Parameters: invalidSelector}},
		"user input identity":    {in: sessionruntime.RunInput{UserInput: &session.UserInput{ID: 1}}, want: codec.ErrInvalidData},
		"effective run identity": {in: sessionruntime.RunInput{EffectiveInput: &session.EffectiveInput{RunID: 1}}, want: codec.ErrInvalidData},
		"oversized user input":   {in: userRun(strings.Repeat("x", 1000)), want: codec.ErrLimitExceeded},
		"invalid effective item": {in: sessionruntime.RunInput{EffectiveInput: &session.EffectiveInput{Inputs: []session.InputItem{{}}}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inv := returning(modelexec.Outcome{Response: textResponse("unused")})
			p := newPrepared(t, inv, nil)
			before := p.store.appends.Load()
			run, err := p.rt.StartRun(tc.in)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || run != nil {
				t.Fatalf("StartRun() = %v, %v; want %v", run, err, tc.want)
			}
			if inv.calls.Load() != 0 || p.store.appends.Load() != before {
				t.Fatal("rejected input invoked or appended")
			}
			mustIdle(t, p.rt)
		})
	}
	t.Run("no invoker", func(t *testing.T) {
		p := newPrepared(t, nil, nil)
		if run, err := p.rt.StartRun(userRun("hello")); !errors.Is(err, sessionruntime.ErrNoInvoker) || run != nil {
			t.Fatalf("StartRun() = %v, %v", run, err)
		}
		mustIdle(t, p.rt)
	})
}

func TestRunRequestCommitPreAppendFailureLeavesNoRun(t *testing.T) {
	// Each payload fits its limits, but together they exceed the request
	// construction or commit limits.
	large := userRun("hello")
	large.UserInput.Parts = make([]session.ContentPart, 16)
	large.EffectiveInput = &session.EffectiveInput{Inputs: make([]session.InputItem, 8)}
	for i := range large.UserInput.Parts {
		large.UserInput.Parts[i] = session.ContentPart{Text: new(strings.Repeat("y", 120))}
	}
	for i := range large.EffectiveInput.Inputs {
		large.EffectiveInput.Inputs[i] = inlineInput(strings.Repeat("z", 120))
	}
	cases := map[string]struct {
		in      sessionruntime.RunInput
		unbound bool
	}{
		"missing binding": {in: userRun("hello"), unbound: true},
		"limits":          {in: large},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inv := returning(modelexec.Outcome{Response: textResponse("unused")})
			p := newPrepared(t, inv, nil)
			if tc.unbound {
				// A fresh Session without ModelBinding cannot construct a request.
				rt, sid, err := sessionruntime.Create(context.Background(), p.g, sessionruntime.StaticConfig(p.config()))
				if err != nil {
					t.Fatal(err)
				}
				p.rt, p.sid = rt, sid
			}
			in := tc.in
			before := p.store.appends.Load()
			run := startRun(t, p.rt, in)
			res, err := run.Wait(context.Background())
			if err == nil || res.Stage != sessionruntime.RunStageRequestCommit || res.Invoked || res.RequestCommit.Proposal != (history.CommitRef{}) ||
				res.RunID != (session.RunID{}) || res.UserInputID != (session.UserInputID{}) || res.ReloadRequired {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.snapshot(t)
			if inv.calls.Load() != 0 || p.store.appends.Load() != before || s.ActiveRun() != (session.RunID{}) || s.RunCount() != 0 {
				t.Fatal("pre-append failure invoked, appended, or left a run")
			}
			requireRunDone(t, p.rt, run)
			mustIdle(t, p.rt)
		})
	}
}

func TestRunRequestCommitUnknownPausesUntilRetry(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	p.store.setHook(lostAckAppend)
	run := startRun(t, p.rt, userRun("hello"))
	paused, err := run.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageRequestCommit || paused.Invoked ||
		paused.RequestCommit.Proposal == (history.CommitRef{}) || paused.RequestID == (session.ModelRequestID{}) || inv.calls.Load() != 0 {
		t.Fatalf("run = %+v, %v", paused, err)
	}
	appends := p.store.appends.Load()
	for range 2 { // Waiting never retries.
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || res.RequestCommit != paused.RequestCommit || inv.calls.Load() != 0 || p.store.appends.Load() != appends {
			t.Fatalf("Wait() = %+v, %v", res, err)
		}
	}
	if st := run.Status(); st.State != sessionruntime.RunStatePaused || !errors.Is(st.Err, session.ErrAcceptanceUnknown) ||
		st.Result.RequestCommit != paused.RequestCommit {
		t.Fatalf("Status() = %+v", st)
	}
	if active, ok := p.rt.ActiveRun(); !ok || active != run {
		t.Fatalf("ActiveRun() = %v, %v", active, ok)
	}
	// The run's batch cannot be resumed or bypassed out of band.
	if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() = %v", err)
	}
	if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := p.rt.StartRun(userRun("again")); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("StartRun() while paused = %v", err)
	}
	if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Reload() = %v", err)
	}
	if p.store.appends.Load() != appends || inv.calls.Load() != 0 {
		t.Fatal("refused operations appended or invoked")
	}
	p.store.setHook(nil)
	// Advance the clock before Retry so Proposal equality proves the
	// preparation timestamp was not resampled.
	p.h.clock.Advance(time.Second)
	res, err := retryWait(t, run)
	snap := requireCompleted(t, p, inv, res, err)
	if res.RequestCommit.Proposal != paused.RequestCommit.Proposal || res.RequestID != paused.RequestID {
		t.Fatal("Retry did not resubmit the exact frozen proposal")
	}
	if snap.RunCount() != 1 {
		t.Fatalf("runs = %d", snap.RunCount())
	}
	requireRunDone(t, p.rt, run)
}

func TestRunRequestCommitReloadRequired(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("ok")})
		p := newPrepared(t, inv, nil)
		p.commitBehind(t, p.sid)
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired || res.Invoked || res.Stage != sessionruntime.RunStageRequestCommit || inv.calls.Load() != 0 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireReloadIdle(t, p)
	})
	for _, tc := range []struct {
		name   string
		window int64
		want   error
	}{{"retry expired", 1, session.ErrRetryExpired}, {"accepted newer head", 16, session.ErrReloadRequired}} {
		t.Run(tc.name, func(t *testing.T) {
			inv := returning(modelexec.Outcome{Response: textResponse("ok")})
			p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.History.RetryWindow = tc.window })
			p.store.setHook(lostAckAppend)
			run := startRun(t, p.rt, userRun("hello"))
			if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
				t.Fatalf("Wait() = %v", err)
			}
			p.store.setHook(nil)
			p.commitBehind(t, p.sid)
			res, err := retryWait(t, run)
			if !errors.Is(err, tc.want) || !res.ReloadRequired || res.Invoked || inv.calls.Load() != 0 {
				t.Fatalf("retried run = %+v, %v", res, err)
			}
			if tc.want == session.ErrReloadRequired && !res.RequestCommit.Accepted {
				t.Fatal("newer head not reported accepted")
			}
			requireReloadIdle(t, p)
		})
	}
}

// requireReloadIdle checks that a run that stopped for reload left the
// runtime idle, refusing writes until Reload.
func requireReloadIdle(t *testing.T, p *prepared) {
	t.Helper()
	if active, ok := p.rt.ActiveRun(); ok {
		t.Fatalf("ActiveRun() = %v", active)
	}
	if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Commit() before Reload = %v", err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
}

func TestRunDetachedWaitDuringInvoke(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		close(b.entered)
		<-b.release
		return modelexec.Outcome{Response: textResponse("late")}, nil
	}}
	p := newPrepared(t, inv, nil)
	run := startRun(t, p.rt, userRun("hello"))
	waitCtx, cancel := context.WithCancel(context.Background())
	done := waitAsync(waitCtx, run)
	b.await(t)
	cancel()
	if out := receive(t, done); !errors.Is(out.err, context.Canceled) || out.res.Stage != sessionruntime.RunStageInitial {
		t.Fatalf("Wait() = %+v, %v", out.res, out.err)
	}
	// The driver keeps running: snapshots stay available, overlapping
	// retries are refused, a canceled wait returns at once, and Status
	// reports the live stage and accepted identities.
	s := p.snapshot(t)
	if s.ActiveRun() == (session.RunID{}) {
		t.Fatal("request not accepted before invocation")
	}
	if err := run.RetryCommit(); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if _, err := run.Wait(canceledContext()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait(canceled) = %v", err)
	}
	if st := run.Status(); st.State != sessionruntime.RunStateRunning || st.Err != nil || st.Result.Stage != sessionruntime.RunStageInvoke ||
		st.Result.RunID != s.ActiveRun() || st.Result.RequestID.RunID() != s.ActiveRun() {
		t.Fatalf("Status() = %+v", st)
	}
	if active, ok := p.rt.ActiveRun(); !ok || active != run {
		t.Fatalf("ActiveRun() = %v, %v", active, ok)
	}
	b.open()
	res, err := run.Wait(context.Background())
	requireCompleted(t, p, inv, res, err)
	requireRunDone(t, p.rt, run)
}

func TestRunConcurrentWaitersObserveOneOutcome(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		close(b.entered)
		<-b.release
		return modelexec.Outcome{Response: textResponse("late")}, nil
	}}
	p := newPrepared(t, inv, nil)
	run := startRun(t, p.rt, userRun("hello"))
	const waiters = 4
	var dones []<-chan runOutcome
	for range waiters {
		dones = append(dones, waitAsync(context.Background(), run))
	}
	b.await(t)
	b.open()
	first := receive(t, dones[0])
	requireCompleted(t, p, inv, first.res, first.err)
	for _, done := range dones[1:] {
		out := receive(t, done)
		if out.err != nil || out.res.RunID != first.res.RunID || out.res.CloseoutCommit != first.res.CloseoutCommit {
			t.Fatalf("waiter = %+v, %v; want %+v", out.res, out.err, first.res)
		}
	}
	// Waiting after completion returns the same outcome at once.
	if res, err := run.Wait(canceledContext()); err != nil || res.RunID != first.res.RunID {
		t.Fatalf("Wait() after completion = %+v, %v", res, err)
	}
	requireRunDone(t, p.rt, run)
}

func TestRunCancelWhileRequestPausedCancelsWithoutInvocation(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("unused")})
	p := newPrepared(t, inv, nil)
	p.store.setHook(failAppend)
	run := startRun(t, p.rt, userRun("hello"))
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	for range 2 { // Cancel is idempotent while the run is owned.
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
	}
	p.store.setHook(nil)
	res, err := retryWait(t, run)
	if !cancelledErr(err) || res.Invoked || inv.calls.Load() != 0 || !res.RequestCommit.Accepted ||
		res.EndReason != session.RunEndedCancelled || res.Stage != sessionruntime.RunStageCompleted {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCancelled)
	requireRunDone(t, p.rt, run)
	// Cancel never released the Group lease: a later run invokes normally
	// under a fresh operation context, and the ended run's Cancel cannot
	// reach it.
	if p.g.Err() != nil {
		t.Fatalf("group ended: %v", p.g.Err())
	}
	next := startRun(t, p.rt, userRun("next"))
	if err := run.Cancel(); !errors.Is(err, sessionruntime.ErrRunEnded) {
		t.Fatalf("stale Cancel() = %v", err)
	}
	if res, err := next.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted || inv.calls.Load() != 1 {
		t.Fatalf("later run = %+v, %v", res, err)
	}
}

// TestRunSignalDuringInvoke covers Run.Cancel and Shutdown while the Invoker
// runs. The Invoker observes each signal's distinct cause and returns it, so
// a Shutdown cause matching ErrGroupShuttingDown must not be mistaken for a
// closed gate: the run still records its closeout.
func TestRunSignalDuringInvoke(t *testing.T) {
	for name, tc := range map[string]struct {
		shutdown bool
		reason   session.RunEndedReason
		wantErr  func(error) bool
	}{
		"cancel":   {reason: session.RunEndedCancelled, wantErr: cancelledErr},
		"shutdown": {shutdown: true, reason: session.RunEndedInterrupted, wantErr: shutdownErr},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBarrier(t)
			causes := make(chan error, 1)
			inv := &invoker{fn: func(ctx context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
				close(b.entered)
				<-ctx.Done()
				causes <- context.Cause(ctx)
				return modelexec.Outcome{}, context.Cause(ctx)
			}}
			p := newPrepared(t, inv, nil)
			run := startRun(t, p.rt, userRun("hello"))
			done := waitAsync(context.Background(), run)
			b.await(t)
			shutDone := make(chan error, 1)
			if tc.shutdown {
				go func() { shutDone <- p.rt.Shutdown(context.Background()) }()
			} else if err := run.Cancel(); err != nil {
				t.Fatal(err)
			}
			out := receive(t, done)
			if !tc.wantErr(out.err) || out.res.EndReason != tc.reason || out.res.Stage != sessionruntime.RunStageCompleted ||
				!out.res.Invoked || out.res.OutcomeKind != modelexec.OutcomeNone {
				t.Fatalf("Wait() = %+v, %v", out.res, out.err)
			}
			requireSignalCause(t, receive(t, causes), tc.shutdown)
			s := p.loaded(t, p.sid)
			requireEnded(t, s, out.res.RunID, tc.reason)
			if c := countRecords(s); c.responses != 0 || c.failures != 0 || c.usages != 0 {
				t.Fatalf("fabricated outcome: %+v", c)
			}
			if tc.shutdown {
				if err := receive(t, shutDone); err != nil {
					t.Fatalf("Shutdown() = %v", err)
				}
				return
			}
			mustIdle(t, p.rt)
		})
	}
}

func TestRunInvokeErrorEndsRunAsError(t *testing.T) {
	errInvoke := errors.New("provider aborted")
	for name, out := range map[string]modelexec.Outcome{
		"zero outcome":    {},
		"partial outcome": {Response: textResponse("partial"), Usage: usageReport()},
	} {
		t.Run(name, func(t *testing.T) {
			inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) { return out, errInvoke }}
			p := newPrepared(t, inv, nil)
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, errInvoke) || res.EndReason != session.RunEndedError || res.Stage != sessionruntime.RunStageCompleted || res.OutcomeKind != modelexec.OutcomeNone || inv.calls.Load() != 1 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, session.RunEndedError)
			if c := countRecords(s); c.responses != 0 || c.failures != 0 || c.usages != 0 {
				t.Fatalf("errored outcome persisted: %+v", c)
			}
			mustIdle(t, p.rt)
		})
	}
}

func TestRunCancelDuringOutcomeCommitCancels(t *testing.T) {
	for name, tc := range map[string]struct {
		resp  func() *session.ModelResponse
		calls int
	}{
		"no calls":    {resp: func() *session.ModelResponse { return textResponse("ok") }},
		"three calls": {resp: richResponse, calls: 3},
	} {
		t.Run(name, func(t *testing.T) {
			var p *prepared
			inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
				p.store.setHook(afterAppend(func() {
					p.store.setHook(nil)
					run, ok := p.rt.ActiveRun()
					if !ok {
						t.Error("no active run during outcome commit")
						return
					}
					if err := run.Cancel(); err != nil {
						t.Errorf("Cancel() = %v", err)
					}
				}))
				return modelexec.Outcome{Response: tc.resp()}, nil
			}}
			p = newPrepared(t, inv, nil)
			res, err := runWait(p.rt, userRun("hello"))
			if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || !res.OutcomeCommit.Accepted || len(res.RequestedCalls) != tc.calls {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, session.RunEndedCancelled)
			// Cancellation, not unavailability, is the honest reason.
			requireNotInvoked(t, s, res.RequestedCalls, session.ToolNotInvokedCancelled)
			mustIdle(t, p.rt)
		})
	}
}

// requireNotInvoked checks that exactly calls, in order, were settled as not
// invoked with reason.
func requireNotInvoked(t *testing.T, s session.Snapshot, calls []session.RequestedCallID, reason session.ToolNotInvokedReason) {
	t.Helper()
	var got []session.RequestedCallID
	for r := range s.Records() {
		d, ok := r.ToolDisposition()
		if !ok {
			continue
		}
		n, ok := d.NotInvoked()
		if !ok || n.Reason() != reason {
			t.Fatalf("disposition %v is not %q", d.CallID(), reason)
		}
		got = append(got, d.CallID())
	}
	if fmt.Sprint(got) != fmt.Sprint(calls) {
		t.Fatalf("settled calls = %v, want %v", got, calls)
	}
}

func TestRunNilToolExecutorSettlesUnavailableAndContinues(t *testing.T) {
	inv := &invoker{}
	inv.fn = func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		if inv.calls.Load() == 1 {
			return modelexec.Outcome{Response: richResponse()}, nil
		}
		return modelexec.Outcome{Response: textResponse("done")}, nil
	}
	p := newPrepared(t, inv, nil) // Config.ToolExecutor is nil
	in := userRun("hello")
	in.Parameters = modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}
	res, err := runWait(p.rt, in)
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Stage != sessionruntime.RunStageCompleted ||
		res.Turns != 2 || res.ToolCalls != 3 || len(res.RequestedCalls) != 0 || inv.calls.Load() != 2 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	requireEnded(t, s, res.RunID, session.RunEndedCompleted)
	var calls []session.RequestedCallID
	for r := range s.Records() {
		if v, ok := r.ModelResponse(); ok {
			for c := range v.Calls() {
				calls = append(calls, c.ID())
			}
		}
		if _, ok := r.ToolInvocation(); ok {
			t.Fatal("unavailable call recorded an invocation")
		}
	}
	requireNotInvoked(t, s, calls, session.ToolNotInvokedUnavailable)
	// The second turn's request carries the three unavailable results in
	// response order.
	req, _ := inv.last()
	results := toolResults(req)
	if len(results) != 3 {
		t.Fatalf("turn 2 tool results = %+v", results)
	}
	for i, id := range []string{"call-a", "call-b", "call-c"} {
		if r := results[i]; r.ProviderCallID != id || r.Outcome != modelrequestformat.ToolOutcomeNotInvoked ||
			!strings.Contains(partsText(r.Parts), "Requested tool was unavailable") {
			t.Fatalf("turn 2 result %d = %+v", i, r)
		}
	}
	// The Session is idle: the next run proceeds normally.
	nextIn := userRun("next")
	nextIn.Parameters = modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}
	if res, err := runWait(p.rt, nextIn); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("next Run() = %+v, %v", res, err)
	}
}

func TestRunOutcomeCommitUnknownRetriesWithoutReinvoking(t *testing.T) {
	resp, usage := richResponse(), usageReport()
	wantResp, wantUsage := resp.Clone(), usage.Clone()
	var p *prepared
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		p.store.setHook(failAppend)
		return modelexec.Outcome{Response: resp, Usage: usage}, nil
	}}
	p = newPrepared(t, inv, nil)
	// One turn keeps the run to Turn 1, so the retried outcome's calls
	// close the run under the turn limit and only Turn 1 could be invoked.
	in := userRun("hello")
	in.MaxTurns = 1
	run := startRun(t, p.rt, in)
	paused, err := run.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageOutcomeCommit || !paused.Invoked ||
		paused.OutcomeCommit.Proposal == (history.CommitRef{}) || paused.EndReason != "" {
		t.Fatalf("Wait() = %+v, %v", paused, err)
	}
	if res, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) || res.OutcomeCommit != paused.OutcomeCommit {
		t.Fatalf("repeated Wait() = %+v, %v", res, err)
	}
	// The Invoker reusing every returned buffer while the outcome batch is
	// frozen cannot alter what is retried and accepted.
	resp.Items[1].Call.Arguments[0] = 'X'
	resp.Items[0].Content.Parts[0].Text = new("mutated")
	resp.Items[2].Private.Data[0] = 'X'
	resp.Items = append(resp.Items[:1], resp.Items[2:]...)
	*usage.Buckets[0].Counters.Input = 999
	*usage.Buckets[0].SelectedModel = "mutated"
	usage.Buckets[0].SelectedRoute = nil
	p.store.setHook(nil)
	res, err := retryWait(t, run)
	if err != nil || res.EndReason != session.RunEndedLimit || inv.calls.Load() != 1 || res.Turns != 1 || res.ToolCalls != 0 ||
		res.OutcomeCommit.Proposal != paused.OutcomeCommit.Proposal || res.UsageID == (session.UsageID{}) || len(res.RequestedCalls) != 3 {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	for _, s := range []session.Snapshot{p.snapshot(t), p.loaded(t, p.sid)} {
		if end := requireEnded(t, s, res.RunID, session.RunEndedLimit); !end.BulkToolCloseout() {
			t.Fatal("turn-limit ending is not a bulk tool closeout")
		}
		requireResponse(t, s, res.RequestID, wantResp)
		if !lastUsage(t, s).Report().MutableClone().Equal(wantUsage) {
			t.Fatal("accepted usage mutated")
		}
		requireTraversal(t, s)
	}
}

// requireTraversal walks response views and detaches selected leaves with
// nonempty siblings intact.
func requireTraversal(t *testing.T, s session.Snapshot) {
	t.Helper()
	n := 0
	for r := range s.Records() {
		if v, ok := r.ModelResponse(); ok {
			for _, item := range v.Items().All() {
				n++
				if content, ok := item.Content(); ok {
					for _, part := range content.Parts().All() {
						if txt, ok := part.Text(); ok && len(txt) == 0 {
							t.Fatal("content text lost")
						}
					}
				}
				if call, ok := item.Call(); ok && len(call.Arguments().Copy()) == 0 {
					t.Fatal("call arguments lost")
				}
				if p, ok := item.Private(); ok && len(p.Data().Copy()) == 0 {
					t.Fatal("private data lost")
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no response items traversed")
	}
}

func TestRunCloseoutUnknownRetriesOnlyCloseout(t *testing.T) {
	var p *prepared
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		p.store.setHook(nth(2, failAppend)) // the outcome commits; its closeout is uncertain
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	p = newPrepared(t, inv, nil)
	run := startRun(t, p.rt, userRun("hello"))
	paused, err := run.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageCloseout || !paused.Invoked ||
		!paused.OutcomeCommit.Accepted || paused.CloseoutCommit.Proposal == (history.CommitRef{}) || paused.EndReason != "" {
		t.Fatalf("Wait() = %+v, %v", paused, err)
	}
	if st := run.Status(); st.State != sessionruntime.RunStatePaused || st.Result.Stage != sessionruntime.RunStageCloseout {
		t.Fatalf("Status() = %+v", st)
	}
	appends := p.store.appends.Load()
	p.store.setHook(nil)
	res, err := retryWait(t, run)
	requireCompleted(t, p, inv, res, err)
	if res.CloseoutCommit.Proposal != paused.CloseoutCommit.Proposal || res.OutcomeCommit != paused.OutcomeCommit || p.store.appends.Load() != appends+1 {
		t.Fatal("Retry did not retry only the frozen closeout")
	}
}

func TestRunCloseoutAcceptedWithNewerHeadRequiresReload(t *testing.T) {
	var p *prepared
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		p.store.setHook(nth(2, lostAckAppend))
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	p = newPrepared(t, inv, nil)
	run := startRun(t, p.rt, userRun("hello"))
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	p.store.setHook(nil)
	p.commitBehind(t, p.sid)
	res, err := retryWait(t, run)
	if !errors.Is(err, session.ErrReloadRequired) || !res.ReloadRequired || !res.CloseoutCommit.Accepted ||
		res.EndReason != session.RunEndedCompleted || res.Stage != sessionruntime.RunStageCloseout || inv.calls.Load() != 1 {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	requireReloadIdle(t, p)
	if s := p.snapshot(t); s.ActiveRun() != (session.RunID{}) {
		t.Fatal("reloaded state still has the closed run active")
	}
}

func TestRunInputDetachedFromCaller(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		close(b.entered)
		<-b.release
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	p := newPrepared(t, inv, nil)
	in := userRun("original")
	in.EffectiveInput = &session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uint64(1))}, inlineInput("inline")}}
	in.Parameters = modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{{SourceRoute: "r", SourceAPIFlavor: "a", SourceModel: "m", Adapter: "d", Kind: "k", Version: 1}}}
	wantUser, wantEffective := in.UserInput.Clone(), in.EffectiveInput.Clone()
	run := startRun(t, p.rt, in)
	b.await(t)
	// The caller reuses every buffer while the driver still runs.
	in.UserInput.Parts[0].Text = new("mutated")
	in.EffectiveInput.Inputs[1].Inline.Parts[0].Text = new("mutated")
	in.EffectiveInput.Inputs[0].UserInputID = new(uint64(9))
	in.Parameters.PrivateReplay[0].SourceAPIFlavor = "mutated"
	b.open()
	res, err := run.Wait(context.Background())
	requireCompleted(t, p, inv, res, err)
	s := p.loaded(t, p.sid)
	for r := range s.Records() {
		if v, ok := r.UserInput(); ok {
			got := v.MutableClone()
			got.RunID, got.ID = 0, 0
			if !got.Equal(wantUser) {
				t.Fatalf("accepted user input = %+v", got)
			}
		}
		if v, ok := r.EffectiveInput(); ok {
			got := v.MutableClone()
			got.RunID = 0
			if !got.Equal(wantEffective) {
				t.Fatalf("accepted effective input = %+v", got)
			}
		}
	}
	rebuilt, err := modelrequest.Reconstruct(s, res.RequestID, testLimits())
	if err != nil || rebuilt.CID() != res.Request.CID() {
		t.Fatalf("Reconstruct() = %v", err)
	}
}

func TestRunUsageIsBestEffort(t *testing.T) {
	wide := func(c *sessionruntime.Config) {
		l := c.Session.Policy.PayloadLimits
		l.MaxBytes, l.MaxByteStringBytes = 16384, 4096
		c.Session.Policy.PayloadLimits = l
	}
	overCommit := labeledUsage(8) // admissible payload, over the commit limit
	cases := map[string]struct {
		usage *session.UsageReport
		tweak func(*sessionruntime.Config)
	}{
		"invalid state":      {usage: &session.UsageReport{}},
		"over payload limit": {usage: labeledUsage(17)},
		"over commit limit":  {usage: overCommit, tweak: wide},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp := textResponse("kept")
			want := resp.Clone()
			inv := returning(modelexec.Outcome{Response: resp, Usage: tc.usage})
			p := newPrepared(t, inv, tc.tweak)
			res, err := runWait(p.rt, userRun("hello"))
			requireCompleted(t, p, inv, res, err)
			if res.UsageErr == nil || res.UsageID != (session.UsageID{}) {
				t.Fatalf("usage result = %v, %v", res.UsageID, res.UsageErr)
			}
			s := p.loaded(t, p.sid)
			requireResponse(t, s, res.RequestID, want)
			if countRecords(s).usages != 0 {
				t.Fatal("usage persisted")
			}
		})
	}
	t.Run("append limit error does not fall back", func(t *testing.T) {
		var p *prepared
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			p.store.setHook(func(context.Context, func(context.Context) (history.Observation, error)) (history.Observation, error) {
				return history.Observation{}, fmt.Errorf("backend: %w", codec.ErrLimitExceeded)
			})
			return modelexec.Outcome{Response: textResponse("kept"), Usage: usageReport()}, nil
		}}
		p = newPrepared(t, inv, nil)
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, codec.ErrLimitExceeded) || paused.Stage != sessionruntime.RunStageOutcomeCommit || paused.UsageErr != nil {
			t.Fatalf("Wait() = %+v, %v", paused, err)
		}
		p.store.setHook(nil)
		res, err := retryWait(t, run)
		requireCompleted(t, p, inv, res, err)
		if res.UsageID == (session.UsageID{}) || countRecords(p.loaded(t, p.sid)).usages != 1 {
			t.Fatal("frozen batch lost usage")
		}
	})
}

func TestRunCaptureFailureClosesRun(t *testing.T) {
	oversized := func() *session.ModelResponse {
		r := textResponse("x")
		r.Items[0].Private = &session.OpaqueProviderData{Adapter: "test", Kind: "blob", Version: 1, Data: bigBytes(5000)}
		return r
	}
	cases := map[string]struct {
		out    modelexec.Outcome
		detail string
		usage  bool
	}{
		"oversized response with usage": {out: modelexec.Outcome{Response: oversized(), Usage: usageReport()}, detail: "model outcome exceeded limits", usage: true},
		"empty outcome":                 {out: modelexec.Outcome{}, detail: "invalid model outcome"},
		"both branches":                 {out: modelexec.Outcome{Response: textResponse("SECRET"), Failure: failure()}, detail: "invalid model outcome"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			inv := returning(tc.out)
			p := newPrepared(t, inv, nil)
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != sessionruntime.RunStageCompleted || res.EndReason != session.RunEndedCaptureFailed || inv.calls.Load() != 1 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			if res.CaptureFailure == nil || res.CaptureFailure.RequestID != res.RequestID.RunRelative() {
				t.Fatalf("CaptureFailure = %+v", res.CaptureFailure)
			}
			s := p.loaded(t, p.sid)
			end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed)
			capture, ok := end.Capture()
			if !ok || capture.RequestID() != res.RequestID || end.BulkToolCloseout() {
				t.Fatal("ending lacks correlated capture evidence")
			}
			got := end.MutableClone()
			if got.Capture == nil || got.Capture.Evidence == nil || got.Capture.Evidence.Detail == nil || *got.Capture.Evidence.Detail != tc.detail {
				t.Fatalf("capture evidence = %+v", got.Capture)
			}
			c := countRecords(s)
			if c.responses != 0 || c.failures != 0 {
				t.Fatalf("records = %+v", c)
			}
			if tc.usage != (c.usages == 1) || tc.usage != (res.UsageID != session.UsageID{}) {
				t.Fatalf("usage = %d records, ID %v", c.usages, res.UsageID)
			}
			mustIdle(t, p.rt)
		})
	}
	t.Run("evidence+usage limit falls back to evidence alone", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: oversized(), Usage: usageReport()})
		// Three setup records plus four request records leave room for one more
		// ordinary record: evidence+usage (2 records) exceeds SoftMaxRetainedRecords,
		// while evidence alone (1 record) fits without falling back to bulk closeout.
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.Session.Policy.SoftMaxRetainedRecords = 8 })
		beforeAppends := p.store.appends.Load()
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != sessionruntime.RunStageCompleted ||
			res.EndReason != session.RunEndedCaptureFailed || res.UsageErr == nil || res.UsageID != (session.UsageID{}) {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Exactly two storage appends: request commit + evidence-only closeout (zero appends for rejected evidence+usage).
		if got := p.store.appends.Load() - beforeAppends; got != 2 {
			t.Fatalf("appends = %d, want 2", got)
		}
		s := p.loaded(t, p.sid)
		end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed)
		if capture, ok := end.Capture(); !ok || capture.RequestID() != res.RequestID || end.BulkToolCloseout() {
			t.Fatal("expected correlated capture evidence without bulk fallback")
		}
		if c := countRecords(s); c.responses != 0 || c.usages != 0 {
			t.Fatalf("records = %+v", c)
		}
		if s.ActiveRun() != (session.RunID{}) {
			t.Fatal("run left active")
		}
		if active, ok := p.rt.ActiveRun(); ok {
			t.Fatalf("ActiveRun() = %v", active)
		}
	})
	t.Run("tight soft limits fall back to minimal ending", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("ok"), Usage: usageReport()})
		// Three setup records plus four request records exhaust ordinary room;
		// only the reserved minimal ending still fits.
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.Session.Policy.SoftMaxRetainedRecords = 7 })
		beforeAppends := p.store.appends.Load()
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, modelexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed || res.UsageErr == nil || res.UsageID != (session.UsageID{}) {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Exactly two storage appends: request commit + minimal closeout (zero appends for rejected attempts).
		if got := p.store.appends.Load() - beforeAppends; got != 2 {
			t.Fatalf("appends = %d, want 2", got)
		}
		s := p.loaded(t, p.sid)
		end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed)
		if _, ok := end.Capture(); ok || !end.BulkToolCloseout() {
			t.Fatal("ending is not the minimal bulk closeout")
		}
		if c := countRecords(s); c.responses != 0 || c.usages != 0 {
			t.Fatalf("records = %+v", c)
		}
	})
	t.Run("closeout append error wrapping limit pauses without fallback and retries cleanly", func(t *testing.T) {
		var p *prepared
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			// The oversized response fails authoring (no outcome append), so the next
			// append is the capture-failure closeout. Failing it with a wrapped
			// codec.ErrLimitExceeded must pause with ErrAcceptanceUnknown rather than
			// falling back to evidence-alone or minimal bulk closeout.
			p.store.setHook(nth(1, func(context.Context, func(context.Context) (history.Observation, error)) (history.Observation, error) {
				return history.Observation{}, fmt.Errorf("storage limit: %w", codec.ErrLimitExceeded)
			}))
			return modelexec.Outcome{Response: oversized(), Usage: usageReport()}, nil
		}}
		p = newPrepared(t, inv, nil)
		beforeAppends := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, codec.ErrLimitExceeded) ||
			paused.Stage != sessionruntime.RunStageCloseout || !paused.Invoked ||
			paused.CloseoutCommit.Proposal == (history.CommitRef{}) || paused.EndReason != "" {
			t.Fatalf("run = %+v, %v", paused, err)
		}
		// Exactly two appends so far: request commit + the single uncertain closeout attempt (no fallback re-authoring).
		if got := p.store.appends.Load() - beforeAppends; got != 2 {
			t.Fatalf("appends while paused = %d, want 2", got)
		}
		p.store.setHook(nil)
		res, err := retryWait(t, run)
		if !errors.Is(err, modelexec.ErrCaptureFailed) || res.Stage != sessionruntime.RunStageCompleted ||
			res.EndReason != session.RunEndedCaptureFailed || !res.CloseoutCommit.Accepted ||
			res.CloseoutCommit.Proposal != paused.CloseoutCommit.Proposal ||
			res.UsageID == (session.UsageID{}) || res.UsageErr != nil || inv.calls.Load() != 1 {
			t.Fatalf("retried run = %+v, %v (calls=%d)", res, err, inv.calls.Load())
		}
		s := p.loaded(t, p.sid)
		end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed)
		if capture, ok := end.Capture(); !ok || capture.RequestID() != res.RequestID || end.BulkToolCloseout() {
			t.Fatal("retried closeout lost correlated capture evidence")
		}
		if c := countRecords(s); c.responses != 0 || c.usages != 1 {
			t.Fatalf("records = %+v", c)
		}
		mustIdle(t, p.rt)
	})
}

func TestRunOrdinaryCloseoutFallsBackToBulkLimitEnding(t *testing.T) {
	t.Run("outcome fills soft record limit", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("ok")})
		// Three setup records plus four request records plus one ModelResponse
		// reach SoftMaxRetainedRecords = 8, leaving only reserved room for the
		// minimal bulk RunEndedLimit ending.
		p := newPrepared(t, inv, func(c *sessionruntime.Config) { c.Session.Policy.SoftMaxRetainedRecords = 8 })
		beforeAppends := p.store.appends.Load()
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, codec.ErrLimitExceeded) || res.Stage != sessionruntime.RunStageCompleted ||
			res.EndReason != session.RunEndedLimit || !res.OutcomeCommit.Accepted || !res.CloseoutCommit.Accepted ||
			inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Exactly three storage appends: request, outcome, and minimal bulk closeout.
		if got := p.store.appends.Load() - beforeAppends; got != 3 {
			t.Fatalf("appends = %d, want 3", got)
		}
		s := p.loaded(t, p.sid)
		end := requireEnded(t, s, res.RunID, session.RunEndedLimit)
		if !end.BulkToolCloseout() {
			t.Fatal("ending is not the minimal bulk closeout")
		}
		if c := countRecords(s); c.responses != 1 || c.ended != 1 {
			t.Fatalf("records = %+v", c)
		}
		if active, ok := p.rt.ActiveRun(); ok {
			t.Fatalf("ActiveRun() = %v", active)
		}
	})
	t.Run("tool dispositions exceed MaxRecordsPerCommit", func(t *testing.T) {
		var p *prepared
		inv := &invoker{}
		inv.fn = func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			if inv.calls.Load() == 1 {
				// Cancel once the outcome is appended, so the interrupted
				// closeout must settle all three calls in its own batch.
				p.store.setHook(afterAppend(func() {
					p.store.setHook(nil)
					if run, ok := p.rt.ActiveRun(); !ok {
						t.Error("no active run during outcome commit")
					} else if err := run.Cancel(); err != nil {
						t.Errorf("Cancel() = %v", err)
					}
				}))
				return modelexec.Outcome{Response: richResponse()}, nil
			}
			return modelexec.Outcome{Response: textResponse("recovered")}, nil
		}
		// MaxRecordsPerCommit = 3 admits RunInput{}'s 2-record request commit
		// (StartRun + ModelRequest) and 1-record response, but rejects closeRun's
		// 4-record batch (3 ToolDispositions + 1 RunEnded), triggering bulk fallback.
		p = newPrepared(t, inv, func(c *sessionruntime.Config) { c.Session.Policy.MaxRecordsPerCommit = 3 })
		beforeAppends := p.store.appends.Load()
		res, err := runWait(p.rt, sessionruntime.RunInput{})
		if !errors.Is(err, context.Canceled) || res.Stage != sessionruntime.RunStageCompleted || inv.calls.Load() != 1 ||
			res.EndReason != session.RunEndedLimit || !res.CloseoutCommit.Accepted || len(res.RequestedCalls) != 3 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if got := p.store.appends.Load() - beforeAppends; got != 3 {
			t.Fatalf("appends = %d, want 3", got)
		}
		s := p.loaded(t, p.sid)
		end := requireEnded(t, s, res.RunID, session.RunEndedLimit)
		if !end.BulkToolCloseout() {
			t.Fatal("ending is not the minimal bulk closeout")
		}
		if c := countRecords(s); c.responses != 1 || c.dispositions != 0 || c.ended != 1 {
			t.Fatalf("records = %+v", c)
		}
		// Because the run closed cleanly, a subsequent Run succeeds rather than
		// failing with session.ErrTransition.
		next, err := runWait(p.rt, sessionruntime.RunInput{Parameters: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}})
		if err != nil || next.EndReason != session.RunEndedCompleted {
			t.Fatalf("follow-up Run() = %+v, %v", next, err)
		}
	})
	t.Run("closeout append error wrapping limit pauses without fallback and retries cleanly", func(t *testing.T) {
		var p *prepared
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			// Hook the 2nd append after invoke (1st is outcome commit, 2nd is ordinary closeout).
			p.store.setHook(nth(2, func(context.Context, func(context.Context) (history.Observation, error)) (history.Observation, error) {
				return history.Observation{}, fmt.Errorf("storage limit: %w", codec.ErrLimitExceeded)
			}))
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		}}
		p = newPrepared(t, inv, nil)
		beforeAppends := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, codec.ErrLimitExceeded) ||
			paused.Stage != sessionruntime.RunStageCloseout || paused.CloseoutCommit.Proposal == (history.CommitRef{}) ||
			paused.EndReason != "" {
			t.Fatalf("run = %+v, %v", paused, err)
		}
		if got := p.store.appends.Load() - beforeAppends; got != 3 {
			t.Fatalf("appends while paused = %d, want 3", got)
		}
		p.store.setHook(nil)
		res, err := retryWait(t, run)
		requireCompleted(t, p, inv, res, err)
		if res.CloseoutCommit.Proposal != paused.CloseoutCommit.Proposal {
			t.Fatal("Retry did not resubmit the exact frozen closeout proposal")
		}
	})
}

func TestStartRunDoesNotWaitForStorage(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	b := newBarrier(t)
	p.store.setHook(nth(1, b.hook()))
	// The request commit's append stays blocked until the barrier opens,
	// which happens only after StartRun has returned.
	var run *sessionruntime.Run
	if err := within(t, func() (err error) { run, err = p.rt.StartRun(userRun("hello")); return err }); err != nil {
		t.Fatalf("StartRun() = %v", err)
	}
	b.await(t)
	if st := run.Status(); st.State != sessionruntime.RunStateRunning || st.Result.Stage != sessionruntime.RunStageRequestCommit ||
		st.Result.RunID != (session.RunID{}) {
		t.Fatalf("Status() during request commit = %+v", st)
	}
	if active, ok := p.rt.ActiveRun(); !ok || active != run {
		t.Fatalf("ActiveRun() = %v, %v", active, ok)
	}
	if err := within(t, func() error { _, err := run.Wait(canceledContext()); return err }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait(canceled) = %v", err)
	}
	if inv.calls.Load() != 0 {
		t.Fatal("invoked before the request commit was accepted")
	}
	b.open()
	res, err := run.Wait(context.Background())
	requireCompleted(t, p, inv, res, err)
	requireRunDone(t, p.rt, run)
}

// nextEvent receives one event; the wall-clock bound only fails hung tests.
func nextEvent(t *testing.T, sub *sessionruntime.Subscription) sessionruntime.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	ev, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("Next() = %v", err)
	}
	return ev
}

func TestRunPublishesCausalEvents(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{
		stream: func(emit func(modelexec.Progress)) {
			for _, text := range []string{"hel", "lo"} {
				emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: text}})
			}
		},
		fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			close(b.entered)
			<-b.release
			return modelexec.Outcome{Response: textResponse("hello")}, nil
		},
	}
	p := newPrepared(t, inv, nil)
	state, sub, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil || state.ActiveRun != nil || state.Provisional != nil || state.Snapshot.Head() != p.snapshot(t).Head() {
		t.Fatalf("Subscribe() = %+v, %v", state, err)
	}
	defer sub.Close()
	run := startRun(t, p.rt, userRun("hello"))
	b.await(t)

	// A subscriber attaching mid-invoke receives the coalesced tip cache.
	mid, late, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil || mid.ActiveRun != run || mid.Provisional == nil || mid.Provisional.Run != run ||
		len(mid.Provisional.Items) != 1 || mid.Provisional.Items[0].Content.Parts[0].Text != "hello" {
		t.Fatalf("mid-invoke Subscribe() = %+v, %v", mid.Provisional, err)
	}
	defer late.Close()

	type step struct {
		kind  sessionruntime.EventKind
		stage sessionruntime.RunStage
	}
	// Both unread deltas for part 0 coalesce into one EventModelProgress.
	want := []step{
		{sessionruntime.EventRunStage, sessionruntime.RunStageRequestCommit},
		{kind: sessionruntime.EventCommitted},
		{sessionruntime.EventRunStage, sessionruntime.RunStageAdmission},
		{sessionruntime.EventRunStage, sessionruntime.RunStageInvoke},
		{kind: sessionruntime.EventModelProgress},
		{sessionruntime.EventRunStage, sessionruntime.RunStageOutcomeCommit},
		{kind: sessionruntime.EventCommitted},
		{sessionruntime.EventRunStage, sessionruntime.RunStageCloseout},
		{kind: sessionruntime.EventCommitted},
		{kind: sessionruntime.EventRunEnded},
	}
	// Progress is read before the outcome commits; an unread backlog would be
	// pruned once the outcome is accepted.
	head := state.Snapshot.Head()
	var res sessionruntime.RunResult
	for i, w := range want {
		if i == 5 {
			b.open()
			res, err = run.Wait(context.Background())
			requireCompleted(t, p, inv, res, err)
		}
		ev := nextEvent(t, sub)
		if ev.Kind != w.kind || (ev.RunStage != nil && ev.RunStage.Stage != w.stage) {
			t.Fatalf("event %d = %v %+v, want %v %v", i, ev.Kind, ev.RunStage, w.kind, w.stage)
		}
		switch ev.Kind {
		case sessionruntime.EventCommitted:
			c := ev.Committed
			if c.PrevHead != head || c.Source != sessionruntime.CommitSourceRun || c.Run != run {
				t.Fatalf("event %d = %+v; want chained from %v", i, c, head)
			}
			head = c.Snapshot.Head()
		case sessionruntime.EventRunStage:
			if ev.RunStage.Run != run || (i > 1) != (ev.RunStage.RequestID == mid.Provisional.RequestID) {
				t.Fatalf("event %d = %+v", i, ev.RunStage)
			}
		case sessionruntime.EventModelProgress:
			mp := ev.ModelProgress
			if mp.Run != run || mp.RequestID != mid.Provisional.RequestID || mp.RunID != mid.Provisional.RunID ||
				mp.Progress.ContentDelta == nil || mp.Progress.ContentDelta.Text != "hello" {
				t.Fatalf("event %d = %+v", i, mp)
			}
		case sessionruntime.EventRunEnded:
			if ev.RunEnded.Run != run || ev.RunEnded.RunID != res.RunID || ev.RunEnded.Err != nil || ev.RunEnded.Result.EndReason != session.RunEndedCompleted {
				t.Fatalf("event %d = %+v", i, ev.RunEnded)
			}
		}
	}
	if head != p.snapshot(t).Head() || mid.Provisional.RequestID != res.RequestID {
		t.Fatal("committed events did not reach the published head")
	}
	// The late subscriber continues from its snapshot without duplicates.
	if ev := nextEvent(t, late); ev.Kind != sessionruntime.EventRunStage || ev.RunStage.Stage != sessionruntime.RunStageOutcomeCommit {
		t.Fatalf("late first event = %v %+v", ev.Kind, ev.RunStage)
	}
	if ev := nextEvent(t, late); ev.Kind != sessionruntime.EventCommitted || ev.Committed.PrevHead != mid.Snapshot.Head() {
		t.Fatalf("late outcome event = %v %+v", ev.Kind, ev.Committed)
	}
}

func TestRunInvokeErrorDiscardsProvisional(t *testing.T) {
	errInvoke := errors.New("provider aborted")
	inv := &invoker{
		stream: func(emit func(modelexec.Progress)) {
			emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "partial"}})
		},
		fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			return modelexec.Outcome{}, errInvoke
		},
	}
	p := newPrepared(t, inv, nil)
	_, sub, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	res, err := runWait(p.rt, userRun("hello"))
	if !errors.Is(err, errInvoke) || res.EndReason != session.RunEndedError {
		t.Fatalf("run = %+v, %v", res, err)
	}
	var kinds []sessionruntime.EventKind
	for {
		ev := nextEvent(t, sub)
		kinds = append(kinds, ev.Kind)
		if ev.Kind == sessionruntime.EventProvisionalDiscarded && ev.ProvisionalDiscarded.RequestID != res.RequestID {
			t.Fatalf("discarded = %+v", ev.ProvisionalDiscarded)
		}
		if ev.Kind == sessionruntime.EventRunEnded {
			break
		}
	}
	// The discard precedes the closeout and prunes the unread progress it
	// made obsolete.
	got := fmt.Sprint(kinds)
	want := fmt.Sprint([]sessionruntime.EventKind{
		sessionruntime.EventRunStage, sessionruntime.EventCommitted, sessionruntime.EventRunStage, sessionruntime.EventRunStage,
		sessionruntime.EventProvisionalDiscarded, sessionruntime.EventRunStage,
		sessionruntime.EventCommitted, sessionruntime.EventRunEnded,
	})
	if got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
}
