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

// TurnPreparer prepares optional pre-turn authoring for Config.PrepareTurn.
// Returning (nil, nil) is a no-op; see Config.PrepareTurn for execution,
// cancellation, and error semantics.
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
