package sessionruntime

import (
	"context"
	"time"

	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessiongate"
	"github.com/stacklok/mecatl/kernel/toolexec"
)

// ConfigFunc constructs a SessionRuntime Config for id on Create or a cold
// Load. ctx is the hosting Group's ownership context (canceled on lease loss or
// shutdown rather than a single caller's wait cancellation). On a resident Load
// hit, ConfigFunc is not called; concurrent cold Loads invoke ConfigFunc once.
//
// Any error returned by ConfigFunc propagates verbatim and fails Create or Load
// without leaving a resident slot behind. On a cold Load, ConfigFunc runs
// before history replay, so id is not yet proven to exist or belong to the
// group. If a subsequent step (Config.Validate, history replay, or root commit)
// fails after ConfigFunc returns, ctx is not canceled for that single resource
// and Shutdown does not run, so ConfigFunc should avoid irreversible host-side
// registration until construction succeeds.
//
// Provisional: revisit post-replay loading hooks and host lifecycle attachment in #2667.
type ConfigFunc func(ctx context.Context, id sessionid.SessionID) (Config, error)

// StaticConfig wraps a prebuilt Config as a ConfigFunc.
func StaticConfig(cfg Config) ConfigFunc {
	return func(context.Context, sessionid.SessionID) (Config, error) {
		return cfg, nil
	}
}

// Config supplies the typed dependencies for constructing one SessionRuntime.
// It is copied by Create and Load; shared state captured by Session.Now, Clock,
// Invoker, ToolExecutor, and PrepareTurn must support concurrent use across any
// runtimes that share it, while per-runtime dependencies built by a ConfigFunc
// are scoped to that single runtime. A resident hit in Load returns the
// existing runtime without applying a different Config.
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
	// ModelPolicy optionally supplies the adapter-owned policy that normalizes
	// each ModelBinding authored through Authoring.ReplaceModelBinding and
	// computes each turn's private-replay parameters. When nil, it is
	// discovered from Invoker (see modelexec.PolicyOf); an explicit
	// ModelPolicy overrides discovery.
	//
	// A runtime whose Sessions switch providers mid-run needs a routing policy
	// (see modelexec.ModelPolicy). With no policy, bindings pass through
	// unchanged and requests use zero parameters, which fail closed on any
	// Private envelope (see modelrequest.Construct).
	ModelPolicy modelexec.ModelPolicy
	// ToolExecutor optionally classifies, prepares, and executes requested tool
	// calls via toolexec.Batch. Execute may be called concurrently for parallel
	// read waves; panics are not recovered, and ctx cancellation carries the
	// same causes as Invoker. When nil, each requested call is settled as
	// session.ToolNotInvokedUnavailable and the run continues.
	ToolExecutor toolexec.Executor
	// PrepareTurn optionally prepares session-scoped records before each fresh
	// turn's RequestCommit (never on RetryCommit). See TurnPreparer for
	// execution, cancellation, and error semantics.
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

// modelPolicy resolves ModelPolicy, falling back to discovery from Invoker.
func (c Config) modelPolicy() modelexec.ModelPolicy {
	if c.ModelPolicy != nil {
		return c.ModelPolicy
	}
	return modelexec.PolicyOf(c.Invoker)
}

// gateConfig derives the Session gate's configuration.
func (c Config) gateConfig(reload func(context.Context) (*session.Session, error), onCommit func(prev, next session.Snapshot, res session.CommitResult)) sessiongate.Config {
	return sessiongate.Config{Clock: c.Clock, CommitTimeout: c.CommitTimeout, Reload: reload, OnCommit: onCommit}
}
