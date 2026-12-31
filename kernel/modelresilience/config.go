package modelresilience

import (
	"fmt"
	"time"
)

// Config fixes the resilience policy of one wrapped Invoker. Wrap copies it;
// durations are measured in Clock's domain. A zero duration disables the bound
// or timer it configures.
//
// Provisional: the Config defaults (MaxAttempts 0->1, full-jitter backoff,
// zero-budget breaker fail-fast, and separate establishment vs stream-idle
// bounds) are shaped for #3386; revisit once host retry UX (#2668) and live
// provider workloads tune them.
type Config struct {
	// Clock is required and drives every backoff, wait, and timer. A paired
	// Breaker must share its clock domain.
	Clock Clock
	// MaxAttempts caps provider attempts per Invoke, including the first. Zero
	// means 1; negative is invalid. With 1, the Breaker, timeouts, and
	// slow-upstream status still apply but nothing is retried, which suits
	// deployments behind an already-retrying gateway.
	MaxAttempts int
	// RecoveryBudget bounds the recovery window, which starts at the first
	// retryable failure or breaker wait. A retry or breaker wait that cannot
	// finish within the remaining budget fails fast instead of waiting. Zero
	// means no window cap, but then a breaker wait always fails fast and a
	// positive RetryAfter fails fast unless MaxBackoff is positive and at least
	// RetryAfter.
	RecoveryBudget time.Duration
	// BaseBackoff is the first retry's backoff ceiling; each later retry
	// doubles it up to MaxBackoff. The delay is drawn with full jitter in
	// [0, ceiling) and never shrinks a failure's RetryAfter.
	BaseBackoff time.Duration
	// MaxBackoff caps the backoff ceiling; zero leaves it uncapped. When both
	// are positive, BaseBackoff must not exceed MaxBackoff.
	MaxBackoff time.Duration
	// PerAttemptTimeout bounds attempt establishment only: it starts with the
	// attempt and stops at its first ContentDelta, CallDelta, or UsageSnapshot,
	// so it never cancels an active stream. Expiry cancels the attempt and
	// yields a retryable, provider-unhealthy timeout failure.
	PerAttemptTimeout time.Duration
	// StreamIdleTimeout bounds silence after the attempt's first ContentDelta,
	// CallDelta, or UsageSnapshot and restarts on each later one. Expiry
	// cancels the attempt like PerAttemptTimeout; a stream that already emitted
	// output is not retried.
	StreamIdleTimeout time.Duration
	// SlowFirstByteThreshold reports InvocationStatusWaitingUpstream when an
	// attempt emits no ContentDelta, CallDelta, or UsageSnapshot in time. It
	// never cancels.
	SlowFirstByteThreshold time.Duration
	// SilentStallThreshold reports InvocationStatusWaitingUpstream when
	// silence follows an attempt's ContentDelta, CallDelta, or UsageSnapshot,
	// restarting on each one. It never cancels.
	SilentStallThreshold time.Duration
	// Breaker optionally gates every attempt. Nil disables circuit breaking.
	// One Breaker may be shared by every Invoker targeting the same provider
	// or route.
	Breaker *Breaker
	// Rand optionally supplies concurrency-safe jitter in [0, 1); nil uses
	// math/rand/v2.Float64. Out-of-range results are clamped into [0, 1).
	Rand func() float64
}

// Validate returns an error wrapping ErrInvalidConfig when Clock is missing,
// MaxAttempts or any duration is negative, or a positive BaseBackoff exceeds a
// positive MaxBackoff.
func (c Config) Validate() error {
	if c.Clock == nil {
		return fmt.Errorf("%w: clock is required", ErrInvalidConfig)
	}
	if c.MaxAttempts < 0 {
		return fmt.Errorf("%w: max attempts %d must not be negative", ErrInvalidConfig, c.MaxAttempts)
	}
	for _, d := range []struct {
		name  string
		value time.Duration
	}{
		{"recovery budget", c.RecoveryBudget},
		{"base backoff", c.BaseBackoff},
		{"max backoff", c.MaxBackoff},
		{"per-attempt timeout", c.PerAttemptTimeout},
		{"stream idle timeout", c.StreamIdleTimeout},
		{"slow first byte threshold", c.SlowFirstByteThreshold},
		{"silent stall threshold", c.SilentStallThreshold},
	} {
		if d.value < 0 {
			return fmt.Errorf("%w: %s %v must not be negative", ErrInvalidConfig, d.name, d.value)
		}
	}
	if c.BaseBackoff > 0 && c.MaxBackoff > 0 && c.BaseBackoff > c.MaxBackoff {
		return fmt.Errorf("%w: base backoff %v exceeds max backoff %v", ErrInvalidConfig, c.BaseBackoff, c.MaxBackoff)
	}
	return nil
}
