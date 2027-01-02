package modelresilience

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/session"
)

// signal is a broadcast that tests wait on for asynchronous conditions.
type signal struct {
	mu sync.Mutex
	ch chan struct{}
}

func newSignal() *signal { return &signal{ch: make(chan struct{})} }

func (s *signal) broadcast() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.ch)
	s.ch = make(chan struct{})
}

// until blocks until cond holds, re-checking on every broadcast.
func (s *signal) until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	timeout := time.After(testTimeout)
	for {
		s.mu.Lock()
		ch := s.ch
		s.mu.Unlock()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// attemptFunc scripts one inner attempt.
type attemptFunc func(ctx context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error)

var errUnscripted = errors.New("unscripted attempt")

// scriptInvoker runs its scripted attempts in call order and records each
// attempt's context.
type scriptInvoker struct {
	attempts []attemptFunc
	sig      *signal

	mu   sync.Mutex
	ctxs []context.Context
}

func (s *scriptInvoker) Invoke(ctx context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	s.mu.Lock()
	i := len(s.ctxs)
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
	if s.sig != nil {
		s.sig.broadcast()
	}
	if i >= len(s.attempts) {
		return modelexec.Outcome{}, errUnscripted
	}
	return s.attempts[i](ctx, emit)
}

func (s *scriptInvoker) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ctxs)
}

func (s *scriptInvoker) ctx(i int) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctxs[i]
}

// recorder is a caller emit that records detached Progress, validates every
// status, and flags concurrent calls.
type recorder struct {
	t      *testing.T
	sig    *signal
	onEmit func(modelexec.Progress)

	inFlight atomic.Int32
	mu       sync.Mutex
	items    []modelexec.Progress
}

func newRecorder(t *testing.T, sig *signal) *recorder { return &recorder{t: t, sig: sig} }

func (r *recorder) emit(p modelexec.Progress) {
	if r.inFlight.Add(1) != 1 {
		r.t.Errorf("concurrent emit calls")
	}
	defer r.inFlight.Add(-1)
	if p.Status != nil {
		checkStatus(r.t, *p.Status)
	}
	r.mu.Lock()
	r.items = append(r.items, p.Clone())
	r.mu.Unlock()
	if r.onEmit != nil {
		r.onEmit(p)
	}
	r.sig.broadcast()
}

func (r *recorder) progress() []modelexec.Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]modelexec.Progress(nil), r.items...)
}

func (r *recorder) statuses() []modelexec.InvocationStatus {
	var out []modelexec.InvocationStatus
	for _, p := range r.progress() {
		if p.Status != nil {
			out = append(out, *p.Status)
		}
	}
	return out
}

// count returns how many statuses match.
func (r *recorder) count(match func(modelexec.InvocationStatus) bool) int {
	n := 0
	for _, s := range r.statuses() {
		if match(s) {
			n++
		}
	}
	return n
}

func (r *recorder) waitPhase(t *testing.T, phase modelexec.InvocationStatusPhase, n int) {
	t.Helper()
	r.sig.until(t, phase.String(), func() bool { return r.count(isPhase(phase)) >= n })
}

func isPhase(phase modelexec.InvocationStatusPhase) func(modelexec.InvocationStatus) bool {
	return func(s modelexec.InvocationStatus) bool { return s.Phase == phase }
}

// kinds summarizes recorded progress as labels for sequence assertions.
func (r *recorder) kinds() []string {
	var out []string
	for _, p := range r.progress() {
		switch {
		case p.Status != nil:
			out = append(out, p.Status.Phase.String())
		case p.ContentDelta != nil:
			out = append(out, "content")
		case p.CallDelta != nil:
			out = append(out, "call")
		case p.UsageSnapshot != nil:
			out = append(out, "usage")
		default:
			out = append(out, "empty")
		}
	}
	return out
}

func assertKinds(t *testing.T, r *recorder, want ...string) {
	t.Helper()
	if got := r.kinds(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("progress = %v, want %v", got, want)
	}
}

// checkStatus enforces the modelexec InvocationStatus rules and that Summary
// is derived only from classified fields.
func checkStatus(t *testing.T, s modelexec.InvocationStatus) {
	t.Helper()
	switch {
	case !s.Phase.Valid():
		t.Errorf("invalid phase in %+v", s)
	case s.Phase == modelexec.InvocationStatusCleared && s != (modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}):
		t.Errorf("cleared status carries metadata: %+v", s)
	case s.Attempt < 0 || s.MaxAttempts < 0 || (s.MaxAttempts > 0 && s.Attempt > s.MaxAttempts):
		t.Errorf("invalid attempts in %+v", s)
	case s.FailureClass != "" && !s.FailureClass.Valid():
		t.Errorf("invalid class in %+v", s)
	case s.HTTPStatus != 0 && (s.HTTPStatus < 100 || s.HTTPStatus > 599):
		t.Errorf("invalid HTTP status in %+v", s)
	case !s.TransportKind.Valid():
		t.Errorf("invalid transport kind in %+v", s)
	case !utf8.ValidString(s.Summary) || len(s.Summary) > modelexec.MaxInvocationStatusSummaryBytes:
		t.Errorf("invalid summary in %+v", s)
	case s.Summary != s.DefaultSummary():
		t.Errorf("summary %q not derived from classified fields", s.Summary)
	}
}

type invokeResult struct {
	out modelexec.Outcome
	err error
}

// start runs Invoke on its own goroutine.
func start(ctx context.Context, inv *Invoker, emit func(modelexec.Progress)) <-chan invokeResult {
	ch := make(chan invokeResult, 1)
	go func() {
		out, err := inv.Invoke(ctx, modelrequest.Request{}, emit)
		ch <- invokeResult{out, err}
	}()
	return ch
}

func await(t *testing.T, ch <-chan invokeResult) invokeResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for Invoke")
		return invokeResult{}
	}
}

func mustWrap(t *testing.T, inner modelexec.Invoker, cfg Config) *Invoker {
	t.Helper()
	inv, err := Wrap(inner, cfg)
	if err != nil {
		t.Fatalf("Wrap() error = %v", err)
	}
	return inv
}

func fixedRand(v float64) func() float64 { return func() float64 { return v } }

func success() modelexec.Outcome {
	return modelexec.Outcome{Response: &session.ModelResponse{}}
}

func withUsage(out modelexec.Outcome, inputs ...int64) modelexec.Outcome {
	out.Usage = usageReport(inputs...)
	return out
}

// failure returns a Failure outcome with the given metadata.
func failure(class session.InvocationFailureClass, meta *modelexec.FailureMetadata) modelexec.Outcome {
	return modelexec.Outcome{Failure: &session.InvocationFailure{Class: class}, FailureMetadata: meta}
}

// retryable returns a retryable, provider-unhealthy upstream failure.
func retryable(httpStatus int) modelexec.Outcome {
	return failure(session.InvocationFailureUpstream, &modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		HTTPStatus:        httpStatus,
	})
}

func returns(out modelexec.Outcome) attemptFunc {
	return func(context.Context, func(modelexec.Progress)) (modelexec.Outcome, error) { return out, nil }
}

func contentDelta(text string) modelexec.Progress {
	return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: text}}
}

func usageSnapshot(input int64) modelexec.Progress {
	return modelexec.Progress{UsageSnapshot: usageReport(input)}
}

// controlled is one inner attempt driven step by step by the test.
type controlled struct {
	steps chan controlStep
	ended chan struct{}
	// onCancel, if set, produces the attempt's return once its ctx ends.
	onCancel func(context.Context) (modelexec.Outcome, error)
}

type controlStep struct {
	emit *modelexec.Progress
	ret  invokeResult
	done chan struct{}
}

func newControlled() *controlled {
	return &controlled{steps: make(chan controlStep), ended: make(chan struct{})}
}

func (c *controlled) attempt(ctx context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	defer close(c.ended)
	for {
		select {
		case s := <-c.steps:
			if s.emit != nil {
				emit(*s.emit)
				close(s.done)
				continue
			}
			close(s.done)
			return s.ret.out, s.ret.err
		case <-ctx.Done():
			if c.onCancel != nil {
				return c.onCancel(ctx)
			}
			return modelexec.Outcome{}, ctx.Err()
		}
	}
}

func (c *controlled) do(t *testing.T, s controlStep) {
	t.Helper()
	s.done = make(chan struct{})
	select {
	case c.steps <- s:
	case <-c.ended:
		t.Fatal("attempt ended before step")
	case <-time.After(testTimeout):
		t.Fatal("timed out sending step")
	}
	<-s.done
}

func (c *controlled) send(t *testing.T, p modelexec.Progress) {
	t.Helper()
	c.do(t, controlStep{emit: &p})
}

func (c *controlled) finish(t *testing.T, out modelexec.Outcome, err error) {
	t.Helper()
	c.do(t, controlStep{ret: invokeResult{out, err}})
}

type ctxKey struct{}

func newRequestID(t *testing.T) session.ModelRequestID {
	t.Helper()
	runID, err := session.NewRunID(session.NewSessionID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	id, err := session.NewModelRequestID(runID, 1)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUnwrapReturnsInnerWithoutModelPolicy(t *testing.T) {
	inner := &scriptInvoker{}
	inv := mustWrap(t, inner, Config{Clock: newFakeClock()})
	if got := inv.Unwrap(); got != modelexec.Invoker(inner) {
		t.Fatalf("Unwrap() = %v, want inner invoker", got)
	}
	var wrapped modelexec.Invoker = inv
	if _, ok := wrapped.(modelexec.ModelPolicy); ok {
		t.Fatal("*Invoker must not implement modelexec.ModelPolicy")
	}
}

func TestInvokeRetriesAndRecovers(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	first := failure(session.InvocationFailureUpstream, &modelexec.FailureMetadata{
		RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true,
		HTTPStatus: 503, TransportKind: modelexec.TransportFailureConnectionReset,
	})
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{
		returns(withUsage(first, 1)),
		func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(contentDelta("hello"))
			return withUsage(success(), 2), nil
		},
	}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, BaseBackoff: time.Second, MaxBackoff: 10 * time.Second, Rand: fixedRand(0.5)})
	id := newRequestID(t)
	ctx := modelexec.WithRequestID(context.WithValue(context.Background(), ctxKey{}, "caller"), id)
	rec := newRecorder(t, sig)
	t0 := clock.Now()

	done := start(ctx, inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, 1)
	clock.Advance(500 * time.Millisecond)
	res := await(t, done)

	if res.err != nil || res.out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
	}
	assertInputs(t, res.out.Usage, 1, 2)
	assertKinds(t, rec, "waiting-retry", "retrying", "content")
	want := modelexec.InvocationStatus{
		Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 2, MaxAttempts: 3,
		NextAttemptAt: t0.Add(500 * time.Millisecond), FailureClass: session.InvocationFailureUpstream,
		HTTPStatus: 503, TransportKind: modelexec.TransportFailureConnectionReset,
	}
	want.Summary = want.DefaultSummary()
	statuses := rec.statuses()
	if !statuses[0].Equal(want) {
		t.Fatalf("WaitingRetry = %+v, want %+v", statuses[0], want)
	}
	want.Phase, want.NextAttemptAt = modelexec.InvocationStatusRetrying, time.Time{}
	want.Summary = want.DefaultSummary()
	if !statuses[1].Equal(want) {
		t.Fatalf("Retrying = %+v, want %+v", statuses[1], want)
	}
	for i := range 2 {
		got, ok := modelexec.RequestIDFromContext(inner.ctx(i))
		if !ok || got != id || inner.ctx(i).Value(ctxKey{}) != "caller" {
			t.Fatalf("attempt %d context lost caller values: %v, %v", i+1, got, ok)
		}
	}
}

func TestInvokeDoesNotRetryNonRetryable(t *testing.T) {
	tests := []struct {
		name        string
		out         modelexec.Outcome
		maxAttempts int
	}{
		{"permanent", failure(session.InvocationFailureAuth, &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}), 3},
		{"unknown", failure(session.InvocationFailureOther, &modelexec.FailureMetadata{}), 3},
		{"nil metadata", failure(session.InvocationFailureUpstream, nil), 3},
		{"single attempt", retryable(503), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptInvoker{attempts: []attemptFunc{returns(tt.out)}}
			inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: tt.maxAttempts})
			rec := newRecorder(t, newSignal())
			out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
			if err != nil || out.Failure != tt.out.Failure || out.FailureMetadata != tt.out.FailureMetadata {
				t.Fatalf("Invoke() = %+v, %v; want inner failure verbatim", out, err)
			}
			if inner.calls() != 1 || len(rec.progress()) != 0 {
				t.Fatalf("calls = %d, progress = %v; want one silent attempt", inner.calls(), rec.kinds())
			}
		})
	}
}

// TestInvokeSingleAttemptStillGates proves MaxAttempts 1 keeps breaker gating
// and slow-upstream status while never retrying.
func TestInvokeSingleAttemptStillGates(t *testing.T) {
	t.Run("breaker", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		tripOpen(t, b, 1)
		inner := &scriptInvoker{}
		inv := mustWrap(t, inner, Config{Clock: clock, Breaker: b})
		out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
		if err != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureUpstream || inner.calls() != 0 {
			t.Fatalf("Invoke() = %+v, %v after %d calls; want breaker fail-fast", out, err, inner.calls())
		}
	})
	t.Run("slow upstream", func(t *testing.T) {
		clock, sig := newFakeClock(), newSignal()
		c := newControlled()
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
		inv := mustWrap(t, inner, Config{Clock: clock, SlowFirstByteThreshold: time.Second})
		rec := newRecorder(t, sig)
		done := start(context.Background(), inv, rec.emit)
		sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
		clock.Advance(time.Second)
		rec.waitPhase(t, modelexec.InvocationStatusWaitingUpstream, 1)
		c.finish(t, retryable(503), nil)
		if res := await(t, done); res.err != nil || res.out.Failure == nil || inner.calls() != 1 {
			t.Fatalf("Invoke() = %+v, %v after %d calls", res.out, res.err, inner.calls())
		}
		assertKinds(t, rec, "waiting-upstream")
		if s := rec.statuses()[0]; s.Attempt != 1 || s.MaxAttempts != 1 {
			t.Fatalf("WaitingUpstream = %+v, want attempt 1 of 1", s)
		}
	})
}

func TestInvokeHonorsRetryAfter(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	first := retryable(429)
	first.FailureMetadata.RetryAfter = 3 * time.Second
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(first), returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, BaseBackoff: time.Second, MaxBackoff: 5 * time.Second, Rand: fixedRand(0.5)})
	rec := newRecorder(t, sig)
	t0 := clock.Now()
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, 1)
	wakeAt := t0.Add(3 * time.Second)
	if got := rec.statuses()[0].NextAttemptAt; !got.Equal(wakeAt) {
		t.Fatalf("NextAttemptAt = %v, want RetryAfter honored", got)
	}
	clock.waitForDeadline(t, wakeAt)
	clock.Advance(2 * time.Second)
	if inner.calls() != 1 {
		t.Fatal("retried before RetryAfter elapsed")
	}
	clock.Advance(time.Second)
	if res := await(t, done); res.err != nil || res.out.Response == nil || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
	}
}

func TestInvokeFailsFastWhenDelayCannotFit(t *testing.T) {
	tests := []struct {
		name       string
		cfg        Config
		retryAfter time.Duration
	}{
		{"retry-after exceeds budget", Config{RecoveryBudget: 2 * time.Second}, 3 * time.Second},
		{"saturated retry-after with budget", Config{RecoveryBudget: time.Hour}, math.MaxInt64},
		{"backoff exceeds budget", Config{RecoveryBudget: 2 * time.Second, BaseBackoff: 10 * time.Second}, 0},
		{"retry-after exceeds max backoff without budget", Config{MaxBackoff: 2 * time.Second}, 3 * time.Second},
		{"retry-after without budget or max backoff", Config{}, time.Nanosecond},
		{"saturated retry-after without budget", Config{MaxBackoff: time.Hour}, math.MaxInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := withUsage(retryable(429), 1)
			first.FailureMetadata.RetryAfter = tt.retryAfter
			inner := &scriptInvoker{attempts: []attemptFunc{returns(first), returns(success())}}
			cfg := tt.cfg
			cfg.Clock, cfg.MaxAttempts, cfg.Rand = newFakeClock(), 3, fixedRand(0.5)
			inv := mustWrap(t, inner, cfg)
			rec := newRecorder(t, newSignal())
			out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
			if err != nil || out.Failure != first.Failure || out.FailureMetadata != first.FailureMetadata {
				t.Fatalf("Invoke() = %+v, %v; want first failure", out, err)
			}
			assertInputs(t, out.Usage, 1)
			if inner.calls() != 1 || len(rec.progress()) != 0 {
				t.Fatalf("calls = %d, progress = %v; want immediate fail-fast", inner.calls(), rec.kinds())
			}
		})
	}
}

func TestInvokeRetryAfterWithinMaxBackoffWithoutBudget(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	first := retryable(429)
	first.FailureMetadata.RetryAfter = 2 * time.Second
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(first), returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, MaxBackoff: 2 * time.Second})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, 1)
	clock.Advance(2 * time.Second)
	if res := await(t, done); res.err != nil || res.out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
	}
}

func TestBackoffCeilingAndJitterNeverOverflow(t *testing.T) {
	for _, attempt := range []int{1, 2, 30, 62, 63, 64, 1000, math.MaxInt} {
		for _, maxBackoff := range []time.Duration{0, time.Minute} {
			for _, base := range []time.Duration{0, time.Nanosecond, time.Second, math.MaxInt64} {
				if maxBackoff > 0 && base > maxBackoff {
					continue
				}
				got := backoffCeiling(base, maxBackoff, attempt)
				capVal := maxBackoff
				if capVal == 0 {
					capVal = math.MaxInt64
				}
				if got < 0 || got > capVal || (base > 0 && got < base) {
					t.Fatalf("backoffCeiling(%v, %v, %d) = %v", base, maxBackoff, attempt, got)
				}
			}
		}
	}
	if got := backoffCeiling(time.Second, 0, 3); got != 4*time.Second {
		t.Fatalf("attempt 3 ceiling = %v, want 4s", got)
	}
	if got := backoffCeiling(time.Second, 3*time.Second, 3); got != 3*time.Second {
		t.Fatalf("capped ceiling = %v, want 3s", got)
	}
	for _, u := range []float64{math.NaN(), math.Inf(-1), -1, 0, 0.5, 0.999999, 1, 2, math.Inf(1)} {
		for _, ceiling := range []time.Duration{0, time.Second, math.MaxInt64} {
			if got := jitter(ceiling, u); got < 0 || got > ceiling {
				t.Fatalf("jitter(%v, %v) = %v", ceiling, u, got)
			}
		}
	}
	if got := jitter(2*time.Second, 0.5); got != time.Second {
		t.Fatalf("jitter(2s, 0.5) = %v, want 1s", got)
	}
}

// TestInvokeHighAttemptCountsNeverOverflow exercises Invoke past 63 retries
// with both zero-jitter uncapped backoff and positive-jitter capped backoff so
// the integrated wait equals the cap without overflow.
func TestInvokeHighAttemptCountsNeverOverflow(t *testing.T) {
	const attempts = 70
	t.Run("uncapped zero jitter", func(t *testing.T) {
		script := make([]attemptFunc, attempts)
		for i := range script {
			script[i] = returns(retryable(503))
		}
		inner := &scriptInvoker{attempts: script}
		inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: attempts, BaseBackoff: time.Second, Rand: fixedRand(0)})
		out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
		if err != nil || out.Failure == nil || inner.calls() != attempts {
			t.Fatalf("Invoke() = %+v, %v after %d calls", out, err, inner.calls())
		}
	})
	t.Run("capped positive jitter past shift 62", func(t *testing.T) {
		clock, sig := newFakeClock(), newSignal()
		script := make([]attemptFunc, attempts)
		for i := range script {
			script[i] = returns(retryable(503))
		}
		inner := &scriptInvoker{sig: sig, attempts: script}
		inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: attempts, BaseBackoff: time.Second, MaxBackoff: 4 * time.Second, Rand: fixedRand(0.5)})
		rec := newRecorder(t, sig)
		done := start(context.Background(), inv, rec.emit)
		for i := 1; i < attempts; i++ {
			rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, i)
			nextAt := rec.statuses()[len(rec.statuses())-1].NextAttemptAt
			wantDelay := nextAt.Sub(clock.Now())
			if i >= 3 && wantDelay != 2*time.Second {
				t.Fatalf("attempt %d delay = %v, want 2s (0.5 * 4s cap)", i, wantDelay)
			}
			clock.waitForDeadline(t, nextAt)
			clock.Advance(wantDelay)
		}
		res := await(t, done)
		if res.err != nil || res.out.Failure == nil || inner.calls() != attempts {
			t.Fatalf("Invoke() = %+v, %v after %d calls", res.out, res.err, inner.calls())
		}
	})
}

func TestInvokeRecoveryBudgetExhaustedDuringBackoff(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	second := withUsage(retryable(502), 2)
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(withUsage(retryable(503), 1)), returns(second), returns(success())}}
	// Delays: 0.99*4s = 3.96s, then 0.99*8s = 7.92s > 10s - 3.96s.
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, RecoveryBudget: 10 * time.Second, BaseBackoff: 4 * time.Second, MaxBackoff: 8 * time.Second, Rand: fixedRand(0.99)})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, 1)
	clock.Advance(3960 * time.Millisecond)
	res := await(t, done)
	if res.err != nil || res.out.Failure != second.Failure || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v after %d calls; want second failure", res.out, res.err, inner.calls())
	}
	assertInputs(t, res.out.Usage, 1, 2)
	assertKinds(t, rec, "waiting-retry", "retrying")
}

func TestInvokeRecoveryBudgetExpiredStopsZeroDelayRetry(t *testing.T) {
	clock := newFakeClock()
	second := withUsage(retryable(502), 2)
	inner := &scriptInvoker{attempts: []attemptFunc{
		returns(withUsage(retryable(503), 1)),
		func(context.Context, func(modelexec.Progress)) (modelexec.Outcome, error) {
			clock.Advance(10 * time.Second)
			return second, nil
		},
		returns(success()),
	}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, RecoveryBudget: 10 * time.Second, BaseBackoff: 0, Rand: fixedRand(0)})
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
	if err != nil || out.Failure != second.Failure || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v after %d calls; want fail-fast after expired budget", out, err, inner.calls())
	}
	assertInputs(t, out.Usage, 1, 2)
}

func TestInvokeNeverRetriesAfterSemanticOutput(t *testing.T) {
	tests := []struct {
		name string
		p    modelexec.Progress
	}{
		{"output", contentDelta("x")},
		{"reasoning", modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentReasoning}}},
		{"refusal", modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentRefusal}}},
		{"call", modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Name: "tool"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptInvoker{attempts: []attemptFunc{
				func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
					emit(tt.p)
					return retryable(503), nil
				},
				returns(success()),
			}}
			inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: 3})
			out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
			if err != nil || out.Failure == nil || inner.calls() != 1 {
				t.Fatalf("Invoke() = %+v, %v after %d calls; want no replay", out, err, inner.calls())
			}
		})
	}
}

func TestInvokeRetriesAfterUsageSnapshotOnly(t *testing.T) {
	inner := &scriptInvoker{attempts: []attemptFunc{
		func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(usageSnapshot(1))
			emit(modelexec.Progress{})
			return retryable(503), nil
		},
		returns(success()),
	}}
	inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: 2})
	rec := newRecorder(t, newSignal())
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
	if err != nil || out.Response == nil || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v after %d calls", out, err, inner.calls())
	}
	assertKinds(t, rec, "usage", "empty", "waiting-retry", "retrying")
}

// TestInvokeFencesLateEmits proves an abandoned attempt's emit is dropped: it
// reaches neither the caller nor the no-replay gate.
func TestInvokeFencesLateEmits(t *testing.T) {
	var stale func(modelexec.Progress)
	inner := &scriptInvoker{attempts: []attemptFunc{
		func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			stale = emit
			return retryable(503), nil
		},
		func(context.Context, func(modelexec.Progress)) (modelexec.Outcome, error) {
			stale(contentDelta("late"))
			return retryable(503), nil
		},
		returns(success()),
	}}
	inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: 3})
	rec := newRecorder(t, newSignal())
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
	if err != nil || out.Response == nil || inner.calls() != 3 {
		t.Fatalf("Invoke() = %+v, %v after %d calls", out, err, inner.calls())
	}
	stale(contentDelta("after return"))
	assertKinds(t, rec, "waiting-retry", "retrying", "waiting-retry", "retrying")
}

func TestInvokeConcatenatesUsageAcrossAttempts(t *testing.T) {
	firstUsage := usageReport(1)
	first := retryable(503)
	first.Usage = firstUsage
	inner := &scriptInvoker{attempts: []attemptFunc{
		returns(first),
		returns(retryable(503)),
		returns(withUsage(retryable(503), 2, 3)),
		returns(withUsage(success(), 4)),
	}}
	inv := mustWrap(t, inner, Config{Clock: newFakeClock(), MaxAttempts: 4})
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
	if err != nil || out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", out, err)
	}
	*firstUsage.Buckets[0].Counters.Input = 100
	assertInputs(t, out.Usage, 1, 2, 3, 4)
}

func TestInvokeReturnsInnerErrorsAndInvalidOutcomesVerbatim(t *testing.T) {
	errInner := errors.New("inner abort")
	tests := []struct {
		name string
		out  modelexec.Outcome
		err  error
	}{
		{"inner error", retryable(503), errInner},
		{"empty outcome", modelexec.Outcome{}, nil},
		{"both branches", modelexec.Outcome{Response: &session.ModelResponse{}, Failure: &session.InvocationFailure{}}, nil},
		{"metadata on response", modelexec.Outcome{Response: &session.ModelResponse{}, FailureMetadata: &modelexec.FailureMetadata{}}, nil},
		{"invalid metadata", failure(session.InvocationFailureUpstream, &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, HTTPStatus: 42}), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, clock := newTestBreaker(t, 1)
			inner := &scriptInvoker{attempts: []attemptFunc{
				func(context.Context, func(modelexec.Progress)) (modelexec.Outcome, error) { return tt.out, tt.err },
				returns(success()),
			}}
			inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, Breaker: b, RecoveryBudget: time.Minute})
			out, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
			if !errors.Is(err, tt.err) || inner.calls() != 1 {
				t.Fatalf("Invoke() err = %v after %d calls, want %v without retry", err, inner.calls(), tt.err)
			}
			if tt.err == nil && (out.Response != tt.out.Response || out.Failure != tt.out.Failure || out.FailureMetadata != tt.out.FailureMetadata) {
				t.Fatalf("Invoke() = %+v, want verbatim %+v", out, tt.out)
			}
			if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != 0 {
				t.Fatalf("breaker = %v/%d, want neutral", state, failures)
			}
		})
	}
}

// TestInvokeNonUnhealthyFailureIsBreakerNeutralNotSuccess proves a failure with
// ProviderUnhealthy == false leaves consecutive unhealthy failures intact rather
// than resetting them like breakerSuccess would.
func TestInvokeNonUnhealthyFailureIsBreakerNeutralNotSuccess(t *testing.T) {
	permanent := failure(session.InvocationFailureAuth, &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent})
	neutralRetryable := failure(session.InvocationFailureUpstream, &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable})
	for _, tc := range []struct {
		name   string
		middle modelexec.Outcome
	}{
		{"permanent", permanent},
		{"retryable-neutral", neutralRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, clock := newTestBreaker(t, 2)
			inv := mustWrap(t, &scriptInvoker{attempts: []attemptFunc{returns(retryable(503)), returns(tc.middle), returns(retryable(503))}}, Config{Clock: clock, MaxAttempts: 1, Breaker: b})
			for i := range 3 {
				if _, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil); err != nil {
					t.Fatalf("call %d: %v", i+1, err)
				}
			}
			if state, _, _, _ := b.snapshot(); state != breakerOpen {
				t.Fatalf("breaker state = %v after unhealthy -> %s -> unhealthy, want open", state, tc.name)
			}
		})
	}
}

// TestInvokeHalfOpenProbeReleasedOnInnerErrorAndInvalidOutcome proves a
// half-open probe whose inner Invoke returns an error or invalid Outcome
// releases the probe slot neutrally so the next caller can immediately probe.
func TestInvokeHalfOpenProbeReleasedOnInnerErrorAndInvalidOutcome(t *testing.T) {
	errInner := errors.New("probe abort")
	tests := []struct {
		name string
		out  modelexec.Outcome
		err  error
	}{
		{"inner error", modelexec.Outcome{}, errInner},
		{"invalid outcome", modelexec.Outcome{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, clock := newTestBreaker(t, 1)
			tripOpen(t, b, 1)
			clock.Advance(testCooldown)
			inner := &scriptInvoker{attempts: []attemptFunc{
				func(context.Context, func(modelexec.Progress)) (modelexec.Outcome, error) { return tt.out, tt.err },
			}}
			inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 1, Breaker: b, RecoveryBudget: time.Minute})
			_, err := inv.Invoke(context.Background(), modelrequest.Request{}, nil)
			if !errors.Is(err, tt.err) {
				t.Fatalf("Invoke() err = %v, want %v", err, tt.err)
			}
			adm := b.allow(context.Background())
			if adm.lease == nil || !adm.lease.probe {
				t.Fatalf("allow() after %s probe = %+v, want immediate fresh probe lease", tt.name, adm)
			}
			adm.lease.finish(breakerSuccess)
		})
	}
}

func TestInvokeBreakerGatesRetries(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	sig := newSignal()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(retryable(503)), returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, RecoveryBudget: time.Minute, Breaker: b})
	rec := newRecorder(t, sig)
	t0 := clock.Now()
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
	s := rec.statuses()[1]
	if s.Attempt != 2 || s.MaxAttempts != 3 || !s.NextAttemptAt.Equal(t0.Add(testCooldown)) {
		t.Fatalf("WaitingBreaker = %+v", s)
	}
	clock.Advance(testCooldown)
	if res := await(t, done); res.err != nil || res.out.Response == nil || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v after %d calls", res.out, res.err, inner.calls())
	}
	assertKinds(t, rec, "waiting-retry", "waiting-breaker", "retrying")
	if state, _, _, _ := b.snapshot(); state != breakerClosed {
		t.Fatalf("breaker state = %v, want closed after probe success", state)
	}
}

func TestInvokeBreakerFailFastWithoutBudget(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	_, _, _, gen := b.snapshot()
	inner := &scriptInvoker{}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, Breaker: b})
	rec := newRecorder(t, newSignal())
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
	if err != nil || inner.calls() != 0 || len(rec.progress()) != 0 {
		t.Fatalf("Invoke() err = %v, calls = %d, progress = %v", err, inner.calls(), rec.kinds())
	}
	if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureUpstream ||
		out.Failure.Explanation == nil || *out.Failure.Explanation != breakerOpenExplanation || out.Usage != nil {
		t.Fatalf("Invoke() = %+v, want canonical breaker failure", out)
	}
	want := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, RetryAfter: testCooldown}
	if out.FailureMetadata == nil || *out.FailureMetadata != want {
		t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, want)
	}
	if _, _, _, after := b.snapshot(); after != gen {
		t.Fatal("fail-fast changed breaker state")
	}
}

func TestInvokeBreakerWaitIntoFirstAttemptClears(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	sig := newSignal()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{
		func(_ context.Context, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(contentDelta("ok"))
			return success(), nil
		},
	}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, RecoveryBudget: time.Minute, Breaker: b})
	rec := newRecorder(t, sig)
	t0 := clock.Now()
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
	if s := rec.statuses()[0]; s.Attempt != 1 || s.MaxAttempts != 2 || !s.NextAttemptAt.Equal(t0.Add(testCooldown)) {
		t.Fatalf("WaitingBreaker = %+v", s)
	}
	clock.Advance(testCooldown)
	if res := await(t, done); res.err != nil || res.out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
	}
	assertKinds(t, rec, "waiting-breaker", "cleared", "content")
}

// TestInvokeBreakerFailFastReturnsPriorFailure proves a breaker fail-fast
// after a genuine attempt returns that attempt's failure and counts its usage
// once.
func TestInvokeBreakerFailFastReturnsPriorFailure(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	first := withUsage(retryable(503), 7)
	inner := &scriptInvoker{attempts: []attemptFunc{returns(first), returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, RecoveryBudget: 10 * time.Second, Breaker: b})
	rec := newRecorder(t, newSignal())
	out, err := inv.Invoke(context.Background(), modelrequest.Request{}, rec.emit)
	if err != nil || out.Failure != first.Failure || out.FailureMetadata != first.FailureMetadata || inner.calls() != 1 {
		t.Fatalf("Invoke() = %+v, %v after %d calls; want prior failure", out, err, inner.calls())
	}
	assertInputs(t, out.Usage, 7)
	assertKinds(t, rec, "waiting-retry")
}

func TestInvokeRecoveryBudgetExhaustedDuringBreakerWait(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	clock.Advance(testCooldown)
	probe := mustLease(context.Background(), t, b)
	defer probe.finish(breakerNeutral)
	sig := newSignal()
	inner := &scriptInvoker{}
	inv := mustWrap(t, inner, Config{Clock: clock, RecoveryBudget: 5 * time.Second, Breaker: b})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
	if s := rec.statuses()[0]; !s.NextAttemptAt.IsZero() {
		t.Fatalf("WaitingBreaker on active probe = %+v, want zero NextAttemptAt", s)
	}
	clock.Advance(5 * time.Second)
	res := await(t, done)
	if res.err != nil || res.out.Failure == nil || res.out.FailureMetadata.RetryAfter != 0 || res.out.FailureMetadata.ProviderUnhealthy || inner.calls() != 0 {
		t.Fatalf("Invoke() = %+v, %v; want canonical breaker failure", res.out, res.err)
	}
}

// TestInvokeBreakerContention proves concurrent waiters share one half-open
// probe: the loser keeps waiting with zero NextAttemptAt and proceeds once the
// probe succeeds.
func TestInvokeBreakerContention(t *testing.T) {
	b, clock := newTestBreaker(t, 1)
	tripOpen(t, b, 1)
	sig := newSignal()
	probe := newControlled()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{probe.attempt, returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, RecoveryBudget: 2 * time.Minute, Breaker: b})
	recs := []*recorder{newRecorder(t, sig), newRecorder(t, sig)}
	var dones []<-chan invokeResult
	for _, rec := range recs {
		dones = append(dones, start(context.Background(), inv, rec.emit))
	}
	for _, rec := range recs {
		rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
		if s := rec.statuses()[0]; s.NextAttemptAt.IsZero() {
			t.Fatalf("cooldown WaitingBreaker = %+v, want NextAttemptAt", s)
		}
	}
	clock.Advance(testCooldown)
	zeroNext := func(s modelexec.InvocationStatus) bool {
		return s.Phase == modelexec.InvocationStatusWaitingBreaker && s.NextAttemptAt.IsZero()
	}
	var loser, winner *recorder
	sig.until(t, "probe contention", func() bool {
		for i, rec := range recs {
			if rec.count(zeroNext) > 0 {
				loser, winner = rec, recs[1-i]
			}
		}
		return loser != nil && inner.calls() == 1
	})
	probe.finish(t, success(), nil)
	for _, done := range dones {
		if res := await(t, done); res.err != nil || res.out.Response == nil {
			t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
		}
	}
	assertKinds(t, winner, "waiting-breaker", "cleared")
	assertKinds(t, loser, "waiting-breaker", "waiting-breaker", "cleared")
}

func TestInvokeCancellation(t *testing.T) {
	t.Run("backoff wait", func(t *testing.T) {
		clock, sig := newFakeClock(), newSignal()
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(retryable(503))}}
		inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, BaseBackoff: time.Second, Rand: fixedRand(0.5)})
		rec := newRecorder(t, sig)
		ctx, cancel := context.WithCancel(context.Background())
		done := start(ctx, inv, rec.emit)
		rec.waitPhase(t, modelexec.InvocationStatusWaitingRetry, 1)
		cancel()
		if res := await(t, done); !errors.Is(res.err, context.Canceled) || inner.calls() != 1 {
			t.Fatalf("Invoke() err = %v after %d calls", res.err, inner.calls())
		}
	})
	t.Run("breaker wait", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		tripOpen(t, b, 1)
		sig := newSignal()
		inner := &scriptInvoker{}
		inv := mustWrap(t, inner, Config{Clock: clock, RecoveryBudget: time.Minute, Breaker: b})
		rec := newRecorder(t, sig)
		ctx, cancel := context.WithCancel(context.Background())
		done := start(ctx, inv, rec.emit)
		rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
		cancel()
		if res := await(t, done); !errors.Is(res.err, context.Canceled) || inner.calls() != 0 {
			t.Fatalf("Invoke() err = %v after %d calls", res.err, inner.calls())
		}
	})
	t.Run("in-flight attempt", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		sig := newSignal()
		c := newControlled()
		// The inner reports an unhealthy failure after cancellation; caller
		// cancellation still wins and stays breaker-neutral.
		c.onCancel = func(context.Context) (modelexec.Outcome, error) { return retryable(503), nil }
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
		inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, Breaker: b, PerAttemptTimeout: time.Minute, StreamIdleTimeout: time.Minute, SlowFirstByteThreshold: time.Minute, SilentStallThreshold: time.Minute})
		ctx, cancel := context.WithCancel(context.Background())
		done := start(ctx, inv, nil)
		sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
		c.send(t, usageSnapshot(1))
		cancel()
		if res := await(t, done); !errors.Is(res.err, context.Canceled) || inner.calls() != 1 {
			t.Fatalf("Invoke() err = %v after %d calls", res.err, inner.calls())
		}
		if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != 0 {
			t.Fatalf("breaker = %v/%d, want neutral", state, failures)
		}
	})
	t.Run("half-open probe", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		tripOpen(t, b, 1)
		clock.Advance(testCooldown)
		sig := newSignal()
		c := newControlled()
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
		inv := mustWrap(t, inner, Config{Clock: clock, Breaker: b})
		ctx, cancel := context.WithCancel(context.Background())
		done := start(ctx, inv, nil)
		sig.until(t, "probe attempt", func() bool { return inner.calls() == 1 })
		cancel()
		if res := await(t, done); !errors.Is(res.err, context.Canceled) {
			t.Fatalf("Invoke() err = %v", res.err)
		}
		if state, _, _, _ := b.snapshot(); state != breakerOpen {
			t.Fatalf("breaker state = %v, want open with probe released", state)
		}
		if l := mustLease(context.Background(), t, b); !l.probe {
			t.Fatal("released probe not immediately re-admitted")
		} else {
			l.finish(breakerNeutral)
		}
	})
	t.Run("already canceled", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		_, _, _, gen := b.snapshot()
		inner := &scriptInvoker{}
		inv := mustWrap(t, inner, Config{Clock: clock, Breaker: b})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := inv.Invoke(ctx, modelrequest.Request{}, nil); !errors.Is(err, context.Canceled) || inner.calls() != 0 {
			t.Fatalf("Invoke() err = %v after %d calls", err, inner.calls())
		}
		if _, _, _, after := b.snapshot(); after != gen {
			t.Fatal("canceled invocation churned breaker state")
		}
	})
}

func TestInvokeEstablishmentTimeout(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	b, err := NewBreaker(BreakerConfig{Threshold: 2, Cooldown: testCooldown, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	attempts := []*controlled{newControlled(), newControlled()}
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{attempts[0].attempt, attempts[1].attempt}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, PerAttemptTimeout: 5 * time.Second, Breaker: b})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	for i := range attempts {
		sig.until(t, "attempt", func() bool { return inner.calls() == i+1 })
		clock.Advance(5 * time.Second)
	}
	res := await(t, done)
	assertTimeout(t, res, establishTimeoutExplanation)
	assertKinds(t, rec, "waiting-retry", "retrying")
	if s := rec.statuses()[0]; s.FailureClass != session.InvocationFailureTimeout {
		t.Fatalf("WaitingRetry = %+v, want timeout class", s)
	}
	if state, _, _, _ := b.snapshot(); state != breakerOpen {
		t.Fatalf("breaker state = %v, want timeouts counted as unhealthy", state)
	}
}

func assertTimeout(t *testing.T, res invokeResult, explanation string) {
	t.Helper()
	out := res.out
	if res.err != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureTimeout ||
		out.Failure.Explanation == nil || *out.Failure.Explanation != explanation {
		t.Fatalf("Invoke() = %+v, %v; want %q timeout", out, res.err, explanation)
	}
	want := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
	if out.FailureMetadata == nil || *out.FailureMetadata != want {
		t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, want)
	}
}

// TestInvokeTimeoutOverridesInnerOutcome proves a decorator timeout wins over
// the transport failure an inner Invoker reports for its canceled attempt,
// keeping that outcome's usage.
func TestInvokeTimeoutOverridesInnerOutcome(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	c := newControlled()
	c.onCancel = func(context.Context) (modelexec.Outcome, error) {
		out := failure(session.InvocationFailureTransport, &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent})
		return withUsage(out, 5), nil
	}
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
	inv := mustWrap(t, inner, Config{Clock: clock, PerAttemptTimeout: 5 * time.Second})
	done := start(context.Background(), inv, nil)
	sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
	clock.Advance(5 * time.Second)
	res := await(t, done)
	assertTimeout(t, res, establishTimeoutExplanation)
	assertInputs(t, res.out.Usage, 5)
}

// TestInvokeCompletedResponseWinsOverRacingTimeout proves a complete valid
// Response returned by the inner Invoker is never discarded or retried when a
// decorator timeout races with completion.
func TestInvokeCompletedResponseWinsOverRacingTimeout(t *testing.T) {
	t.Run("establishment timeout", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		sig := newSignal()
		c := newControlled()
		want := withUsage(success(), 7)
		c.onCancel = func(context.Context) (modelexec.Outcome, error) {
			return want, nil
		}
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt, returns(retryable(503))}}
		inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, Breaker: b, PerAttemptTimeout: 5 * time.Second})
		done := start(context.Background(), inv, nil)
		sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
		clock.Advance(5 * time.Second)
		res := await(t, done)
		if res.err != nil || res.out.Response != want.Response || inner.calls() != 1 {
			t.Fatalf("Invoke() = %+v, %v after %d calls; want completed Response without retry", res.out, res.err, inner.calls())
		}
		assertInputs(t, res.out.Usage, 7)
		if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != 0 {
			t.Fatalf("breaker = %v/%d, want closed/0 after completed Response", state, failures)
		}
	})
	t.Run("stream idle timeout", func(t *testing.T) {
		b, clock := newTestBreaker(t, 1)
		sig := newSignal()
		c := newControlled()
		want := withUsage(success(), 9)
		c.onCancel = func(context.Context) (modelexec.Outcome, error) {
			return want, nil
		}
		inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
		inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, Breaker: b, StreamIdleTimeout: 5 * time.Second})
		done := start(context.Background(), inv, nil)
		sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
		c.send(t, contentDelta("hi"))
		clock.Advance(5 * time.Second)
		res := await(t, done)
		if res.err != nil || res.out.Response != want.Response || inner.calls() != 1 {
			t.Fatalf("Invoke() = %+v, %v after %d calls; want completed Response", res.out, res.err, inner.calls())
		}
		assertInputs(t, res.out.Usage, 9)
		if state, failures, _, _ := b.snapshot(); state != breakerClosed || failures != 0 {
			t.Fatalf("breaker = %v/%d, want closed/0 after completed Response", state, failures)
		}
	})
}

func TestInvokeEstablishmentTimeoutStopsOnActivity(t *testing.T) {
	tests := []struct {
		name string
		p    modelexec.Progress
	}{
		{"content", contentDelta("x")},
		{"call", modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Name: "tool"}}},
		{"usage", usageSnapshot(1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock, sig := newFakeClock(), newSignal()
			c := newControlled()
			inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
			inv := mustWrap(t, inner, Config{Clock: clock, PerAttemptTimeout: 5 * time.Second})
			done := start(context.Background(), inv, nil)
			sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
			c.send(t, tt.p)
			clock.Advance(time.Hour)
			c.send(t, tt.p)
			if err := inner.ctx(0).Err(); err != nil {
				t.Fatalf("established attempt canceled: %v", err)
			}
			c.finish(t, success(), nil)
			if res := await(t, done); res.err != nil || res.out.Response == nil {
				t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
			}
		})
	}
}

func TestInvokeStreamIdleTimeoutResetsAndIsTerminalAfterOutput(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	c := newControlled()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt, returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 3, StreamIdleTimeout: 10 * time.Second})
	done := start(context.Background(), inv, nil)
	sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
	// Silence before establishment is unbounded by the idle timeout.
	clock.Advance(time.Hour)
	c.send(t, contentDelta("a"))
	clock.Advance(6 * time.Second)
	c.send(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Name: "tool"}})
	clock.Advance(6 * time.Second)
	c.send(t, usageSnapshot(1))
	clock.Advance(9 * time.Second)
	c.send(t, modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}})
	if err := inner.ctx(0).Err(); err != nil {
		t.Fatalf("active stream canceled: %v", err)
	}
	clock.Advance(time.Second)
	res := await(t, done)
	assertTimeout(t, res, idleTimeoutExplanation)
	if inner.calls() != 1 {
		t.Fatalf("calls = %d, want no replay after output", inner.calls())
	}
}

func TestInvokeStreamIdleTimeoutRetriesBeforeOutput(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	c := newControlled()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt, returns(success())}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, StreamIdleTimeout: 10 * time.Second})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
	c.send(t, usageSnapshot(1))
	clock.Advance(10 * time.Second)
	if res := await(t, done); res.err != nil || res.out.Response == nil || inner.calls() != 2 {
		t.Fatalf("Invoke() = %+v, %v after %d calls", res.out, res.err, inner.calls())
	}
	assertKinds(t, rec, "usage", "waiting-retry", "retrying")
}

func TestInvokeSlowFirstByte(t *testing.T) {
	tests := []struct {
		name  string
		steps []modelexec.Progress
		want  []string
	}{
		{"usage clears explicitly", []modelexec.Progress{usageSnapshot(1), contentDelta("a")}, []string{"waiting-upstream", "cleared", "usage", "content"}},
		{"content clears implicitly", []modelexec.Progress{contentDelta("a"), usageSnapshot(1)}, []string{"waiting-upstream", "content", "usage"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock, sig := newFakeClock(), newSignal()
			c := newControlled()
			inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
			inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, SlowFirstByteThreshold: 5 * time.Second})
			rec := newRecorder(t, sig)
			done := start(context.Background(), inv, rec.emit)
			sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
			clock.Advance(5 * time.Second)
			rec.waitPhase(t, modelexec.InvocationStatusWaitingUpstream, 1)
			for _, p := range tt.steps {
				c.send(t, p)
			}
			clock.Advance(time.Hour)
			if err := inner.ctx(0).Err(); err != nil {
				t.Fatalf("soft timer canceled attempt: %v", err)
			}
			c.finish(t, success(), nil)
			if res := await(t, done); res.err != nil || res.out.Response == nil {
				t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
			}
			assertKinds(t, rec, tt.want...)
			if s := rec.statuses()[0]; s.Attempt != 1 || s.MaxAttempts != 2 || !s.NextAttemptAt.IsZero() || s.FailureClass != "" {
				t.Fatalf("WaitingUpstream = %+v", s)
			}
		})
	}
}

func TestInvokeSilentStall(t *testing.T) {
	clock, sig := newFakeClock(), newSignal()
	c := newControlled()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{c.attempt}}
	inv := mustWrap(t, inner, Config{Clock: clock, SilentStallThreshold: 5 * time.Second})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	sig.until(t, "attempt", func() bool { return inner.calls() == 1 })
	// No stall is reported before the first activity.
	clock.Advance(time.Hour)
	c.send(t, contentDelta("a"))
	clock.Advance(5 * time.Second)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingUpstream, 1)
	c.send(t, contentDelta("b"))
	clock.Advance(5 * time.Second)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingUpstream, 2)
	clock.Advance(time.Hour)
	c.send(t, usageSnapshot(1))
	if err := inner.ctx(0).Err(); err != nil {
		t.Fatalf("soft timer canceled attempt: %v", err)
	}
	c.finish(t, success(), nil)
	if res := await(t, done); res.err != nil || res.out.Response == nil {
		t.Fatalf("Invoke() = %+v, %v", res.out, res.err)
	}
	assertKinds(t, rec, "content", "waiting-upstream", "content", "waiting-upstream", "cleared", "usage")
}

// gatedWaitClock returns nil from Wait only when release closes, ignoring ctx
// cancellation so a test can force establishTimer past Clock.Wait after a
// concurrent delta has already established the attempt.
type gatedWaitClock struct {
	now     time.Time
	entered chan struct{}
	release chan struct{}
}

func (c *gatedWaitClock) Now() time.Time { return c.now }

func (c *gatedWaitClock) Wait(context.Context, time.Time) error {
	close(c.entered)
	<-c.release
	return nil
}

// TestInvokeSoftTimerNeverOverwritesNewerDelta forces the slow-first-byte timer
// to return nil from Clock.Wait after the first ContentDelta has already been
// emitted, proving the mutex-guarded !a.established re-check suppresses a stale
// WaitingUpstream update.
func TestInvokeSoftTimerNeverOverwritesNewerDelta(t *testing.T) {
	clock := &gatedWaitClock{
		now:     time.Unix(1_000_000, 0),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sig := newSignal()
	rec := newRecorder(t, sig)
	var emittedSemantic bool
	a := startAttempt(context.Background(), &Config{Clock: clock, MaxAttempts: 1, SlowFirstByteThreshold: 5 * time.Second}, rec.emit, &emittedSemantic, 1)
	defer a.close()
	<-clock.entered
	a.forward(contentDelta("a"))
	// Unblock the timer goroutine while the attempt is still open and join it
	// before closing; it must observe a.established == true under mu and stay
	// silent rather than overwriting the newer delta.
	close(clock.release)
	a.wg.Wait()
	a.forward(contentDelta("b"))
	if !emittedSemantic {
		t.Fatal("emittedSemantic = false, want true")
	}
	assertKinds(t, rec, "content", "content")
}

func TestInvokeSummariesNeverDiscloseFailureDetail(t *testing.T) {
	const secret = "SECRET-TOKEN-sk-live-1234"
	b, clock := newTestBreaker(t, 1)
	sig := newSignal()
	text := secret
	first := retryable(503)
	first.Failure.Explanation = &text
	first.Failure.Evidence = &session.ObservedEvidence{Detail: &text, Correlation: &text}
	c := newControlled()
	inner := &scriptInvoker{sig: sig, attempts: []attemptFunc{returns(first), c.attempt}}
	inv := mustWrap(t, inner, Config{Clock: clock, MaxAttempts: 2, RecoveryBudget: time.Minute, Breaker: b, SlowFirstByteThreshold: time.Second})
	rec := newRecorder(t, sig)
	done := start(context.Background(), inv, rec.emit)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingBreaker, 1)
	clock.Advance(testCooldown)
	sig.until(t, "retry attempt", func() bool { return inner.calls() == 2 })
	clock.Advance(time.Second)
	rec.waitPhase(t, modelexec.InvocationStatusWaitingUpstream, 1)
	c.finish(t, success(), nil)
	if res := await(t, done); res.err != nil {
		t.Fatal(res.err)
	}
	assertKinds(t, rec, "waiting-retry", "waiting-breaker", "retrying", "waiting-upstream")
	for _, s := range rec.statuses() {
		if strings.Contains(s.Summary, "SECRET") {
			t.Fatalf("status disclosed failure detail: %+v", s)
		}
	}
}
