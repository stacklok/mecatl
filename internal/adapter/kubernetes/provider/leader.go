package provider

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

const (
	// LeaderLeaseID keys the Lease that elects the single reconciling replica.
	LeaderLeaseID session.SessionID = "mecatl-execution-reconciler"
	// DefaultLeaderLeaseDuration bounds the reconciliation gap after a leader
	// stops without releasing its lease.
	DefaultLeaderLeaseDuration = 15 * time.Second
	leaderRetryPeriod          = 2 * time.Second
	// leaderDrainMargin is how long before its lease expires a leader that
	// cannot renew steps down, leaving in-flight work time to drain.
	leaderDrainMargin    = 5 * time.Second
	leaderReleaseTimeout = 2 * time.Second
)

type leaderElection struct {
	lease    port.SessionLease
	identity string
	retry    time.Duration
	margin   time.Duration
	now      func() time.Time
}

// WithLeaderElection runs reconciliation only while identity holds the
// leader lease.
func (r *Reconciler) WithLeaderElection(lease port.SessionLease, identity string) *Reconciler {
	r.election = &leaderElection{
		lease:    lease,
		identity: identity,
		retry:    leaderRetryPeriod,
		margin:   leaderDrainMargin,
		now:      time.Now,
	}
	return r
}

// leaderTerm scopes reconciliation to one tenure; stop waits for work in flight.
type leaderTerm struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	stopped bool
	active  sync.WaitGroup
}

func newLeaderTerm(parent context.Context) *leaderTerm {
	ctx, cancel := context.WithCancel(parent)
	return &leaderTerm{ctx: ctx, cancel: cancel}
}

func (t *leaderTerm) enter() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.ctx.Err() != nil {
		return false
	}
	t.active.Add(1)
	return true
}

func (t *leaderTerm) exit() { t.active.Done() }

func (t *leaderTerm) stop() {
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
	t.cancel()
	t.active.Wait()
}

// lead starts the workers and slot sweep for one term and resynchronizes
// every environment, since a previous leader may have judged them differently.
func (r *Reconciler) lead(parent context.Context) *leaderTerm {
	term := newLeaderTerm(parent)
	if r.upgrades.environments != nil {
		for _, obj := range r.upgrades.environments.List() {
			if env, ok := obj.(*unstructured.Unstructured); ok {
				r.queue.Add(env.GetName())
			}
		}
	}
	go wait.UntilWithContext(term.ctx, func(context.Context) { r.work(term) }, time.Second)
	go wait.UntilWithContext(term.ctx, func(ctx context.Context) {
		if term.enter() {
			defer term.exit()
			r.sweepSlots(ctx)
		}
	}, slotSweepInterval)
	return term
}

// elect campaigns for the lease until ctx ends, reconciling while it holds it.
func (r *Reconciler) elect(ctx context.Context) {
	e := r.election
	for ctx.Err() == nil {
		held, err := e.acquire(ctx)
		if err != nil {
			if !errors.Is(err, port.ErrLeaseHeld) && ctx.Err() == nil {
				r.diagnostics.Log(ctx, port.LevelWarn, "reconciler leader election failed",
					"error", err)
			}
			sleepCtx(ctx, e.retry)
			continue
		}
		r.diagnostics.Log(ctx, port.LevelInfo, "reconciler leadership acquired",
			"identity", e.identity, "token", held.Token)
		term := r.lead(ctx)
		held = e.hold(ctx, held)
		term.stop()
		if ctx.Err() != nil {
			r.release(ctx, held)
			return
		}
		r.diagnostics.Log(ctx, port.LevelWarn, "reconciler leadership lost",
			"identity", e.identity)
	}
}

func (r *Reconciler) release(ctx context.Context, held port.Lease) {
	e := r.election
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaderReleaseTimeout)
	defer cancel()
	if err := e.lease.Release(releaseCtx, held); err != nil {
		r.diagnostics.Log(ctx, port.LevelWarn, "reconciler lease release failed",
			"identity", e.identity, "error", err)
		return
	}
	r.diagnostics.Log(ctx, port.LevelInfo, "reconciler leadership released",
		"identity", e.identity)
}

func (e *leaderElection) acquire(ctx context.Context) (port.Lease, error) {
	callCtx, cancel := context.WithTimeout(ctx, e.margin)
	defer cancel()
	return e.lease.Acquire(callCtx, LeaderLeaseID, e.identity)
}

func (e *leaderElection) hold(ctx context.Context, held port.Lease) port.Lease {
	ticker := time.NewTicker(e.retry)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return held
		case <-ticker.C:
		}
		next, ok := e.renew(ctx, held)
		if !ok {
			return held
		}
		held = next
	}
}

// renew reports false once the lease is lost, or when held is within the
// drain margin of its last granted expiry.
func (e *leaderElection) renew(ctx context.Context, held port.Lease) (port.Lease, bool) {
	deadline := held.Expiry.Add(-e.margin)
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	next, err := e.lease.Renew(callCtx, held)
	cancel()
	if err == nil {
		return next, true
	}
	return held, ctx.Err() == nil && !errors.Is(err, port.ErrLeaseHeld) &&
		e.now().Before(deadline)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
