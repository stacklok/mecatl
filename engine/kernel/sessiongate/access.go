package sessiongate

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Access is the live operational surface of one gated Session, excluding
// lifecycle controls (Reload and Shutdown) that remain on concrete *Gate.
//
// *Gate implements Access directly as a single-attempt, policy-free barrier.
// Higher layers (such as sessionruntime) may wrap a *Gate in an Access
// decorator — for example to retry uncertain commits automatically — provided
// every implementation upholds these invariants:
//
//   - Snapshot returns the latest locally applied accepted Snapshot without
//     blocking on in-flight storage appends.
//   - Commit invokes author at most once; if the submitted batch returns
//     session.ErrAcceptanceUnknown, a decorator may resubmit that exact frozen
//     pending batch via Retry without re-authoring.
//   - Retry resubmits an existing paused frozen batch strictly once without
//     re-authoring.
//   - Admit grants execution admission only while the underlying gate is open,
//     owned, idle, and not awaiting reload.
type Access interface {
	Snapshot() (session.Snapshot, error)
	Commit(author func(*session.SessionCommit) error) (session.CommitResult, error)
	Retry() (session.CommitResult, error)
	Admit(opCtx context.Context) (*Admission, error)
}

var _ Access = (*Gate)(nil)
