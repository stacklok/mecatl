package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// CommitRetryPolicy configures optional automatic retries on uncertain storage
// commits (session.ErrAcceptanceUnknown) inside one SessionRuntime.
//
// The zero policy disables automatic retries so uncertain commits pause
// immediately for explicit manual RetryCommit (Run.RetryCommit or
// SessionRuntime.RetryCommit). A positive BaseBackoff enables automatic
// retries on resident commits — run commits (request, outcome, tool
// invocation/disposition, and closeout) and out-of-band SessionRuntime.Commit —
// while keeping manual RetryCommit and SessionRuntime.Create strictly
// single-attempt.
//
// Retries resubmit only the existing frozen history.CommitRef proposal without
// re-authoring batches or re-invoking the model or tools. Durations are
// measured in Config.Clock's domain.
//
// Unlike modelresilience.Config, which retries model invocations that may be
// re-sent, this policy only resubmits an already-frozen storage proposal whose
// acceptance is unknown, so it has no breaker, timeouts, or RetryAfter and
// its zero value means "never retry automatically" rather than one attempt.
//
// Provisional: the field set and defaults are shaped for #3290; revisit once
// host retry UX (#2668) and real storage outage behavior tune them.
type CommitRetryPolicy struct {
	// BaseBackoff is the first retry's backoff ceiling; each later retry doubles
	// it up to MaxBackoff with full jitter in [0, ceiling). Positive BaseBackoff
	// enables automatic retries on session.ErrAcceptanceUnknown; the zero policy
	// disables automatic retry (manual pause mode).
	BaseBackoff time.Duration
	// MaxBackoff caps the backoff ceiling. Required (>= BaseBackoff) whenever
	// BaseBackoff > 0.
	MaxBackoff time.Duration
	// MaxAttempts optionally caps total storage attempts per frozen proposal,
	// including the initial uncertain attempt (and reported directly in
	// CommitStatus.MaxAttempts). Zero means unbounded until resolution, lease
	// loss, or expired Shutdown drain; when enabled, positive values must be
	// >= 2 (1 is invalid with BaseBackoff > 0). Negative is invalid.
	MaxAttempts int
	// RecoveryBudget optionally bounds elapsed time from observing the first
	// uncertain outcome of one frozen proposal (in Config.Clock's domain); each
	// distinct proposal starts a fresh budget. A backoff wait
	// that would exceed remaining budget stops retrying without sleeping. Zero
	// means unbounded; negative is invalid.
	RecoveryBudget time.Duration
	// Rand optionally supplies concurrency-safe jitter in [0, 1); nil uses
	// math/rand/v2.Float64. Out-of-range or NaN values are clamped into [0, 1).
	Rand func() float64
}

// Validate checks p without invoking Rand. It returns an error matching
// sessiongate.ErrInvalid when any duration or MaxAttempts is negative, when
// BaseBackoff is zero while any other field is non-zero, or when BaseBackoff is
// positive and MaxBackoff <= 0, BaseBackoff > MaxBackoff, or MaxAttempts == 1.
func (p CommitRetryPolicy) Validate() error {
	if p.BaseBackoff < 0 || p.MaxBackoff < 0 || p.RecoveryBudget < 0 || p.MaxAttempts < 0 {
		return fmt.Errorf("%w: commit retry policy fields must not be negative", sessiongate.ErrInvalid)
	}
	if p.BaseBackoff == 0 {
		if p.MaxBackoff != 0 || p.MaxAttempts != 0 || p.RecoveryBudget != 0 || p.Rand != nil {
			return fmt.Errorf("%w: commit retry policy requires positive BaseBackoff when any other field is set", sessiongate.ErrInvalid)
		}
		return nil
	}
	if p.MaxBackoff <= 0 {
		return fmt.Errorf("%w: commit retry policy requires positive MaxBackoff when BaseBackoff > 0", sessiongate.ErrInvalid)
	}
	if p.BaseBackoff > p.MaxBackoff {
		return fmt.Errorf("%w: commit retry policy BaseBackoff exceeds MaxBackoff", sessiongate.ErrInvalid)
	}
	if p.MaxAttempts == 1 {
		return fmt.Errorf("%w: commit retry policy MaxAttempts must be 0 or >= 2 when enabled", sessiongate.ErrInvalid)
	}
	return nil
}

// CommitStatusPhase is the closed in-memory vocabulary for ephemeral automatic
// storage-commit retry status reported through EventCommitStatus,
// SubscribeState.CommitStatus, and RunStatus.CommitStatus.
//
// The zero value is invalid and unset.
type CommitStatusPhase int

const (
	// CommitStatusCleared reports that no automatic commit retry is active. It
	// is emitted on out-of-band commits when automatic retrying stops without
	// EventCommitted (for example on cap exhaustion, non-transient error,
	// conflict, ErrAcceptedApply, lease loss, or expired Shutdown drain).
	CommitStatusCleared CommitStatusPhase = iota + 1
	// CommitStatusWaitingRetry reports that automatic commit retry is backing
	// off after an uncertain commit before the next attempt.
	CommitStatusWaitingRetry
	// CommitStatusRetrying reports that automatic commit retry is actively
	// resubmitting the frozen proposal.
	CommitStatusRetrying
)

// Valid reports whether p is a defined CommitStatusPhase value. The zero value
// is invalid.
func (p CommitStatusPhase) Valid() bool {
	switch p {
	case CommitStatusCleared, CommitStatusWaitingRetry, CommitStatusRetrying:
		return true
	}
	return false
}

// String returns a stable lowercase label, or CommitStatusPhase(n) for unknown
// or zero values.
func (p CommitStatusPhase) String() string {
	switch p {
	case CommitStatusCleared:
		return "cleared"
	case CommitStatusWaitingRetry:
		return "waiting-retry"
	case CommitStatusRetrying:
		return "retrying"
	}
	return "CommitStatusPhase(" + strconv.Itoa(int(p)) + ")"
}

// CommitStatus reports transient, display-only storage-commit retry state while
// SessionRuntime automatically retries an uncertain commit. It is never
// persisted to Session history and grants no execution or retry authority.
//
// When Phase is CommitStatusCleared, Attempt, MaxAttempts, NextAttemptAt, and
// Proposal are all zero so live subscribers and late-joining snapshots (which
// report nil CommitStatus) agree.
//
// Unlike modelexec.InvocationStatus (emitted by modelresilience for model
// invocation retries), this status describes resubmission of one frozen
// storage proposal and carries no failure class or upstream detail.
//
// Provisional: the fields are shaped for #3290's display needs; revisit once
// host retry UX (#2668) consumes them.
type CommitStatus struct {
	// Phase is the current retry phase.
	Phase CommitStatusPhase
	// Attempt is the 1-based upcoming or active storage attempt number: the
	// initial uncertain attempt is 1, so the first retry wait and attempt
	// report 2. Zero when Phase is CommitStatusCleared.
	Attempt int
	// MaxAttempts is the configured CommitRetryPolicy.MaxAttempts (0 means
	// unbounded). Zero when Phase is CommitStatusCleared.
	MaxAttempts int
	// NextAttemptAt is the scheduled wake-up instant in Config.Clock's domain
	// (UTC with monotonic reading stripped) while Phase is
	// CommitStatusWaitingRetry, and zero otherwise.
	NextAttemptAt time.Time
	// Proposal is the frozen proposal being retried, or zero when Phase is
	// CommitStatusCleared.
	Proposal history.CommitRef
}

// Clone returns a copy of s.
func (s CommitStatus) Clone() CommitStatus { return s }

// Equal reports whether s and other represent the same CommitStatus, comparing
// NextAttemptAt as an instant via time.Time.Equal and all other fields
// directly.
func (s CommitStatus) Equal(other CommitStatus) bool {
	return s.Phase == other.Phase &&
		s.Attempt == other.Attempt &&
		s.MaxAttempts == other.MaxAttempts &&
		s.NextAttemptAt.Equal(other.NextAttemptAt) &&
		s.Proposal == other.Proposal
}

// CommitStatusEvent is one ephemeral automatic storage-commit retry status
// update delivered on EventCommitStatus and snapshotted in
// SubscribeState.CommitStatus while retry trouble is active. Unread updates in
// a Subscription's contiguous tail coalesce in place into a single slot, and
// EventCommitted, EventReloaded, EventRunPaused, and EventRunEnded prune any
// unread EventCommitStatus slots.
type CommitStatusEvent struct {
	// Source attributes the retrying commit.
	Source CommitSource
	// Run is the retrying run handle when Source is CommitSourceRun, else nil.
	Run *Run
	// RunID is the accepted run when Source is CommitSourceRun, or zero before
	// the run's first request commit is accepted (and for CommitSourceOutOfBand).
	RunID session.RunID
	// RequestID is the current turn's accepted request when Source is
	// CommitSourceRun, or zero before acceptance (and for CommitSourceOutOfBand).
	RequestID session.ModelRequestID
	// Stage is the committing run stage when Source is CommitSourceRun, and
	// RunStageInitial for CommitSourceOutOfBand.
	Stage RunStage
	// Status is the transient retry status.
	Status CommitStatus
}

// --- Package-internal caller surface ---

// enabled reports whether p activates automatic commit retries.
func (p CommitRetryPolicy) enabled() bool { return p.BaseBackoff > 0 }

// clone detaches e for independent subscriber or snapshot ownership.
func (e CommitStatusEvent) clone() CommitStatusEvent {
	e.Status = e.Status.Clone()
	return e
}

// commitRetry tracks per-proposal retry state across one commit driver loop.
// Switching to a distinct frozen proposal resets attempt count and recovery
// budget so each uncertain commit receives its own full policy window. It is
// owned by the single goroutine driving that loop.
type commitRetry struct {
	// rt is the owning runtime supplying policy, clock, and status publication.
	rt *SessionRuntime
	// source and run attribute published status; run is nil out of band.
	source CommitSource
	run    *Run
	// runCtx is run's operation context (nil out of band), watched once per
	// backoff for an early wakeup when it is canceled during the wait.
	runCtx context.Context
	// manual is true while the loop resumes a manual RetryCommit of manualP:
	// that paused proposal is never retried automatically. It clears on the
	// first distinct proposal, which then retries automatically.
	manual  bool
	manualP history.CommitRef

	// proposal is the frozen proposal currently being retried, and attempt its
	// last completed storage attempt (1 for the initial uncertain one).
	proposal history.CommitRef
	attempt  int
	// deadline is proposal's RecoveryBudget end, or zero when unbounded or not
	// yet started.
	deadline time.Time
	// emitted reports whether this loop published any status for proposal, so
	// a non-accepted exit must clear it (and, out of band, emit Cleared).
	emitted bool
}

// newCommitRetry initializes per-loop retry state. When manual is true,
// manualP names the paused proposal being manually retried once; only a
// distinct subsequent proposal may enter automatic retries.
func newCommitRetry(rt *SessionRuntime, source CommitSource, run *Run, manual bool, manualP history.CommitRef) commitRetry {
	var runCtx context.Context
	if run != nil {
		runCtx = run.ctx
	}
	return commitRetry{
		rt:      rt,
		source:  source,
		run:     run,
		runCtx:  runCtx,
		manual:  manual,
		manualP: manualP,
	}
}

// waitNext decides whether to automatically retry proposal after err under
// Config.CommitRetry. When it returns true, CommitStatusRetrying has already
// been published and the caller must immediately perform the next retry
// attempt. When it returns false, the caller stops retrying and returns err.
func (c *commitRetry) waitNext(stage RunStage, proposal history.CommitRef, err error) bool {
	policy := c.rt.cfg.CommitRetry
	if !policy.enabled() || !retryableCommitError(err) {
		return false
	}
	if c.manual {
		if proposal == c.manualP {
			return false
		}
		c.manual = false
	}
	if proposal != c.proposal || c.attempt == 0 {
		c.proposal = proposal
		c.attempt = 1
		c.deadline = time.Time{}
		c.emitted = false
	}
	if c.rt.commitRetryStopped() {
		return false
	}
	if policy.MaxAttempts > 0 && c.attempt >= policy.MaxAttempts {
		return false
	}
	now := c.rt.cfg.Clock.Now()
	if c.deadline.IsZero() && policy.RecoveryBudget > 0 {
		c.deadline = now.Add(policy.RecoveryBudget)
	}
	ceiling := backoffCeiling(policy.BaseBackoff, policy.MaxBackoff, c.attempt)
	delay := jitter(ceiling, policy.sampleRand())
	if policy.RecoveryBudget > 0 {
		remaining := max(c.deadline.Sub(now), 0)
		if remaining == 0 || delay > remaining {
			return false
		}
	}
	wakeAt := now.Add(delay)
	nextAttempt := c.attempt + 1
	c.emitted = true
	c.rt.setCommitStatus(c.statusEvent(stage, CommitStatus{
		Phase:         CommitStatusWaitingRetry,
		Attempt:       nextAttempt,
		MaxAttempts:   policy.MaxAttempts,
		NextAttemptAt: wakeAt.UTC().Round(0),
		Proposal:      proposal,
	}))
	if c.rt.waitBackoff(c.runCtx, wakeAt) {
		return false
	}
	c.attempt = nextAttempt
	c.rt.setCommitStatus(c.statusEvent(stage, CommitStatus{
		Phase:       CommitStatusRetrying,
		Attempt:     c.attempt,
		MaxAttempts: policy.MaxAttempts,
		Proposal:    proposal,
	}))
	return true
}

// clearCommitStatus drops live commitStatus without emitting an event (used
// when a run commit retry exits non-accepted before a later stage or closeout).
func (r *SessionRuntime) clearCommitStatus() {
	r.mu.Lock()
	r.commitStatus = nil
	r.mu.Unlock()
}

// retryableCommitError reports whether err is a transient uncertain commit
// eligible for automatic retry. Backend integrity errors (history.ErrCorrupt)
// and payload/history limit errors (codec.ErrLimitExceeded) wrapped in
// ErrAcceptanceUnknown are non-transient and short-circuit immediately so the
// commit pauses truthfully with ErrAcceptanceUnknown.
func retryableCommitError(err error) bool {
	return errors.Is(err, session.ErrAcceptanceUnknown) &&
		!errors.Is(err, history.ErrCorrupt) &&
		!errors.Is(err, codec.ErrLimitExceeded)
}

// isPreAttemptOwnershipRefusal reports whether err is the refusal a retry
// returns before any storage attempt because Shutdown closed the gate
// (resourcegroup.ErrGroupShuttingDown) or lease ownership ended (the
// ownership context's error). Such a refusal says nothing about the frozen
// proposal, so it must never overwrite a prior uncertain outcome.
func isPreAttemptOwnershipRefusal(r *SessionRuntime, err error) bool {
	if err == nil || errors.Is(err, session.ErrAcceptanceUnknown) {
		return false
	}
	if errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		return true
	}
	lost := r.handle.Context().Err()
	return lost != nil && errors.Is(err, lost)
}

// --- File-private helpers ---

// sampleRand draws one jitter sample using p.Rand or math/rand/v2.Float64.
func (p CommitRetryPolicy) sampleRand() float64 {
	if p.Rand != nil {
		return p.Rand()
	}
	return rand.Float64() //nolint:gosec // Backoff jitter is not security-sensitive.
}

// statusEvent builds a CommitStatusEvent for c at stage; RunID and RequestID
// are populated under SessionRuntime.mu by setCommitStatus.
func (c *commitRetry) statusEvent(stage RunStage, status CommitStatus) CommitStatusEvent {
	if c.source == CommitSourceOutOfBand {
		stage = RunStageInitial
	}
	return CommitStatusEvent{
		Source: c.source,
		Run:    c.run,
		Stage:  stage,
		Status: status,
	}
}

// setCommitStatus updates live commitStatus and publishes EventCommitStatus.
func (r *SessionRuntime) setCommitStatus(ev CommitStatusEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.Source == CommitSourceRun && ev.Run != nil {
		ev.RunID = ev.Run.acceptedRunID
		ev.RequestID = ev.Run.acceptedRequestID
	}
	stored := ev.clone()
	r.commitStatus = &stored
	r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &ev})
}

// commitRetryStopped reports whether lease ownership ended or Shutdown's drain
// context expired, so no further retry wait or attempt may start.
func (r *SessionRuntime) commitRetryStopped() bool {
	if r.handle.Context().Err() != nil {
		return true
	}
	select {
	case <-r.drainStop:
		return true
	default:
		return false
	}
}

// waitBackoff waits in Config.Clock's domain until wakeAt and reports whether
// retrying must stop because group ownership ended or Shutdown's drain expired
// (drainStop), either before or during the wait. The wait derives from the
// ownership context, so ownership loss ends it directly; a watcher ends it on
// drainStop. A live -> canceled transition on runCtx or a running ->
// shutting-down transition on shutdownWake during this wait wakes Clock.Wait
// early once without stopping; if either was already active before
// waitBackoff began, it is not watched so repeated retries do not busy-loop.
// The watcher exits before waitBackoff returns.
func (r *SessionRuntime) waitBackoff(runCtx context.Context, wakeAt time.Time) (stopped bool) {
	if r.commitRetryStopped() {
		return true
	}
	var cancelCh <-chan struct{}
	if runCtx != nil && runCtx.Err() == nil {
		cancelCh = runCtx.Done()
	}
	var shutdownCh <-chan struct{}
	select {
	case <-r.shutdownWake:
	default:
		shutdownCh = r.shutdownWake
	}

	waitCtx, cancelWait := context.WithCancel(r.handle.Context())
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-r.drainStop:
		case <-cancelCh:
		case <-shutdownCh:
		case <-watchStop:
		}
		cancelWait()
	}()

	_ = r.cfg.Clock.Wait(waitCtx, wakeAt)
	close(watchStop)
	<-watchDone
	return r.commitRetryStopped()
}

// backoffCeiling returns base doubled for each attempt after the first, capped
// at maxBackoff (uncapped when non-positive) without signed overflow.
func backoffCeiling(base, maxBackoff time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	ceiling := maxBackoff
	if ceiling <= 0 {
		ceiling = math.MaxInt64
	}
	shift := attempt - 1
	if shift <= 0 {
		return min(base, ceiling)
	}
	if shift >= 62 || base > ceiling>>shift {
		return ceiling
	}
	return base << shift
}

// jitter scales ceiling by u clamped into [0, 1), returning a delay in
// [0, ceiling].
func jitter(ceiling time.Duration, u float64) time.Duration {
	switch {
	case ceiling <= 0 || !(u > 0): // also catches NaN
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
