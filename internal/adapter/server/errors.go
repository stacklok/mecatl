package server

import (
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/port"
)

// Sentinel errors the service returns; the gRPC and HTTP adapters map these to
// their respective status codes (codes.InvalidArgument / NotFound, HTTP 400 /
// 404).
var (
	// ErrManagementUnauthorized is deliberately resource-free: an unauthorized
	// caller learns neither backend support nor aggregate storage scope.
	ErrManagementUnauthorized = errors.New("server: management authorization required")
	// ErrMaintenanceExclusionUnavailable reports that destructive storage
	// maintenance cannot prove active-session exclusion in this deployment.
	ErrMaintenanceExclusionUnavailable = errors.New("server: storage maintenance exclusion unavailable")
	// ErrStorageHealthBackend is the sanitized aggregate-health backend failure.
	ErrStorageHealthBackend = errors.New("server: storage health unavailable")
	// ErrCleanupPlanStale reports that catalog candidates, scope, or policy changed
	// after dry-run. No item is deleted from a stale plan.
	ErrCleanupPlanStale = errors.New("server: cleanup plan is stale")
	// ErrCleanupUnsupported honestly reports a backend without indexed pruning.
	ErrCleanupUnsupported = errors.New("server: session cleanup is unsupported")
	// ErrCleanupBackend is the sanitized stable maintenance failure.
	ErrCleanupBackend = errors.New("server: storage maintenance failed")
	// ErrStaleRunControl is returned when a control (approve / cancel / steer)
	// carries an expected_run_id that does NOT name the run it would affect.
	// The control is refused and the current run is left untouched.
	//
	// It is a PRECONDITION-class failure, not a bad request: the request is
	// well-formed and the caller's belief was simply overtaken by events — the run
	// they meant to act on has already ended and another has begun. Adapters map
	// it to Aborted / HTTP 409 Conflict, alongside the other
	// you-lost-a-race sentinels (for example ErrProposalConflict), so a
	// client can distinguish "retry against the current run" from "fix your
	// arguments".
	ErrStaleRunControl = errors.New("server: control targets a run that is no longer current")
	// ErrAskNotPending means an exact run is live/rehydratable but the addressed
	// ordinary ask is unknown or was already consumed.
	ErrAskNotPending = errors.New("server: permission ask is not pending")
	// ErrPlanResolutionRequired keeps plan asks on their dedicated choreography;
	// detached ordinary controls must never consume or continue them.
	ErrPlanResolutionRequired = errors.New("server: plan ask requires plan resolution")
	// ErrInvalidArgument signals a malformed or missing required field.
	ErrInvalidArgument = errors.New("server: invalid argument")
	// ErrModelResetRequiresFork signals that resetting a session's model back to
	// the server default via SetModel would change the session's provider, which
	// requires ForkSession with reset_model.
	ErrModelResetRequiresFork = fmt.Errorf("%w: resetting model to server default requires ForkSession", ErrInvalidArgument)
	// ErrNotFound signals an unknown session id.
	ErrNotFound = errors.New("server: session not found")
	// ErrTeamNotFound signals an unknown team id. It is distinct from ErrNotFound
	// (whose message names a session) so a team lookup reports a team-appropriate
	// message rather than "session not found: team X". Adapters map it to the same
	// codes.NotFound / HTTP 404 as ErrNotFound.
	ErrTeamNotFound = errors.New("server: team not found")
	// ErrChildNotFound signals a CancelChild for a child id the session's
	// in-flight run does not hold live — unknown, or already finished (the
	// finished-as-you-pressed race). The wording is FAMILY-NEUTRAL ("child
	// agent", never "subagent"): it covers subagent, parallel-branch,
	// team-member, and background-shell child ids alike. Distinct from
	// ErrNotFound (whose message names a session) so the HTTP /cancel-child
	// mirror reports a child-appropriate message; adapters map it to the same
	// codes.NotFound / HTTP 404.
	ErrChildNotFound = errors.New("server: child agent not found or already finished")
	// ErrNoMCPProvider signals that an MCP inspection RPC requiring a live
	// provider (ReadMcpResource / GetMcpPrompt) was called but no MCP provider
	// is configured. Adapters map it to FailedPrecondition / HTTP 412.
	ErrNoMCPProvider = errors.New("server: no MCP provider configured")
	// ErrFailedStepRetryIneligible is the stable precondition sentinel returned when a
	// session cannot retry its failed model step from persisted conversation state.
	// Eligibility is based only on typed persisted state.
	ErrFailedStepRetryIneligible = fmt.Errorf("%w: failed-step retry is not eligible", ErrFailedPrecondition)
	// ErrFailedPrecondition signals the request is well-formed but the server is
	// in a state that forbids it — typically a server-side misconfiguration the
	// client cannot fix by changing its arguments (e.g. spawning a Mutating team
	// member when no EnvironmentForker is wired, or a member catalog that violates
	// the read-only-share invariant). Adapters map it to FailedPrecondition /
	// HTTP 412, distinguishing it from a bad request (ErrInvalidArgument).
	ErrFailedPrecondition = errors.New("server: failed precondition")
	// ErrEnvironmentLogicalRootUnavailable reports that the authenticated guest
	// could not attach the prepared repository worktree. The fixed wording is safe
	// for client transports and deliberately excludes daemon/backend detail.
	ErrEnvironmentLogicalRootUnavailable = fmt.Errorf("%w: Guest could not attach the prepared repository worktree", ErrFailedPrecondition)
	// ErrLearningUnavailable means reflection/proposal persistence is not wired.
	ErrLearningUnavailable = errors.New("server: learning proposals are not configured")
	// ErrAttemptVersionConflict reports an opaque expected-version CAS mismatch.
	ErrAttemptVersionConflict = errors.New("server: learning attempt version conflict")
	// ErrAttemptTerminalConflict reports a lifecycle state that cannot perform the requested control.
	ErrAttemptTerminalConflict = errors.New("server: learning attempt terminal conflict")
	// ErrAttemptLiveClaimConflict reports an attempt currently fenced by a live worker claim.
	ErrAttemptLiveClaimConflict = errors.New("server: learning attempt has a live claim")
	// ErrReflectionCancelled reports caller cancellation during explicit reflection.
	ErrReflectionCancelled = errors.New("server: reflection cancelled")
	// ErrReflectionDeadline reports an explicit reflection deadline.
	ErrReflectionDeadline = errors.New("server: reflection timed out")
	// ErrReflectionQueueFull reports bounded coordinator admission exhaustion.
	ErrReflectionQueueFull = errors.New("server: reflection queue is full")
	// ErrReflectionFailed is the sanitized typed boundary for provider or persistence faults.
	ErrReflectionFailed = errors.New("server: reflection service failed")
	// ErrProposalConflict reports a stale proposal version or invalid lifecycle transition.
	ErrProposalConflict = errors.New("server: proposal conflict")
	// ErrInternal signals a server-side fault that is NOT the client's fault — a
	// transport/protocol error talking to a downstream (e.g. an MCP server that
	// is connected but errors a read). Adapters map it to Internal / HTTP 500,
	// distinguishing it from a bad request (ErrInvalidArgument). It exists so the
	// MCP read methods can keep an unknown-server name as InvalidArgument while a
	// genuine fault on a known server is reported as a server error.
	ErrInternal = errors.New("server: internal error")
	// ErrTooManySessionEngines is returned by createSession when the per-session
	// engine registry is already at Config.MaxSessionEngines. It bounds the memory
	// growth (CWE-770) from per-session engines created (by a client-MCP session OR a
	// non-default provider/model selector) but never released via CloseSession /
	// EndSession — the gRPC/HTTP surfaces have no connection-teardown drain, so a
	// hostile authed client could otherwise grow the map unbounded. Releasing a
	// session frees a slot. Adapters map it to ResourceExhausted / HTTP 429, mirroring
	// ErrTooManyTeams.
	ErrTooManySessionEngines = errors.New("server: too many live per-session engines")
	// ErrSessionLeasedElsewhere is returned by the run-entry funnel
	// (StartRunContent / resumeFromAwaiting) when a cross-process session lease
	// for the id is held by a DIFFERENT, still-live
	// process: in a multi-replica deployment another replica owns this session, so
	// this one must NOT drive it (the single-writer invariant). It is the
	// composition-side surfacing of port.ErrLeaseHeld at the run-entry gate.
	// Adapters map it to FailedPrecondition / HTTP 409 Conflict — distinct from
	// ErrNoActiveRun: the session exists and is well-formed, it is just owned
	// elsewhere right now (a later retry, after the holder releases or its lease
	// lapses, can succeed). Only ever returned when a SessionLease is wired.
	ErrSessionLeasedElsewhere = errors.New("server: session is leased by another process")
	// ErrUnavailable is returned by the run-entry funnel (acquireLease, covering
	// StartRunContent + resumeFromAwaiting) when the server is DRAINING — it has
	// been asked to stop accepting new runs (mecak8s graceful shutdown).
	// A drained run-entry is rejected before leasing/launching so a rolling update
	// steers new traffic to a survivor. In-flight runs are cancelled (not drained
	// to completion); a same-process Approve on a LIVE run is NOT a new run-entry
	// and stays allowed (it delivers a verdict to an already-running run). Adapters
	// map it to Unavailable / HTTP 503. The gate starts false (byte-identical
	// default); Service.Drain arms it.
	ErrUnavailable = errors.New("server: draining, not accepting new runs")
	// ErrIdentityBrokerUnavailable is returned when the agent identity broker
	// cannot be reached to open a session's broker session, or its audit sink
	// does not accept the records an operation waits for. The session's agent
	// does not run without one. Adapters map it to Unavailable / HTTP 503; a
	// later retry can succeed.
	ErrIdentityBrokerUnavailable = errors.New("server: identity broker unavailable")
	// ErrBearerRejected is returned when the identity broker refuses the
	// request's access token at session open (token_used, subject_invalid)
	// before the request changed anything. It carries the authenticator's
	// bearer_rejected tag, so a client refreshes its access token and retries
	// once. Adapters map it to Unauthenticated / HTTP 401 with an invalid_token
	// challenge. It is never returned once a request has changed state.
	ErrBearerRejected = errors.New("server: access token rejected")
	// ErrSignInRequired is returned when the identity broker reports that the
	// user's authority was revoked (signed_out, upstream_revoked,
	// owner_action_required) at session open: a refreshed access token would be
	// refused too, so the client signs the user in again. Adapters map it to
	// Unauthenticated / HTTP 401 with an invalid_token challenge.
	ErrSignInRequired = errors.New("server: sign in required")
	// ErrIdentityBrokerSessionRefused is returned when the identity broker
	// refuses to pair the request's access token with the session's broker
	// session (owner_mismatch, session_owned). Adapters map it to
	// PermissionDenied / HTTP 403; retrying does not help.
	ErrIdentityBrokerSessionRefused = errors.New("server: identity broker refused the session")
	// ErrContextWindowUnavailable is a transient admission failure: running with
	// the speculative floor could irreversibly compact valid persisted history.
	ErrContextWindowUnavailable = errors.New("server: context window unavailable")
	// ErrNotAwaitingPlan is returned by ApprovePlan when the session is not parked
	// awaiting a PLAN-ORIGINATED permission ask (issue #206): either a run
	// is LIVE for the session (an approve mid-run — use the Converse ResumeApproval
	// frame for a live run), the session is not in StateAwaiting, or its pending
	// ask is a generic tool-permission ask rather than the plan-approval gate's
	// PresentPlan signalling call. It is a PRECONDITION failure (the session exists
	// and is well-formed, it is just not in the state this atomic RPC requires),
	// NOT a bad request. Adapters map it to FailedPrecondition / HTTP 409 Conflict
	// (distinct from ErrNoActiveRun's "known session, no live run" — here the
	// session may well be live, just not awaiting a plan ask).
	ErrNotAwaitingPlan = errors.New("server: session is not awaiting a plan approval")
	// Schedule-surface sentinels (internal/adapter/server/schedule.go). Defined
	// here so toStatus/writeServiceError map them in the one error-classification
	// chokepoint alongside the team/session sentinels.
	// ErrNoScheduleStore signals that no ScheduleStore is available — the
	// configured store backend does not expose one. Adapters map it to
	// Unimplemented / HTTP 501.
	ErrNoScheduleStore = errors.New("server: scheduled tasks are not supported by the configured store")
	// ErrNoEventLog signals that no durable EventLog
	// (port.EventLog) is configured — the configured store backend does not expose
	// one. It is the EventLog analogue of ErrNoScheduleStore:
	// StreamSessionEvents returns it so the wire adapters map to UNIMPLEMENTED
	// (HTTP 501), honestly reporting that the read-back surface is absent rather
	// than pretending an unknown id. ListSessions does NOT use it (it degrades to
	// an empty list via PrunableStore instead).
	ErrNoEventLog = errors.New("server: no durable event log configured")
	// ErrClientMCPUnsupported means this DEPLOYMENT does not accept
	// client-provided MCP servers on session creation (the listener-scoped
	// authority, applied to outbound MCP). It is the deployment's refusal, not the
	// build's: the RPC and the field exist, this deployment just does not offer
	// them, exactly as ErrNoEventLog reports a wired-storage fact one level up.
	// Both map to UNIMPLEMENTED / 501 for that reason, and a client that wants to
	// know BEFORE it asks reads mcp_servers_on_create from GetCompatibilityInfo.
	ErrClientMCPUnsupported = errors.New("server: client-provided MCP servers are not accepted on this deployment")
	// ErrClientMCPUnreachable means the deployment DID accept the request but at
	// least one requested MCP server could not be connected, so the session was
	// not created. It is the counterpart of ErrClientMCPUnsupported and a
	// deliberately DIFFERENT code: "this deployment refuses the field" is
	// permanent and a client should stop asking, while "your server did not
	// answer" is transient and retryable once the client's own endpoint is up.
	// Collapsing them into one code would make an SDK unable to tell a
	// misconfigured deployment from a sleeping sidecar.
	//
	// Creation is ALL-OR-NOTHING on the wire for the reason this sentinel exists:
	// a partially-mounted session is one the client cannot detect, since the
	// unreachable-server WARN goes to the operator's log and the create otherwise
	// returns a perfectly ordinary session id.
	ErrClientMCPUnreachable = errors.New("server: a requested client-provided MCP server could not be connected")
	// ErrSessionDeleteUnsupported means the configured store cannot physically
	// remove snapshots and their sidecars.
	ErrSessionDeleteUnsupported = errors.New("server: session deletion is not supported by the configured store")
	// ErrSchedulerNotRunning is returned by FireNow when a ScheduleStore IS
	// available (Create/Get/List/etc. all work) but no scheduler.Scheduler is
	// wired on this process (s.scheduler == nil — e.g. --scheduler was not
	// passed, or this is a store-only replica). It is distinct from
	// ErrNoScheduleStore (which means the STORE itself cannot hold schedules at
	// all): here the schedule exists and is well-formed, there is just no
	// in-process scheduler to drive a manual fire. Adapters map it to
	// FailedPrecondition / HTTP 412, the same class as ErrScheduleDisabled.
	ErrSchedulerNotRunning = errors.New("server: scheduler is not running")
	// ErrScheduleDisabled is returned by FireNow when the schedule is not enabled
	// (paused or done). It answers a port.ErrFireNowDisabled from the scheduler.
	// Adapters map it to FailedPrecondition / HTTP 412.
	ErrScheduleDisabled = errors.New("server: schedule is disabled")
	// ErrFireNowOverlap is returned by FireNow when the singleton overlap check
	// found a prior fire still running. It answers a port.ErrFireNowOverlap from the scheduler
	// and wraps it (the port-level sentinel a layer that may not import
	// this adapter — e.g. engine/agent's Schedule tool — matches via errors.Is,
	// the same create-seam default-true Singleton holding through every surface).
	// Adapters map it to FailedPrecondition / HTTP 412 (the schedule exists and
	// is well-formed, it is just running — the same precondition-failed class as
	// ErrScheduleDisabled; the two surfaces agree).
	ErrFireNowOverlap = fmt.Errorf("server: fire-now skipped (prior fire still running): %w", port.ErrFireNowOverlap)
	// ErrScheduleExhausted is returned by FireNow when a one-shot schedule has
	// already fired (FireCount > 0). It answers a port.ErrFireNowExhausted from the scheduler.
	// Adapters map it to FailedPrecondition / HTTP 412.
	ErrScheduleExhausted = errors.New("server: one-shot schedule already fired")
	// ErrScheduleNotLeader is returned by FireNow when this replica is not the
	// scheduler leader (a multi-replica deployment where a peer holds the
	// `__scheduler__` lease). It answers a port.ErrFireNowNotLeader from the scheduler. Adapters map it
	// to FailedPrecondition / HTTP 412; the message names the current leader
	// (when known) so a client can redirect.
	ErrScheduleNotLeader = errors.New("server: not the scheduler leader")
	// ErrScheduleSetupUnavailable is returned by SetUpSchedule and
	// RevokeScheduleGrant when this deployment cannot set schedules up: it runs
	// no identity broker or has schedule grants turned off (both calls), its
	// authorization server issues no schedule grants (no
	// schedule_grant_max_lifetime), or the request carries no access token to
	// convert (SetUpSchedule only). Adapters map it to FailedPrecondition / HTTP 412; retrying
	// does not help until an operator changes the deployment.
	ErrScheduleSetupUnavailable = errors.New("server: schedule setup is not available on this deployment")
	// ErrScheduleChanged is returned by UpdateSchedule when the request names
	// an expected_version and the stored spec is no longer that version: the
	// schedule changed since the caller read it, and nothing was written.
	// Adapters map it to FailedPrecondition / HTTP 412 with reason
	// schedule_changed; read the schedule again before editing it.
	ErrScheduleChanged = errors.New("server: the schedule changed since it was read")
	// ErrScheduleNeedsOwnerAction is returned when a scheduled run does not
	// start because its schedule's owner must set it up again: it changed
	// since setup, its horizon passed, its grant was revoked, the owner's
	// sign-in ended or was revoked, or the identity broker no longer holds
	// the grant of a schedule recorded as set up. It wraps ErrFailedPrecondition, so a
	// manual fire's adapters map it to FailedPrecondition / HTTP 412.
	ErrScheduleNeedsOwnerAction = fmt.Errorf("%w: the schedule needs owner action", ErrFailedPrecondition)
	// ErrScheduleEnded is returned when a scheduled run does not start
	// because its schedule was deleted. It wraps port.ErrScheduleNotFound.
	ErrScheduleEnded = fmt.Errorf("%w: the schedule was deleted", port.ErrScheduleNotFound)
)
