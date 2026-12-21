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

// TestFinishCommitKeepsUncertainOnPreAttemptRefusal verifies that an
// automatic out-of-band retry refused before any storage attempt (Shutdown
// closing the gate between backoff and retry) keeps the prior uncertain
// outcome and its frozen proposal instead of reporting the plain refusal.
func TestFinishCommitKeepsUncertainOnPreAttemptRefusal(t *testing.T) {
	r := liveRuntime(t)
	r.shutdownWake = make(chan struct{})
	r.drainStop = make(chan struct{})
	r.cfg.Clock = frozenClock{now: time.Unix(1_000_000, 0)}
	r.cfg.CommitRetry = zeroDelayRetry

	r.mu.Lock()
	op := r.startCommitLocked()
	r.mu.Unlock()
	prop := history.CommitRef{Sequence: 4}
	var retries int
	r.finishCommit(op,
		func() (session.CommitResult, error) {
			return session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown
		},
		func() (session.CommitResult, error) {
			retries++
			return session.CommitResult{}, resourcegroup.ErrGroupShuttingDown
		},
	)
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

// TestFinishCloseoutKeepsUncertainOnPreAttemptRefusal verifies the same for a
// run's closeout retry against a real gate that Shutdown closed.
func TestFinishCloseoutKeepsUncertainOnPreAttemptRefusal(t *testing.T) {
	r := frozenRuntime(t, func(cfg *Config) {
		cfg.Invoker = stubInvoker{}
		cfg.CommitRetry = zeroDelayRetry
	})
	if err := r.gate.Shutdown(context.Background()); err != nil {
		t.Fatalf("gate.Shutdown() = %v", err)
	}
	if _, err := r.gate.Retry(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("gate.Retry() after Shutdown = %v; want ErrGroupShuttingDown", err)
	}
	run := &Run{}
	prop := history.CommitRef{Sequence: 9}
	paused, err := r.finishCloseout(run, session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown)
	if !paused || !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("finishCloseout() = %v, %v; want paused with ErrAcceptanceUnknown", paused, err)
	}
	if run.res.CloseoutCommit.Proposal != prop || run.pausedProposal != prop {
		t.Fatalf("closeout = %+v, pausedProposal = %v; want frozen proposal %v", run.res.CloseoutCommit, run.pausedProposal, prop)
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
	r.cfg.CommitRetry = CommitRetryPolicy{
		BaseBackoff: time.Millisecond,
		MaxBackoff:  time.Second,
		Rand:        func() float64 { return 0 }, // zero delay -> immediate frozenClock.Wait return
	}
	_, sub, err := r.Subscribe(SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	r.mu.Lock()
	op := r.startCommitLocked()
	r.mu.Unlock()
	prop := history.CommitRef{Sequence: 4}
	r.finishCommit(op,
		func() (session.CommitResult, error) {
			return session.CommitResult{Proposal: prop}, session.ErrAcceptanceUnknown
		},
		func() (session.CommitResult, error) {
			return session.CommitResult{Proposal: prop, Accepted: true, Head: prop, ReloadRequired: true}, session.ErrAcceptedApply
		},
	)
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
