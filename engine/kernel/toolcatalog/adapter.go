package toolcatalog

import (
	"context"
	"slices"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// Adapter is a pluggable local tool bundle registered with a Catalog (for
// example workspace tools, an MCP client adapter, delegation, or schedules).
// Implementations must be safe for concurrent Classify, Prepare, and Execute
// calls across parallel read waves and across Catalogs that share it.
type Adapter interface {
	// ID returns the adapter's nonempty valid UTF-8 registration identifier,
	// unique within a Catalog.
	ID() string

	// Classify follows the toolexec.Executor.Classify purity contract. It sees
	// raw JSON argument bytes both for the requested call and for the re-encoded
	// effective ToolInvocation.Arguments after Prepare, and must not retain or
	// mutate argsJSON.
	Classify(name string, argsJSON []byte) toolexec.Concurrency

	// Prepare translates an accepted requested call into effective invocation
	// intent or a pre-invocation NotInvoked disposition, following the
	// toolexec.Executor.Prepare contract.
	Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error)

	// Execute runs an accepted effective invocation at most once, following the
	// toolexec.Executor.Execute contract. Its raw output is first seen by
	// ExecuteInterceptors.
	Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error)
}

// ToolMetadata carries non-wire filter and policy hints owned by registration.
// It is never persisted in session.ToolCatalog. Assignment shares Tags; Clone
// detaches it.
type ToolMetadata struct {
	// ReadOnly hints that the tool is advertised as read-only for filtering or
	// policy checks. Scheduling authority remains Adapter.Classify.
	ReadOnly bool
	// Tags carries optional caller-defined classification labels.
	Tags []string
}

// Clone returns a copy of m with detached Tags storage.
func (m ToolMetadata) Clone() ToolMetadata {
	return ToolMetadata{
		ReadOnly: m.ReadOnly,
		Tags:     slices.Clone(m.Tags),
	}
}

// ToolEntry pairs one advertised session.ToolDefinition with its non-wire
// registration ToolMetadata. Assignment shares ArgumentSchema and Tags; Clone
// detaches both.
type ToolEntry struct {
	// Definition is the model-facing tool definition persisted when advertised.
	Definition session.ToolDefinition
	// Metadata holds non-wire registration hints passed to filters and interceptors.
	Metadata ToolMetadata
}

// Clone returns a deep copy of e with detached Definition.ArgumentSchema and
// Metadata.Tags storage.
func (e ToolEntry) Clone() ToolEntry {
	return ToolEntry{
		Definition: e.Definition.Clone(),
		Metadata:   e.Metadata.Clone(),
	}
}
