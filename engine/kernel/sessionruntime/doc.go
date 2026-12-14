// Package sessionruntime is the live owner of one isolated kernel Session.
// A SessionRuntime is a resourcegroup.Resource: it is resident in exactly one
// resourcegroup.Group and owns a sessiongate.Gate, which in turn owns the
// passive session.Session bound to the Session's fenced History and serializes
// its commits. Loop sequencing, canonical submission coordination, and
// supervised model work belong here, not on the passive Session aggregate or
// on resourcegroup.Group.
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
// # Operations
//
// A runtime has one exclusive active mode. Commit authors out-of-band records
// (model binding, instructions, tool catalog, usage) through a short-lived
// Authoring handle; Run drives one single-turn run through modelexec: it
// commits StartRun, inputs, and the ModelRequest atomically, wins final
// admission under group ownership, invokes Config.Invoker at most once,
// commits the outcome with best-effort usage, and closes the run out. Work
// runs on runtime-owned goroutines, so canceling a caller's wait never cancels
// it; WaitCommit and WaitRun observe it, and RetryCommit and RetryRun resubmit
// a batch whose acceptance is unknown without re-authoring or re-invoking.
// Cancel stops the active run without releasing the lease. Reload explicitly
// reconstructs accepted state after a commit reported ReloadRequired; it never
// runs automatically and grants no invocation authority. Shutdown cancels the
// active run, lets it record its interruption while the lease is still held,
// and bounds unresolved work by its drain context.
//
// # Provisional scope
//
// The caller-wait API shape of Run(waitCtx, in), WaitRun, and RetryRun (and
// whether Commit, WaitCommit, and RetryCommit share that observation model) is
// provisional pending the #2664 streaming and subscription design, where runs
// launch independently and callers attach a session or run event stream for
// deltas, stage transitions, human-in-the-loop prompts, and completion or pause
// outcomes. Runs are also single-turn: a response that requests tool calls
// settles each call as not invoked (unavailable) and ends the run with an error
// until tool execution lands (#2892). Commit requires an idle runtime. An
// active run in accepted history that this runtime does not drive, such as one
// revealed by Load or Reload, blocks Run with session.ErrTransition and is not
// reachable by Cancel, WaitRun, or RetryRun; recovering it is deferred (#2665).
// No steering, queuing, or streaming is selected here.
package sessionruntime
