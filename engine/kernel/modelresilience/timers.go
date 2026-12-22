package modelresilience

import (
	"context"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
)

// attemptRun fences one provider attempt's progress and owns its timers.
//
// Every forwarded Progress and every timer decision serializes on mu, so a
// timer acting on stale state can never overwrite newer progress, and an
// establishment timeout and the first delta linearize: whichever takes mu
// first wins. close sets open to false under mu, cancels the attempt, and
// joins every timer goroutine, after which late emits from an abandoned inner
// goroutine are dropped and the timeout flags are final. No goroutine waits
// on anything while holding mu, and close joins only after releasing it, so
// fencing cannot deadlock.
type attemptRun struct {
	clock Clock
	// emit is the caller's non-nil emit, called only under mu while open.
	emit func(modelexec.Progress)
	// ctx is the attempt context; cancel ends it.
	ctx    context.Context
	cancel context.CancelFunc
	// estCtx descends from ctx and ends at establishment so the
	// establishment timers stop waiting.
	estCtx    context.Context
	estCancel context.CancelFunc
	// upstream is the attempt's WaitingUpstream status.
	upstream modelexec.Progress
	wg       sync.WaitGroup

	mu sync.Mutex
	// emittedSemantic is the invocation-wide flag, owned by Invoke and written
	// only under mu while an attempt is open.
	emittedSemantic *bool
	open            bool
	// established is set by the first ContentDelta, CallDelta, or
	// UsageSnapshot.
	established bool
	// upstreamWaiting records an emitted, not yet cleared WaitingUpstream.
	upstreamWaiting bool
	// activitySeq and lastActivity advance on every ContentDelta, CallDelta,
	// or UsageSnapshot.
	activitySeq  uint64
	lastActivity time.Time
	// wake, when non-nil, is closed on the next activity or on close to
	// release parked stream timers.
	wake                      chan struct{}
	estTimedOut, idleTimedOut bool
}

// startAttempt opens an attempt under parent and starts the timers cfg
// enables. The caller must call close exactly once after the inner Invoke
// returns.
func startAttempt(parent context.Context, cfg *Config, emit func(modelexec.Progress), emittedSemantic *bool, attempt int) *attemptRun {
	a := &attemptRun{
		clock:           cfg.Clock,
		emit:            emit,
		emittedSemantic: emittedSemantic,
		open:            true,
		upstream: newStatus(modelexec.InvocationStatus{
			Phase:       modelexec.InvocationStatusWaitingUpstream,
			Attempt:     attempt,
			MaxAttempts: cfg.MaxAttempts,
		}),
	}
	a.ctx, a.cancel = context.WithCancel(parent)
	a.estCtx, a.estCancel = context.WithCancel(a.ctx)
	start := cfg.Clock.Now()
	if d := cfg.PerAttemptTimeout; d > 0 {
		a.spawn(func() { a.establishTimer(start.Add(d), a.timeoutEstablishment) })
	}
	if d := cfg.SlowFirstByteThreshold; d > 0 {
		a.spawn(func() { a.establishTimer(start.Add(d), a.reportUpstream) })
	}
	if d := cfg.StreamIdleTimeout; d > 0 {
		a.spawn(func() { a.streamTimer(d, a.timeoutIdle) })
	}
	if d := cfg.SilentStallThreshold; d > 0 {
		a.spawn(func() { a.streamTimer(d, a.reportUpstream) })
	}
	return a
}

func (a *attemptRun) spawn(f func()) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		f()
	}()
}

// forward is the emit handed to the inner Invoker for this attempt. It drops
// updates after close. A ContentDelta, CallDelta, or UsageSnapshot is upstream
// activity: it establishes the attempt and restarts stream timers. Only a
// ContentDelta or CallDelta sets emittedSemantic, which forbids retry. A
// UsageSnapshot arriving while WaitingUpstream is shown is preceded by an
// explicit Cleared, because consumers clear status on deltas but not on usage.
// Empty and Status-only updates are forwarded without counting as activity.
func (a *attemptRun) forward(p modelexec.Progress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.open {
		return
	}
	semantic := p.ContentDelta != nil || p.CallDelta != nil
	if semantic || p.UsageSnapshot != nil {
		a.activityLocked()
		if semantic {
			*a.emittedSemantic = true
			a.upstreamWaiting = false
		} else if a.upstreamWaiting {
			a.upstreamWaiting = false
			a.emit(newStatus(modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}))
		}
	}
	a.emit(p)
}

// activityLocked records upstream activity. a.mu must be held.
func (a *attemptRun) activityLocked() {
	a.activitySeq++
	a.lastActivity = a.clock.Now()
	if !a.established {
		a.established = true
		a.estCancel()
	}
	a.wakeLocked()
}

// wakeLocked releases parked stream timers. a.mu must be held.
func (a *attemptRun) wakeLocked() {
	if a.wake != nil {
		close(a.wake)
		a.wake = nil
	}
}

// close fences the attempt and joins its timers. Afterward forward drops every
// update and estTimedOut and idleTimedOut are final.
func (a *attemptRun) close() {
	a.mu.Lock()
	a.open = false
	a.wakeLocked()
	a.mu.Unlock()
	a.cancel()
	a.wg.Wait()
}

// timedOut reports whether a decorator timeout canceled the attempt. Call
// only after close.
func (a *attemptRun) timedOut() bool {
	return a.estTimedOut || a.idleTimedOut
}

// establishTimer calls fire under mu if until is reached while the attempt is
// open and not yet established.
func (a *attemptRun) establishTimer(until time.Time, fire func()) {
	if a.clock.Wait(a.estCtx, until) != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open && !a.established {
		fire()
	}
}

// streamTimer runs a restartable timer measuring silence since the latest
// activity. It parks until establishment, then calls fire under mu once d
// elapses with no newer activity, and parks again until the next activity so
// one silence fires once. A wait that outlives a restart simply re-arms
// against the newer activity, so restarts need not interrupt it.
func (a *attemptRun) streamTimer(d time.Duration, fire func()) {
	for {
		a.mu.Lock()
		if !a.open {
			a.mu.Unlock()
			return
		}
		if !a.established {
			a.parkLocked()
			continue
		}
		seq, until := a.activitySeq, a.lastActivity.Add(d)
		a.mu.Unlock()

		if a.clock.Wait(a.ctx, until) != nil {
			return
		}
		a.mu.Lock()
		if !a.open {
			a.mu.Unlock()
			return
		}
		if a.activitySeq != seq {
			a.mu.Unlock()
			continue
		}
		fire()
		a.parkLocked()
	}
}

// parkLocked releases a.mu and blocks until the next activity or close.
func (a *attemptRun) parkLocked() {
	if a.wake == nil {
		a.wake = make(chan struct{})
	}
	wake := a.wake
	a.mu.Unlock()
	<-wake
}

// timeoutEstablishment cancels an attempt that failed to establish in time.
// a.mu must be held.
func (a *attemptRun) timeoutEstablishment() {
	a.estTimedOut = true
	a.cancel()
}

// timeoutIdle cancels an attempt whose stream went idle. a.mu must be held.
func (a *attemptRun) timeoutIdle() {
	a.idleTimedOut = true
	a.cancel()
}

// reportUpstream emits WaitingUpstream without canceling. a.mu must be held.
func (a *attemptRun) reportUpstream() {
	a.upstreamWaiting = true
	a.emit(a.upstream)
}
