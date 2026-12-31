package toolcatalog

import (
	"context"
	"fmt"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/views"
)

// SyncPolicy selects when Catalog.PrepareTurn authors a ReplaceToolCatalog of
// the projected catalog into session history. Every policy publishes nothing
// while Snapshot.ToolCatalog() already canonically matches the projection
// (same tools in the same order with identical Name, Description, and
// ArgumentSchema bytes).
type SyncPolicy int

const (
	// SyncExplicitOnly is the zero-value cache-safe default: publishes
	// ReplaceToolCatalog only when the session has no accepted catalog yet or
	// RequestSync was explicitly called.
	SyncExplicitOnly SyncPolicy = iota
	// SyncOnRunStart publishes on initial catalog absence, Turn 1 of a new run,
	// or explicit RequestSync; mid-run turns remain cache-stable unless
	// RequestSync is called.
	SyncOnRunStart
	// SyncOnChange publishes on any turn where the projected catalog differs
	// from Snapshot.ToolCatalog().
	SyncOnChange
)

// Valid reports whether p is one of the defined SyncPolicy values.
func (p SyncPolicy) Valid() bool {
	return p == SyncExplicitOnly || p == SyncOnRunStart || p == SyncOnChange
}

// String returns the kebab-case name of p, or "SyncPolicy(<n>)" for undefined
// values.
func (p SyncPolicy) String() string {
	switch p {
	case SyncExplicitOnly:
		return "explicit-only"
	case SyncOnRunStart:
		return "on-run-start"
	case SyncOnChange:
		return "on-change"
	default:
		return fmt.Sprintf("SyncPolicy(%d)", int(p))
	}
}

// CatalogFilter decides whether a registered tool entry is visible in a
// projected session.ToolCatalog for the current snapshot/turn (for example
// hiding tools by permission mode or agent tool ceilings). It must be pure and
// side-effect-free.
//
// CatalogFilter is advertisement-only: Catalog.Prepare gates calls against the
// accepted Snapshot.ToolCatalog(), not live filter output. Runtime policy
// enforcement on already-advertised tools belongs to PrepareInterceptor.
type CatalogFilter func(ctx context.Context, in FilterInput) (bool, error)

// FilterInput is the immutable input passed to a CatalogFilter during Project
// or PrepareTurn. Entry holds detached copies of Definition and Metadata.
type FilterInput struct {
	// Snapshot is the accepted session snapshot being projected against.
	Snapshot session.Snapshot
	// AdapterID is the registered ID of the Adapter that owns Entry.
	AdapterID string
	// Entry is a detached copy of the registered tool's definition and metadata.
	Entry ToolEntry
}

// --- Package-internal sync helpers ---

// catalogMatchesView reports whether current canonically matches want, as
// defined by SyncPolicy.
func catalogMatchesView(current session.ToolCatalogView, want *session.ToolCatalog) bool {
	if want == nil {
		return false
	}
	tools := current.Tools()
	if tools.Len() != len(want.Tools) {
		return false
	}
	for i, w := range want.Tools {
		cur := tools.At(i)
		if cur.Name() != w.Name || cur.Description() != w.Description ||
			!cur.ArgumentSchema().Equal(views.BorrowBytes(w.ArgumentSchema)) {
			return false
		}
	}
	return true
}

// replaceCatalogAuthor captures an owned copy of projected for atomic authoring.
func replaceCatalogAuthor(projected session.ToolCatalog) func(*sessionruntime.Authoring) error {
	owned := projected.Clone()
	return func(a *sessionruntime.Authoring) error {
		return a.ReplaceToolCatalog(owned)
	}
}
