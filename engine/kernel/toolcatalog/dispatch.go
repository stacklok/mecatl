package toolcatalog

import (
	"context"
	"sync/atomic"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/views"
)

var _ toolexec.Executor = (*Catalog)(nil)

// Classify implements toolexec.Executor by delegating in.Call to its owning
// Adapter.Classify with detached argument bytes. It is pure: it records no
// Catalog state, so Prepare resolves the owning adapter afresh. Unknown tools
// and calls scoped to another session return toolexec.ConcurrencySerial.
func (c *Catalog) Classify(in toolexec.ClassifyInput) toolexec.Concurrency {
	state := c.currentState()
	if state == nil || !c.ownsCall(in.Call.ID()) {
		return toolexec.ConcurrencySerial
	}
	name := in.Call.Name()
	rt, ok := state.tools[name]
	if !ok {
		return toolexec.ConcurrencySerial
	}
	return rt.reg.adapter.Classify(name, in.Call.Arguments().Copy())
}

// Prepare implements toolexec.Executor. It gates calls against the accepted
// Snapshot.ToolCatalog() and the currently registered owning adapter, then
// runs Config.PrepareInterceptors outer-to-inner around that Adapter.Prepare
// (see PrepareInterceptor). An adapter re-registered after Classify therefore
// serves the call when the tool name and ArgumentSchema bytes still match the
// advertised definition. On success the call is pinned to that adapter
// registration for Execute.
//
// Pre-invocation rejections settle as NotInvoked dispositions without error:
//   - session.ToolNotInvokedUnavailable when the catalog or tool is absent or
//     the advertised ArgumentSchema bytes differ from registration;
//   - session.ToolNotInvokedPolicyRejected when Prepare rewrites
//     Invocation.Name or, for in.Concurrency == ConcurrencyParallelRead, the
//     owning Adapter.Classify of the effective invocation is not
//     ConcurrencyParallelRead;
//   - session.ToolNotInvokedPreparationFailed when rewritten Arguments exceed
//     in.Limits or fail JSON encoding.
//
// It returns ErrInvalid when in.Concurrency is undefined or in.Snapshot or
// in.Call belongs to another session. Adapter and interceptor errors follow
// ErrPrepareFailed.
func (c *Catalog) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	state := c.currentState()
	if state == nil || ctx == nil || !in.Concurrency.Valid() ||
		in.Snapshot.SessionID() != c.sessionID || !c.ownsCall(in.Call.ID()) {
		return toolexec.Preparation{}, ErrInvalid
	}

	name := in.Call.Name()
	rt, advertised, ok := resolvePrepareTarget(state, in)
	if !ok {
		return notInvokedPreparation(session.ToolNotInvokedUnavailable), nil
	}

	pctx := PrepareContext{
		PrepareInput: in,
		AdapterID:    rt.reg.id,
		Advertised:   advertised,
		Metadata:     rt.entry.Metadata.Clone(),
	}
	chain := func(ctx context.Context, pctx PrepareContext) (toolexec.Preparation, error) {
		return rt.reg.adapter.Prepare(ctx, pctx.PrepareInput)
	}
	for i := len(c.prepareInterceptors) - 1; i >= 0; i-- {
		interceptor := c.prepareInterceptors[i]
		nextFn := chain
		chain = func(ctx context.Context, pctx PrepareContext) (prep toolexec.Preparation, err error) {
			var hopState atomic.Uint32
			defer func() {
				if hopState.Swap(hopClosed) == hopRunning {
					prep, err = toolexec.Preparation{}, ErrPrepareFailed
				}
			}()
			next := PrepareFunc(guardHop(&hopState, ErrPrepareFailed, nextFn))
			return interceptor(ctx, pctx, next)
		}
	}

	prep, err := chain(ctx, pctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return toolexec.Preparation{}, ctxErr
		}
		return toolexec.Preparation{}, ErrPrepareFailed
	}

	if prep.Invocation == nil || prep.NotInvoked != nil {
		return prep, nil
	}

	if rejected, reject := validatePreparedInvocation(rt, name, in.Limits, in.Concurrency, prep.Invocation); reject {
		return rejected, nil
	}

	c.setPin(in.Call.ID(), pinnedCall{reg: rt.reg, metadata: rt.entry.Metadata.Clone()})
	return prep, nil
}

// Execute implements toolexec.Executor. It runs Config.ExecuteInterceptors
// outer-to-inner around the Adapter.Execute of the registration that prepared
// the call, at most once per prepared call (see ExecuteInterceptor). It settles
// as session.ToolNotInvokedUnavailable without invoking any adapter when the
// call has no unconsumed Prepare pin, or when the tool is no longer registered
// to that same registration (for example after Unregister, even if the
// adapter ID was registered again); other calls are unaffected. An Execute
// already running completes on its adapter regardless of later inventory
// changes. It returns ErrInvalid when in.Invocation belongs to another
// session. Adapter and interceptor errors follow ErrExecuteFailed.
func (c *Catalog) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	state := c.currentState()
	if state == nil || ctx == nil || !c.ownsCall(in.Invocation.CallID()) {
		return toolexec.Outcome{}, ErrInvalid
	}

	pin, ok := c.takePin(in.Invocation.CallID())
	if !ok {
		return notInvokedOutcome(session.ToolNotInvokedUnavailable), nil
	}
	rt, found := state.tools[in.Invocation.Name()]
	if !found || rt.reg != pin.reg {
		return notInvokedOutcome(session.ToolNotInvokedUnavailable), nil
	}

	ectx := ExecuteContext{
		ExecuteInput: in,
		AdapterID:    pin.reg.id,
		Metadata:     pin.metadata,
	}
	chain := func(ctx context.Context, _ ExecuteContext) (toolexec.Outcome, error) {
		return pin.reg.adapter.Execute(ctx, in)
	}
	for i := len(c.executeInterceptors) - 1; i >= 0; i-- {
		interceptor := c.executeInterceptors[i]
		nextFn := chain
		chain = func(ctx context.Context, ectx ExecuteContext) (out toolexec.Outcome, err error) {
			var hopState atomic.Uint32
			defer func() {
				if hopState.Swap(hopClosed) == hopRunning {
					out, err = toolexec.Outcome{}, ErrExecuteFailed
				}
			}()
			next := ExecuteFunc(guardHop(&hopState, ErrExecuteFailed, nextFn))
			return interceptor(ctx, ectx, next)
		}
	}

	out, err := chain(ctx, ectx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return toolexec.Outcome{}, ctxErr
		}
		return toolexec.Outcome{}, ErrExecuteFailed
	}
	return out, nil
}

// --- File-private dispatch helpers ---

const (
	hopOpen uint32 = iota
	hopRunning
	hopFinished
	hopClosed
)

// guardHop enforces an interceptor's single-use, no-late-call next contract
// (see PrepareInterceptor) with one atomic state, so a late call cannot race
// the interceptor's return.
func guardHop[In, Out any](state *atomic.Uint32, fail error, hop func(context.Context, In) (Out, error)) func(context.Context, In) (Out, error) {
	return func(ctx context.Context, in In) (Out, error) {
		if !state.CompareAndSwap(hopOpen, hopRunning) {
			var zero Out
			return zero, fail
		}
		defer state.CompareAndSwap(hopRunning, hopFinished)
		return hop(ctx, in)
	}
}

func resolvePrepareTarget(state *registryState, in toolexec.PrepareInput) (registeredTool, session.ToolDefinitionView, bool) {
	name := in.Call.Name()
	cat, present := in.Snapshot.ToolCatalog()
	if !present {
		return registeredTool{}, session.ToolDefinitionView{}, false
	}
	advertised, found := lookupCatalogTool(cat, name)
	if !found {
		return registeredTool{}, session.ToolDefinitionView{}, false
	}
	rt, ok := state.tools[name]
	if !ok || !advertised.ArgumentSchema().Equal(views.BorrowBytes(rt.entry.Definition.ArgumentSchema)) {
		return registeredTool{}, session.ToolDefinitionView{}, false
	}
	return rt, advertised, true
}

func validatePreparedInvocation(
	rt registeredTool,
	requestedName string,
	limits codec.Limits,
	scheduledClass toolexec.Concurrency,
	inv *session.ToolInvocation,
) (toolexec.Preparation, bool) {
	if inv.Name != requestedName {
		return notInvokedPreparation(session.ToolNotInvokedPolicyRejected), true
	}

	// Check only Arguments (not *inv, whose authoring IDs are zero) before
	// MarshalJSON so oversized or malformed maps fail bounded.
	if err := codec.Check(inv.Arguments, limits); err != nil {
		return notInvokedPreparation(session.ToolNotInvokedPreparationFailed), true
	}

	if scheduledClass == toolexec.ConcurrencyParallelRead {
		effectiveJSON, err := inv.Arguments.MarshalJSON()
		if err != nil {
			return notInvokedPreparation(session.ToolNotInvokedPreparationFailed), true
		}
		if rt.reg.adapter.Classify(inv.Name, effectiveJSON) != toolexec.ConcurrencyParallelRead {
			return notInvokedPreparation(session.ToolNotInvokedPolicyRejected), true
		}
	}
	return toolexec.Preparation{}, false
}

func lookupCatalogTool(cat session.ToolCatalogView, name string) (session.ToolDefinitionView, bool) {
	for _, def := range cat.Tools().All() {
		if def.Name() == name {
			return def, true
		}
	}
	return session.ToolDefinitionView{}, false
}

func notInvokedOutcome(reason session.ToolNotInvokedReason) toolexec.Outcome {
	return toolexec.Outcome{
		NotInvoked: &session.ToolNotInvoked{Reason: reason},
	}
}

func notInvokedPreparation(reason session.ToolNotInvokedReason) toolexec.Preparation {
	d := notInvokedOutcome(reason)
	return toolexec.Preparation{NotInvoked: &d}
}
