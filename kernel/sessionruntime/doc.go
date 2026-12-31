// Package sessionruntime is the live owner of one isolated kernel Session.
// A SessionRuntime is a resourcegroup.Resource resident in a
// resourcegroup.Group; it wraps a sessiongate.Gate over the passive
// session.Session to coordinate runs, storage commits, optional commit retries,
// and live subscriptions.
//
// Obtain a runtime with Create, Load, or Get (which wrap resourcegroup.Create,
// resourcegroup.Load, and resourcegroup.Get). A runtime executes one exclusive
// active operation at a time:
//   - StartRun / ActiveRun / *Run: multi-turn model → tool → model execution
//     via modelexec.Interaction and toolexec.Batch, with optional pre-turn
//     authoring via Config.PrepareTurn.
//   - Commit / WaitCommit / RetryCommit: out-of-band record authoring via
//     Authoring.
//   - CloseInterruptedRun: explicit closeout of a foreign active run already
//     in accepted history (for example after Load or Reload following a crash).
//   - Reload: explicit reconstruction after ReloadRequired (never automatic).
//
// Subscribe atomically captures SubscribeState (published Snapshot, ActiveRun,
// detached ProvisionalInvocation, and active CommitStatus) and delivers later
// Events in causal order on a bounded per-subscriber queue.
//
// Accepted history is never rolled back, and canceling a caller's wait context
// never cancels runtime work. Uncertain commits (session.ErrAcceptanceUnknown)
// pause for explicit RetryCommit unless Config.CommitRetry is configured.
// Canceled model and tool calls that ignore cancellation are abandoned after
// Config.SettlementTimeout (or Shutdown's drain), reported through
// EventWorkAbandoned and Config.Observer. Load and Reload are passive: a
// foreign active run blocks StartRun with session.ErrTransition until closed
// via CloseInterruptedRun.
//
// Provisional: live tool progress is not streamed, out-of-band Commit and
// CloseInterruptedRun pauses have no dedicated subscription event, and no
// steering or queuing is implemented.
package sessionruntime
