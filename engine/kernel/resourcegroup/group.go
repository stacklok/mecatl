package resourcegroup

import (
	"context"
	"errors"
	"sync"
	"time"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// closedCh is returned by Done on nil/zero Groups.
var closedCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Group is one resident group holding the lease generation gen. Obtain it from
// Manager.Load; the zero Group is unusable and a Group must not be copied.
// Methods are safe for concurrent use.
//
// A Group is active until Shutdown or lease loss starts teardown, which runs
// exactly once. Teardown closes Done after canceling the ownership context,
// stopping renewal, optionally releasing the lease, and leaving the Manager.
type Group struct {
	manager  *Manager
	gid      groupid.GroupID
	backend  groupstorage.Backend
	gen      groupstorage.Generation
	sendTime time.Time // sampled before the Claim that granted gen

	// liveCtx is the ownership context exposed through Handle.Context and
	// parent of every constructor's initCtx.
	liveCtx    context.Context
	liveCancel context.CancelFunc
	// renewCtx stops the renewal loop, which closes renewDone on exit.
	renewCtx    context.Context
	renewCancel context.CancelFunc
	renewDone   chan struct{}
	// leaseLostCh closes when renewal detects lease loss.
	leaseLostCh chan struct{}
	// forceDrainStop closes when Manager.Shutdown times out on a stuck graceful drain.
	forceDrainStop chan struct{}
	// done closes after teardownErr is final.
	done chan struct{}
	// ctors counts constructor goroutines until their cleanup completes. Adds
	// happen under mu only while admission is open, so teardown may Wait.
	ctors sync.WaitGroup

	// mu guards the fields below. It is never held together with Manager.mu.
	mu              sync.Mutex
	resources       map[engineid.ID]*resourceSlot
	shuttingDown    bool // admission closed
	teardownStarted bool
	drainAborted    bool
	leaseLost       bool
	err             error
	teardownErr     error
}

// newGroup builds an active Group for a fresh grant. Renewal starts separately.
func newGroup(m *Manager, gid groupid.GroupID, backend groupstorage.Backend, gen groupstorage.Generation, sendTime time.Time) *Group {
	g := &Group{
		manager:        m,
		gid:            gid,
		backend:        backend,
		gen:            gen,
		sendTime:       sendTime,
		renewDone:      make(chan struct{}),
		leaseLostCh:    make(chan struct{}),
		forceDrainStop: make(chan struct{}),
		done:           make(chan struct{}),
		resources:      make(map[engineid.ID]*resourceSlot),
	}
	g.liveCtx, g.liveCancel = context.WithCancel(context.Background())
	g.renewCtx, g.renewCancel = context.WithCancel(context.Background())
	return g
}

// GroupID returns the group identity, or zero on nil/zero receivers.
func (g *Group) GroupID() groupid.GroupID {
	if g == nil {
		return groupid.GroupID{}
	}
	return g.gid
}

// Members returns one page of permanent group members of kind from storage,
// including resources not resident here. Nil/zero receivers return ErrInvalid.
func (g *Group) Members(ctx context.Context, kind engineid.Kind, req groupstorage.MemberPageRequest) (groupstorage.MemberPage, error) {
	if g == nil || g.backend == nil {
		return groupstorage.MemberPage{}, ErrInvalid
	}
	return g.backend.Members(ctx, kind, req)
}

// Done returns a channel closed when teardown completes. Nil/zero receivers
// return a closed channel.
func (g *Group) Done() <-chan struct{} {
	if g == nil || g.done == nil {
		return closedCh
	}
	return g.done
}

// Err returns nil while the Group is active, ErrLeaseLost as soon as lease
// loss is detected, and otherwise the teardown result once Done is closed.
// Nil/zero receivers return nil.
func (g *Group) Err() error {
	if g == nil || g.done == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// Shutdown closes admission and starts graceful teardown if none has started,
// then waits for teardown or ctx. The first caller's ctx bounds the drain:
// resources receive a context that stays live, with the lease still renewed,
// until they finish, ctx ends, Manager.Shutdown aborts a stuck drain when its
// ctx expires, or the lease is lost (then bounded by ShutdownTimeout). The
// lease is released only after a clean drain. Shutdown returns the teardown
// error, or ctx.Err() if ctx ends first, in which case teardown continues in
// the background. Nil/zero receivers return nil.
func (g *Group) Shutdown(ctx context.Context) error {
	if g == nil || g.done == nil {
		return nil
	}
	g.mu.Lock()
	g.shuttingDown = true
	start := !g.teardownStarted
	g.teardownStarted = true
	g.mu.Unlock()
	if start {
		g.manager.markClosing(g.gid, g)
		go g.runTeardown(ctx, true) //nolint:gosec // teardown is bounded by ctx, Manager.Shutdown abort, and its own clock timeouts
	}
	select {
	case <-g.done:
		return g.teardownErr
	default:
	}
	select {
	case <-g.done:
		return g.teardownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startRenew starts the renewal loop. It does not take g.mu.
func (g *Group) startRenew() { go g.renew() }

// renew keeps the lease alive until renewCtx is canceled or the lease is lost.
// Local validity is sendTime+LeaseDuration of the last successful Claim or
// Renew, never extended by an unconfirmed call.
func (g *Group) renew() {
	defer close(g.renewDone)
	cfg := g.manager.cfg
	clock := cfg.Clock
	validUntil := g.sendTime.Add(cfg.LeaseDuration)
	nextRenew := g.sendTime.Add(cfg.RenewInterval)
	for g.renewCtx.Err() == nil {
		if !clock.Now().Before(validUntil) {
			g.onLeaseLost()
			return
		}
		if err := clock.Wait(g.renewCtx, minTime(nextRenew, validUntil)); err != nil {
			return
		}
		sendTime := clock.Now()
		if !sendTime.Before(validUntil) {
			g.onLeaseLost()
			return
		}
		budget := min(cfg.AttemptTimeout, validUntil.Sub(sendTime))
		attemptCtx, stop := withClockTimeout(g.renewCtx, clock, budget)
		err := g.backend.Renew(attemptCtx, g.gen, cfg.LeaseDuration)
		stop()
		if g.renewCtx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			validUntil = sendTime.Add(cfg.LeaseDuration)
			nextRenew = sendTime.Add(cfg.RenewInterval)
		case errors.Is(err, groupstorage.ErrSuperseded) ||
			errors.Is(err, groupstorage.ErrReleased) ||
			errors.Is(err, groupstorage.ErrInvalid):
			g.onLeaseLost()
			return
		default:
			nextRenew = clock.Now().Add(cfg.RetryInterval)
		}
	}
}

// minTime returns the earlier of a and b.
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// onLeaseLost records lease loss, cancels the ownership context, and starts
// involuntary teardown unless teardown is already running, in which case the
// running teardown observes leaseLostCh.
func (g *Group) onLeaseLost() {
	g.mu.Lock()
	if g.leaseLost {
		g.mu.Unlock()
		return
	}
	g.leaseLost = true
	if g.err == nil {
		g.err = ErrLeaseLost
	}
	g.shuttingDown = true
	g.liveCancel()
	close(g.leaseLostCh)
	start := !g.teardownStarted
	g.teardownStarted = true
	g.mu.Unlock()
	if start {
		g.manager.markClosing(g.gid, g)
		go g.runTeardown(context.Background(), false)
	}
}

// abortDrain cuts short a stuck graceful drain when Manager.Shutdown times out
// waiting on this Group, preventing indefinite lease renewal.
func (g *Group) abortDrain() {
	g.mu.Lock()
	if !g.drainAborted {
		g.drainAborted = true
		close(g.forceDrainStop)
	}
	g.mu.Unlock()
}

// runTeardown is the single teardown coordinator. Callers mark the Manager
// slot closing synchronously before spawning it. For voluntary teardown ctx is
// the first Shutdown caller's ctx; involuntary lease-loss teardown ignores ctx.
// It holds neither lock while calling the Manager, resources, or storage.
func (g *Group) runTeardown(ctx context.Context, voluntary bool) {
	cfg := g.manager.cfg
	residents := g.closeAdmission()

	drainCtx, waitCtx, stopWait := g.drainBounds(ctx, voluntary && !g.isLeaseLost())
	allFinished, resourceErr := g.drain(drainCtx, waitCtx, residents)
	waitErr := waitCtx.Err()
	stopWait()

	voluntaryExpired := voluntary && ctx.Err() != nil
	// Ownership ends on every path after draining finishes (or gives up), before
	// stopping renewal, Release, and closing Done.
	g.liveCancel()
	renewStopped := g.stopRenewal()
	leaseLost := g.isLeaseLost()

	var releaseErr error
	if allFinished && resourceErr == nil && !leaseLost && renewStopped && !voluntaryExpired {
		relCtx, stopRel := withClockTimeout(context.Background(), cfg.Clock, cfg.AttemptTimeout)
		releaseErr = g.backend.Release(relCtx, g.gen)
		stopRel()
	}

	errs := []error{resourceErr, releaseErr}
	switch {
	case leaseLost:
		errs = append(errs, ErrLeaseLost)
	case !allFinished:
		errs = append(errs, waitErr)
	case voluntaryExpired:
		errs = append(errs, ctx.Err())
	}
	if !renewStopped {
		errs = append(errs, context.DeadlineExceeded)
	}
	teardownErr := errors.Join(errs...)

	g.manager.removeGroup(g.gid, g)
	g.mu.Lock()
	g.teardownErr = teardownErr
	if g.err == nil {
		g.err = teardownErr
	}
	g.mu.Unlock()
	close(g.done)
}

// isLeaseLost reports whether renewal has detected lease loss.
func (g *Group) isLeaseLost() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.leaseLost
}

// closeAdmission snapshots resident resources and cancels every in-flight
// constructor. Admission is already closed, so the snapshot is complete:
// later constructor results are shut down by their own goroutines, which
// teardown joins through ctors.
func (g *Group) closeAdmission() []Resource {
	g.mu.Lock()
	defer g.mu.Unlock()
	var residents []Resource
	for _, slot := range g.resources {
		if slot.resident != nil {
			residents = append(residents, slot.resident)
		} else {
			slot.loading.canceling = true
			slot.loading.cancel()
		}
	}
	return residents
}

// drainBounds returns the ctx passed to Resource.Shutdown, the ctx bounding
// teardown's wait for resources, and a stop function that joins any helper
// goroutine. Involuntary teardown drains with the canceled ownership context
// and waits up to ShutdownTimeout. A graceful drain keeps both contexts live
// until ctx ends, which also cancels ownership; lease loss mid-drain cancels
// drainCtx at once and bounds the remaining wait by ShutdownTimeout.
func (g *Group) drainBounds(ctx context.Context, graceful bool) (drainCtx, waitCtx context.Context, stop func()) {
	cfg := g.manager.cfg
	clock := cfg.Clock
	if !graceful {
		g.liveCancel()
		waitCtx, stop = withClockTimeout(context.Background(), clock, cfg.ShutdownTimeout)
		return g.liveCtx, waitCtx, stop
	}
	drainCtx, drainCancel := context.WithCancel(ctx)
	waitCtx, waitCancel := context.WithCancel(ctx)
	watchCtx, watchCancel := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-g.leaseLostCh:
			drainCancel()
			if clock.Wait(watchCtx, clock.Now().Add(cfg.ShutdownTimeout)) == nil {
				waitCancel()
			}
		case <-g.forceDrainStop:
			g.liveCancel()
			drainCancel()
			waitCancel()
		case <-ctx.Done():
			g.liveCancel()
			drainCancel()
		case <-watchCtx.Done():
		}
	}()
	return drainCtx, waitCtx, func() {
		watchCancel()
		<-watchDone
		drainCancel()
		waitCancel()
	}
}

// drain shuts residents down concurrently with drainCtx and waits, until
// waitCtx ends, for them and every constructor goroutine. It reports whether
// all finished and the joined resource errors observed so far. Unfinished
// work keeps running in the background.
func (g *Group) drain(drainCtx, waitCtx context.Context, residents []Resource) (allFinished bool, resourceErr error) {
	var errMu sync.Mutex
	var errs []error
	var drained sync.WaitGroup
	for _, r := range residents {
		drained.Go(func() {
			if err := safeShutdown(drainCtx, r); err != nil {
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		})
	}
	allDone := make(chan struct{})
	go func() {
		drained.Wait()
		g.ctors.Wait()
		close(allDone)
	}()
	select {
	case <-allDone:
		allFinished = true
	case <-waitCtx.Done():
		select {
		case <-allDone:
			allFinished = true
		default:
		}
	}
	errMu.Lock()
	defer errMu.Unlock()
	return allFinished, errors.Join(errs...)
}

// stopRenewal cancels the renewal loop and waits up to AttemptTimeout for it
// to exit, so no Renew can race Release. It reports whether the loop exited.
func (g *Group) stopRenewal() bool {
	g.renewCancel()
	ctx, stop := withClockTimeout(context.Background(), g.manager.cfg.Clock, g.manager.cfg.AttemptTimeout)
	defer stop()
	select {
	case <-g.renewDone:
		return true
	case <-ctx.Done():
		select {
		case <-g.renewDone:
			return true
		default:
			return false
		}
	}
}
