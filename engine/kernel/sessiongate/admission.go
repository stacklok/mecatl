package sessiongate

import (
	"context"
	"sync"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// canceledCtx is returned by zero Admissions so callers never observe live
// execution authority without a Gate.
var canceledCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// Admission is one granted execution-authority handle held for the duration of
// a single bounded external call (such as a model invocation or tool call).
// Acquire it immediately before launching the call, run the call under
// Context(), and call Release as soon as the call returns — before committing
// its outcome. Do not hold an Admission across detached background jobs that
// outlive a call or turn.
//
// While any admission is held, Reload returns ErrBusy and Shutdown's drain
// waits for its Release, so the gate's Session is never replaced underneath
// admitted execution. Holding an admission does not block Commit, Retry, or
// further Admit calls; callers that need exclusive execution serialize above
// the gate. The zero Admission carries no authority.
type Admission struct {
	gate   *Gate
	ctx    context.Context
	cancel context.CancelCauseFunc
	// stopOp detaches the opCtx cancellation hook.
	stopOp func() bool
	once   sync.Once
}

// Admit grants final execution admission. It checks, in order: Shutdown
// (resourcegroup.ErrGroupShuttingDown), group ownership (the ownership
// context's error), opCtx (its error), a required reload
// (session.ErrReloadRequired), authoring, reloading, or an in-flight commit
// attempt (ErrBusy), and a retained uncertain batch
// (ErrPendingCommit). A nil or zero receiver or nil opCtx returns ErrInvalid.
//
// The admission's context ends when opCtx ends (with opCtx's cause), when group
// ownership ends, when Shutdown begins (cause resourcegroup.ErrGroupShuttingDown),
// or on Release. Admission does no I/O and is not acceptance evidence.
func (g *Gate) Admit(opCtx context.Context) (*Admission, error) {
	if !g.valid() || opCtx == nil {
		return nil, ErrInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ownedLocked(); err != nil {
		return nil, err
	}
	if err := opCtx.Err(); err != nil {
		return nil, err
	}
	if g.reloadRequired {
		return nil, session.ErrReloadRequired
	}
	if g.busyLocked() {
		return nil, ErrBusy
	}
	if g.pending != nil {
		return nil, ErrPendingCommit
	}
	ctx, cancel := context.WithCancelCause(g.handle.Context())
	adm := &Admission{gate: g, ctx: ctx, cancel: cancel}
	adm.stopOp = context.AfterFunc(opCtx, func() { cancel(context.Cause(opCtx)) })
	g.admissions[adm] = struct{}{}
	return adm, nil
}

// Context returns the admitted execution context, or a canceled context for a
// nil or zero Admission. It stays canceled after Release.
func (a *Admission) Context() context.Context {
	if a == nil || a.ctx == nil {
		return canceledCtx
	}
	return a.ctx
}

// Release ends the admission, cancels its context, and unblocks Reload and
// Shutdown's drain. It is idempotent and safe on nil or zero receivers.
func (a *Admission) Release() {
	if a == nil || a.gate == nil {
		return
	}
	a.once.Do(func() {
		a.stopOp()
		a.cancel(context.Canceled)
		g := a.gate
		g.mu.Lock()
		delete(g.admissions, a)
		g.broadcastLocked()
		g.mu.Unlock()
	})
}

// cancelAdmissionsLocked signals every active admission that the gate is
// shutting down. Admissions stay registered until released.
func (g *Gate) cancelAdmissionsLocked() {
	for a := range g.admissions {
		a.cancel(resourcegroup.ErrGroupShuttingDown)
	}
}
