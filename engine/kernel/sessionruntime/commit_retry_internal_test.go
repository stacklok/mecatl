package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestBackoffCeiling(t *testing.T) {
	for _, tc := range []struct {
		name              string
		base, max, expect time.Duration
		attempt           int
	}{
		{"zero base", 0, time.Second, 0, 1},
		{"negative base", -time.Second, time.Second, 0, 1},
		{"attempt 1", 100 * time.Millisecond, time.Second, 100 * time.Millisecond, 1},
		{"attempt 2", 100 * time.Millisecond, time.Second, 200 * time.Millisecond, 2},
		{"attempt 3", 100 * time.Millisecond, time.Second, 400 * time.Millisecond, 3},
		{"attempt 4", 100 * time.Millisecond, time.Second, 800 * time.Millisecond, 4},
		{"capped at max", 100 * time.Millisecond, time.Second, time.Second, 5},
		{"huge attempt capped", 100 * time.Millisecond, time.Second, time.Second, 1000},
		{"huge attempt uncapped saturates", time.Second, 0, math.MaxInt64, 100},
		{"base exceeds max", 2 * time.Second, time.Second, time.Second, 1},
		{"attempt <= 0", 100 * time.Millisecond, time.Second, 100 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := backoffCeiling(tc.base, tc.max, tc.attempt); got != tc.expect {
				t.Fatalf("backoffCeiling(%v, %v, %d) = %v; want %v", tc.base, tc.max, tc.attempt, got, tc.expect)
			}
		})
	}
}

func TestJitter(t *testing.T) {
	const ceiling = time.Second
	for _, tc := range []struct {
		name    string
		ceiling time.Duration
		u       float64
		wantMin time.Duration
		wantMax time.Duration
	}{
		{"zero ceiling", 0, 0.5, 0, 0},
		{"negative ceiling", -time.Second, 0.5, 0, 0},
		{"zero u", ceiling, 0, 0, 0},
		{"negative u", ceiling, -0.5, 0, 0},
		{"NaN u", ceiling, math.NaN(), 0, 0},
		{"half u", ceiling, 0.5, 500 * time.Millisecond, 500 * time.Millisecond},
		{"one clamped below ceiling", ceiling, 1.0, ceiling - time.Millisecond, ceiling},
		{"above one clamped", ceiling, 42.0, ceiling - time.Millisecond, ceiling},
		{"pos inf clamped", ceiling, math.Inf(1), ceiling - time.Millisecond, ceiling},
		{"neg inf zero", ceiling, math.Inf(-1), 0, 0},
		{"max int64 ceiling at 1.0 stays non-negative", math.MaxInt64, 1.0, 0, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := jitter(tc.ceiling, tc.u)
			if got < tc.wantMin || got > tc.wantMax {
				t.Fatalf("jitter(%v, %v) = %v; want in [%v, %v]", tc.ceiling, tc.u, got, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestRetryableCommitError(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"nil":                 {nil, false},
		"conflict":            {session.ErrConflict, false},
		"retry expired":       {session.ErrRetryExpired, false},
		"accepted apply":      {session.ErrAcceptedApply, false},
		"reload required":     {session.ErrReloadRequired, false},
		"acceptance unknown":  {session.ErrAcceptanceUnknown, true},
		"wrapped unknown":     {fmt.Errorf("%w: transient io", session.ErrAcceptanceUnknown), true},
		"corrupt unknown":     {errors.Join(session.ErrAcceptanceUnknown, history.ErrCorrupt), false},
		"limit unknown":       {errors.Join(session.ErrAcceptanceUnknown, codec.ErrLimitExceeded), false},
		"bare corrupt":        {history.ErrCorrupt, false},
		"bare limit exceeded": {codec.ErrLimitExceeded, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := retryableCommitError(tc.err); got != tc.want {
				t.Fatalf("retryableCommitError(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

// zeroDelayRetry is an enabled policy whose zero jitter lets frozenClock.Wait
// return immediately.
var zeroDelayRetry = CommitRetryPolicy{
	BaseBackoff: time.Millisecond,
	MaxBackoff:  time.Second,
	Rand:        func() float64 { return 0 },
}

// fakeAccess is a minimal sessiongate.Access double for isolated unit tests of
// retryingGate without a full SessionRuntime or storage stack.
type fakeAccess struct {
	commitFn func(func(*session.SessionCommit) error) (session.CommitResult, error)
	retryFn  func() (session.CommitResult, error)
}

func (*fakeAccess) Snapshot() (session.Snapshot, error) { return session.Snapshot{}, nil }
func (*fakeAccess) Admit(context.Context) (*sessiongate.Admission, error) {
	return nil, sessiongate.ErrInvalid
}
func (f *fakeAccess) Commit(author func(*session.SessionCommit) error) (session.CommitResult, error) {
	return f.commitFn(author)
}
func (f *fakeAccess) Retry() (session.CommitResult, error) { return f.retryFn() }

// TestRetryingGateKeepsUncertainOnPreAttemptRefusal verifies that when
// base.Retry returns a pre-attempt refusal (zero Proposal, non-uncertain error
// such as Shutdown closing the gate between backoff and retry), retryingGate
// preserves the prior uncertain outcome and frozen proposal, and Retry() itself
// stays strictly single-attempt.
func TestRetryingGateKeepsUncertainOnPreAttemptRefusal(t *testing.T) {
	prop := history.CommitRef{Sequence: 4}
	var authorCalls, retries int
	var phases []CommitStatusPhase
	var cleared bool

	g := &retryingGate{
		base: &fakeAccess{
			commitFn: func(author func(*session.SessionCommit) error) (session.CommitResult, error) {
				authorCalls++
				if author != nil {
					_ = author(nil)
				}
				return session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown
			},
			retryFn: func() (session.CommitResult, error) {
				retries++
				return session.CommitResult{}, resourcegroup.ErrGroupShuttingDown
			},
		},
		policy:       zeroDelayRetry,
		clock:        frozenClock{now: time.Unix(1_000_000, 0)},
		ownerCtx:     context.Background(),
		drainStop:    make(chan struct{}),
		shutdownWake: make(chan struct{}),
		onStatus: func(s CommitStatus) {
			phases = append(phases, s.Phase)
		},
		onNonAcceptedClear: func(err error) {
			cleared = !errors.Is(err, session.ErrAcceptanceUnknown)
		},
	}

	res, err := g.Commit(nil)
	if authorCalls != 1 || retries != 1 {
		t.Fatalf("authorCalls = %d, retries = %d; want 1, 1", authorCalls, retries)
	}
	if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Proposal != prop {
		t.Fatalf("Commit() = %+v, %v; want frozen proposal %v with ErrAcceptanceUnknown", res, err, prop)
	}
	if len(phases) != 2 || phases[0] != CommitStatusWaitingRetry || phases[1] != CommitStatusRetrying {
		t.Fatalf("phases = %v; want [waiting-retry retrying]", phases)
	}
	if cleared {
		t.Fatalf("onNonAcceptedClear treated ErrAcceptanceUnknown as non-uncertain")
	}

	// Direct Retry() delegates strictly once without invoking retry policy.
	if _, err := g.Retry(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Retry() = %v; want ErrGroupShuttingDown", err)
	}
	if retries != 2 {
		t.Fatalf("retries after direct Retry() = %d; want 2", retries)
	}
}

// TestFinishCommitKeepsUncertainOnPreAttemptRefusal verifies that an
// out-of-band Commit whose retryingGate hits a pre-attempt refusal leaves
// modeCommit paused with the frozen proposal and clears live commitStatus.
func TestFinishCommitKeepsUncertainOnPreAttemptRefusal(t *testing.T) {
	r := liveRuntime(t)
	r.shutdownWake = make(chan struct{})
	r.drainStop = make(chan struct{})
	r.cfg.Clock = frozenClock{now: time.Unix(1_000_000, 0)}
	r.cfg.CommitRetry = zeroDelayRetry

	r.mu.Lock()
	op := r.startCommitLocked(CommitSourceOutOfBand, session.RunID{})
	r.mu.Unlock()
	prop := history.CommitRef{Sequence: 4}
	var retries int
	dg := &retryingGate{
		base: &fakeAccess{
			commitFn: func(func(*session.SessionCommit) error) (session.CommitResult, error) {
				return session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown
			},
			retryFn: func() (session.CommitResult, error) {
				retries++
				return session.CommitResult{}, resourcegroup.ErrGroupShuttingDown
			},
		},
		policy:       r.cfg.CommitRetry,
		clock:        r.cfg.Clock,
		ownerCtx:     r.handle.Context(),
		drainStop:    r.drainStop,
		shutdownWake: r.shutdownWake,
		onStatus: func(status CommitStatus) {
			r.setCommitOpStatus(op, status)
		},
	}
	r.finishCommit(op, func() (session.CommitResult, error) { return dg.Commit(nil) })
	if retries != 1 {
		t.Fatalf("retries = %d; want 1", retries)
	}
	if !errors.Is(op.err, session.ErrAcceptanceUnknown) || op.res.Proposal != prop {
		t.Fatalf("op = %+v, %v; want frozen proposal %v with ErrAcceptanceUnknown", op.res, op.err, prop)
	}
	r.mu.Lock()
	mode, status := r.mode, r.commitStatus
	r.mu.Unlock()
	if mode != modeCommit || status != nil {
		t.Fatalf("mode = %v, commitStatus = %+v; want paused modeCommit with nil status", mode, status)
	}
}

// TestFinishCommitClearsStatusOnErrAcceptedApply verifies that when an
// out-of-band retry exits with session.ErrAcceptedApply (where res.Accepted is
// true but OnCommit did NOT run), live commitStatus clears and subscribers
// receive CommitStatusCleared with zero metadata.
func TestFinishCommitClearsStatusOnErrAcceptedApply(t *testing.T) {
	r := liveRuntime(t)
	r.shutdownWake = make(chan struct{})
	r.drainStop = make(chan struct{})
	r.cfg.Clock = frozenClock{now: time.Unix(1_000_000, 0)}
	r.cfg.CommitRetry = zeroDelayRetry
	_, sub, err := r.Subscribe(SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	r.mu.Lock()
	op := r.startCommitLocked(CommitSourceOutOfBand, session.RunID{})
	r.mu.Unlock()
	prop := history.CommitRef{Sequence: 4}
	dg := &retryingGate{
		base: &fakeAccess{
			commitFn: func(func(*session.SessionCommit) error) (session.CommitResult, error) {
				return session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown
			},
			retryFn: func() (session.CommitResult, error) {
				return session.CommitResult{Proposal: prop, Accepted: true, Head: prop, ReloadRequired: true}, session.ErrAcceptedApply
			},
		},
		policy:       r.cfg.CommitRetry,
		clock:        r.cfg.Clock,
		ownerCtx:     r.handle.Context(),
		drainStop:    r.drainStop,
		shutdownWake: r.shutdownWake,
		onStatus: func(status CommitStatus) {
			r.setCommitOpStatus(op, status)
		},
	}
	r.finishCommit(op, func() (session.CommitResult, error) { return dg.Commit(nil) })
	if !errors.Is(op.err, session.ErrAcceptedApply) || !op.res.Accepted {
		t.Fatalf("op = %+v, %v", op.res, op.err)
	}
	if st, s2, err := r.Subscribe(SubscribeOptions{}); err != nil || st.CommitStatus != nil {
		t.Fatalf("SubscribeState.CommitStatus after ErrAcceptedApply = %+v, %v; want nil", st.CommitStatus, err)
	} else {
		s2.Close()
	}
	// WaitingRetry -> Retrying -> Cleared coalesced into one unread tail slot,
	// so the subscriber observes CommitStatusCleared with zero metadata.
	ev, err := sub.Next(context.Background())
	if err != nil || ev.Kind != EventCommitStatus || ev.CommitStatus == nil {
		t.Fatalf("sub.Next() = %+v, %v; want EventCommitStatus", ev, err)
	}
	want := CommitStatus{Phase: CommitStatusCleared}
	if ev.CommitStatus.Source != CommitSourceOutOfBand || ev.CommitStatus.Stage != RunStageInitial || !ev.CommitStatus.Status.Equal(want) {
		t.Fatalf("CommitStatusEvent = %+v; want cleared out-of-band zero metadata", ev.CommitStatus)
	}
}

func TestDrainGateRefusesAfterDrainStop(t *testing.T) {
	ch := make(chan struct{})
	close(ch)
	g := drainGate{r: &SessionRuntime{drainStop: ch}}

	if _, err := g.Snapshot(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Snapshot() = %v; want ErrGroupShuttingDown", err)
	}
	authored := false
	res, err := g.Commit(func(*session.SessionCommit) error {
		authored = true
		return nil
	})
	if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res != (session.CommitResult{}) || authored {
		t.Fatalf("Commit() = %+v, %v (authored=%v); want zero result, ErrGroupShuttingDown, no author call", res, err, authored)
	}
	if res, err := g.Retry(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res != (session.CommitResult{}) {
		t.Fatalf("Retry() = %+v, %v; want zero result, ErrGroupShuttingDown", res, err)
	}
	if adm, err := g.Admit(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || adm != nil {
		t.Fatalf("Admit() = %v, %v; want nil, ErrGroupShuttingDown", adm, err)
	}
}
