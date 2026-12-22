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
// Invoker, and ToolExecutor remains caller-owned and must support concurrent
// use across runtimes. A resident hit in Load returns the existing runtime
// without applying a different Config.
type Config struct {
	// Session supplies passive Session policy, writer identity, and optional clock.
	Session session.Config
	// History supplies the explicit resource bounds of the Session's History.
	History history.Policy
	// Clock supplies the deterministic time domain for CommitTimeout and
	// CommitRetry backoff. Required.
	Clock resourcegroup.Clock
	// CommitTimeout bounds each storage append attempt. Required (> 0).
	CommitTimeout time.Duration
	// CommitRetry optionally configures automatic retry on uncertain storage
	// commits (session.ErrAcceptanceUnknown) for resident run commits,
	// out-of-band SessionRuntime.Commit, and SessionRuntime.CloseInterruptedRun.
	// The zero policy disables automatic retry (manual pause mode). It does not
	// apply to SessionRuntime.Create or manual RetryCommit.
	CommitRetry CommitRetryPolicy
	// Invoker is optional for Create/Load/Snapshot/Commit/CloseInterruptedRun
	// and required by StartRun.
	// As documented on Load, a resident runtime is returned as is without
	// replacing its configured Invoker. Invoke runs on the runtime's driver
	// goroutine; panics are not recovered and crash the process. On
	// cancellation, ctx.Err() is context.Canceled; inspect context.Cause(ctx)
	// with errors.Is to distinguish Run.Cancel (toolexec.ErrCancelled) from
	// Shutdown (resourcegroup.ErrGroupShuttingDown) or lease loss (plain
	// context.Canceled).
	Invoker modelexec.Invoker
	// ToolExecutor optionally classifies, prepares, and executes the tool calls
	// a run's model responses request through toolexec.Batch. As with Invoker,
	// a resident runtime returned by Load keeps its configured ToolExecutor.
	// Consecutive ConcurrencyParallelRead calls may overlap across worker
	// goroutines while ConcurrencySerial calls run as serial barriers. Classify
	// and Prepare run on the runtime's driver goroutine and Execute may run on
	// worker goroutines for concurrent read waves; panics are not recovered and
	// crash the process. On cancellation, ctx.Err() is context.Canceled;
	// inspect context.Cause(ctx) with errors.Is to distinguish Run.Cancel
	// (toolexec.ErrCancelled) from Shutdown (resourcegroup.ErrGroupShuttingDown)
	// or lease loss (plain context.Canceled). When nil, each requested call is
	// settled as session.ToolNotInvokedUnavailable and the run continues to its
	// next model turn.
	ToolExecutor toolexec.Executor
}

// Validate checks both policies, the required writer identity, Clock,
// CommitTimeout, and CommitRetry without I/O, clock sampling, ID allocation, or
// calling injected code. A nil Session.Now is allowed, as in session.Config,
// and so are a nil Invoker and a nil ToolExecutor. Invalid policies propagate
// their own errors; a zero Session.InstanceID returns session.ErrInvalidConfig;
// a nil Clock, non-positive CommitTimeout, or invalid CommitRetry returns
// sessiongate.ErrInvalid.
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
	return c.gateConfig(nil, nil).Validate()
}

// gateConfig derives the Session gate's configuration.
func (c Config) gateConfig(reload func(context.Context) (*session.Session, error), onCommit func(prev, next session.Snapshot, res session.CommitResult)) sessiongate.Config {
	return sessiongate.Config{Clock: c.Clock, CommitTimeout: c.CommitTimeout, Reload: reload, OnCommit: onCommit}
}
