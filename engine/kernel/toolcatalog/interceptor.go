package toolcatalog

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// PrepareContext carries the requested call, snapshot, limits, scheduling
// class, owning adapter metadata, and advertised definition into a
// PrepareInterceptor chain.
type PrepareContext struct {
	toolexec.PrepareInput
	// AdapterID is the registered ID of the owning Adapter.
	AdapterID string
	// Advertised is the matching definition from Snapshot.ToolCatalog().
	Advertised session.ToolDefinitionView
	// Metadata is a detached copy of the tool's registration metadata.
	Metadata ToolMetadata
}

// PrepareFunc invokes the next stage in a PrepareInterceptor chain, ending at
// the owning Adapter.Prepare.
type PrepareFunc func(ctx context.Context, in PrepareContext) (toolexec.Preparation, error)

// PrepareInterceptor wraps Adapter.Prepare in outer-to-inner order. It may
// short-circuit with a NotInvoked Preparation, inspect or rewrite inputs/outputs
// around next, or enforce policy/approval checks before returning; rewriting
// PrepareInput.Concurrency does not affect Catalog.Prepare's escalation check,
// which uses the original scheduled class. It may call next at most once, must
// wait for next to return before returning, and must not call next afterward;
// violations fail with ErrPrepareFailed without reaching inner stages on
// duplicate or late calls.
type PrepareInterceptor func(ctx context.Context, in PrepareContext, next PrepareFunc) (toolexec.Preparation, error)

// ExecuteContext carries the accepted effective invocation, limits, and owning
// adapter metadata into an ExecuteInterceptor chain.
type ExecuteContext struct {
	toolexec.ExecuteInput
	// AdapterID is the registered ID of the owning Adapter.
	AdapterID string
	// Metadata is a detached copy of the tool's registration metadata captured
	// when the call was prepared.
	Metadata ToolMetadata
}

// ExecuteFunc invokes the next stage in an ExecuteInterceptor chain, ending at
// the owning Adapter.Execute.
type ExecuteFunc func(ctx context.Context, in ExecuteContext) (toolexec.Outcome, error)

// ExecuteInterceptor wraps Adapter.Execute in outer-to-inner order. Its next
// obeys the same single-use, no-late-call rules as PrepareInterceptor, failing
// with ErrExecuteFailed. The owning Adapter always receives the original
// committed ExecuteInput. On the return path it may inspect, scrub, rewrite, or
// bound raw unreleased output in memory before the final Outcome returns to
// toolexec.
type ExecuteInterceptor func(ctx context.Context, in ExecuteContext, next ExecuteFunc) (toolexec.Outcome, error)
