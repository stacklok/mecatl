package sessionruntime

import (
	"context"
	"slices"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// TurnPrepareInput is the immutable context passed to Config.PrepareTurn
// before a turn's RequestCommit.
type TurnPrepareInput struct {
	// Snapshot is the accepted session state before this turn. On Turn 1 it
	// reflects idle state before StartRun; on Turn k+1 it includes Turn k's
	// ModelResponse and all settled ToolDispositions.
	Snapshot session.Snapshot
	// RunID is zero on Turn 1 (before StartRun is accepted) and the active
	// run's accepted RunID on Turn k+1.
	RunID session.RunID
	// Turn is the 1-based next model turn number (1, 2, ...).
	Turn int
	// Limits is a copy of Config.Session.Policy.PayloadLimits.
	Limits codec.Limits
}

// TurnPreparer prepares optional session-scoped records before each fresh
// turn's RequestCommit (never on RetryCommit). It runs outside
// sessiongate.Gate.Commit with the run's operation context (carrying the same
// cancellation causes as Config.Invoker) and must honor ctx.Done. Returning
// (nil, nil) is a no-op; any returned closure runs synchronously inside that
// turn's RequestCommit with a scoped Authoring, after Turn 1's StartRun/inputs
// and before the ModelRequest is built. Panics in the preparer or its returned
// closure are not recovered.
//
// Errors and cancellations before Turn 1's RequestCommit stop the run with
// nothing committed (RunStageInitial); on Turn k+1, a non-cancellation error
// closes out with session.RunEndedLimit when it matches codec.ErrLimitExceeded
// and session.RunEndedError otherwise, while cancellation closes out per
// SessionRuntime.StartRun.
type TurnPreparer func(ctx context.Context, in TurnPrepareInput) (func(*Authoring) error, error)

// ComposeTurnPreparers combines fns into one TurnPreparer that skips nil
// entries, runs the remaining preparers sequentially in order (short-circuiting
// on the first error), and composes any non-nil returned authoring closures to
// run in the same order inside the turn's RequestCommit, so overlapping
// replacements follow session.SessionCommit semantics. When every preparer is
// nil or returns (nil, nil), the composed preparer returns (nil, nil).
func ComposeTurnPreparers(fns ...TurnPreparer) TurnPreparer {
	active := slices.DeleteFunc(slices.Clone(fns), func(fn TurnPreparer) bool { return fn == nil })
	return func(ctx context.Context, in TurnPrepareInput) (func(*Authoring) error, error) {
		var authors []func(*Authoring) error
		for _, fn := range active {
			author, err := fn(ctx, in)
			if err != nil {
				return nil, err
			}
			if author != nil {
				authors = append(authors, author)
			}
		}
		if len(authors) == 0 {
			return nil, nil
		}
		return func(a *Authoring) error {
			for _, author := range authors {
				if err := author(a); err != nil {
					return err
				}
			}
			return nil
		}, nil
	}
}
