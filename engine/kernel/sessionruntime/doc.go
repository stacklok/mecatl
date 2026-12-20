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
// Authoring handle and waits for the result; WaitCommit and RetryCommit observe
// or resubmit it. StartRun launches one run and returns a *Run handle at once:
// a runtime-owned driver goroutine runs sequential model → tool → model
// turns. The first turn commits StartRun, inputs, and the ModelRequest
// atomically; each turn wins final admission under group ownership, invokes
// Config.Invoker at most once, and commits the outcome with best-effort usage.
// The tool calls an accepted response requests are executed through
// Config.ToolExecutor with toolexec.Batch in read-parallel / mutate-serial
// waves: adjacent ConcurrencyParallelRead calls may overlap and commit their
// ToolDispositions independently while sibling reads remain in flight,
// ConcurrencySerial calls enforce serial barriers with durable
// immediate-barrier Prerequisites, and every requested call settles before the
// next turn's ModelRequest is committed; without a ToolExecutor each call is
// settled as unavailable and the run continues. A response whose terminal
// class is not session.ResponseTerminalNormal never executes its calls: the
// run is closed out with a reason derived from the class (limit, refusal,
// interrupted, or error) and a bulk tool closeout when calls were requested.
// The run is also closed out once a normal response requests no tools,
// RunInput.MaxModelSteps is reached, or it stops. ActiveRun returns the owned
// run. A Run is scoped to its own launch: Wait and Status observe it,
// RetryCommit resubmits a batch whose acceptance is unknown without
// re-authoring, re-preparing, or re-invoking, and Cancel stops it without
// releasing the lease. Canceling a caller's wait never cancels work. Reload explicitly reconstructs accepted state after a commit
// reported ReloadRequired; it never runs automatically and grants no
// invocation authority. Shutdown cancels the active run, lets it record its
// interruption while the lease is still held, and bounds unresolved work by
// its drain context. Observation, cancellation, and Shutdown signaling never
// wait on in-flight storage appends, and outcomes collected while storage waits
// remain transient until their commits are accepted.
//
// # Subscriptions
//
// Subscribe atomically captures the published Snapshot, the active Run, and a
// copy of the provisional tip cache, then delivers every later Event in causal
// order with no gap or duplicate. EventCommitted (one per locally applied
// accepted commit, chained by PrevHead) and EventReloaded carry durable state;
// run stage, pause, and end events and streamed model progress are
// runtime-local and never persisted. The provisional tip cache
// (ProvisionalInvocation) coalesces the active request's streamed progress
// within Config.Session.Policy.PayloadLimits and tracks any active transient
// trouble status (retry backoff, retry attempt, circuit-breaker wait, or
// slow-upstream stall). Trouble status is cleared explicitly via
// modelexec.InvocationStatusCleared or automatically on any ContentDelta or
// CallDelta (UsageSnapshot does not clear Status); when nothing active remains,
// SubscribeState.Provisional is nil. The cache stays frozen through its
// outcome commit, and is cleared when the outcome is accepted, when
// non-persistence is proven (EventProvisionalDiscarded), or silently when the
// run ends unresolved. If content or call deltas overflow PayloadLimits or
// conflict in branch or kind, the cache freezes (Truncated), publishes one
// EventProvisionalTruncated, and suppresses further content and call deltas
// while continuing to forward UsageSnapshot and Status updates (emitting
// InvocationStatusCleared if a suppressed delta clears an active trouble
// status). Each Subscription is bounded: unread EventModelProgress deltas in
// the queue tail coalesce in place by item/part/usage/status key (with
// ContentDelta/CallDelta removing any superseded unread status slot so causal
// clear ordering never inverts), obsolete progress is pruned when its request
// resolves, and any buffer overflow closes only that subscriber with
// ErrSubscriberLagged. Publishers never block on subscribers.
//
// # Provisional scope
//
// Live tool progress is not streamed: subscribers observe tool facts through
// EventCommitted and the coarse RunStageTools. Commit requires an idle runtime, and its pauses
// are reported to its caller rather than to subscriptions. An active run in
// accepted history that this runtime does not drive, such as one revealed by
// Load or Reload, makes a started run fail with session.ErrTransition and is
// not returned by ActiveRun; recovering it is deferred (#2665). No steering
// or queuing is selected here.
package sessionruntime
