// Package sessionruntime is the live owner of one isolated kernel Session.
// A SessionRuntime is a resourcegroup.Resource: it is resident in exactly one
// resourcegroup.Group, privately owns the passive session.Session bound to the
// Session's fenced History, and serves immutable snapshots. Loop sequencing,
// canonical submission coordination, and supervised model/tool work belong here,
// not on the passive Session aggregate or on resourcegroup.Group.
//
// Create and Load are typed domain entry points built on the generic
// resourcegroup.Create and resourcegroup.Load. Each passes a closure that builds
// the Session from the Handle's lease-fenced backend, so no registration with
// the Manager is needed and unrelated resource kinds coexist in the same Group.
// Dependency direction is sessionruntime to resourcegroup, never the reverse.
//
// Create allocates a SessionID after validating its inputs, commits the Session's
// creation record, and returns the ID even when a later step fails: an ID proves
// neither acceptance nor membership, and accepted history is never rolled back.
// An indeterminate Create can therefore orphan history if its caller abandons
// the ID. A successful root commit atomically makes the Session a permanent
// member of the Group, which lets a host recover the Group from the SessionID
// through groupstorage.Store.LookupGroup and Load it on another Manager.
//
// Snapshot, Shutdown, and the identity accessors are operational. Run and Cancel
// are provisional declarations that return ErrNotImplemented: a run is not
// started by construction or history replay, and execution admission,
// cancellation, and uncertainty reports need a concrete first interaction
// consumer before those signatures are final. This slice selects neither
// steering/queue behavior nor a public async handle.
package sessionruntime
