package modelresilience_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/modelresilience"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// These tests compose sessionruntime.SessionRuntime, Wrap, and NewBreaker
// end to end. One fake clock is handed unchanged to sessionruntime.Config
// (as its resourcegroup.Clock), modelresilience.Config, and BreakerConfig,
// proving the two Clock interfaces are structurally identical.

const (
	// testTimeout is a wall-clock safety net that fails a hung test; tests never
	// rely on it for ordering.
	testTimeout = 10 * time.Second
	// commitTimeout differs from every resilience delay so a commit attempt's
	// clock waiter never matches a deadline the tests wait for.
	commitTimeout = 37 * time.Second
	// settlementTimeout is likewise distinct from every resilience delay and
	// far beyond any clock advance the tests use.
	settlementTimeout = time.Hour
	// secret is planted in provider failure explanations and must never reach
	// a status Summary.
	secret = "sk-planted-secret-7c1e"
)

// fakeClock is a deterministic clock advanced explicitly by tests. It
// satisfies both resourcegroup.Clock and modelresilience.Clock.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters map[*clockWaiter]struct{}
	changed chan struct{} // closed and replaced whenever waiters change
}

type clockWaiter struct {
	until time.Time
	ch    chan struct{}
}

var (
	_ resourcegroup.Clock   = (*fakeClock)(nil)
	_ modelresilience.Clock = (*fakeClock)(nil)
)

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_000_000, 0), waiters: map[*clockWaiter]struct{}{}, changed: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Wait(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	if !c.now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	w := &clockWaiter{until: until, ch: make(chan struct{})}
	c.waiters[w] = struct{}{}
	c.broadcastLocked()
	c.mu.Unlock()
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiters, w)
		c.broadcastLocked()
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *fakeClock) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Advance moves time forward and wakes every waiter whose deadline is reached.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for w := range c.waiters {
		if !c.now.Before(w.until) {
			close(w.ch)
			delete(c.waiters, w)
		}
	}
	c.broadcastLocked()
}

// waitForDeadline blocks until some goroutine waits for exactly at.
func (c *fakeClock) waitForDeadline(t *testing.T, at time.Time) {
	t.Helper()
	timeout := time.After(testTimeout)
	for {
		c.mu.Lock()
		found := false
		for w := range c.waiters {
			found = found || w.until.Equal(at)
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("timed out waiting for clock deadline %v", at)
		}
	}
}

// env is one resource group whose Sessions share clock. Leases use a separate,
// never-advanced clock so resilience waits never trigger renewals.
type env struct {
	clock *fakeClock
	group *resourcegroup.Group
}

func newEnv(t *testing.T) *env {
	t.Helper()
	lease := newFakeClock()
	store := mem.New(lease.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage:  store.OpenGroup,
		Clock:           lease,
		LeaseDuration:   10 * time.Second,
		RenewInterval:   4 * time.Second,
		AttemptTimeout:  time.Second,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = m.Shutdown(ctx)
	})
	g, err := m.Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatalf("Manager.Load() = %v", err)
	}
	return &env{clock: newFakeClock(), group: g}
}

// runtime creates a model-bound Session in e's group whose Invoker is inv.
func (e *env) runtime(t *testing.T, inv modelexec.Invoker) *sessionruntime.SessionRuntime {
	t.Helper()
	limits := codec.Limits{MaxBytes: 16 * 1024, MaxStringBytes: 1024, MaxByteStringBytes: 1024, MaxArrayElements: 64, MaxMapPairs: 64, MaxDepth: 12, MaxNodes: 2048, MaxCollectionElements: 512}
	rt, _, err := sessionruntime.Create(context.Background(), e.group, sessionruntime.StaticConfig(sessionruntime.Config{
		Session: session.Config{
			Policy:     session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 1 << 16, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 1 << 16, MaxDecodedWork: 1 << 24},
			InstanceID: 1,
			Now:        e.clock.Now,
		},
		History:           history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 4},
		Clock:             e.clock,
		CommitTimeout:     commitTimeout,
		SettlementTimeout: settlementTimeout,
		Invoker:           inv,
	}))
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if _, err := rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"}); err != nil {
			return err
		}
		return a.ReplaceRootInstructions(session.RootInstructions{Blocks: []session.InstructionBlock{{
			Key:    "test/root",
			Parts:  []session.ContentPart{{Text: new("be helpful")}},
			Source: session.ContentSource{Description: "test"},
		}}})
	}); err != nil {
		t.Fatalf("setup Commit() = %v", err)
	}
	return rt
}

// wrap returns inner decorated with cfg, failing the test on error.
func wrap(t *testing.T, inner modelexec.Invoker, cfg modelresilience.Config) *modelresilience.Invoker {
	t.Helper()
	inv, err := modelresilience.Wrap(inner, cfg)
	if err != nil {
		t.Fatalf("Wrap() = %v", err)
	}
	return inv
}

// newBreaker returns a Threshold 1, 5s-cooldown Breaker on clock.
func newBreaker(t *testing.T, clock modelresilience.Clock) *modelresilience.Breaker {
	t.Helper()
	b, err := modelresilience.NewBreaker(modelresilience.BreakerConfig{Threshold: 1, Cooldown: cooldown, Clock: clock})
	if err != nil {
		t.Fatalf("NewBreaker() = %v", err)
	}
	return b
}

const cooldown = 5 * time.Second

// scripted is an inner Invoker the test drives step by step: every attempt
// signals invoked on entry, then emits each progress step and returns on a
// finish step, or returns ctx.Err() if its context ends first.
type scripted struct {
	calls   atomic.Int32
	invoked chan struct{}
	steps   chan scriptStep
}

type scriptStep struct {
	progress *modelexec.Progress
	out      modelexec.Outcome
	done     chan struct{}
}

func newScripted() *scripted {
	return &scripted{invoked: make(chan struct{}, 16), steps: make(chan scriptStep)}
}

func (s *scripted) Invoke(ctx context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	s.calls.Add(1)
	s.invoked <- struct{}{}
	for {
		select {
		case st := <-s.steps:
			if st.progress != nil {
				emit(*st.progress)
				close(st.done)
				continue
			}
			close(st.done)
			return st.out, nil
		case <-ctx.Done():
			return modelexec.Outcome{}, ctx.Err()
		}
	}
}

// awaitInvoke waits until the next attempt has entered Invoke; any status
// the decorator emits before an attempt has then been published.
func (s *scripted) awaitInvoke(t *testing.T) {
	t.Helper()
	select {
	case <-s.invoked:
	case <-time.After(testTimeout):
		t.Fatal("inner Invoke not entered")
	}
}

// send hands st to the active attempt and waits until it is applied; an
// emitted update has then been published to every subscription.
func (s *scripted) send(t *testing.T, st scriptStep) {
	t.Helper()
	st.done = make(chan struct{})
	select {
	case s.steps <- st:
	case <-time.After(testTimeout):
		t.Fatal("inner Invoke not active")
	}
	select {
	case <-st.done:
	case <-time.After(testTimeout):
		t.Fatal("step not applied")
	}
}

func (s *scripted) emit(t *testing.T, p modelexec.Progress) {
	t.Helper()
	s.send(t, scriptStep{progress: &p})
}

func (s *scripted) finish(t *testing.T, out modelexec.Outcome) {
	t.Helper()
	s.send(t, scriptStep{out: out})
}

// fixed is an inner Invoker that counts calls and returns out.
type fixed struct {
	calls atomic.Int32
	out   modelexec.Outcome
}

func (f *fixed) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	f.calls.Add(1)
	return f.out, nil
}

func textResponse(text string) *session.ModelResponse {
	return &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new(text)}}}}},
	}
}

func textDelta(text string) modelexec.Progress {
	return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: text}}
}

func statusProgress(s modelexec.InvocationStatus) modelexec.Progress {
	return modelexec.Progress{Status: &s}
}

func bucket(route string, input int64) session.UsageBucket {
	return session.UsageBucket{SelectedRoute: new(route), Counters: session.UsageCounters{Input: new(input)}}
}

func activeUsage(buckets ...session.UsageBucket) *session.UsageReport {
	return &session.UsageReport{State: session.UsageReportActive, Buckets: buckets}
}

// unhealthy is a retryable, provider-unhealthy upstream failure.
func unhealthy() modelexec.Outcome {
	return modelexec.Outcome{
		Failure:         &session.InvocationFailure{Class: session.InvocationFailureUpstream, Explanation: new("upstream overloaded " + secret)},
		FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 503},
	}
}

func userRun(text string) sessionruntime.RunInput {
	return sessionruntime.RunInput{UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new(text)}}}}
}

func startRun(t *testing.T, rt *sessionruntime.SessionRuntime) *sessionruntime.Run {
	t.Helper()
	run, err := rt.StartRun(userRun("hello"))
	if err != nil {
		t.Fatalf("StartRun() = %v", err)
	}
	return run
}

func wait(t *testing.T, run *sessionruntime.Run) (sessionruntime.RunResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	return run.Wait(ctx)
}

// runWait starts a run and waits for it to settle.
func runWait(t *testing.T, rt *sessionruntime.SessionRuntime) (sessionruntime.RunResult, error) {
	t.Helper()
	return wait(t, startRun(t, rt))
}

// subscribe registers a subscription that is closed when the test ends.
func subscribe(t *testing.T, rt *sessionruntime.SessionRuntime, opts sessionruntime.SubscribeOptions) (sessionruntime.SubscribeState, *sessionruntime.Subscription) {
	t.Helper()
	st, sub, err := rt.Subscribe(opts)
	if err != nil {
		t.Fatalf("Subscribe() = %v", err)
	}
	t.Cleanup(sub.Close)
	return st, sub
}

// want describes one expected event; stage applies only to EventRunStage.
type want struct {
	kind  sessionruntime.EventKind
	stage sessionruntime.RunStage
}

func stage(s sessionruntime.RunStage) want {
	return want{kind: sessionruntime.EventRunStage, stage: s}
}

var (
	committed   = want{kind: sessionruntime.EventCommitted}
	progressEv  = want{kind: sessionruntime.EventModelProgress}
	ended       = want{kind: sessionruntime.EventRunEnded}
	runStart    = []want{stage(sessionruntime.RunStageRequestCommit), committed, stage(sessionruntime.RunStageAdmission), stage(sessionruntime.RunStageInvoke)}
	runResolved = []want{stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout), committed, ended}
)

// requireEvents reads exactly len(wants) events matching wants in order.
func requireEvents(t *testing.T, sub *sessionruntime.Subscription, wants ...want) []sessionruntime.Event {
	t.Helper()
	evs := make([]sessionruntime.Event, len(wants))
	for i, w := range wants {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		ev, err := sub.Next(ctx)
		cancel()
		if err != nil {
			t.Fatalf("event %d: Next() = %v", i, err)
		}
		if ev.Kind != w.kind || (ev.RunStage != nil && ev.RunStage.Stage != w.stage) {
			t.Fatalf("event %d = %v %+v, want %v %v", i, ev.Kind, ev.RunStage, w.kind, w.stage)
		}
		evs[i] = ev
	}
	return evs
}

// requireNoEvent proves sub's queue is empty: Next with an ended context
// returns a queued event first if there is one.
func requireNoEvent(t *testing.T, sub *sessionruntime.Subscription) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ev, err := sub.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() = %v %+v, %v; want no queued event", ev.Kind, ev.ModelProgress, err)
	}
}

// nextStatus reads one ModelProgress event and returns its Status.
func nextStatus(t *testing.T, sub *sessionruntime.Subscription, phase modelexec.InvocationStatusPhase) modelexec.InvocationStatus {
	t.Helper()
	p := requireEvents(t, sub, progressEv)[0].ModelProgress.Progress
	if p.Status == nil || p.Status.Phase != phase {
		t.Fatalf("progress = %+v, want %v status", p, phase)
	}
	return *p.Status
}

// nextText reads one ModelProgress event and returns its content text.
func nextText(t *testing.T, sub *sessionruntime.Subscription) string {
	t.Helper()
	p := requireEvents(t, sub, progressEv)[0].ModelProgress.Progress
	if p.ContentDelta == nil {
		t.Fatalf("progress = %+v, want ContentDelta", p)
	}
	return p.ContentDelta.Text
}

// provisional returns a late joiner's ProvisionalInvocation.
func provisional(t *testing.T, rt *sessionruntime.SessionRuntime) *sessionruntime.ProvisionalInvocation {
	t.Helper()
	st, _ := subscribe(t, rt, sessionruntime.SubscribeOptions{})
	if st.Provisional == nil {
		t.Fatal("no ProvisionalInvocation while invoking")
	}
	return st.Provisional
}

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

// records summarizes accepted record kinds.
type records struct{ requests, responses, failures, usages int }

func countRecords(t *testing.T, rt *sessionruntime.SessionRuntime) (records, session.Snapshot) {
	t.Helper()
	s, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	var r records
	for v := range s.Records() {
		if _, ok := v.ModelRequest(); ok {
			r.requests++
		}
		if _, ok := v.ModelResponse(); ok {
			r.responses++
		}
		if _, ok := v.InvocationFailure(); ok {
			r.failures++
		}
		if _, ok := v.Usage(); ok {
			r.usages++
		}
	}
	return r, s
}

func requireNoSecret(t *testing.T, s modelexec.InvocationStatus) {
	t.Helper()
	if s.Summary == "" || strings.Contains(s.Summary, secret) || strings.Contains(s.Summary, "planted") {
		t.Fatalf("Summary %q is empty or discloses the provider explanation", s.Summary)
	}
}

func TestRuntimeRetryRecoversWithinOneRequest(t *testing.T) {
	e := newEnv(t)
	inner := newScripted()
	rt := e.runtime(t, wrap(t, inner, modelresilience.Config{
		Clock:          e.clock,
		MaxAttempts:    3,
		RecoveryBudget: 30 * time.Second,
		BaseBackoff:    time.Second,
		MaxBackoff:     4 * time.Second,
		Rand:           func() float64 { return 0.5 },
	}))
	_, live := subscribe(t, rt, sessionruntime.SubscribeOptions{})
	// slow reads only at checkpoints, so unread updates coalesce.
	_, slow := subscribe(t, rt, sessionruntime.SubscribeOptions{Buffer: 8})
	run := startRun(t, rt)
	requireEvents(t, live, runStart...)
	requireEvents(t, slow, runStart...)

	// Attempt 1 fails transiently; RetryAfter (2s) outweighs the jittered
	// 500ms backoff, so attempt 2 is due at failedAt+2s.
	inner.awaitInvoke(t)
	failedAt := e.clock.Now()
	inner.finish(t, modelexec.Outcome{
		Failure:         &session.InvocationFailure{Class: session.InvocationFailureRateLimit, Explanation: new("rate limited for key " + secret), Evidence: &session.ObservedEvidence{Detail: new(secret)}},
		FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, HTTPStatus: 429, RetryAfter: 2 * time.Second},
		Usage:           activeUsage(bucket("attempt-1", 11)),
	})
	wakeAt := failedAt.Add(2 * time.Second)
	e.clock.waitForDeadline(t, wakeAt)

	waiting := nextStatus(t, live, modelexec.InvocationStatusWaitingRetry)
	if waiting.Attempt != 2 || waiting.MaxAttempts != 3 || !waiting.NextAttemptAt.Equal(wakeAt) ||
		waiting.FailureClass != session.InvocationFailureRateLimit || waiting.HTTPStatus != 429 {
		t.Fatalf("WaitingRetry = %+v", waiting)
	}
	requireNoSecret(t, waiting)
	requireNoEvent(t, live)

	// A subscriber joining during backoff sees the badge in its handoff.
	lateState, late := subscribe(t, rt, sessionruntime.SubscribeOptions{})
	if p := lateState.Provisional; p == nil || p.Run != run || p.Status == nil || !p.Status.Equal(waiting) || p.Items != nil {
		t.Fatalf("late Provisional = %+v", p)
	}
	requireNoEvent(t, late)

	e.clock.Advance(2 * time.Second)
	inner.awaitInvoke(t)
	retrying := nextStatus(t, live, modelexec.InvocationStatusRetrying)
	if retrying.Attempt != 2 || retrying.MaxAttempts != 3 || !retrying.NextAttemptAt.IsZero() ||
		retrying.FailureClass != session.InvocationFailureRateLimit || retrying.HTTPStatus != 429 {
		t.Fatalf("Retrying = %+v", retrying)
	}
	requireNoSecret(t, retrying)
	// The slow subscriber's unread WaitingRetry was replaced in place.
	if got := nextStatus(t, slow, modelexec.InvocationStatusRetrying); !got.Equal(retrying) {
		t.Fatalf("slow coalesced status = %+v, want %+v", got, retrying)
	}
	requireNoEvent(t, slow)
	nextStatus(t, late, modelexec.InvocationStatusRetrying)

	// Content clears the badge for live subscribers and late joiners.
	inner.emit(t, textDelta("hel"))
	if got := nextText(t, live); got != "hel" {
		t.Fatalf("delta = %q", got)
	}
	if p := provisional(t, rt); p.Status != nil || provisionalText(p) != "hel" {
		t.Fatalf("Provisional after content = %+v", p)
	}
	inner.emit(t, textDelta("lo"))
	if got := nextText(t, live); got != "lo" {
		t.Fatalf("delta = %q", got)
	}
	inner.finish(t, modelexec.Outcome{Response: textResponse("hello"), Usage: activeUsage(bucket("attempt-2", 22))})
	res, err := wait(t, run)
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 1 || res.FailureClass != "" ||
		res.FailureMetadata != nil || res.UsageID == (session.UsageID{}) || res.UsageErr != nil {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
	requireNoEvent(t, live)
	// Unread content is pruned once the committed response supersedes it, so
	// lagging subscribers catch up straight to the resolution.
	requireEvents(t, slow, runResolved...)
	requireNoEvent(t, slow)
	requireEvents(t, late, runResolved...)
	requireNoEvent(t, late)

	// The live stream showed exactly three commits (request, outcome,
	// closeout), and history holds one request and response, no failure, and
	// one Usage concatenating both attempts' buckets in order.
	if n := inner.calls.Load(); n != 2 {
		t.Fatalf("inner calls = %d, want 2", n)
	}
	c, snap := countRecords(t, rt)
	if c != (records{requests: 1, responses: 1, usages: 1}) {
		t.Fatalf("records = %+v", c)
	}
	for v := range snap.Records() {
		u, ok := v.Usage()
		if !ok {
			continue
		}
		if got, want := u.Report().MutableClone(), *activeUsage(bucket("attempt-1", 11), bucket("attempt-2", 22)); !got.Equal(want) {
			t.Fatalf("committed usage = %+v, want %+v", got, want)
		}
	}
}

func TestRuntimePostEmissionStatus(t *testing.T) {
	t.Run("silent stall reports and clears after content", func(t *testing.T) {
		e := newEnv(t)
		inner := newScripted()
		rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, SilentStallThreshold: 2 * time.Second}))
		_, live := subscribe(t, rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, rt)
		requireEvents(t, live, runStart...)
		inner.awaitInvoke(t)

		inner.emit(t, textDelta("a"))
		nextText(t, live)
		e.clock.waitForDeadline(t, e.clock.Now().Add(2*time.Second))
		e.clock.Advance(2 * time.Second)
		stall := nextStatus(t, live, modelexec.InvocationStatusWaitingUpstream)
		if stall.Attempt != 1 || stall.MaxAttempts != 3 || stall.Summary == "" {
			t.Fatalf("WaitingUpstream = %+v", stall)
		}
		if p := provisional(t, rt); p.Status == nil || !p.Status.Equal(stall) || provisionalText(p) != "a" {
			t.Fatalf("Provisional during stall = %+v", p)
		}

		inner.emit(t, textDelta("b"))
		nextText(t, live)
		if p := provisional(t, rt); p.Status != nil || provisionalText(p) != "ab" {
			t.Fatalf("Provisional after content = %+v", p)
		}
		inner.finish(t, modelexec.Outcome{Response: textResponse("ab")})
		if res, err := wait(t, run); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, live, runResolved...)
	})

	t.Run("retry and breaker badges dropped after content", func(t *testing.T) {
		e := newEnv(t)
		inner := newScripted()
		rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3}))
		_, live := subscribe(t, rt, sessionruntime.SubscribeOptions{})
		run := startRun(t, rt)
		requireEvents(t, live, runStart...)
		inner.awaitInvoke(t)

		retry := modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 2, MaxAttempts: 3, NextAttemptAt: e.clock.Now().Add(time.Second), Summary: "inner retry"}
		// Positive control: before content the same status is forwarded.
		inner.emit(t, statusProgress(retry))
		nextStatus(t, live, modelexec.InvocationStatusWaitingRetry)
		inner.emit(t, textDelta("a"))
		nextText(t, live)
		for _, s := range []modelexec.InvocationStatus{
			retry,
			{Phase: modelexec.InvocationStatusRetrying, Attempt: 2, MaxAttempts: 3, Summary: "inner retrying"},
			{Phase: modelexec.InvocationStatusWaitingBreaker, Attempt: 2, MaxAttempts: 3, Summary: "inner breaker"},
		} {
			inner.emit(t, statusProgress(s))
			requireNoEvent(t, live)
		}
		if p := provisional(t, rt); p.Status != nil {
			t.Fatalf("post-emission retry status reached Provisional: %+v", p.Status)
		}
		// WaitingUpstream and Cleared still pass.
		inner.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: "stalled"}))
		nextStatus(t, live, modelexec.InvocationStatusWaitingUpstream)
		inner.emit(t, statusProgress(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}))
		nextStatus(t, live, modelexec.InvocationStatusCleared)
		inner.finish(t, modelexec.Outcome{Response: textResponse("a")})
		if res, err := wait(t, run); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEvents(t, live, runResolved...)
	})
}

// tripBreaker runs one session whose provider-unhealthy failure opens b, and
// returns when the cooldown ends.
func tripBreaker(t *testing.T, e *env, b *modelresilience.Breaker) time.Time {
	t.Helper()
	rt := e.runtime(t, wrap(t, &fixed{out: unhealthy()}, modelresilience.Config{Clock: e.clock, MaxAttempts: 1, Breaker: b}))
	trippedAt := e.clock.Now()
	res, err := runWait(t, rt)
	if err != nil || res.EndReason != session.RunEndedError || res.FailureClass != session.InvocationFailureUpstream ||
		res.FailureMetadata == nil || !res.FailureMetadata.ProviderUnhealthy {
		t.Fatalf("tripping run = %+v, %v", res, err)
	}
	return trippedAt.Add(cooldown)
}

func TestRuntimeSessionsShareBreaker(t *testing.T) {
	e := newEnv(t)
	breaker := newBreaker(t, e.clock)
	reopenAt := tripBreaker(t, e, breaker)
	e.clock.Advance(2 * time.Second)

	// Without a recovery budget, a session fails fast on the open breaker
	// without calling its provider, and the short-circuit is not counted.
	fastInner := &fixed{out: modelexec.Outcome{Response: textResponse("ok")}}
	fast := e.runtime(t, wrap(t, fastInner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, Breaker: breaker}))
	res, err := runWait(t, fast)
	if err != nil || res.EndReason != session.RunEndedError || res.FailureClass != session.InvocationFailureUpstream {
		t.Fatalf("fail-fast run = %+v, %v", res, err)
	}
	if m := res.FailureMetadata; m == nil || m.ProviderUnhealthy || m.RetryDisposition != modelexec.RetryDispositionRetryable || m.RetryAfter != 3*time.Second {
		t.Fatalf("fail-fast FailureMetadata = %+v", m)
	}
	if n := fastInner.calls.Load(); n != 0 {
		t.Fatalf("fail-fast inner calls = %d", n)
	}
	if c, _ := countRecords(t, fast); c != (records{requests: 1, failures: 1}) {
		t.Fatalf("fail-fast records = %+v", c)
	}

	// With a budget longer than the cooldown, a session waits out the
	// original cooldown (not extended by the fail-fast), probes, and closes
	// the breaker.
	inner := newScripted()
	rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, RecoveryBudget: 10 * time.Second, Breaker: breaker}))
	_, live := subscribe(t, rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, rt)
	requireEvents(t, live, runStart...)
	e.clock.waitForDeadline(t, reopenAt)
	waiting := nextStatus(t, live, modelexec.InvocationStatusWaitingBreaker)
	if waiting.Attempt != 1 || waiting.MaxAttempts != 3 || !waiting.NextAttemptAt.Equal(reopenAt) {
		t.Fatalf("WaitingBreaker = %+v, want NextAttemptAt %v", waiting, reopenAt)
	}
	if p := provisional(t, rt); p.Status == nil || !p.Status.Equal(waiting) {
		t.Fatalf("late Provisional = %+v", p)
	}
	if n := inner.calls.Load(); n != 0 {
		t.Fatalf("inner called while breaker open: %d", n)
	}

	e.clock.Advance(3 * time.Second)
	inner.awaitInvoke(t)
	nextStatus(t, live, modelexec.InvocationStatusCleared)
	inner.emit(t, textDelta("ok"))
	nextText(t, live)
	inner.finish(t, modelexec.Outcome{Response: textResponse("ok")})
	if res, err := wait(t, run); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("probe run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
	if c, _ := countRecords(t, rt); c != (records{requests: 1, responses: 1}) {
		t.Fatalf("probe records = %+v", c)
	}

	// The probe closed the shared breaker: the budget-less session now
	// reaches its provider at once.
	if res, err := runWait(t, fast); err != nil || res.EndReason != session.RunEndedCompleted || fastInner.calls.Load() != 1 {
		t.Fatalf("post-recovery run = %+v, %v (calls %d)", res, err, fastInner.calls.Load())
	}
}

func TestRuntimeCancelDuringWaits(t *testing.T) {
	// requireCancelled cancels run and checks it ended cancelled with no
	// outcome for the aborted invocation.
	requireCancelled := func(t *testing.T, rt *sessionruntime.SessionRuntime, run *sessionruntime.Run) {
		t.Helper()
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := wait(t, run)
		if !errors.Is(err, context.Canceled) || errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res.EndReason != session.RunEndedCancelled {
			t.Fatalf("canceled run = %+v, %v", res, err)
		}
		if c, _ := countRecords(t, rt); c.responses != 0 || c.failures != 0 {
			t.Fatalf("records = %+v; want no outcome", c)
		}
	}
	// requireBreakerAdmits proves the breaker is closed or due to probe at
	// once: a budget-less session reaches its provider and succeeds.
	requireBreakerAdmits := func(t *testing.T, e *env, b *modelresilience.Breaker) {
		t.Helper()
		f := &fixed{out: modelexec.Outcome{Response: textResponse("ok")}}
		rt := e.runtime(t, wrap(t, f, modelresilience.Config{Clock: e.clock, MaxAttempts: 1, Breaker: b}))
		if res, err := runWait(t, rt); err != nil || res.EndReason != session.RunEndedCompleted || f.calls.Load() != 1 {
			t.Fatalf("admission check run = %+v, %v (calls %d)", res, err, f.calls.Load())
		}
	}

	t.Run("backoff", func(t *testing.T) {
		e := newEnv(t)
		breaker := newBreaker(t, e.clock)
		inner := newScripted()
		rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, RecoveryBudget: 30 * time.Second, BaseBackoff: 4 * time.Second, Rand: func() float64 { return 0.5 }, Breaker: breaker}))
		run := startRun(t, rt)
		inner.awaitInvoke(t)
		out := unhealthy()
		out.FailureMetadata.ProviderUnhealthy = false // keep the breaker closed
		failedAt := e.clock.Now()
		inner.finish(t, out)
		e.clock.waitForDeadline(t, failedAt.Add(2*time.Second))
		requireCancelled(t, rt, run)
		if n := inner.calls.Load(); n != 1 {
			t.Fatalf("inner calls = %d, want 1", n)
		}
		requireBreakerAdmits(t, e, breaker)
	})

	t.Run("open breaker", func(t *testing.T) {
		e := newEnv(t)
		breaker := newBreaker(t, e.clock)
		reopenAt := tripBreaker(t, e, breaker)
		inner := newScripted()
		rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, RecoveryBudget: 10 * time.Second, Breaker: breaker}))
		run := startRun(t, rt)
		e.clock.waitForDeadline(t, reopenAt)
		requireCancelled(t, rt, run)
		if n := inner.calls.Load(); n != 0 {
			t.Fatalf("inner calls = %d, want 0", n)
		}
		// The abandoned wait neither extended the cooldown nor took the probe.
		e.clock.Advance(cooldown)
		requireBreakerAdmits(t, e, breaker)
	})

	t.Run("half-open probe", func(t *testing.T) {
		e := newEnv(t)
		breaker := newBreaker(t, e.clock)
		tripBreaker(t, e, breaker)
		e.clock.Advance(cooldown)
		inner := newScripted()
		rt := e.runtime(t, wrap(t, inner, modelresilience.Config{Clock: e.clock, MaxAttempts: 3, Breaker: breaker}))
		run := startRun(t, rt)
		inner.awaitInvoke(t) // holding the single probe
		requireCancelled(t, rt, run)
		// The canceled probe was released neutrally, so another session probes
		// at once instead of failing fast on an active probe.
		requireBreakerAdmits(t, e, breaker)
	})
}
