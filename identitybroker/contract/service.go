// Package contract is the identity broker's contract: the Service interface,
// its requests and results, its errors and reasons, definition references,
// and ceilings. It imports only the standard library and golang-jwt/jwt/v5.
// The contract is not stable; it changes with the broker.
package contract

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Service is the contract between Mecatl and the identity broker: every call
// Mecatl makes goes through it, whether the broker runs in process or as its
// own service. Requests and results are plain values owned by this package,
// and every error is an *Error carrying a Code and, where the design defines
// one, a Reason. Package identitybroker implements it and aliases its types.
//
// Behavior every implementation provides:
//
//   - OpenSession for a host session that already has an open broker session
//     returns that session when the incarnation and owner match. A different
//     owner fails with CodePermissionDenied and ReasonSessionOwned; a different
//     incarnation fails with CodeAlreadyExists.
//   - OpenSession with no access token pairs the broker session with the
//     owner the caller reports, and the session holds no refresh token.
//   - FindSession finds the open broker session from its root host session.
//   - A closed broker session is never reopened. It refuses registration and
//     calls with its closing reason, such as ReasonSessionClosed with
//     CodeFailedPrecondition, and a later OpenSession for the same host
//     session opens a new broker session with a new ID.
//   - RegisterAgent refuses a request whose owner differs from the broker
//     session's owner with CodePermissionDenied: one session tree has one
//     owner. It also refuses, with CodePermissionDenied, an agent with no
//     parent whose host session or incarnation is not the broker session's
//     root host session or incarnation, an agent whose parent is not
//     registered to the session or whose reported parent host session is not
//     the parent's recorded host session, an agent whose stand-in parent
//     (StandInParent) is not the session's root agent, and a new agent whose
//     definition reference is not exactly one the broker loaded. A stand-in
//     parent mark with no parent is CodeInvalidArgument.
//   - In a session opened from a schedule's grant, RegisterAgent refuses,
//     with CodePermissionDenied, an agent with no parent whose definition's
//     source or name is not the schedule's; its revision is whichever the
//     broker loaded. In a run's session, that agent's effective ceiling is
//     its definition's narrowed to the schedule's ceiling, so a server added
//     after setup stays out until the schedule is renewed; in a setup's
//     session it is the definition's own. An agent registered before, in
//     another session, keeps its effective ceiling when it registers in a
//     run's session; AuthorizeCall holds its calls there to the schedule's
//     ceiling as well.
//   - Registering the same incarnation again returns the same agent with a
//     fresh credential, so a lost response or an expiring credential is
//     handled by registering again. Registering it into a new broker session
//     moves it there, keeping its identity. A registration of the same
//     incarnation with a different owner, host session, definition
//     reference, parent, or stand-in parent mark fails with
//     CodeAlreadyExists and changes nothing.
//     An agent registering again is not checked against the definitions
//     loaded now: it keeps the definition it registered with.
//   - A failed registration leaves any earlier registration as it was. A
//     registration that keeps losing a race to other registrations of the
//     same incarnation fails with CodeAborted; registering again succeeds.
//   - Agents with different incarnations are different agents. An agent's
//     subject is its SPIFFE ID, spiffe://<trust domain>/agent/<ag_
//     identifier>, which carries no definition name, incarnation, or
//     ancestry; identitybroker.CheckRegistration checks that form, and a
//     caller holding an earlier registration of the incarnation checks the agent is the same.
//   - A broker session ID the broker never issued is refused with
//     CodePermissionDenied.
//   - Invalid requests fail with CodeInvalidArgument.
//
// An implementation that converts access tokens at session open (design step
// (3); identitybroker.Broker with identitybroker.WithAuthServer) also:
//
//   - Refuses, without calling AS-1, an access token whose sub_id, read
//     without verification, is not the reported owner, with
//     CodePermissionDenied and ReasonOwnerMismatch, or is missing or not of
//     format iss_sub, with CodeUnauthenticated and ReasonSubjectInvalid; and
//     an open of a session whose verified owner is another user, with
//     ReasonSessionOwned. A broker session has two owners: the one the
//     caller reported, which pairs it, and the verified owner, recorded only
//     when AS-1 first accepts a token for it.
//   - Exchanges the token at AS-1 for a refresh token the session holds,
//     never past the session's hard expiry, and reports it in
//     Session.HoldsRefreshToken. A token AS-1 may already have converted,
//     for any session, is never presented to AS-1 again: an open repeating
//     it returns the session as it is when the session holds a live refresh
//     token, and fails with ReasonTokenUsed otherwise. AS-1's token_used and
//     its refusal of the token fail with CodeUnauthenticated and
//     ReasonTokenUsed or ReasonSubjectInvalid, after which the client
//     refreshes its access token and opens again; a user-wide revocation
//     fails with ReasonSignedOut, ReasonUpstreamRevoked, or
//     ReasonOwnerActionRequired and the reason's code, after which the user
//     signs in again; an unavailable AS-1 fails with
//     CodeUnavailable, and any other failure with CodeInternal. A failed
//     exchange leaves an existing session paired, with any refresh token it
//     held, and closes one the open created: a refused open never leaves a
//     session. An answer that does not match the request or cannot be
//     decoded closes the session.
//   - Returns only once the open's record is accepted. Otherwise the open
//     changes nothing and fails with ReasonRecordNotAccepted: with
//     CodeUnauthenticated when it converted the request's token, which is
//     spent, so the client refreshes it before opening again, and
//     CodeUnavailable otherwise.
//     When the session closes while AS-1 converts the token, the open fails
//     with CodeFailedPrecondition and ReasonSessionClosed and the session
//     keeps no refresh token; the token has been spent, so the client
//     refreshes it before opening again.
//   - Closes a session with ReasonSessionClosed when its refresh token's
//     expiry, the session's hard expiry, passes: from then on every call
//     finds it closed, and the next OpenSession for its host session opens a
//     new broker session.
//
// No request names the calling workload: the broker authenticates it itself,
// and Mecatl gets a Service from identitybroker.NewInProcess, whose
// implementations provide this behavior by implementing identitybroker.Core.
type Service interface {
	// OpenSession opens the broker session for a root host session, or returns
	// the one already open for it.
	//
	// An open naming a schedule (OpenSessionRequest.ScheduleID) opens it from
	// the schedule's grant instead of an access token: its stored grant for
	// a run, or the pending setup's for the setup's own listing session. The
	// host session's open broker session is returned as it is only when the
	// same schedule opened it; a session opened from another schedule, or
	// for a user, fails with CodeAlreadyExists either way. The checks run in
	// order, none calling AS-1:
	//   - a reported owner that is not the schedule's recorded owner:
	//     CodePermissionDenied, ReasonOwnerMismatch for a run, and
	//     ReasonSessionOwned for a setup's session;
	//   - a deleted schedule: CodeFailedPrecondition, ReasonScheduleEnded;
	//   - for a run, a schedule revoked without a deletion and not set up
	//     again since: CodeFailedPrecondition, ReasonSetupRequired;
	//   - for a run, a schedule holding no stored grant: the session opens
	//     with none, as an open without an access token does, and its gateway
	//     calls fail with ReasonNoGrant; for a setup's session, a setup that
	//     is not pending: CodeFailedPrecondition;
	//   - for a run, a digest (OpenSessionRequest.Digest) other than the one
	//     the schedule's setup stored, its version included:
	//     CodeFailedPrecondition, ReasonSetupRequired; so is a repeated open
	//     of a run's session with another digest than the one it opened with;
	//   - a grant past its horizon: CodeFailedPrecondition,
	//     ReasonSetupRequired.
	// The grant is then exchanged at AS-1 for the session's refresh token,
	// which ends no later than the horizon, and, for a setup's session, than
	// the setup lapses, and is held for the schedule's recorded owner, whom a
	// call's run owner must equal. A setup has one listing session, which
	// every open of the setup returns while it is open, and which closes once
	// the setup is completed, cancelled, replaced, revoked, or lapses; a setup
	// that ends during the open's exchange fails it with
	// CodeFailedPrecondition. AS-1's revocation
	// of the grant fails with ReasonScheduleEnded after a deletion and
	// ReasonSetupRequired otherwise, as does a grant AS-1 no longer accepts
	// once its horizon has passed; other failures are as for an access token.
	// Each refusal by an end of the schedule's authority also names that end
	// in Error.ScheduleEnd (horizon reached, schedule changed, revoked at
	// AS-1 or at the broker, deleted), which its record carries, since one
	// reason covers several of them. A run's open whose
	// record is not accepted is tried once more, then fails with
	// CodeUnavailable and ReasonRecordNotAccepted.
	OpenSession(ctx context.Context, req OpenSessionRequest) (Session, error)
	// FindSession returns the open broker session for a root host session, and
	// whether one is open. While an open of the host session is creating a
	// new broker session, it waits for that open to end, so a find-then-close
	// closes the session the open made; a cancelled wait fails with
	// CodeUnavailable.
	FindSession(ctx context.Context, req FindSessionRequest) (Session, bool, error)
	// CloseSession closes a broker session with a closing reason, or a root
	// host session's (CloseSessionRequest.RootHostSessionID), without
	// waiting for an open in progress. Closing an already closed session
	// succeeds and keeps its first reason.
	CloseSession(ctx context.Context, req CloseSessionRequest) error
	// RegisterAgent registers an agent instance in an open broker session and
	// returns its reference and credential.
	RegisterAgent(ctx context.Context, req RegisterAgentRequest) (Registration, error)
	// AuthorizeCall decides whether the agent presenting the credential may
	// make an MCP call, and returns the gateway token when it may. A denial is
	// an error, so a caller that ignores the result cannot dispatch.
	//
	// The checks run in order, each failing as shown:
	//   - an invalid request: CodeInvalidArgument, recorded naming only the
	//     calling workload;
	//   - an unknown session: as for any call;
	//   - a closed session: its closing reason;
	//   - a rejection report for an attempt never issued, or already
	//     reported: CodePermissionDenied, ReasonDenied;
	//   - a session that holds no refresh token: CodeFailedPrecondition,
	//     ReasonNoGrant;
	//   - in a schedule setup's listing session, a call that is not a
	//     listing: CodePermissionDenied, ReasonDenied; and a listing once the
	//     setup is no longer pending: CodeFailedPrecondition,
	//     ReasonSessionClosed, closing the session;
	//   - a credential that does not verify for the session: as
	//     VerifyCredential refuses it;
	//   - a run the broker knows bound to another agent or acting under
	//     another delegation; a new run naming no delegation from an agent
	//     that is not a root instance; a run naming a delegation not reported
	//     for this run and agent; or a run owner that is not the run's owner
	//     and the grant's owner: CodePermissionDenied, ReasonDenied;
	//   - a server no gateway routes: CodePermissionDenied, ReasonDenied;
	//   - a call the acting agent's effective ceiling does not allow (its
	//     definition's ceiling, narrowed by its parent's when it registered):
	//     a tool the ceiling excludes, a tool not on a server's list of the
	//     only tools it allows, or a tool on a server it does not grant, or a
	//     listing of a server it does not grant, and, in a scheduled run's
	//     session, such a call the schedule's ceiling does not allow:
	//     CodePermissionDenied, ReasonDenied, recorded with the ceiling
	//     checked, the two intersected in a run;
	//   - in a scheduled run's session, a tools/call of a tool not on the
	//     schedule's tool list (Session.Tools), from any instance in the run:
	//     CodePermissionDenied, ReasonDenied.
	//
	// A call that passes the run checks records a run the broker had not
	// seen: as a root run of the acting agent with the reported owner, or, for
	// a call naming a reported delegation, as that delegation's run.
	//
	// Then the broker obtains a fresh gateway token for this call alone,
	// failing as shown:
	//   - the gateway's authorization server not bound, or an authorization
	//     server or the broker's records unavailable: CodeUnavailable;
	//   - a reported attempt that does not match the call:
	//     CodePermissionDenied, ReasonDenied;
	//   - the session closed during the call: its closing reason;
	//   - AS-1's svid_expired, denied, signed_out, upstream_revoked, or
	//     owner_action_required: that reason; its actor_token_expired:
	//     ReasonSVIDExpired; its approval_required: ReasonDenied;
	//   - a revoked grant, unless the session holds a newer one:
	//     ReasonSessionClosed, closing the session;
	//   - consent the gateway requires: CodeFailedPrecondition,
	//     ReasonConsentRequired;
	//   - a user the gateway's authorization server does not know, who has
	//     never signed in at the gateway: CodeFailedPrecondition,
	//     ReasonSubjectUnknown; the call is not retried with a new ID-JAG;
	//   - a gateway token whose response does not carry the call entry the
	//     broker sent (step (8a)): CodeInternal, ReasonCallEntryMissing when
	//     the response has none, ReasonCallEntryMismatch when it has another;
	//     the token is discarded and the call not retried;
	//   - any other failure: CodeInternal.
	AuthorizeCall(ctx context.Context, req AuthorizeCallRequest) (Authorization, error)
	// ReportDelegation reports that a run of one agent delegated work to a
	// run of another, so the receiving run may make calls. An accepted report
	// records the delegation and the receiving run, and records the
	// delegating run as a root run when the broker has not seen it.
	//
	// The checks run in order, each failing as shown:
	//   - an invalid request: CodeInvalidArgument;
	//   - an unknown session: as for any call;
	//   - a closed session: its closing reason;
	//   - a delegating run bound to another agent, or itself delegated by a
	//     delegation not reported for it; or, unseen, from an agent that is
	//     not a root instance registered to the session:
	//     CodePermissionDenied, ReasonDenied;
	//   - a stand-in delegating run (StandInDelegatingRun) that is not a root
	//     run of the session's root agent: CodePermissionDenied, ReasonDenied;
	//   - a receiving agent not registered to the session:
	//     CodePermissionDenied, ReasonDenied;
	//   - an owner that is not the delegating run's owner:
	//     CodePermissionDenied, ReasonDenied;
	//   - a delegation already reported with different content, the
	//     stand-in mark included: CodeAlreadyExists; with the same content
	//     the report succeeds;
	//   - a receiving run already recorded: CodePermissionDenied,
	//     ReasonDenied.
	ReportDelegation(ctx context.Context, req ReportDelegationRequest) error
	// ReportCall reports what the MCP client observed of one attempt of a
	// tools/call the broker authorized: whether it dispatched the call and
	// the outcome it observed. The broker records each report as reported
	// by mecak8s, joined to the decision that issued the attempt, and never
	// waits on its sink for it. A closed session still takes reports of the
	// attempts it issued.
	//
	// Each report is handled as shown:
	//   - an invalid request, including a dispatch or outcome outside its
	//     fixed set: CodeInvalidArgument, recorded as a rejected report;
	//   - an unknown session, an attempt the broker did not issue in the
	//     session, or one it issued for another operation: recorded as a
	//     mismatch, not dropped, and accepted;
	//   - the same report again, joined or recorded as a mismatch: accepted,
	//     and nothing more is recorded while the broker remembers the first;
	//   - a different report of an attempt already reported, or a late
	//     result for an attempt whose outcome was not reported unknown:
	//     recorded as a mismatch and accepted.
	ReportCall(ctx context.Context, req ReportCallRequest) error
	// ReportScheduleRun reports what a scheduled run found at the gateway
	// that the broker does not observe itself: a lapse that ended the run,
	// with the server that lapsed and whether the run's listing or a call
	// found it, or the tools the schedule's setup recorded that the run's
	// listing lacked. The broker records each report as reported by
	// mecak8s, marked with the run's schedule and grant record, and never
	// waits on its sink for it: the report changes nothing the broker
	// holds. A closed session still takes reports.
	//
	// The checks run in order, each failing as shown and recorded as a
	// refused report:
	//   - an invalid request: CodeInvalidArgument;
	//   - a session the workload does not hold: CodePermissionDenied;
	//   - a session not opened from a schedule's stored grant, such as a
	//     user's, a setup's, or a run's opened without a grant:
	//     CodePermissionDenied, ReasonDenied;
	//   - a lapsed server or missing tool the schedule's tool list does not
	//     name: CodePermissionDenied, ReasonDenied.
	ReportScheduleRun(ctx context.Context, req ReportScheduleRunRequest) error
	// BeginScheduleSetup begins setting up, or renewing, a schedule's grant
	// while its owner is present (design "Schedule setup"), converting the
	// owner's access token at AS-1 into a grant that issues only refresh
	// tokens, until req.Horizon or AS-1's cap, whichever is earlier. The
	// grant is held as the schedule's pending setup and is never used for
	// runs: a new setup replaces an earlier pending one, recording that
	// one's drop as CancelScheduleSetup does, and a schedule's stored grant
	// stays in use until a renewal completes. A pending setup lapses after a
	// few minutes; a lapse is not recorded.
	//
	// The checks run in order, each failing as shown, none of them calling
	// AS-1, so the token is not spent:
	//   - an invalid request, or a horizon not later than the clock skew
	//     from now, which every run's open would count as passed:
	//     CodeInvalidArgument;
	//   - an access token whose sub_id, read without verification, is
	//     missing or not of format iss_sub: CodeUnauthenticated,
	//     ReasonSubjectInvalid; or not req.Owner: CodePermissionDenied,
	//     ReasonOwnerMismatch;
	//   - a schedule recorded for another owner: CodePermissionDenied,
	//     ReasonSessionOwned; a deleted schedule: CodeFailedPrecondition,
	//     ReasonScheduleEnded;
	//   - a definition the broker did not load: CodePermissionDenied;
	//   - a token AS-1 may already have converted, or is converting, for any
	//     session or schedule: CodeUnauthenticated, ReasonTokenUsed.
	// The exchange then fails as OpenSession's does, and an answer that does
	// not match the request or cannot be decoded with CodeInternal; a failed
	// setup leaves the schedule as it was. A schedule deleted, or set up by
	// another owner, while AS-1 converted the token fails the setup as the
	// checks above would. One changed meanwhile is set up with the digest
	// req carries, so its runs, whose digest differs, are refused with
	// ReasonSetupRequired. A broker that converts no access tokens fails
	// every setup with CodeInternal.
	BeginScheduleSetup(ctx context.Context, req BeginScheduleSetupRequest) (ScheduleSetup, error)
	// CompleteScheduleSetup completes a setup or renewal begun, once its
	// listing session has listed the definition's gateway servers. The
	// schedule's tool list is the tools in req.ListedTools that the
	// definition's ceiling allows, and its ceiling is the definition's
	// narrowed to the servers with at least one; the servers it leaves out
	// are returned. The setup
	// is recorded, as a renewal when the schedule holds a stored grant, and
	// only once its record is accepted does the pending grant replace the
	// stored one: runs already open keep their own refresh tokens, and new
	// runs use the new grant, whose records refer to this record.
	//
	// It fails as shown, leaving a stored grant in use:
	//   - an invalid request: CodeInvalidArgument;
	//   - a schedule recorded for another owner: CodePermissionDenied,
	//     ReasonSessionOwned; a deleted schedule: CodeFailedPrecondition,
	//     ReasonScheduleEnded;
	//   - a setup that is not pending, or that is replaced, cancelled, or
	//     lapses before it is stored: CodeFailedPrecondition;
	//   - a record not accepted: CodeUnauthenticated,
	//     ReasonRecordNotAccepted, and the pending setup is dropped, so the
	//     client refreshes its access token and sets the schedule up again.
	// Once the record is sent, the setup's listing session is closed.
	CompleteScheduleSetup(ctx context.Context, req CompleteScheduleSetupRequest) (CompletedScheduleSetup, error)
	// CancelScheduleSetup drops a schedule's pending setup and closes its
	// listing session, leaving any stored grant in use. Cancelling a setup
	// that is not pending succeeds. The drop is recorded, naming the setup
	// and the access token its begin converted, without waiting for the
	// record.
	//
	// It takes no owner and checks none: the broker trusts the workload,
	// which authorizes its caller against the schedule first, to name it. An
	// owner check would let a mis-reported owner keep a grant the workload
	// meant to drop, failing open.
	CancelScheduleSetup(ctx context.Context, req CancelScheduleSetupRequest) error
	// RevokeSchedule drops a schedule's stored grant and pending setup, so
	// no new run uses them, and closes the pending setup's listing session;
	// runs already open keep their own refresh tokens. A revocation without
	// a deletion does not stop a setup whose AS-1 exchange began before it:
	// that setup can still complete and store its grant, the owner's last
	// action winning.
	// For a deleted schedule it also marks the schedule ended, so a setup
	// fails with CodeFailedPrecondition and ReasonScheduleEnded. Otherwise it
	// marks the schedule revoked, keeping its recorded owner, until a setup
	// completes: a run's open fails with CodeFailedPrecondition and
	// ReasonSetupRequired, including one whose AS-1 exchange is under way,
	// and another owner's setup with ReasonSessionOwned. Revoking
	// succeeds whatever the broker holds for the schedule, and is recorded
	// without waiting for the record.
	//
	// Like CancelScheduleSetup, it takes no owner and checks none: the
	// workload authorizes its caller against the schedule first, and an
	// owner check would let a mis-reported owner keep a deleted schedule's
	// grant alive, failing open.
	RevokeSchedule(ctx context.Context, req RevokeScheduleRequest) error
	// FindSchedule returns what the broker holds for a schedule: its
	// recorded owner, stored grant, pending setup, and whether it ended.
	// Like every session open and schedule call, it first records each
	// schedule grant that reached its horizon since the last such call
	// (mecatl_schedule_expired), so a caller that wants that record at the
	// horizon itself calls it then.
	FindSchedule(ctx context.Context, req FindScheduleRequest) (ScheduleStatus, error)
}

// Owner is a session owner: the user's company identity, such as issuer
// "https://login.example.com" and subject "alice-204".
type Owner struct {
	Issuer  string
	Subject string
}

// Validate reports whether o names an issuer and a subject in printable text
// without spaces. The error is an *Error with CodeInvalidArgument.
func (o Owner) Validate() error {
	if !IsToken(o.Issuer) || !IsToken(o.Subject) {
		return invalid("owner issuer and subject must be non-empty printable text without spaces")
	}
	return nil
}

// Session is a broker session.
type Session struct {
	// ID is the broker session ID. The broker allocates it and never reuses it.
	ID            string
	HostSessionID string
	Incarnation   string
	// Owner is the owner the caller reported when it opened the session.
	Owner Owner
	// HoldsRefreshToken reports whether the session held a live refresh token
	// when the call returned: while it does, the caller need not send an
	// access token. The broker itself never presents a token AS-1 may
	// already have converted, for any session, to AS-1 again. The refresh
	// token never leaves the broker.
	HoldsRefreshToken bool
	// ScheduleID is the schedule the session was opened from; empty for a
	// session opened for a user. A run's session that holds no refresh token
	// opened without a grant, as the schedule held none, and its gateway
	// calls fail with ReasonNoGrant.
	ScheduleID string
	// SetupID is the setup whose listing session this is, not a run's; empty
	// otherwise.
	SetupID string
	// Tools is the tool list of a run's session opened from its schedule's
	// stored grant, the only tools any instance in the run may call
	// (ScheduleGrantView.Tools); nil for any other session.
	Tools *ToolList
}

// OpenSessionRequest opens the broker session for a root host session.
type OpenSessionRequest struct {
	HostSessionID string
	// Incarnation is the host session's incarnation, which its main agent
	// registers with, so it must be a Mecatl incarnation (see
	// RegisterAgentRequest.Incarnation).
	Incarnation string
	Owner       Owner
	// AccessToken is the user's AS-1 access token, when the request has one.
	// A broker that converts tokens checks that its sub_id is Owner and
	// exchanges it at AS-1 for the session's refresh token. AS-1 converts each
	// token once, so the caller passes a freshly refreshed token, and need not
	// pass one while the session holds a live refresh token; a token AS-1 may
	// already have converted, for any session, is not exchanged again. A
	// token not converted before replaces the session's refresh token. Other
	// brokers ignore it.
	AccessToken Token
	// ScheduleID opens the session from the schedule's grant instead of an
	// access token, which the request then carries none of: for one of the
	// schedule's runs or, with SetupID, for its setup's listing (design
	// "Scheduled-run session open" and "Schedule setup", "Connections").
	ScheduleID string
	// SetupID names the schedule's pending setup whose grant the setup's own
	// listing session is opened from. That session belongs to the setup, not
	// to a host session or a run: the request names no host session or
	// incarnation, and the broker allocates both, which Session returns for
	// the root instance to register with.
	SetupID string
	// Digest is a run's digest of its schedule as it stands, computed under
	// the version the schedule's setup recorded. When the schedule holds a
	// stored grant, it must equal the digest that setup stored, or the run is
	// refused with ReasonSetupRequired; a schedule holding none opens without
	// one whatever the digest. It is zero for a setup's session, whose setup
	// carries its own.
	Digest ScheduleDigest
	// Trigger is what started a scheduled run: its schedule's timer, or a
	// manual fire such as a retry. Both open through the same checks; the
	// open records which (identitybroker.ScheduleConsent.Trigger). Only a run's open
	// carries one, and it may leave it unset.
	Trigger ScheduleTrigger
}

// ScheduleTrigger is what started a scheduled run.
type ScheduleTrigger string

// The triggers of a scheduled run.
const (
	// ScheduleTriggerTimer is a run its schedule's timer started.
	ScheduleTriggerTimer ScheduleTrigger = "timer"
	// ScheduleTriggerManual is a run started by hand, such as a fire-now
	// request.
	ScheduleTriggerManual ScheduleTrigger = "manual"
)

// ScheduleDigest is mecak8s's digest of the schedule fields that decide what
// a run does (credentials-and-lifecycle.md, "Schedule setup"). The broker
// treats it as opaque and only compares it: mecak8s owns its fields and
// encoding, and Version names them, so a schedule is compared under the
// version it was set up with.
type ScheduleDigest struct {
	Version string
	Value   string
}

// maxScheduleDigestBytes bounds a ScheduleDigest's version and value each,
// so a digest the broker records stays small.
const maxScheduleDigestBytes = 256

// validate reports whether d is a digest the broker accepts: a version and a
// value, each non-empty printable text without spaces of at most
// maxScheduleDigestBytes.
func (d ScheduleDigest) validate() error {
	for _, s := range []string{d.Version, d.Value} {
		if !IsToken(s) || len(s) > maxScheduleDigestBytes {
			return invalid(fmt.Sprintf("a schedule digest's version and value must be non-empty printable text without spaces, at most %d bytes each", maxScheduleDigestBytes))
		}
	}
	return nil
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r OpenSessionRequest) Validate() error {
	if r.ScheduleID != "" {
		if err := requireIDs("schedule", r.ScheduleID); err != nil {
			return err
		}
		if !r.AccessToken.IsZero() {
			return invalid("an open names a schedule or carries an access token, not both")
		}
	}
	if r.Digest != (ScheduleDigest{}) {
		if r.ScheduleID == "" || r.SetupID != "" {
			return invalid("only a scheduled run's open carries a schedule digest")
		}
		if err := r.Digest.validate(); err != nil {
			return err
		}
	}
	switch {
	case r.Trigger == "":
	case r.ScheduleID == "" || r.SetupID != "":
		return invalid("only a scheduled run's open carries a trigger")
	case r.Trigger != ScheduleTriggerTimer && r.Trigger != ScheduleTriggerManual:
		return invalid("a scheduled run's trigger must be timer or manual")
	}
	if r.SetupID != "" {
		switch {
		case r.ScheduleID == "":
			return invalid("a setup ID requires a schedule")
		case r.HostSessionID != "" || r.Incarnation != "":
			return invalid("a setup's session names no host session or incarnation; the broker allocates them")
		}
		if err := requireIDs("setup", r.SetupID); err != nil {
			return err
		}
		return r.Owner.Validate()
	}
	if err := requireIDs("host session", r.HostSessionID); err != nil {
		return err
	}
	if !isIncarnation(r.Incarnation) {
		return invalidIncarnation(r.Incarnation)
	}
	return r.Owner.Validate()
}

// FindSessionRequest finds the open broker session for a root host session.
type FindSessionRequest struct {
	RootHostSessionID string
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r FindSessionRequest) Validate() error {
	return requireIDs("root host session", r.RootHostSessionID)
}

// CloseSessionRequest closes a broker session, named by exactly one of
// SessionID and RootHostSessionID.
type CloseSessionRequest struct {
	SessionID string
	// RootHostSessionID closes an incarnation of a root host session instead,
	// when the host session is deleted or its scheduled run ends: its open
	// broker session of RootHostIncarnation, if any, and the one an open of
	// that incarnation in progress is creating, which that open then fails
	// and stores nothing for. For a while afterwards, any other open of
	// RootHostIncarnation fails with ReasonSessionClosed before converting
	// anything, unless an earlier check refuses it first, so an open that
	// started before the close gives the host session no new broker session;
	// on another replica, or once that while has passed, it can. A broker
	// session of another incarnation, as when the host session is created
	// again under its ID, is neither closed nor refused, and keeps the host
	// session's delegation history, which is otherwise forgotten. Closing a
	// host session with no broker session succeeds.
	RootHostSessionID string
	// RootHostIncarnation is the closed host session's incarnation, required
	// with RootHostSessionID and empty otherwise.
	RootHostIncarnation string
	// Reason is the closing reason later calls on the session fail with.
	// ReasonSessionClosed is the only closing reason Mecatl supplies today.
	Reason Reason
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r CloseSessionRequest) Validate() error {
	switch {
	case r.SessionID != "" && r.RootHostSessionID != "":
		return invalid("a close names a broker session or a root host session, not both")
	case r.RootHostSessionID != "":
		if err := requireIDs("root host session", r.RootHostSessionID); err != nil {
			return err
		}
		if !isIncarnation(r.RootHostIncarnation) {
			return invalidIncarnation(r.RootHostIncarnation)
		}
	default:
		if err := requireIDs("broker session", r.SessionID); err != nil {
			return err
		}
		if r.RootHostIncarnation != "" {
			return invalid("a close of a broker session names no root host incarnation")
		}
	}
	if r.Reason != ReasonSessionClosed {
		return invalid(fmt.Sprintf("closing reason %q is not supported", r.Reason))
	}
	return nil
}

// AgentRef refers to a registered agent instance by its canonical subject,
// its SPIFFE ID, which the caller checks with
// identitybroker.CheckRegistration. The zero value refers to no agent.
type AgentRef struct {
	Subject string
}

// IsZero reports whether a refers to no agent.
func (a AgentRef) IsZero() bool { return a == AgentRef{} }

// RegisterAgentRequest registers an agent instance in a broker session.
type RegisterAgentRequest struct {
	SessionID string
	// HostSessionID is the agent's own host session. With no Parent it must
	// equal the broker session's root host session. A child agent's is its own
	// child session; ParentHostSessionID ties it to its parent.
	HostSessionID string
	// Owner must equal the broker session's owner.
	Owner Owner
	// Incarnation is the agent instance's incarnation, which the harness
	// allocates and persists: its host session's incarnation. With no Parent
	// it must equal the broker session's incarnation. The broker keys agents
	// by it. It must be a Mecatl incarnation: inc_ and 26 lowercase base32
	// characters, or legacy_ and 64 hex characters.
	Incarnation string
	// Definition is the definition the instance runs. Name is required, and a
	// new instance's reference must be exactly one the broker loaded, so it
	// registers only with Source and Revision set. Source and Revision may
	// still be empty in a request, which the broker then refuses as not
	// loaded, until sessions record their exact reference (#2548).
	Definition DefinitionRef
	// Parent is the registered instance that created this one; zero for a
	// session's main agent.
	Parent AgentRef
	// ParentHostSessionID is the host session the child's session was created
	// under, as the harness records it, or the root host session for a member
	// of a team created over the API, whose session records none and whose
	// parent is the root's main agent. It is required with Parent and must be
	// empty without one. The broker refuses a child whose ParentHostSessionID
	// is not its parent's recorded host session, so each child is tied to its
	// parent and, through it, to the session's tree.
	ParentHostSessionID string
	// StandInParent marks Parent as standing in for the API request that
	// created the instance, as for a member of a team created over the API:
	// the root's main agent is its parent in the tree, but did not create
	// it. It requires Parent, which must be the session's root instance. An
	// instance registered again must report the same mark (check 7).
	StandInParent bool
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r RegisterAgentRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID, "host session", r.HostSessionID); err != nil {
		return err
	}
	if !isIncarnation(r.Incarnation) {
		return invalidIncarnation(r.Incarnation)
	}
	if err := r.Owner.Validate(); err != nil {
		return err
	}
	if err := r.validateDefinition(); err != nil {
		return err
	}
	if r.Parent.IsZero() {
		if r.ParentHostSessionID != "" {
			return invalid("parent host session must be empty without a parent")
		}
		if r.StandInParent {
			return invalid("a stand-in parent mark needs a parent")
		}
		return nil
	}
	if !IsToken(r.Parent.Subject) {
		return invalid("parent subject must be non-empty printable text without spaces")
	}
	return requireIDs("parent host session", r.ParentHostSessionID)
}

// validateDefinition applies DefinitionRef's rules to the fields that are set,
// and requires Name.
func (r RegisterAgentRequest) validateDefinition() error {
	d := r.Definition
	if !isSegment(d.Name) {
		return invalid(fmt.Sprintf("definition name %q must match [A-Za-z0-9._-]+, be at most %d bytes, and not be '.' or '..'", d.Name, MaxSegmentBytes))
	}
	if d.Source != "" && !isSegment(d.Source) {
		return invalid(fmt.Sprintf("definition source %q must match [A-Za-z0-9._-]+, be at most %d bytes, and not be '.' or '..'", d.Source, MaxSegmentBytes))
	}
	if d.Revision != "" && !IsToken(d.Revision) {
		return invalid(fmt.Sprintf("definition revision %q must be printable text without spaces", d.Revision))
	}
	return nil
}

// Registration is a registered agent instance and its credential. Mecatl's
// trusted harness code holds the credential and presents it on each call;
// it never reaches the engine or the model.
type Registration struct {
	Agent      AgentRef
	Credential Token
	// ExpiresAt is when the credential expires. Register again before then
	// for a fresh one.
	ExpiresAt time.Time
}

// VerifyCredentialRequest asks whether an agent credential is valid for use
// in a broker session.
type VerifyCredentialRequest struct {
	SessionID  string
	Credential Token
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r VerifyCredentialRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID); err != nil {
		return err
	}
	if r.Credential.IsZero() {
		return invalid("credential is required")
	}
	return nil
}

// VerifyCredentialForOwnerRequest asks whether an agent credential is valid
// for use under a grant of Owner, whichever of the owner's broker sessions
// the agent is registered to. AS-1's actor-token validator sends it, with
// Owner read from the grant's sub_id.
type VerifyCredentialForOwnerRequest struct {
	Owner      Owner
	Credential Token
}

// VerifiedAgent is the agent a valid credential identifies.
type VerifiedAgent struct {
	Agent AgentRef
	// AgentID is the agent's opaque ag_ identifier, the last segment of
	// ActorID. It never contains a SPIFFE path or definition name.
	AgentID string
	// ActorID is the agent's name in an ID-JAG's act.sub:
	// spiffe://<trust domain>/agent/<AgentID>, in the broker's agent trust
	// domain.
	ActorID string
	// ExpiresAt is when the credential expires.
	ExpiresAt time.Time
}

// The MCP methods AuthorizeCallRequest.Method names.
const (
	MethodToolsCall = "tools/call"
	MethodToolsList = "tools/list"
)

// AuthorizeCallRequest asks whether an agent may make one MCP call.
type AuthorizeCallRequest struct {
	SessionID string
	// Credential is the acting agent's credential from RegisterAgent. The
	// broker identifies the acting agent from it.
	Credential Token
	// OperationID identifies this call.
	OperationID string
	// ToolCallID is the ID of the model's tool call this call serves, as
	// the acting agent's host session records it. With the host session and
	// incarnation in the acting agent's registration, it names the point in
	// the transcript where the call was made (audit.md, "Transcript point").
	// A tools/call names it when the model gave one that ValidToolCallID
	// accepts; otherwise it names none, and the decision marks the point
	// unavailable rather than the call being refused. A tools/list carries
	// none.
	ToolCallID string
	// RunID is the run the call belongs to.
	RunID string
	// DelegationID is the delegation the run acts under; empty for a root
	// run.
	DelegationID string
	// RunOwner is the owner the run acts for.
	RunOwner Owner
	// Method is MethodToolsCall or MethodToolsList.
	Method string
	// Server is the gateway backend the call is routed to, such as "github".
	Server string
	// Tool is the exact tool name the call sends as params.name, such as
	// "github.pull_request_read": the server's name, a dot, and the tool's
	// name on the server. Set for tools/call only.
	Tool string
	// ArgumentsSHA256 is the argument hash, 64 lowercase hex characters, as
	// credentials-and-lifecycle.md step (8), "The argument hash", defines it:
	// the SHA-256 of the RFC 8785 (JCS) serialization of params.arguments as
	// sent, or of {} when there are none, not of the raw request bytes. Set
	// for tools/call only.
	ArgumentsSHA256 string
	// RejectedAttemptID, when set, reports that the gateway rejected the token
	// of that attempt, so the broker obtains a fresh one. A caller reports an
	// attempt at most once, with the attempt's own call fields.
	RejectedAttemptID string
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r AuthorizeCallRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID, "operation", r.OperationID, "run", r.RunID, "server", r.Server); err != nil {
		return err
	}
	if r.Credential.IsZero() {
		return invalid("credential is required")
	}
	if err := r.RunOwner.Validate(); err != nil {
		return err
	}
	if r.DelegationID != "" && !IsToken(r.DelegationID) {
		return invalid("delegation ID must be printable text without spaces")
	}
	if r.RejectedAttemptID != "" && !IsToken(r.RejectedAttemptID) {
		return invalid("rejected attempt ID must be printable text without spaces")
	}
	switch r.Method {
	case MethodToolsCall:
		if !IsToken(r.Tool) {
			return invalid("a tools/call must name its tool in printable text without spaces")
		}
		if name, ok := strings.CutPrefix(r.Tool, r.Server+"."); !ok || name == "" {
			return invalid("a tools/call must name its tool as its server's name, a dot, and the tool's name on the server")
		}
		if !isSHA256Hex(r.ArgumentsSHA256) {
			return invalid("a tools/call must carry its arguments' SHA-256 as 64 lowercase hex characters")
		}
		if r.ToolCallID != "" && !ValidToolCallID(r.ToolCallID) {
			return invalid("a tools/call's tool call ID must be printable text without spaces, at most 256 bytes")
		}
	case MethodToolsList:
		if r.Tool != "" || r.ArgumentsSHA256 != "" || r.ToolCallID != "" {
			return invalid("a tools/list carries no tool, no arguments hash, and no tool call ID")
		}
	default:
		return invalid(fmt.Sprintf("method %q is not supported", r.Method))
	}
	return nil
}

// ScheduleRunStage is where a scheduled run found what it reports: the
// listing at its start, or a gateway call during the run.
type ScheduleRunStage string

const (
	// ScheduleRunListing is the listing of the run's gateway servers at its
	// start, before the model's first turn.
	ScheduleRunListing ScheduleRunStage = "listing"
	// ScheduleRunCall is a gateway call, by the main agent or a helper.
	ScheduleRunCall ScheduleRunStage = "call"
)

// MaxReportedMissingTools bounds a ReportScheduleRunRequest's MissingTools,
// which can name at most every tool a schedule's setup recorded.
const MaxReportedMissingTools = MaxListedServers * MaxListedToolsPerServer

// ReportScheduleRunRequest reports what a scheduled run found at the
// gateway (Service.ReportScheduleRun): either a lapse, LapsedServer, or the
// tools the run's listing lacked, MissingTools, never both.
type ReportScheduleRunRequest struct {
	// SessionID is the run's broker session.
	SessionID string
	// Stage is where the run found it. A lapse is found at either; missing
	// tools only at the listing.
	Stage ScheduleRunStage
	// LapsedServer is the gateway server whose lapse ended the run: one that
	// listed no tools or only its sign-in tool, or whose listing or call was
	// refused, or answered, as needing its owner to connect it again.
	LapsedServer string
	// MissingTools are the tools the schedule's setup recorded that the
	// run's listing lacked, each as "<server>.<tool>"; the run went on
	// without them.
	MissingTools []string
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r ReportScheduleRunRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID); err != nil {
		return err
	}
	switch {
	case r.Stage != ScheduleRunListing && r.Stage != ScheduleRunCall:
		return invalid("the stage must be listing or call")
	case (r.LapsedServer == "") == (len(r.MissingTools) == 0):
		return invalid("a report names either a lapsed server or missing tools")
	case r.LapsedServer != "" && !IsToken(r.LapsedServer):
		return invalid("the lapsed server must be non-empty printable text without spaces")
	case len(r.MissingTools) > 0 && r.Stage != ScheduleRunListing:
		return invalid("missing tools are found only at the run's listing")
	case len(r.MissingTools) > MaxReportedMissingTools:
		return invalid(fmt.Sprintf("at most %d missing tools can be reported", MaxReportedMissingTools))
	case slices.ContainsFunc(r.MissingTools, func(tool string) bool { return !IsToken(tool) }):
		return invalid("missing tools must be non-empty printable text without spaces")
	}
	return nil
}

// ReportDelegationRequest reports a delegation from a run of one agent to a
// new run of another, both in one broker session.
type ReportDelegationRequest struct {
	SessionID string
	// DelegationID identifies the delegation within the session. Calls of the
	// receiving run name it in AuthorizeCallRequest.DelegationID.
	DelegationID string
	// DelegatingRun is the run that delegates, and DelegatingAgent the agent
	// it is bound to.
	DelegatingRun   string
	DelegatingAgent AgentRef
	// ReceivingRun is the new run that receives the work, and ReceivingAgent
	// the agent it is bound to.
	ReceivingRun   string
	ReceivingAgent AgentRef
	// Owner is the receiving run's owner. It must equal the delegating run's.
	Owner Owner
	// StandInDelegatingRun marks DelegatingRun as standing in for the API
	// request that started the work, as for the run of the root's main agent
	// mecak8s starts for each RunTeam call: the main agent did not delegate.
	// DelegatingAgent must then be the session's root instance and
	// DelegatingRun one of its root runs. The mark is part of the
	// delegation's content, so a repeat must report the same mark.
	StandInDelegatingRun bool
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r ReportDelegationRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID, "delegation", r.DelegationID,
		"delegating run", r.DelegatingRun, "receiving run", r.ReceivingRun); err != nil {
		return err
	}
	if !IsToken(r.DelegatingAgent.Subject) || !IsToken(r.ReceivingAgent.Subject) {
		return invalid("delegating and receiving agents must be non-empty printable text without spaces")
	}
	if r.DelegatingRun == r.ReceivingRun {
		return invalid("the receiving run must differ from the delegating run")
	}
	return r.Owner.Validate()
}

// DispatchOutcome is a reported attempt's dispatch, in audit.md's fixed set
// for the Dispatch event. Its values are the matching identitybroker.DecisionOutcome
// strings, which the broker's records carry.
type DispatchOutcome string

const (
	// DispatchSuccess means the tools/call was, or may have been, sent: it
	// may have run.
	DispatchSuccess DispatchOutcome = "success"
	// DispatchFailure means the MCP client reports the tools/call was never
	// sent.
	DispatchFailure DispatchOutcome = "failure"
)

// ObservedOutcome is the outcome the MCP client observed of a dispatched
// attempt, in audit.md's fixed set for the Observed outcome event. Its values
// are the matching identitybroker.DecisionOutcome strings.
type ObservedOutcome string

// Observed outcomes; ObservedUnknown means the call may have run but no
// completion was observed.
const (
	ObservedSuccess ObservedOutcome = "success"
	ObservedFailure ObservedOutcome = "failure"
	ObservedError   ObservedOutcome = "error"
	ObservedUnknown ObservedOutcome = "unknown"
)

// ReportCallRequest reports one attempt of a tools/call the broker
// authorized, as the MCP client that sent it observed it. It carries no
// credential, arguments, or result content: only references and fixed
// values.
type ReportCallRequest struct {
	// SessionID is the broker session the attempt was authorized in.
	SessionID string
	// OperationID and AttemptID name the call and the attempt, as
	// AuthorizeCallRequest.OperationID and Authorization.AttemptID did.
	OperationID string
	AttemptID   string
	// Dispatch is DispatchSuccess when the tools/call was, or may have been,
	// sent, and DispatchFailure when it never was (audit.md, "AuditEvent
	// profile").
	Dispatch DispatchOutcome
	// Outcome is the outcome observed of a dispatched call. Empty when
	// Dispatch is DispatchFailure.
	Outcome ObservedOutcome
	// LateResult reports a result observed after the attempt's outcome was
	// reported unknown: a new observed outcome of the same attempt, never
	// unknown.
	LateResult bool
	// Cause is the client's fixed code for why the attempt was not sent or
	// was refused, such as invalid_token; empty when it has none. It is
	// lowercase letters, digits, and underscores, at most maxCauseBytes.
	Cause string
}

// maxCauseBytes bounds ReportCallRequest.Cause.
const maxCauseBytes = 64

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r ReportCallRequest) Validate() error {
	if err := requireIDs("broker session", r.SessionID, "operation", r.OperationID, "attempt", r.AttemptID); err != nil {
		return err
	}
	if !r.InSets() {
		return invalid("dispatch must be success or failure, and the outcome of a dispatched call success, failure, error, or unknown")
	}
	switch {
	case r.Dispatch == DispatchFailure && (r.Outcome != "" || r.LateResult):
		return invalid("an attempt that was not dispatched has no outcome")
	case r.Dispatch == DispatchSuccess && r.Outcome == "":
		return invalid("a dispatched attempt must report its outcome")
	case r.LateResult && r.Outcome == ObservedUnknown:
		return invalid("a late result is never unknown")
	case !isCause(r.Cause):
		return invalid(fmt.Sprintf("a cause must be at most %d lowercase letters, digits, and underscores", maxCauseBytes))
	}
	return nil
}

// InSets reports whether r's dispatch and outcome are values of their fixed
// sets (audit.md, "AuditEvent profile"); an empty outcome is checked by
// Validate.
func (r ReportCallRequest) InSets() bool {
	switch r.Dispatch {
	case DispatchSuccess, DispatchFailure:
	default:
		return false
	}
	switch r.Outcome {
	case "", ObservedSuccess, ObservedFailure, ObservedError, ObservedUnknown:
		return true
	}
	return false
}

// isCause reports whether s is empty or a fixed code: lowercase letters,
// digits, and underscores, at most maxCauseBytes.
func isCause(s string) bool {
	if len(s) > maxCauseBytes {
		return false
	}
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// isSHA256Hex reports whether s is 64 lowercase hex characters.
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Authorization is an allowed MCP call.
type Authorization struct {
	// GatewayToken is the token the call is dispatched with, obtained for
	// this call alone.
	GatewayToken Token
	// ExpiresAt is the broker's use-before deadline for GatewayToken: the
	// earliest of the ID-JAG's exp, AS-2's expires_in, and the token's own
	// exp. The authorization server may keep the token valid longer.
	ExpiresAt time.Time
	// AttemptID identifies this authorization, so a caller whose token the
	// gateway rejects reports it in AuthorizeCallRequest.RejectedAttemptID.
	AttemptID string
}

// BeginScheduleSetupRequest begins setting up, or renewing, a schedule's
// grant while its owner is present (credentials-and-lifecycle.md, "Schedule
// setup").
type BeginScheduleSetupRequest struct {
	// ScheduleID is the schedule, which exists already: setup is a step on a
	// schedule, apart from creating it.
	ScheduleID string
	// Owner is the schedule's owner, as the caller verified the request's
	// user. The access token's sub_id must equal it, and so must the owner
	// the broker recorded for the schedule, if any.
	Owner Owner
	// AccessToken is the owner's freshly refreshed AS-1 access token, which
	// the broker converts into the schedule grant. AS-1 converts each token
	// once, so it is spent whether or not the setup completes.
	AccessToken Token
	// Horizon is when the owner asks the grant to end. AS-1 may cap it at its
	// maximum for schedule grants; ScheduleSetup.Horizon is the horizon
	// granted.
	Horizon time.Time
	// Definition is the definition the schedule runs, exactly one the broker
	// loaded, such as the built-in system/main at its loaded revision.
	Definition DefinitionRef
	// Digest is the schedule's digest as the owner sets it up. Completing
	// the setup stores it with the grant, and each run's open must carry it
	// (OpenSessionRequest.Digest), so a schedule changed since, during this
	// setup included, needs setup again.
	Digest ScheduleDigest
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r BeginScheduleSetupRequest) Validate() error {
	if err := requireIDs("schedule", r.ScheduleID); err != nil {
		return err
	}
	if err := r.Owner.Validate(); err != nil {
		return err
	}
	if r.AccessToken.IsZero() {
		return invalid("an access token is required")
	}
	if r.Horizon.IsZero() {
		return invalid("a horizon is required")
	}
	if err := r.Definition.validate(); err != nil {
		return invalid("definition " + err.Error())
	}
	return r.Digest.validate()
}

// ScheduleSetup is a setup or renewal begun and not yet completed. Its grant
// is never used for runs; it lapses at ExpiresAt unless completed first.
type ScheduleSetup struct {
	ScheduleID string
	// SetupID names this setup to complete or cancel it. It is unguessable,
	// and a later setup of the schedule gets a new one.
	SetupID    string
	Definition DefinitionRef
	// Horizon is the horizon AS-1 granted: no later than the one requested,
	// and earlier when AS-1 capped it at its maximum.
	Horizon time.Time
	// ExpiresAt is when the broker drops the setup unless it completes.
	ExpiresAt time.Time
	// Renewal reports that the schedule held a grant when the setup began:
	// runs keep using that grant until the renewal completes.
	Renewal bool
}

// CompleteScheduleSetupRequest completes a setup or renewal begun, once its
// listing session has listed the definition's gateway servers
// (credentials-and-lifecycle.md, "Schedule setup", "Connections").
type CompleteScheduleSetupRequest struct {
	ScheduleID string
	SetupID    string
	// Owner is the schedule's owner, as the caller verified the request's
	// user; it must be the owner the broker recorded for the schedule.
	Owner Owner
	// ListedTools are the real tools each gateway server listed in the
	// setup's listing session, by server, each by its name on the server,
	// as a ceiling's exclusions name tools. A server that listed only its
	// sign-in tool, or whose listing AS-2 refused with subject_unknown or
	// consent_required, lists none, and is left out of the schedule's
	// ceiling.
	ListedTools map[string][]string
}

// MaxListedServers, MaxListedToolsPerServer, and MaxListedToolNameBytes bound
// a CompleteScheduleSetupRequest's ListedTools, which come from upstream MCP
// servers and are held for the schedule and recorded at each of its runs'
// opens, so a record stays small. A request over a bound is refused, never
// truncated, since a truncated list would narrow what the owner consented to.
const (
	MaxListedServers        = 64
	MaxListedToolsPerServer = 512
	MaxListedToolNameBytes  = 128
)

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r CompleteScheduleSetupRequest) Validate() error {
	if err := requireIDs("schedule", r.ScheduleID, "setup", r.SetupID); err != nil {
		return err
	}
	if len(r.ListedTools) > MaxListedServers {
		return invalid(fmt.Sprintf("at most %d servers can be listed", MaxListedServers))
	}
	for server, tools := range r.ListedTools {
		if !IsToken(server) || slices.ContainsFunc(tools, func(tool string) bool { return !IsToken(tool) }) {
			return invalid("listed server and tool names must be non-empty printable text without spaces")
		}
		if len(tools) > MaxListedToolsPerServer || slices.ContainsFunc(tools, func(tool string) bool { return len(tool) > MaxListedToolNameBytes }) {
			return invalid(fmt.Sprintf("a server can list at most %d tools, each named in at most %d bytes", MaxListedToolsPerServer, MaxListedToolNameBytes))
		}
	}
	return r.Owner.Validate()
}

// CompletedScheduleSetup is a setup or renewal completed: the grant runs now
// use, and the servers left out of its ceiling, which the owner is shown and
// can connect before renewing.
type CompletedScheduleSetup struct {
	ScheduleID string
	ScheduleGrantView
	// LeftOut are the servers of the definition's ceiling that listed no
	// real tools at setup, sorted.
	LeftOut []string
	// Renewal reports that the grant replaced one the schedule held.
	Renewal bool
}

// CancelScheduleSetupRequest cancels a setup begun and not completed.
type CancelScheduleSetupRequest struct {
	ScheduleID string
	SetupID    string
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r CancelScheduleSetupRequest) Validate() error {
	return requireIDs("schedule", r.ScheduleID, "setup", r.SetupID)
}

// RevokeScheduleRequest ends a schedule's grants at the broker.
type RevokeScheduleRequest struct {
	ScheduleID string
	// Deleted reports that the schedule was deleted. The broker then marks
	// it ended, so a setup or run open already under way fails with
	// ReasonScheduleEnded. Otherwise, as when the workload revokes it for
	// its owner, the schedule holds no grant, and its runs fail with
	// ReasonSetupRequired, until it is set up again. The
	// broker checks no owner (Service.RevokeSchedule). A schedule that
	// changes need not be revoked: its digest changes, so its runs are
	// refused until it is set up again.
	Deleted bool
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r RevokeScheduleRequest) Validate() error {
	return requireIDs("schedule", r.ScheduleID)
}

// FindScheduleRequest finds what the broker holds for a schedule.
type FindScheduleRequest struct {
	ScheduleID string
}

// Validate reports whether r is well formed. The error is an *Error with
// CodeInvalidArgument.
func (r FindScheduleRequest) Validate() error {
	return requireIDs("schedule", r.ScheduleID)
}

// ScheduleStatus is what the broker holds for a schedule. With no Grant,
// Pending, or Ended, the broker holds nothing for it: it was never set up,
// or its grants ended without a deletion.
type ScheduleStatus struct {
	ScheduleID string
	// Owner is the schedule's recorded owner, the verified owner of its
	// grants; zero when it holds none and was neither deleted nor revoked.
	Owner Owner
	// Ended is the reason the schedule ended, ReasonScheduleEnded after a
	// deletion; empty otherwise. An ended schedule holds no grant.
	Ended Reason
	// Revoked reports that the schedule was revoked without a deletion and
	// no setup has completed since: it holds no stored grant, and its runs
	// fail with ReasonSetupRequired.
	Revoked bool
	// Grant is the grant runs use; nil when none. Its horizon may have
	// passed: the owner then needs to renew it.
	Grant *ScheduleGrantView
	// Pending is a setup or renewal in progress; nil when none.
	Pending *ScheduleSetup
}

// ScheduleGrantView is a schedule's stored grant, without the grant itself,
// which never leaves the broker.
type ScheduleGrantView struct {
	Definition DefinitionRef
	// Ceiling is the schedule's ceiling: the definition's ceiling narrowed to
	// the servers that listed real tools at setup.
	Ceiling Ceiling
	// Tools is the schedule's tool list: the tools those servers listed that
	// the ceiling allows, the only tools its runs may call.
	Tools   ToolList
	Horizon time.Time
	// Record is the AuditID of the setup or renewal record that stored the
	// grant.
	Record string
}

// requireIDs checks name/value pairs of identifiers.
func requireIDs(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if !IsToken(pairs[i+1]) {
			return invalid(pairs[i] + " ID must be non-empty printable text without spaces")
		}
	}
	return nil
}

func invalid(detail string) error {
	return NewError(CodeInvalidArgument, "", detail)
}
