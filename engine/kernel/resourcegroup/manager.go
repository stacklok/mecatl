package resourcegroup

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Manager owns the process-local Groups opened from one ManagerConfig. Obtain
// it from NewManager; the zero Manager is unusable and a Manager must not be
// copied. Methods are safe for concurrent use.
type Manager struct {
	cfg ManagerConfig

	// mu guards closed and slots. It is never held together with Group.mu.
	mu     sync.Mutex
	closed bool
	// slots holds at most one opening, open, or closing entry per group. It is
	// non-nil exactly for Managers built by NewManager.
	slots map[groupid.GroupID]managerSlot
}

// slotState is the residency phase of one group in a Manager.
type slotState int

const (
	// slotOpening has a shared openFlight resolving and claiming the group.
	slotOpening slotState = iota + 1
	// slotOpen has a resident Group returned to loaders.
	slotOpen
	// slotClosing has a Group tearing down; loaders fail fast until removal.
	slotClosing
)

// managerSlot is one group's entry: flight is set while opening, group after.
type managerSlot struct {
	state  slotState
	flight *openFlight
	group  *Group
}

// openFlight is one shared group open. Fields other than cancel, done, and
// settled are guarded by Manager.mu. done closes when the outcome (group or err)
// is final; settled closes after any cleanup of a lease that will not become
// resident, so Shutdown can wait for late grants to be released.
type openFlight struct {
	cancel    context.CancelFunc
	waiters   int
	abandoned bool // every waiter canceled; new loaders wait for settled
	finished  bool
	group     *Group
	err       error
	done      chan struct{}
	settled   chan struct{}
}

// NewManager validates and copies cfg. Invalid configuration returns
// ErrInvalidConfig.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Manager{cfg: cfg, slots: make(map[groupid.GroupID]managerSlot)}, nil
}

// Load returns the resident Group for gid, opening it if needed. Concurrent
// loads share one open and one AcquisitionID. ctx bounds only this caller's
// wait: canceling one waiter does not cancel the shared open, but canceling
// the last waiter does, and a lease granted afterwards is released. A group
// still tearing down returns ErrGroupShuttingDown; a closed Manager returns
// ErrManagerClosed. Nil/zero receivers and zero gid return ErrInvalid.
//
// Opening fails fast on storage resolution errors, a backend for another
// group, groupstorage.ErrHeld, and groupstorage.ErrInvalid. Other Claim errors,
// and grants already expired by local time, are retried after RetryInterval
// with the same AcquisitionID so a lost response reconciles to the same
// Generation.
func (m *Manager) Load(ctx context.Context, gid groupid.GroupID) (*Group, error) {
	if m == nil || m.slots == nil || gid == (groupid.GroupID{}) {
		return nil, ErrInvalid
	}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrManagerClosed
		}
		slot, ok := m.slots[gid]
		if ok && slot.state == slotOpen {
			m.mu.Unlock()
			return slot.group, nil
		}
		if ok && slot.state == slotClosing {
			m.mu.Unlock()
			return nil, ErrGroupShuttingDown
		}
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		var f *openFlight
		switch {
		case ok && slot.flight.abandoned:
			settled := slot.flight.settled
			m.mu.Unlock()
			select {
			case <-settled:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case ok:
			f = slot.flight
			f.waiters++
		default:
			openCtx, cancel := context.WithCancel(context.Background())
			f = &openFlight{
				cancel:  cancel,
				waiters: 1,
				done:    make(chan struct{}),
				settled: make(chan struct{}),
			}
			m.slots[gid] = managerSlot{state: slotOpening, flight: f}
			go m.open(openCtx, gid, f)
		}
		m.mu.Unlock()
		return m.await(ctx, f)
	}
}

// await waits for f on behalf of one counted waiter. Once f installs a Group,
// at least one waiter receives it, even when that waiter's ctx is also done.
func (m *Manager) await(ctx context.Context, f *openFlight) (*Group, error) {
	select {
	case <-f.done:
		return f.group, f.err
	case <-ctx.Done():
	}
	m.mu.Lock()
	if !f.finished {
		f.waiters--
		if f.waiters == 0 {
			f.abandoned = true
			f.cancel()
		}
		m.mu.Unlock()
		return nil, ctx.Err()
	}
	m.mu.Unlock()
	if f.group != nil {
		return f.group, nil
	}
	return nil, ctx.Err()
}

// open runs one shared open on its own goroutine. ctx is canceled when every
// waiter leaves or the Manager shuts down.
func (m *Manager) open(ctx context.Context, gid groupid.GroupID, f *openFlight) {
	defer f.cancel()
	cfg := m.cfg
	backend, err := m.resolve(ctx, gid)
	if err != nil {
		m.failOpen(gid, f, err)
		return
	}
	acq := groupstorage.NewAcquisitionID()
	for {
		sendTime := cfg.Clock.Now()
		attemptCtx, stop := withClockTimeout(ctx, cfg.Clock, cfg.AttemptTimeout)
		gen, err := backend.Claim(attemptCtx, acq, cfg.LeaseDuration)
		stop()
		switch {
		case err == nil && gen == 0:
			m.failOpen(gid, f, ErrInvalid)
			return
		case err == nil && cfg.Clock.Now().Before(sendTime.Add(cfg.LeaseDuration)):
			m.completeOpen(gid, f, backend, gen, sendTime)
			return
		case err == nil:
			// The grant expired locally before installation. Retrying with the
			// same acq refreshes it or mints a successor generation.
			if ctx.Err() != nil {
				m.releaseUnused(backend, gen)
				m.failOpen(gid, f, ctx.Err())
				return
			}
		case errors.Is(err, groupstorage.ErrHeld) || errors.Is(err, groupstorage.ErrInvalid):
			m.failOpen(gid, f, err)
			return
		case ctx.Err() != nil:
			m.failOpen(gid, f, ctx.Err())
			return
		}
		if werr := cfg.Clock.Wait(ctx, cfg.Clock.Now().Add(cfg.RetryInterval)); werr != nil {
			m.failOpen(gid, f, werr)
			return
		}
	}
}

// resolve obtains and verifies gid's backend within AttemptTimeout.
func (m *Manager) resolve(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	rctx, stop := withClockTimeout(ctx, m.cfg.Clock, m.cfg.AttemptTimeout)
	defer stop()
	backend, err := m.cfg.ResolveStorage(rctx, gid)
	if err != nil {
		return nil, err
	}
	if backend == nil || backend.GroupID() != gid {
		return nil, ErrInvalid
	}
	return backend, nil
}

// failOpen publishes a failed open with no lease to clean up.
func (m *Manager) failOpen(gid groupid.GroupID, f *openFlight, err error) {
	m.mu.Lock()
	if m.closed {
		err = ErrManagerClosed
	}
	m.finishFlight(gid, f, nil, err)
	m.mu.Unlock()
	close(f.settled)
}

// completeOpen installs a freshly claimed Group, unless the Manager closed or
// every waiter left, in which case the grant is released before settling.
func (m *Manager) completeOpen(gid groupid.GroupID, f *openFlight, backend groupstorage.Backend, gen groupstorage.Generation, sendTime time.Time) {
	m.mu.Lock()
	if m.closed || f.abandoned {
		err := ErrManagerClosed
		if !m.closed {
			err = context.Canceled
		}
		// Keep the opening slot until Release completes so a new loader waits
		// for settled instead of racing the release with a fresh Claim.
		f.finished, f.err = true, err
		close(f.done)
		m.mu.Unlock()
		m.releaseUnused(backend, gen)
		m.mu.Lock()
		m.finishFlight(gid, f, nil, err)
		m.mu.Unlock()
		close(f.settled)
		return
	}
	g := newGroup(m, gid, backend, gen, sendTime)
	m.slots[gid] = managerSlot{state: slotOpen, group: g}
	g.startRenew()
	f.group, f.finished = g, true
	close(f.done)
	m.mu.Unlock()
	close(f.settled)
}

// finishFlight removes f's opening slot and publishes its outcome once. The
// caller holds m.mu.
func (m *Manager) finishFlight(gid groupid.GroupID, f *openFlight, g *Group, err error) {
	if slot, ok := m.slots[gid]; ok && slot.flight == f {
		delete(m.slots, gid)
	}
	if !f.finished {
		f.group, f.err, f.finished = g, err, true
		close(f.done)
	}
}

// releaseUnused best-effort releases a grant that never became resident.
func (m *Manager) releaseUnused(backend groupstorage.Backend, gen groupstorage.Generation) {
	ctx, stop := withClockTimeout(context.Background(), m.cfg.Clock, m.cfg.AttemptTimeout)
	defer stop()
	_ = backend.Release(ctx, gen)
}

// markClosing moves g's open slot to closing so loaders fail fast while it
// tears down. It is called without g.mu held.
func (m *Manager) markClosing(gid groupid.GroupID, g *Group) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slot, ok := m.slots[gid]; ok && slot.group == g {
		m.slots[gid] = managerSlot{state: slotClosing, group: g}
	}
}

// removeGroup drops g's slot after teardown so gid can be opened again. It is
// called without g.mu held.
func (m *Manager) removeGroup(gid groupid.GroupID, g *Group) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slot, ok := m.slots[gid]; ok && slot.group == g {
		delete(m.slots, gid)
	}
}

// Shutdown closes the Manager to new loads, cancels in-flight opens and waits
// for them to settle (releasing late grants), then shuts down every resident
// or closing Group concurrently with ctx. If ctx expires while a Group is still
// draining, Manager aborts that Group's graceful drain so lease renewal stops.
// It joins all errors, including ctx.Err() if ctx ends before opens settle. It
// is idempotent; nil/zero receivers return nil.
func (m *Manager) Shutdown(ctx context.Context) error {
	if m == nil || m.slots == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	var flights []*openFlight
	var groups []*Group
	for _, slot := range m.slots {
		if slot.state == slotOpening {
			slot.flight.cancel()
			flights = append(flights, slot.flight)
		} else {
			groups = append(groups, slot.group)
		}
	}
	m.mu.Unlock()

	errs := make([]error, len(groups)+1)
	for _, f := range flights {
		select {
		case <-f.settled:
		case <-ctx.Done():
			errs[len(groups)] = ctx.Err()
		}
		if errs[len(groups)] != nil {
			break
		}
	}
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Go(func() {
			err := g.Shutdown(ctx)
			if err != nil && ctx.Err() != nil {
				// Do not leave a prior Group.Shutdown(context.Background())
				// renewing its lease indefinitely after Manager.Shutdown ends.
				g.abortDrain()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
