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
// invocation/disposition, and closeout), out-of-band SessionRuntime.Commit,
// and SessionRuntime.CloseInterruptedRun — while keeping manual RetryCommit and
// SessionRuntime.Create strictly single-attempt.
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
	// is emitted on out-of-band Commit and CloseInterruptedRun when automatic
	// retrying stops without EventCommitted (for example on cap exhaustion,
	// non-transient error, conflict, ErrAcceptedApply, lease loss, or expired
	// Shutdown drain).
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
	// RunID is the accepted run when Source is CommitSourceRun (or zero before
	// the run's first request commit is accepted), the recovered foreign run
	// when Source is CommitSourceRecovery, and zero for CommitSourceOutOfBand.
	RunID session.RunID
	// RequestID is the current turn's accepted request when Source is
	// CommitSourceRun (or zero before acceptance), and zero for
	// CommitSourceOutOfBand and CommitSourceRecovery.
	RequestID session.ModelRequestID
	// Stage is the committing run stage when Source is CommitSourceRun, and
	// RunStageInitial for CommitSourceOutOfBand and CommitSourceRecovery.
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

// commitOpGate returns the sessiongate.Access used by a modeCommit operation
// (out-of-band Commit or CloseInterruptedRun). When Config.CommitRetry is
// disabled it returns the raw gate directly; otherwise it wraps r.gate so
// Commit retries uncertain outcomes automatically while Retry stays strictly
// single-attempt.
func (r *SessionRuntime) commitOpGate(op *commitOp) sessiongate.Access {
	if !r.cfg.CommitRetry.enabled() {
		return r.gate
	}
	return &retryingGate{
		base:         r.gate,
		policy:       r.cfg.CommitRetry,
		clock:        r.cfg.Clock,
		ownerCtx:     r.handle.Context(),
		drainStop:    r.drainStop,
		shutdownWake: r.shutdownWake,
		onStatus: func(status CommitStatus) {
			r.setCommitOpStatus(op, status)
		},
	}
}

// runGate returns the sessiongate.Access owned by one Run launch. When
// Config.CommitRetry is disabled it returns the raw gate directly; otherwise
// it wraps r.gate so every run Commit (request, outcome, tool invocation or
// disposition, and closeout) retries uncertain outcomes automatically while
// Retry (used by manual Run.RetryCommit) stays strictly single-attempt.
func (r *SessionRuntime) runGate(run *Run) sessiongate.Access {
	if !r.cfg.CommitRetry.enabled() {
		return r.gate
	}
	return &retryingGate{
		base:         r.gate,
		policy:       r.cfg.CommitRetry,
		clock:        r.cfg.Clock,
		ownerCtx:     r.handle.Context(),
		drainStop:    r.drainStop,
		shutdownWake: r.shutdownWake,
		runCtx:       run.ctx,
		onStatus: func(status CommitStatus) {
			r.setRunCommitStatus(run, status)
		},
		onNonAcceptedClear: func(err error) {
			if !errors.Is(err, session.ErrAcceptanceUnknown) {
				r.clearCommitStatus()
			}
		},
	}
}

// --- File-private retryingGate decorator and helpers ---

// retryingGate is a self-contained sessiongate.Access decorator that
// automatically retries transient session.ErrAcceptanceUnknown outcomes from
// Commit by resubmitting the frozen pending batch through base.Retry under
// policy and clock, without re-invoking the authoring callback. Snapshot,
// Admit, and Retry delegate directly to base so manual Retry stays strictly
// single-attempt.
//
// It holds only narrow dependencies (no *SessionRuntime pointer) so it can be
// reasoned about and unit-tested independently of SessionRuntime internals.
type retryingGate struct {
	base   sessiongate.Access
	policy CommitRetryPolicy
	clock  resourcegroup.Clock
	// ownerCtx (lease ownership) and drainStop (expired Shutdown drain) abort
	// backoff immediately and prevent starting further retry attempts.
	ownerCtx  context.Context
	drainStop <-chan struct{}
	// shutdownWake (Shutdown start) and optional runCtx (Run.Cancel) each wake
	// an active backoff early at most once on a live -> signaled transition.
	shutdownWake <-chan struct{}
	runCtx       context.Context
	// onStatus publishes WaitingRetry and Retrying updates; optional.
	onStatus func(CommitStatus)
	// onNonAcceptedClear is called when Commit emitted status during retries
	// and exits without local acceptance (including ErrAcceptedApply); optional.
	onNonAcceptedClear func(err error)
}

var _ sessiongate.Access = (*retryingGate)(nil)

func (g *retryingGate) Snapshot() (session.Snapshot, error) {
	return g.base.Snapshot()
}

func (g *retryingGate) Admit(opCtx context.Context) (*sessiongate.Admission, error) {
	return g.base.Admit(opCtx)
}

func (g *retryingGate) Retry() (session.CommitResult, error) {
	return g.base.Retry()
}

// Commit invokes base.Commit(author) once and, when policy is enabled and the
// outcome is a retryable session.ErrAcceptanceUnknown, loops base.Retry() with
// backoff, wakeups, and status publication until the frozen batch resolves,
// stops on policy caps or non-transient errors, or aborts on ownership loss or
// expired Shutdown drain. A pre-attempt ownership/shutdown refusal on base.Retry
// (zero Proposal, non-ErrAcceptanceUnknown) never overwrites the prior
// uncertain outcome.
func (g *retryingGate) Commit(author func(*session.SessionCommit) error) (session.CommitResult, error) {
	res, err := g.base.Commit(author)
	if !g.policy.enabled() || !retryableCommitError(err) {
		return res, err
	}
	proposal := res.Proposal
	attempt := 1
	var deadline time.Time
	emitted := false
	for retryableCommitError(err) {
		wakeAt, ok := g.nextWakeAt(attempt, &deadline)
		if !ok {
			break
		}
		nextAttempt := attempt + 1
		emitted = true
		g.emitStatus(CommitStatus{
			Phase:         CommitStatusWaitingRetry,
			Attempt:       nextAttempt,
			MaxAttempts:   g.policy.MaxAttempts,
			NextAttemptAt: wakeAt.UTC().Round(0),
			Proposal:      proposal,
		})
		if g.waitBackoff(wakeAt) {
			break
		}
		attempt = nextAttempt
		g.emitStatus(CommitStatus{
			Phase:       CommitStatusRetrying,
			Attempt:     attempt,
			MaxAttempts: g.policy.MaxAttempts,
			Proposal:    proposal,
		})
		nextRes, nextErr := g.base.Retry()
		if nextRes.Proposal == (history.CommitRef{}) && !errors.Is(nextErr, session.ErrAcceptanceUnknown) {
			// Refused before any storage attempt (Shutdown or ownership loss):
			// keep the prior uncertain outcome and frozen proposal.
			break
		}
		res, err = nextRes, nextErr
		if res.Proposal != (history.CommitRef{}) {
			proposal = res.Proposal
		}
	}
	if emitted && (!res.Accepted || err != nil) && g.onNonAcceptedClear != nil {
		g.onNonAcceptedClear(err)
	}
	return res, err
}

// nextWakeAt checks stop conditions and policy caps, returning the next wake
// instant or false when automatic retrying must stop.
func (g *retryingGate) nextWakeAt(attempt int, deadline *time.Time) (time.Time, bool) {
	if g.stopped() || (g.policy.MaxAttempts > 0 && attempt >= g.policy.MaxAttempts) {
		return time.Time{}, false
	}
	now := g.clock.Now()
	if deadline.IsZero() && g.policy.RecoveryBudget > 0 {
		*deadline = now.Add(g.policy.RecoveryBudget)
	}
	ceiling := backoffCeiling(g.policy.BaseBackoff, g.policy.MaxBackoff, attempt)
	delay := jitter(ceiling, g.policy.sampleRand())
	if g.policy.RecoveryBudget > 0 {
		remaining := max(deadline.Sub(now), 0)
		if remaining == 0 || delay > remaining {
			return time.Time{}, false
		}
	}
	return now.Add(delay), true
}

func (g *retryingGate) emitStatus(status CommitStatus) {
	if g.onStatus != nil {
		g.onStatus(status)
	}
}

// stopped reports whether lease ownership ended or Shutdown's drain context
// expired, so no further retry wait or attempt may start.
func (g *retryingGate) stopped() bool {
	if g.ownerCtx != nil && g.ownerCtx.Err() != nil {
		return true
	}
	select {
	case <-g.drainStop:
		return true
	default:
		return false
	}
}

// waitBackoff waits in g.clock's domain until wakeAt and reports whether
// retrying must stop because group ownership ended or Shutdown's drain expired
// (drainStop), either before or during the wait. The wait derives from
// ownerCtx, so ownership loss ends it directly; a watcher ends it on drainStop.
// A live -> canceled transition on runCtx or a running -> shutting-down
// transition on shutdownWake during this wait wakes Clock.Wait early once
// without stopping; if either was already active before waitBackoff began, it
// is not watched so repeated retries do not busy-loop. The watcher exits before
// waitBackoff returns.
func (g *retryingGate) waitBackoff(wakeAt time.Time) (stopped bool) {
	if g.stopped() {
		return true
	}
	var cancelCh <-chan struct{}
	if g.runCtx != nil && g.runCtx.Err() == nil {
		cancelCh = g.runCtx.Done()
	}
	var shutdownCh <-chan struct{}
	if g.shutdownWake != nil {
		select {
		case <-g.shutdownWake:
		default:
			shutdownCh = g.shutdownWake
		}
	}

	parent := g.ownerCtx
	if parent == nil {
		parent = context.Background()
	}
	waitCtx, cancelWait := context.WithCancel(parent)
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-g.drainStop:
		case <-cancelCh:
		case <-shutdownCh:
		case <-watchStop:
		}
		cancelWait()
	}()

	_ = g.clock.Wait(waitCtx, wakeAt)
	close(watchStop)
	<-watchDone
	return g.stopped()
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

// sampleRand draws one jitter sample using p.Rand or math/rand/v2.Float64.
func (p CommitRetryPolicy) sampleRand() float64 {
	if p.Rand != nil {
		return p.Rand()
	}
	return rand.Float64() //nolint:gosec // Backoff jitter is not security-sensitive.
}

// setCommitOpStatus records live commitStatus for a modeCommit operation
// (out-of-band Commit or CloseInterruptedRun) and publishes EventCommitStatus
// to subscribers.
func (r *SessionRuntime) setCommitOpStatus(op *commitOp, status CommitStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := CommitStatusEvent{
		Source: op.source,
		RunID:  op.runID,
		Stage:  RunStageInitial,
		Status: status,
	}
	stored := ev.clone()
	r.commitStatus = &stored
	r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &ev})
}

// setRunCommitStatus records live commitStatus for run at its current stage
// and publishes EventCommitStatus to subscribers.
func (r *SessionRuntime) setRunCommitStatus(run *Run, status CommitStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := CommitStatusEvent{
		Source:    CommitSourceRun,
		Run:       run,
		RunID:     run.acceptedRunID,
		RequestID: run.acceptedRequestID,
		Stage:     run.liveStage,
		Status:    status,
	}
	stored := ev.clone()
	r.commitStatus = &stored
	r.publishCommitStatusLocked(Event{Kind: EventCommitStatus, CommitStatus: &ev})
}

// clearCommitStatus drops live commitStatus without emitting an event (used
// when a run commit retry exits non-accepted before a later stage or closeout).
func (r *SessionRuntime) clearCommitStatus() {
	r.mu.Lock()
	r.commitStatus = nil
	r.mu.Unlock()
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
