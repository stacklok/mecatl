package modelexec

import (
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
)

// ModelPolicy is the adapter-owned policy for one Session's ModelBinding and
// private replay. Implementations must be safe for concurrent use across
// sessions, authoring callbacks, and run drivers. A multi-provider routing
// Invoker must implement ModelPolicy directly, dispatching both methods by
// APIFlavor or Route; see PolicyOf for decorators.
type ModelPolicy interface {
	// NormalizeBinding validates b against the adapter's constraints, failing
	// closed on an unsupported APIFlavor, and returns a detached copy with
	// canonical Settings.Options (for example via the adapter's ModelOptions.Map).
	// It is idempotent, never injects default control values (Settings keeps
	// its explicit-controls contract), and does not mutate b or its
	// caller-owned maps and slices.
	NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error)
	// ReplayParameters computes the chronological-v1 parameters for target from
	// observed, the distinct private-envelope metadata tuples in the source
	// history. It may select compatible same-provider or provider-permitted
	// cross-model tuples, set OmitUnmatchedPrivate for foreign or incompatible
	// ones, or return an error to fail closed on unsupported same-adapter kinds
	// or versions. Argument lifetime and content follow
	// modelrequest.ConstructWithPolicy.
	ReplayParameters(target session.ModelBindingView, observed []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error)
}

// PolicyOf returns the ModelPolicy that governs inv: inv itself when it
// implements ModelPolicy, else the first implementation found by following
// Unwrap() Invoker through decorators, at most 16 hops deep. It returns nil for
// a nil inv, a chain without a ModelPolicy, or a cyclic or over-deep chain.
//
// A decorator should expose Unwrap() Invoker only when it is transparent to
// ModelBinding and private-replay policy (for example retries, timeouts, or
// observation); otherwise it must implement ModelPolicy directly.
func PolicyOf(inv Invoker) ModelPolicy {
	cur := inv
	for range maxPolicyUnwrapHops + 1 {
		if cur == nil {
			return nil
		}
		if p, ok := cur.(ModelPolicy); ok {
			return p
		}
		u, ok := cur.(interface{ Unwrap() Invoker })
		if !ok {
			return nil
		}
		cur = u.Unwrap()
	}
	return nil
}

// --- File-private ---

// maxPolicyUnwrapHops bounds the decorator chain PolicyOf walks, so a cyclic
// Unwrap terminates.
const maxPolicyUnwrapHops = 16
