package modelresilience

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Fixed explanations for failures the decorator synthesizes. They are
// constants so no provider detail, error text, or credential can reach them.
const (
	breakerOpenExplanation      = "local circuit breaker is open for this provider route"
	establishTimeoutExplanation = "provider did not start responding before the attempt timeout"
	idleTimeoutExplanation      = "provider stream was idle longer than the stream idle timeout"
)

// Invoker is a modelexec.Invoker decorator applying one Config's resilience
// policy to an inner Invoker. It is safe for concurrent Invoke calls, across
// sessions, and holds no per-invocation state between calls.
type Invoker struct {
	inner modelexec.Invoker
	cfg   Config
}

var _ modelexec.Invoker = (*Invoker)(nil)

// Wrap validates cfg and returns an Invoker decorating inner. Errors wrap
// ErrInvalidConfig, including for a nil inner. MaxAttempts 0 is normalized to
// 1 and a nil Rand to math/rand/v2.Float64.
//
// The returned Outcome concatenates the active usage buckets of every failed
// attempt, in attempt order, ahead of the terminal attempt's. Usage is lost
// when Invoke returns an error, namely on caller cancellation (including
// during backoff or a breaker wait) and on an unexpected inner error; when an
// invalid inner Outcome is returned verbatim; when a timed-out attempt's inner
// Invoke returned an error rather than an Outcome carrying Usage; and when
// the merged report exceeds codec limits at Interaction capture, which then
// fails closed.
func Wrap(inner modelexec.Invoker, cfg Config) (*Invoker, error) {
	if inner == nil {
		return nil, fmt.Errorf("%w: inner invoker is required", ErrInvalidConfig)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 1
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Float64
	}
	return &Invoker{inner: inner, cfg: cfg}, nil
}

// Invoke runs up to MaxAttempts attempts of req through the inner Invoker as
// one logical invocation, propagating ctx and its values to every attempt.
// A nil emit is treated as a no-op.
//
// Each attempt is first gated by the Breaker, if any, waiting out a cooldown
// or active probe within RecoveryBudget and otherwise failing fast.
// An attempt failure is retried only when its FailureMetadata is
// RetryDispositionRetryable, attempts remain, and no ContentDelta or CallDelta
// has been emitted; a UsageSnapshot alone does not prevent retry. The final
// failure is returned with its causal FailureMetadata unchanged.
//
// After each attempt its progress is fenced and its timers joined, and the
// outcome is resolved in this order:
//  1. A canceled ctx returns ctx.Err(), with breaker-neutral effect.
//  2. A valid Response (err == nil) is returned and recorded as breaker
//     success, even if a decorator timer raced with its completion, so a
//     completed response is never discarded or retried.
//  3. A decorator timeout yields a retryable, provider-unhealthy
//     InvocationFailureTimeout, whether the inner Invoker returned its
//     context's error or a Failure Outcome; active Usage from such an Outcome
//     is kept.
//  4. Any other inner error is returned unchanged without retry.
//  5. An invalid Outcome (not exactly one of Response and Failure, or invalid
//     or misplaced FailureMetadata) is returned verbatim without retry.
//  6. A Failure is recorded as breaker failure when ProviderUnhealthy, else
//     neutral, then retried or returned.
//
// Invoke joins every goroutine it starts before returning.
func (inv *Invoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	if emit == nil {
		emit = func(modelexec.Progress) {}
	}
	r := &invocation{inv: inv, emit: emit}
	return r.run(ctx, req)
}

// invocation is the state of one Invoke call, owned by its goroutine except
// for emittedSemantic, which open attempts write under their fence.
type invocation struct {
	inv  *Invoker
	emit func(modelexec.Progress)
	// emittedSemantic records any forwarded ContentDelta or CallDelta.
	emittedSemantic bool
	usage           usageAccumulator
	// windowStarted and deadline track the recovery window, which starts at
	// the first retryable failure or breaker wait when RecoveryBudget > 0.
	windowStarted bool
	deadline      time.Time
	// prior is the latest retried failure; its usage is already accumulated.
	// prior.Failure != nil iff at least one attempt has been retried.
	prior modelexec.Outcome
}

func (r *invocation) run(ctx context.Context, req modelrequest.Request) (modelexec.Outcome, error) {
	cfg := &r.inv.cfg
	for attempt := 1; ; attempt++ {
		lease, out, done, err := r.acquireBreakerLease(ctx, attempt)
		if err != nil || done {
			return out, err
		}
		if attempt > 1 {
			r.emit(newStatus(r.failureStatus(modelexec.InvocationStatusRetrying, attempt, r.prior)))
		}

		a := startAttempt(ctx, cfg, r.emit, &r.emittedSemantic, attempt)
		out, err = r.inv.inner.Invoke(a.ctx, req, a.forward)
		a.close()

		switch {
		case ctx.Err() != nil:
			lease.finish(breakerNeutral)
			return modelexec.Outcome{}, ctx.Err()
		case err == nil && out.Response != nil && validOutcome(out):
			lease.finish(breakerSuccess)
			r.usage.attach(&out, true)
			return out, nil
		case a.timedOut():
			out = timeoutOutcome(a.estTimedOut, out, err)
		case err != nil:
			lease.finish(breakerNeutral)
			return modelexec.Outcome{}, err
		case !validOutcome(out):
			lease.finish(breakerNeutral)
			return out, nil
		}

		if out.FailureMetadata != nil && out.FailureMetadata.ProviderUnhealthy {
			lease.finish(breakerFailure)
		} else {
			lease.finish(breakerNeutral)
		}
		if !r.shouldRetry(out, attempt) {
			r.usage.attach(&out, true)
			return out, nil
		}
		r.usage.add(out.Usage)
		r.prior = out
		if retry, err := r.backoff(ctx, attempt); err != nil || !retry {
			if err != nil {
				return modelexec.Outcome{}, err
			}
			return r.priorFailure(), nil
		}
	}
}

// shouldRetry reports whether a classified Failure outcome may be retried on
// another attempt.
func (r *invocation) shouldRetry(out modelexec.Outcome, attempt int) bool {
	return !r.emittedSemantic &&
		out.FailureMetadata != nil &&
		out.FailureMetadata.RetryDisposition == modelexec.RetryDispositionRetryable &&
		attempt < r.inv.cfg.MaxAttempts
}

// acquireBreakerLease obtains a breaker lease for attempt, waiting within the
// recovery budget while the breaker is open or probing. It returns done with a
// fail-fast Outcome when the wait cannot fit, and ctx.Err() when canceled.
// Leaving a breaker wait into attempt 1 emits Cleared; later attempts emit
// Retrying afterward anyway. A nil Breaker returns a nil lease, whose finish
// is a no-op.
func (r *invocation) acquireBreakerLease(ctx context.Context, attempt int) (lease *breakerLease, out modelexec.Outcome, done bool, err error) {
	cfg := &r.inv.cfg
	if err := ctx.Err(); err != nil {
		return nil, modelexec.Outcome{}, false, err
	}
	if cfg.Breaker == nil {
		return nil, modelexec.Outcome{}, false, nil
	}
	waited := false
	for {
		dec := cfg.Breaker.allow(ctx)
		if dec.lease != nil {
			if waited && attempt == 1 {
				r.emit(newStatus(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}))
			}
			return dec.lease, modelexec.Outcome{}, false, nil
		}
		now := cfg.Clock.Now()
		r.startWindow(now)
		if cfg.RecoveryBudget == 0 {
			return nil, r.breakerFailFast(dec), true, nil
		}
		remaining := max(r.deadline.Sub(now), 0)
		if remaining == 0 || (!dec.probeActive && dec.retryAfter > remaining) {
			return nil, r.breakerFailFast(dec), true, nil
		}
		until, next := r.deadline, time.Time{}
		if !dec.probeActive && dec.retryAfter > 0 {
			next = now.Add(dec.retryAfter)
			until = next
		}
		r.emit(newStatus(modelexec.InvocationStatus{
			Phase:         modelexec.InvocationStatusWaitingBreaker,
			Attempt:       attempt,
			MaxAttempts:   cfg.MaxAttempts,
			NextAttemptAt: next,
		}))
		waited = true
		if err := r.waitBreaker(ctx, until, dec.changed); err != nil {
			return nil, modelexec.Outcome{}, false, err
		}
	}
}

// waitBreaker blocks until until is reached, the breaker changes state, or ctx
// ends, returning ctx.Err() only in the last case. Its clock waiter goroutine
// is always canceled and joined before it returns.
func (r *invocation) waitBreaker(ctx context.Context, until time.Time, changed <-chan struct{}) error {
	waitCtx, cancel := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() { waited <- r.inv.cfg.Clock.Wait(waitCtx, until) }()
	select {
	case <-waited:
		cancel()
		return ctx.Err()
	case <-changed:
	case <-ctx.Done():
	}
	cancel()
	<-waited
	return ctx.Err()
}

// breakerFailFast returns the Outcome for a breaker wait that cannot fit the
// recovery budget: the latest genuine failure when an attempt already ran,
// otherwise a synthesized retryable upstream failure. The synthesized failure
// is never recorded to the Breaker and is not provider-unhealthy, so a
// short-circuit cannot prolong its own cooldown.
func (r *invocation) breakerFailFast(dec breakerDecision) modelexec.Outcome {
	if r.prior.Failure != nil {
		return r.priorFailure()
	}
	explanation := breakerOpenExplanation
	return modelexec.Outcome{
		Failure: &session.InvocationFailure{Class: session.InvocationFailureUpstream, Explanation: &explanation},
		FailureMetadata: &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionRetryable,
			RetryAfter:       dec.retryAfter,
		},
	}
}

// priorFailure returns the latest retried failure with the accumulated usage,
// which already includes its own buckets.
func (r *invocation) priorFailure() modelexec.Outcome {
	out := r.prior
	r.usage.attach(&out, false)
	return out
}

// startWindow starts the recovery window at now if a positive budget applies
// and it has not started yet.
func (r *invocation) startWindow(now time.Time) {
	if !r.windowStarted && r.inv.cfg.RecoveryBudget > 0 {
		r.deadline = now.Add(r.inv.cfg.RecoveryBudget)
		r.windowStarted = true
	}
}

// backoff waits before retrying after the failed attempt r.prior. It reports
// false without waiting when the delay, which never shrinks RetryAfter,
// cannot fit the remaining recovery budget (or, without a budget, when a
// positive RetryAfter exceeds a positive MaxBackoff or MaxBackoff is unset).
// Durations are compared before any time arithmetic, so a saturated RetryAfter
// cannot overflow. It returns ctx.Err() if canceled while waiting.
func (r *invocation) backoff(ctx context.Context, attempt int) (bool, error) {
	cfg := &r.inv.cfg
	meta := r.prior.FailureMetadata
	now := cfg.Clock.Now()
	r.startWindow(now)
	delay := jitter(backoffCeiling(cfg.BaseBackoff, cfg.MaxBackoff, attempt), cfg.Rand())
	retryAfter := meta.RetryAfter
	if cfg.RecoveryBudget > 0 {
		remaining := max(r.deadline.Sub(now), 0)
		if remaining == 0 || retryAfter > remaining || delay > remaining {
			return false, nil
		}
	} else if retryAfter > 0 && (cfg.MaxBackoff == 0 || retryAfter > cfg.MaxBackoff) {
		return false, nil
	}
	delay = max(delay, retryAfter)
	wakeAt := now.Add(delay)
	s := r.failureStatus(modelexec.InvocationStatusWaitingRetry, attempt+1, r.prior)
	s.NextAttemptAt = wakeAt
	r.emit(newStatus(s))
	if err := cfg.Clock.Wait(ctx, wakeAt); err != nil {
		return false, err
	}
	return true, nil
}

// failureStatus returns a phase status for attempt describing failure's
// classified fields; failure must carry FailureMetadata.
func (r *invocation) failureStatus(phase modelexec.InvocationStatusPhase, attempt int, failure modelexec.Outcome) modelexec.InvocationStatus {
	s := modelexec.InvocationStatus{
		Phase:         phase,
		Attempt:       attempt,
		MaxAttempts:   r.inv.cfg.MaxAttempts,
		HTTPStatus:    failure.FailureMetadata.HTTPStatus,
		TransportKind: failure.FailureMetadata.TransportKind,
	}
	if failure.Failure.Class.Valid() {
		s.FailureClass = failure.Failure.Class
	}
	return s
}

// newStatus wraps s as an emittable Progress populated with its disclosure-safe
// DefaultSummary. Cleared statuses carry no metadata, so callers pass only the
// Phase and DefaultSummary yields "".
func newStatus(s modelexec.InvocationStatus) modelexec.Progress {
	s.Summary = s.DefaultSummary()
	return modelexec.Progress{Status: &s}
}

// backoffCeiling returns base doubled for each attempt after the first,
// capped at maxBackoff (uncapped when zero) without overflowing.
func backoffCeiling(base, maxBackoff time.Duration, attempt int) time.Duration {
	if base == 0 {
		return 0
	}
	ceiling := maxBackoff
	if ceiling == 0 {
		ceiling = math.MaxInt64
	}
	shift := attempt - 1
	if shift >= 62 || base > ceiling>>shift {
		return ceiling
	}
	return base << shift
}

// jitter scales ceiling by u clamped into [0, 1), returning a delay in
// [0, ceiling].
func jitter(ceiling time.Duration, u float64) time.Duration {
	switch {
	case !(u > 0): // also catches NaN
		return 0
	case u >= 1:
		u = math.Nextafter(1, 0)
	}
	d := time.Duration(float64(ceiling) * u)
	if d < 0 || d > ceiling {
		return ceiling
	}
	return d
}

// timeoutOutcome synthesizes the retryable, provider-unhealthy timeout failure
// for an attempt a decorator timer canceled, keeping active Usage from an
// Outcome the inner Invoker returned.
func timeoutOutcome(establishment bool, inner modelexec.Outcome, err error) modelexec.Outcome {
	explanation := idleTimeoutExplanation
	if establishment {
		explanation = establishTimeoutExplanation
	}
	out := modelexec.Outcome{
		Failure: &session.InvocationFailure{Class: session.InvocationFailureTimeout, Explanation: &explanation},
		FailureMetadata: &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		},
	}
	if err == nil && inner.Usage != nil && inner.Usage.State == session.UsageReportActive {
		out.Usage = inner.Usage
	}
	return out
}

// validOutcome reports whether out carries exactly one of Response and
// Failure, with FailureMetadata only on a Failure and valid when present.
func validOutcome(out modelexec.Outcome) bool {
	if (out.Response == nil) == (out.Failure == nil) {
		return false
	}
	if out.FailureMetadata == nil {
		return true
	}
	return out.Failure != nil && out.FailureMetadata.Validate() == nil
}
