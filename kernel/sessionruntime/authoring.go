package sessionruntime

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessiongate"
)

// Authoring adds non-run-control records to one SessionRuntime.Commit or
// Config.PrepareTurn closure's batch, scoped to the runtime's Session. It is
// valid only while the callback runs and must be used from that goroutine;
// afterward, and for a nil or zero Authoring, every method returns
// session.ErrBatch. Each method has the semantics of the like-named
// session.SessionCommit addition, and a failed addition leaves earlier
// additions unchanged.
type Authoring struct {
	batch  *session.SessionCommit
	scope  sessionid.SessionID
	policy modelexec.ModelPolicy
}

// ReplaceModelBinding adds a complete Session-scoped ModelBinding replacement.
// With a model policy (see Config.ModelPolicy), the normalized copy from
// ModelPolicy.NormalizeBinding is committed and its error is returned
// unchanged, leaving the batch untouched; otherwise v is added as given.
func (a *Authoring) ReplaceModelBinding(v session.ModelBinding) error {
	b, err := a.live()
	if err != nil {
		return err
	}
	if a.policy != nil {
		if v, err = a.policy.NormalizeBinding(v); err != nil {
			return err
		}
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
// the caller's goroutine with an Authoring invalidated on return or panic; a
// panic discards the batch and propagates. An fn error or gate refusal ends the
// commit without storage I/O, as in sessiongate.Gate.Commit, whose CommitResult
// and error Commit otherwise returns.
//
// Once authored, storage submission is bounded by group ownership and
// Config.CommitTimeout, retrying uncertain commits automatically when
// Config.CommitRetry is enabled (see CommitRetryPolicy). An unresolved
// session.ErrAcceptanceUnknown leaves the frozen batch paused for RetryCommit
// or WaitCommit (and emits CommitStatusCleared if automatic retries ran). If
// waitCtx ends first, Commit returns a zero result and waitCtx.Err() without
// canceling the attempt; observe its outcome with WaitCommit. Each accepted
// commit is published as EventCommitted with CommitSourceOutOfBand.
//
// Refusals before authoring return resourcegroup.ErrInvalid (nil/zero receiver,
// nil waitCtx, or nil fn), resourcegroup.ErrGroupShuttingDown (or the ownership
// context's error), sessiongate.ErrPendingCommit, sessiongate.ErrBusy,
// waitCtx.Err(), or session.ErrReloadRequired.
//
// Provisional: requires an idle runtime and leaves out-of-band pauses
// caller-observed through WaitCommit/RetryCommit; revisit if runs need
// concurrent out-of-band authoring or subscribers need a pause event.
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

// --- Package-internal authoring helpers ---

// runAuthoring runs fn synchronously against b with a scoped Authoring
// invalidated on return or panic.
func (r *SessionRuntime) runAuthoring(b *session.SessionCommit, fn func(*Authoring) error) error {
	a := &Authoring{batch: b, scope: r.sessionID, policy: r.policy}
	defer func() { a.batch = nil }()
	return fn(a)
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
	a := &Authoring{batch: b, scope: r.sessionID, policy: r.policy}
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
