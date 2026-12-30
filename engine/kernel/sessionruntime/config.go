package sessionruntime

import (
	"context"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// Config supplies the typed dependencies for constructing one SessionRuntime.
// It is copied by Create and Load; shared state captured by Session.Now, Clock,
// Invoker, ToolExecutor, and PrepareTurn remains caller-owned and must support
// concurrent use across runtimes. A resident hit in Load returns the existing
// runtime without applying a different Config.
type Config struct {
	// Session supplies passive Session policy, writer identity, and optional clock.
	Session session.Config
	// History supplies the explicit resource bounds of the Session's History.
	History history.Policy
	// Clock supplies the deterministic time domain for CommitTimeout,
	// CommitRetry backoff, and SettlementTimeout. Required.
	Clock resourcegroup.Clock
	// CommitTimeout bounds each storage append attempt. Required (> 0).
	CommitTimeout time.Duration
	// CommitRetry optionally configures automatic retry on uncertain storage
	// commits; the zero policy disables automatic retry (see CommitRetryPolicy).
	CommitRetry CommitRetryPolicy
	// SettlementTimeout bounds, on Clock, the post-cancellation grace period
	// for an already-admitted Invoker.Invoke or ToolExecutor.Execute call (not
	// uncanceled execution, Classify, Prepare, PrepareTurn, or commits).
	// Required (> 0). On expiry, the call is abandoned (see AbandonedWork,
	// ErrSettlementTimeout, and Observer).
	SettlementTimeout time.Duration
	// Observer optionally receives non-droppable host-level runtime
	// notifications. The zero value is a no-op.
	Observer Observer
	// Invoker is optional except for StartRun. Panics are not recovered. On
	// cancellation, ctx.Err() is context.Canceled; inspect context.Cause(ctx)
	// with errors.Is to distinguish Run.Cancel (toolexec.ErrCancelled) from
	// Shutdown (resourcegroup.ErrGroupShuttingDown) or lease loss (plain
	// context.Canceled).
	Invoker modelexec.Invoker
	// ToolExecutor optionally classifies, prepares, and executes requested tool
	// calls via toolexec.Batch. Execute may be called concurrently for parallel
	// read waves; panics are not recovered, and ctx cancellation carries the
	// same causes as Invoker. When nil, each requested call is settled as
	// session.ToolNotInvokedUnavailable and the run continues.
	ToolExecutor toolexec.Executor
	// PrepareTurn optionally prepares session-scoped records before each fresh
	// turn's RequestCommit (never on RetryCommit). It runs outside
	// sessiongate.Gate.Commit with the run's operation context (carrying the
	// same cancellation causes as Invoker) and must honor ctx.Done. Any
	// returned closure runs synchronously inside that turn's RequestCommit with
	// a scoped Authoring, after Turn 1's StartRun/inputs and before the
	// ModelRequest is built.
	//
	// Errors and cancellations before Turn 1's RequestCommit stop the run with
	// nothing committed (RunStageInitial); on Turn k+1, a non-cancellation
	// error closes out the run with session.RunEndedLimit when it matches
	// codec.ErrLimitExceeded and session.RunEndedError otherwise, while
	// cancellation closes out per StartRun. ReloadRequired and ownership loss
	// stop without calling PrepareTurn or writing. Panics in PrepareTurn or its
	// returned closure are not recovered.
	PrepareTurn TurnPreparer
}

// Validate checks both policies, the required writer identity, Clock,
// CommitTimeout, and CommitRetry without I/O, clock sampling, ID allocation, or
// calling injected code. A nil Session.Now is allowed, as in session.Config,
// and so are a nil Invoker, a nil ToolExecutor, and a nil PrepareTurn. Invalid
// policies propagate their own errors; a zero Session.InstanceID returns
// session.ErrInvalidConfig; a nil Clock, non-positive CommitTimeout or
// SettlementTimeout, or invalid CommitRetry returns sessiongate.ErrInvalid.
func (c Config) Validate() error {
	if err := c.Session.Policy.Validate(); err != nil {
		return err
	}
	if c.Session.InstanceID == 0 {
		return session.ErrInvalidConfig
	}
	if err := c.History.Validate(); err != nil {
		return err
	}
	if err := c.CommitRetry.Validate(); err != nil {
		return err
	}
	if err := c.gateConfig(nil, nil).Validate(); err != nil {
		return err
	}
	if c.SettlementTimeout <= 0 {
		return sessiongate.ErrInvalid
	}
	return nil
}

// --- Package-internal caller surface ---

// gateConfig derives the Session gate's configuration.
func (c Config) gateConfig(reload func(context.Context) (*session.Session, error), onCommit func(prev, next session.Snapshot, res session.CommitResult)) sessiongate.Config {
	return sessiongate.Config{Clock: c.Clock, CommitTimeout: c.CommitTimeout, Reload: reload, OnCommit: onCommit}
}
