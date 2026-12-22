package modelresilience

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// BreakerConfig fixes Breaker policy; there are no defaults. NewBreaker copies
// it.
type BreakerConfig struct {
	// Threshold is the number of consecutive provider-unhealthy failures, while
	// the breaker is closed, that trip it open. It must be at least 1.
	Threshold int
	// Cooldown is the positive time the breaker stays open before admitting one
	// half-open probe attempt.
	Cooldown time.Duration
	// Clock is required and measures Cooldown. A Breaker paired with a wrapped
	// Invoker must share that Invoker's clock domain.
	Clock Clock
}

// Validate returns an error wrapping ErrInvalidConfig unless Threshold is at
// least 1, Cooldown is positive, and Clock is set.
func (c BreakerConfig) Validate() error {
	switch {
	case c.Threshold < 1:
		return fmt.Errorf("%w: breaker threshold %d must be at least 1", ErrInvalidConfig, c.Threshold)
	case c.Cooldown <= 0:
		return fmt.Errorf("%w: breaker cooldown %v must be positive", ErrInvalidConfig, c.Cooldown)
	case c.Clock == nil:
		return fmt.Errorf("%w: breaker clock is required", ErrInvalidConfig)
	}
	return nil
}

// Breaker is a circuit breaker shared concurrently by wrapped Invokers
// targeting the same provider or route. The zero value is not usable; create
// one with NewBreaker.
//
// In-flight attempts started before a state transition cannot extend a later
// cooldown or close the breaker early.
type Breaker struct {
	threshold int
	cooldown  time.Duration
	clock     Clock

	mu                  sync.Mutex
	state               breakerState
	consecutiveFailures int
	// openUntil is meaningful only while open or half-open.
	openUntil time.Time
	// generation advances on every state transition (not closed-state failure
	// counts). Leases stamp their issue generation and are ignored once it
	// moves on, so pre-trip attempts cannot extend cooldown or close early.
	generation uint64
	// changed is closed and replaced on every state transition so waiters wake
	// without polling.
	changed chan struct{}
}

// NewBreaker validates cfg and returns a closed Breaker. Errors wrap
// ErrInvalidConfig.
func NewBreaker(cfg BreakerConfig) (*Breaker, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Breaker{
		threshold: cfg.Threshold,
		cooldown:  cfg.Cooldown,
		clock:     cfg.Clock,
		changed:   make(chan struct{}),
	}, nil
}

// --- Package-internal caller surface (used by Invoker) ---
//
// Invoker interacts with Breaker exclusively through allow, breakerDecision,
// (*breakerLease).finish, and breakerOutcome.

// breakerOutcome classifies a finished attempt for (*breakerLease).finish.
type breakerOutcome uint8

const (
	// breakerNeutral is an outcome that says nothing about provider health, such
	// as cancellation or a permanent request error. It neither counts nor resets
	// closed-state failures and releases a probe without a new cooldown.
	breakerNeutral breakerOutcome = iota
	// breakerSuccess resets failures and closes the breaker.
	breakerSuccess
	// breakerFailure is a provider-unhealthy failure. It counts toward Threshold
	// while closed and reopens the breaker for a fresh Cooldown after a probe.
	breakerFailure
)

// breakerDecision is the one-shot allow/reject result of (*Breaker).allow.
// Exactly one of these holds:
//   - lease is non-nil: the attempt may proceed and must call lease.finish.
//   - probeActive is true: another attempt is probing; wait on changed.
//   - otherwise the breaker is open: wait retryAfter (positive) or on changed.
//
// changed is the broadcast channel current at decision time; it is closed on
// the next state transition.
type breakerDecision struct {
	lease       *breakerLease
	retryAfter  time.Duration
	probeActive bool
	changed     <-chan struct{}
}

// allow decides whether one attempt may proceed now. A closed breaker allows
// every attempt. An open breaker whose cooldown has elapsed moves to half-open
// and issues exactly one probe lease; the probe lease is released neutrally as
// soon as ctx is canceled, even before finish is called, so a canceled probe
// never blocks other callers. allow never blocks.
func (b *Breaker) allow(ctx context.Context) breakerDecision {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerClosed:
		return breakerDecision{lease: &breakerLease{b: b, generation: b.generation}, changed: b.changed}
	case breakerHalfOpen:
		return breakerDecision{probeActive: true, changed: b.changed}
	}
	if now := b.clock.Now(); now.Before(b.openUntil) {
		return breakerDecision{retryAfter: b.openUntil.Sub(now), changed: b.changed}
	}
	b.state = breakerHalfOpen
	b.transitionLocked()
	l := &breakerLease{b: b, generation: b.generation, probe: true, cbDone: make(chan struct{})}
	// The callback blocks on b.mu until allow returns; it never waits on
	// anything else, so finish can safely wait for it.
	l.stop = context.AfterFunc(ctx, func() {
		defer close(l.cbDone)
		l.complete(breakerNeutral)
	})
	return breakerDecision{lease: l, changed: b.changed}
}

// breakerLease tracks one allowed attempt so its outcome can be reported back
// to the Breaker. The caller must call finish once the attempt's outcome is
// known; extra calls are no-ops. Only the first completion, from finish or
// probe cancellation, is recorded.
type breakerLease struct {
	b          *Breaker
	generation uint64
	probe      bool
	// stop and cbDone are set only for probes: stop unregisters the
	// cancellation callback and cbDone closes when that callback returns.
	stop     func() bool
	cbDone   chan struct{}
	stopOnce sync.Once
	// done is guarded by b.mu.
	done bool
}

// finish records outcome unless the lease already completed. For a probe it
// first unregisters the cancellation callback, waiting for it if it already
// started, so no callback outlives finish. finish must not be called with b.mu
// held. A nil lease (when Config.Breaker is nil) finishes as a no-op.
func (l *breakerLease) finish(outcome breakerOutcome) {
	if l == nil {
		return
	}
	if l.stop != nil {
		l.stopOnce.Do(func() {
			if !l.stop() {
				<-l.cbDone
			}
		})
	}
	l.complete(outcome)
}

// --- Breaker state-machine internals (private to breaker.go) ---

// breakerState is the Breaker's closed, open, or half-open state.
type breakerState uint8

const (
	// breakerClosed allows every attempt and counts consecutive failures.
	breakerClosed breakerState = iota
	// breakerOpen rejects attempts until openUntil, then allows one probe. A
	// released probe returns the breaker here with openUntil already elapsed, so
	// the next allow call probes immediately.
	breakerOpen
	// breakerHalfOpen has exactly one probe in flight and rejects other attempts
	// until that probe finishes.
	breakerHalfOpen
)

// transitionLocked advances the generation and wakes waiters. b.mu must be
// held.
func (b *Breaker) transitionLocked() {
	b.generation++
	close(b.changed)
	b.changed = make(chan struct{})
}

// recordLocked applies outcome for lease l if l is still current. b.mu must be
// held.
func (b *Breaker) recordLocked(l *breakerLease, outcome breakerOutcome) {
	if l.generation != b.generation {
		return
	}
	if l.probe {
		// Generation matches, so the breaker is still half-open with l probing.
		switch outcome {
		case breakerSuccess:
			b.state = breakerClosed
			b.consecutiveFailures = 0
			b.openUntil = time.Time{}
		case breakerFailure:
			b.state = breakerOpen
			b.openUntil = b.clock.Now().Add(b.cooldown)
		default:
			// Keep the elapsed openUntil so the next caller probes immediately.
			b.state = breakerOpen
		}
		b.transitionLocked()
		return
	}
	switch outcome {
	case breakerSuccess:
		b.consecutiveFailures = 0
	case breakerFailure:
		b.consecutiveFailures++
		if b.consecutiveFailures >= b.threshold {
			b.state = breakerOpen
			b.openUntil = b.clock.Now().Add(b.cooldown)
			b.transitionLocked()
		}
	}
}

// complete records outcome once.
func (l *breakerLease) complete(outcome breakerOutcome) {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	if l.done {
		return
	}
	l.done = true
	l.b.recordLocked(l, outcome)
}
