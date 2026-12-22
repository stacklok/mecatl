package sessionruntime

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// Authoring adds out-of-band, non-run-control records to the batch of one
// SessionRuntime.Commit call, scoped to the runtime's Session. It is valid only
// while Commit's callback runs and must be used from that goroutine; afterward,
// and for a nil or zero Authoring, every method returns session.ErrBatch. Each
// method has the semantics of the like-named session.SessionCommit addition,
// and a failed addition leaves earlier additions unchanged.
type Authoring struct {
	batch *session.SessionCommit
	scope sessionid.SessionID
}

// ReplaceModelBinding adds a complete Session-scoped ModelBinding replacement.
func (a *Authoring) ReplaceModelBinding(v session.ModelBinding) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceModelBinding(a.scope, v)
}

// ReplaceRootInstructions adds a complete Session-scoped RootInstructions
// replacement.
func (a *Authoring) ReplaceRootInstructions(v session.RootInstructions) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceRootInstructions(a.scope, v)
}

// ReplaceUserInstructions adds a complete Session-scoped UserInstructions
// replacement.
func (a *Authoring) ReplaceUserInstructions(v session.UserInstructions) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceUserInstructions(a.scope, v)
}

// ReplaceToolCatalog adds a complete Session-scoped ToolCatalog replacement.
func (a *Authoring) ReplaceToolCatalog(v session.ToolCatalog) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceToolCatalog(a.scope, v)
}

// AddUsage adds a usage record with an active report and at most one of run or
// request as correlation, returning its provisional identity.
func (a *Authoring) AddUsage(run *session.RunID, request *session.ModelRequestID, purpose string, report session.UsageReport) (session.UsageID, error) {
	b, err := a.live()
	if err != nil {
		return session.UsageID{}, err
	}
	return b.AddUsage(run, request, purpose, report)
}

// ReplaceUsage adds a complete replacement report for an existing usage
// identity.
func (a *Authoring) ReplaceUsage(id session.UsageID, report session.UsageReport) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	return b.ReplaceUsage(id, report)
}

// Commit authors and submits one out-of-band batch. fn runs synchronously on
// the caller's goroutine with an Authoring that is invalidated when fn returns
// or panics; a panic discards the batch, returns the runtime to idle, and
// propagates. An fn error or a gate refusal ends the commit without storage
// I/O, as in sessiongate.Gate.Commit, whose CommitResult and error Commit
// otherwise returns. An error matching session.ErrAcceptanceUnknown leaves the
// frozen batch paused for RetryCommit or WaitCommit.
//
// Once authored, the batch is submitted by a runtime goroutine bounded by group
// ownership and Config.CommitTimeout. When Config.CommitRetry is enabled,
// transient session.ErrAcceptanceUnknown outcomes are automatically retried
// using the frozen proposal while the commit stays running (so WaitCommit waits
// for recovery, Commit and RetryCommit return sessiongate.ErrBusy, and Shutdown
// drains up to drainCtx); if automatic retrying stops unresolved, the frozen
// batch pauses for manual RetryCommit or WaitCommit and subscribers receive
// CommitStatusCleared. If waitCtx ends first, Commit returns a zero result and
// waitCtx.Err() without canceling the attempt, whose outcome WaitCommit then
// reports.
//
// Each accepted commit, including one by RetryCommit, is published to
// subscriptions as EventCommitted with CommitSourceOutOfBand.
//
// Provisional: Commit requires an idle runtime, returning sessiongate.ErrBusy
// during a run, another commit, or Reload, and sessiongate.ErrPendingCommit
// while an earlier commit is paused. Revisit if records must be authored
// out of band during an active run. An out-of-band commit's pause stays
// caller-observed through WaitCommit and RetryCommit rather than a dedicated
// pause subscription event (active automatic retry trouble and its clearance
// are surfaced via EventCommitStatus); revisit if subscribers need a pause event.
//
// It returns resourcegroup.ErrInvalid for a nil or zero receiver, nil waitCtx,
// or nil fn, resourcegroup.ErrGroupShuttingDown after Shutdown, the ownership
// context's error after lease loss, waitCtx.Err() if already ended, and
// session.ErrReloadRequired before entering modeCommit when the gate requires
// reload.
func (r *SessionRuntime) Commit(waitCtx context.Context, fn func(*Authoring) error) (session.CommitResult, error) {
	if !r.valid() || waitCtx == nil || fn == nil {
		return session.CommitResult{}, resourcegroup.ErrInvalid
	}
	r.mu.Lock()
	if err := r.ownedLocked(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	if r.mode == modeCommit && !r.commit.running {
		r.mu.Unlock()
		return session.CommitResult{}, sessiongate.ErrPendingCommit
	}
	if err := r.claimLocked(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	if err := waitCtx.Err(); err != nil {
		r.mu.Unlock()
		return session.CommitResult{}, err
	}
	if r.gate.ReloadRequired() {
		r.mu.Unlock()
		return session.CommitResult{}, session.ErrReloadRequired
	}
	op := r.startCommitLocked(CommitSourceOutOfBand, session.RunID{})
	// The gate's authoring callback hands its batch to this goroutine, which
	// runs fn and replies; the channels order all batch access.
	batches := make(chan *session.SessionCommit)
	replies := make(chan error)
	go r.finishCommit(op, func() (session.CommitResult, error) {
		return r.commitOpGate(op).Commit(func(b *session.SessionCommit) error {
			batches <- b
			return <-replies
		})
	})
	r.mu.Unlock()

	select {
	case b := <-batches:
		r.author(op, b, replies, fn)
	case <-op.done: // refused before authoring
		return r.observeCommit(op)
	}
	return r.awaitCommit(waitCtx, op)
}

// --- File-private authoring helpers ---

// errAuthorAborted aborts the gate's authoring when fn panics or exits its
// goroutine; it is never returned to callers.
var errAuthorAborted = errors.New("session runtime authoring aborted")

// live returns the batch while the callback runs.
func (a *Authoring) live() (*session.SessionCommit, error) {
	if a == nil || a.batch == nil {
		return nil, session.ErrBatch
	}
	return a.batch, nil
}

// author runs fn on the caller's goroutine and replies with its result. If fn
// panics or exits the goroutine, it aborts the gate's authoring and waits for
// the runtime to return to idle before the panic continues.
func (r *SessionRuntime) author(op *commitOp, b *session.SessionCommit, replies chan<- error, fn func(*Authoring) error) {
	a := &Authoring{batch: b, scope: r.sessionID}
	finished := false
	defer func() {
		a.batch = nil
		if finished {
			return
		}
		replies <- errAuthorAborted
		<-op.done
		r.mu.Lock()
		if r.unobservedCommit == op {
			r.unobservedCommit = nil
		}
		r.mu.Unlock()
	}()
	err := fn(a)
	a.batch = nil
	finished = true
	replies <- err
}
