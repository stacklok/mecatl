// Package sessionruntime is the live owner of one isolated kernel Session.
// A SessionRuntime is a resourcegroup.Resource resident in one
// resourcegroup.Group; it owns a sessiongate.Gate over the passive
// session.Session and coordinates run sequencing, storage submission, optional
// commit retries, and subscriber delivery.
//
// Create and Load wrap resourcegroup.Create and resourcegroup.Load without
// manager registration (dependency direction is sessionruntime to
// resourcegroup). Accepted history is never rolled back; Create's root commit
// atomically records Group membership so another Manager can locate and Load
// the Session by SessionID.
//
// # Operations
//
// A runtime runs in one exclusive active mode: idle, an out-of-band Commit or
// CloseInterruptedRun (sharing WaitCommit and RetryCommit, with Authoring for
// Commit), an active run (StartRun, ActiveRun, and its launch-scoped *Run
// handle), or an explicit Reload.
//
// StartRun launches a driver goroutine that runs sequential model → tool → model
// turns via modelexec.Interaction and toolexec.Batch (or settles calls as
// unavailable when ToolExecutor is nil) until a non-normal terminal response,
// a normal response with no tool calls, MaxModelSteps, cancellation, or error
// closes the run out. Canceling a caller's wait never cancels work. Reload
// reconstructs accepted state after ReloadRequired and never runs
// automatically. CloseInterruptedRun explicitly closes out a foreign active run
// already present in accepted history (for example after Load or Reload) with
// honest tool dispositions and session.RunEndedInterrupted without invoking the
// model or tools. Run.Cancel ends the run as session.RunEndedCancelled with
// context.Canceled. Shutdown cancels the active run, lets it record its
// session.RunEndedInterrupted closeout while the lease holds (its error also
// matching resourcegroup.ErrGroupShuttingDown), and bounds unresolved work by
// drainCtx; whichever signals a run first decides its ending.
// Observation, cancellation, and Shutdown signaling never wait on in-flight
// storage appends, and collected outcomes remain transient until accepted.
//
// # Commit retry
//
// Uncertain storage commits (session.ErrAcceptanceUnknown) pause for explicit
// RetryCommit by default. Configuring Config.CommitRetry (CommitRetryPolicy)
// instead retries resident run commits, out-of-band Commit, and
// CloseInterruptedRun automatically on Config.Clock, resubmitting only the
// frozen proposal without re-authoring or re-invoking (Create and manual
// RetryCommit remain single-attempt). Run.Cancel and Shutdown each wake an
// active backoff early once; lease loss or an expired Shutdown drain aborts
// backoff immediately, and unresolved retries fall back to the same paused
// state as manual mode.
//
// # Subscriptions
//
// Subscribe atomically captures SubscribeState (published Snapshot, ActiveRun,
// detached ProvisionalInvocation tip cache, and active CommitStatus) and
// delivers later Events in causal order without blocking publishers.
// EventCommitted and EventReloaded carry durable history; run events, streamed
// EventModelProgress, and EventCommitStatus are runtime-local and never
// persisted. Each Subscription has a bounded queue (overflow closes only that
// subscriber with ErrSubscriberLagged), coalesces unread EventModelProgress and
// EventCommitStatus updates in its queue tail, and prunes obsolete ephemeral
// events when structural events resolve them.
//
// # Provisional scope
//
// Live tool progress is not streamed, out-of-band Commit and
// CloseInterruptedRun pauses have no dedicated subscription event, and no
// steering or queuing is implemented. Load and Reload remain strictly passive:
// an active run already present in accepted history is not owned by ActiveRun
// and causes StartRun to fail with session.ErrTransition until the caller
// explicitly closes it out with CloseInterruptedRun.
package sessionruntime
