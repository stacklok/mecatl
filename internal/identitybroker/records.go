package identitybroker

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"
)

// The broker's records follow docs/drafts/agent-identity/audit.md, "AuditEvent
// profile": each is one event with its own AuditID, a mecatl_ type, an
// outcome, the subjects who acted and for whom with how the broker knows each
// (Subjects), and the event's own facts in its fields. Records name
// credentials by reference, never by value. The audit sink
// (adapter/auditsink) writes them as toolhive-core audit events.

// Record types, the AuditEvent Type of each record.
const (
	TypeSessionOpen        = "mecatl_session_open"
	TypeSessionClose       = "mecatl_session_close"
	TypeInstanceRegistered = "mecatl_instance_registered"
	TypeDelegation         = "mecatl_delegation"
	TypeIDJAG              = "mecatl_id_jag"
	TypeToolDecision       = "mecatl_tool_decision"
	TypeToolDispatch       = "mecatl_tool_dispatch"
	TypeToolOutcome        = "mecatl_tool_outcome"
	TypeToolReportRejected = "mecatl_tool_report_rejected"
	TypeScheduleSetup      = "mecatl_schedule_setup"
	TypeScheduleRevoked    = "mecatl_schedule_revoked"
	TypeScheduleExpired    = "mecatl_schedule_expired"
	TypeScheduleRunReport  = "mecatl_schedule_run_report"
)

// The AuditEvent profile every Mecatl producer records in (audit.md,
// "AuditEvent profile"): its name and version, and its Metadata.Extra keys.
// The broker's sink and mecak8s's own recorder both write them.
const (
	// AuditProfile names the profile and its version, in
	// Metadata.Extra["mecatl.profile"].
	AuditProfile = "mecatl-agent-identity/1"

	ExtraProfile     = "mecatl.profile"
	ExtraProvenance  = "mecatl.provenance"
	ExtraOccurredAt  = "mecatl.occurred_at"
	ExtraClock       = "mecatl.clock"
	ExtraOperationID = "mecatl.operation_id"
	ExtraAttemptID   = "mecatl.attempt_id"
	ExtraSupersedes  = "mecatl.supersedes"
	ExtraReplica     = "mecatl.replica"
	ExtraDeployment  = "mecatl.deployment"
	ExtraTrustDomain = "mecatl.trust_domain"
)

// ComponentMecak8s is mecak8s as a recording component: the Component of its
// own audit events, and the component ProvenanceReportedByMecak8s names.
const ComponentMecak8s = "mecak8s"

// ComponentBroker is the Component of every record the broker's audit sink
// writes.
const ComponentBroker = "mecatl-broker"

// Record is one of the broker's records: *SessionOpenRecord,
// *SessionCloseRecord, *RegistrationRecord, *DelegationRecord, *IDJAGRecord,
// *DecisionRecord, *DispatchRecord, *OutcomeRecord, *ReportRejectedRecord,
// *ScheduleSetupRecord, *ScheduleRevokedRecord, *ScheduleExpiredRecord, or
// *ScheduleRunReportRecord.
type Record interface {
	// Header returns what every record carries.
	Header() RecordHeader
	// Subjects returns the record's subjects by audit.md's Subjects keys,
	// each with its provenance. Every key the record's event names is
	// present; a subject the broker does not have is marked unavailable.
	Subjects() Subjects
	record()
}

// RecordHeader is what every record carries.
type RecordHeader struct {
	// AuditID identifies the record: minted once, when the broker makes the
	// record, and never shared with another record.
	AuditID string
	// Type is the record's AuditEvent type, one of the Type constants. The
	// broker sets it; Header returns the record's own type whatever it holds.
	Type string
	// At is when the event happened, on the broker's clock; for a call
	// report's records, when the broker received the report.
	At      time.Time
	Outcome DecisionOutcome
	// Code and Reason are a refusal's; empty on success.
	Code   Code
	Reason Reason
	// Supersedes is the AuditID of this event's success record, for a
	// refusal recorded after it because the event could not take effect:
	// the sink did not confirm the success, which it may still have kept, or
	// the session closed while the success was recorded. Records are never
	// edited; this one follows the earlier one.
	Supersedes string
}

// The Subjects keys of audit.md's AuditEvent profile.
const (
	SubjectUserIssuer       = "user_iss"
	SubjectUserID           = "user_id"
	SubjectOwnerIssuer      = "owner_iss"
	SubjectOwnerID          = "owner_id"
	SubjectUserClientID     = "user_client_id"
	SubjectUserClientIssuer = "user_client_iss"
	SubjectWorkloadIssuer   = "workload_iss"
	SubjectWorkloadSubject  = "workload_sub"
	SubjectAgentSPIFFEID    = "agent_spiffe_id"
	SubjectAgentActorID     = "agent_actor_id"
	SubjectAgentInstanceRef = "agent_instance_ref"
	SubjectRunOwnerIssuer   = "run_owner_iss"
	SubjectRunOwnerID       = "run_owner_id"
)

// The Subjects keys the embedded MCP gateway's events name the accepted
// gateway token and its call by, which join each event to one decision.
const (
	// SubjectGatewayTokenJTI is the accepted gateway token's jti, the
	// decision's data.gateway_token.jti: one attempt of one call.
	SubjectGatewayTokenJTI = "gateway_token_jti"
	// SubjectOperationID is the operation the accepted token is bound to,
	// the decision's metadata.extra "mecatl.operation_id": the call, across
	// its attempts.
	SubjectOperationID = "operation_id"
)

// SubjectProvenance says how a record knows a subject, as audit.md's
// mecatl.provenance marks it.
type SubjectProvenance string

const (
	// ProvenanceVerified marks a subject the broker verified, or one AS-1
	// accepted in a token the broker presented to it.
	ProvenanceVerified SubjectProvenance = "verified"
	// ProvenanceCredentialVerified marks an instance whose credential the
	// broker verified, though mecak8s reported which instance it is.
	ProvenanceCredentialVerified SubjectProvenance = "credential-verified" // #nosec G101 -- a provenance mark, not a credential.
	// ProvenanceUnavailable marks a subject the broker does not have.
	ProvenanceUnavailable SubjectProvenance = "unavailable"
	// ProvenanceReportedByMecak8s marks a subject mecak8s reported and the
	// broker did not verify.
	ProvenanceReportedByMecak8s SubjectProvenance = "reported:" + ComponentMecak8s
)

// ProvenanceFromRecord marks a subject taken from the retained record auditID.
func ProvenanceFromRecord(auditID string) SubjectProvenance {
	return SubjectProvenance("record:" + auditID)
}

// Subject is a record's subject and how the record knows it.
type Subject struct {
	Value      string
	Provenance SubjectProvenance
}

// Subjects are a record's subjects by Subjects key.
type Subjects map[string]Subject

// set adds key with value and provenance, or as unavailable when value is
// empty, so a missing fact is never left out.
func (s Subjects) set(key, value string, p SubjectProvenance) {
	if value == "" {
		s[key] = Subject{Provenance: ProvenanceUnavailable}
		return
	}
	s[key] = Subject{Value: value, Provenance: p}
}

// User is the user a broker session's refresh token was granted for, as
// AS-1 accepted their access token: the company identity from its sub_id,
// AS-1's own issuer and subject, and the client the token was issued to. The
// broker reads them from the token without verifying it, and keeps them only
// once AS-1 accepts the token. A claim the token lacks is empty.
type User struct {
	Owner    Owner
	Issuer   string
	Subject  string
	ClientID string
}

// addUser adds the user keys: u's with provenance p when known is true, and
// otherwise only owner, the reported owner, marked as reported by mecak8s,
// with the user's own keys unavailable. An identity the broker did not
// verify never appears as user_id.
func (s Subjects) addUser(known bool, u User, p SubjectProvenance, owner Owner) {
	if !known {
		u, p = User{Owner: owner}, ProvenanceReportedByMecak8s
	}
	s.set(SubjectOwnerIssuer, u.Owner.Issuer, p)
	s.set(SubjectOwnerID, u.Owner.Subject, p)
	s.set(SubjectUserIssuer, u.Issuer, p)
	s.set(SubjectUserID, u.Subject, p)
	// The client the user's token was issued to, and the authorization
	// server that issued it.
	s.set(SubjectUserClientID, u.ClientID, p)
	if u.ClientID == "" {
		s.set(SubjectUserClientIssuer, "", p)
	} else {
		s.set(SubjectUserClientIssuer, u.Issuer, p)
	}
}

// addWorkload adds the workload keys. A verified workload is qualified by
// the issuer its authenticator verified; a workload no authenticator
// verified is marked as reported, with no issuer.
func (s Subjects) addWorkload(w Workload) {
	p, issuer := ProvenanceReportedByMecak8s, ""
	if w.Verified {
		p, issuer = ProvenanceVerified, w.Issuer
	}
	s.set(SubjectWorkloadIssuer, issuer, p)
	s.set(SubjectWorkloadSubject, w.Name, p)
}

// addAgent adds the agent keys: its SPIFFE ID and ag_ identifier with
// provenance p, and its instance reference, the incarnation, with
// instanceProvenance.
func (s Subjects) addAgent(agent AgentRef, agentID string, p SubjectProvenance, incarnation string, instanceProvenance SubjectProvenance) {
	s.set(SubjectAgentSPIFFEID, agent.Subject, p)
	s.set(SubjectAgentActorID, agentID, p)
	s.set(SubjectAgentInstanceRef, incarnation, instanceProvenance)
}

// addRunOwner adds the run owner keys, always as mecak8s reported them.
func (s Subjects) addRunOwner(owner Owner) {
	s.set(SubjectRunOwnerIssuer, owner.Issuer, ProvenanceReportedByMecak8s)
	s.set(SubjectRunOwnerID, owner.Subject, ProvenanceReportedByMecak8s)
}

// sessionUser returns s's verified user and the AuditID of the open record
// that verified them; an empty ID when none did.
func sessionUser(s *brokerSession) (string, User) {
	if s.user == nil {
		return "", User{}
	}
	return s.user.record, s.user.User
}

// OpenKind is how a successful session open treated the request's access
// token or, for an open naming a schedule, the schedule's grant.
type OpenKind string

const (
	// OpenConverted means AS-1 converted the access token into the session's new
	// refresh token.
	OpenConverted OpenKind = "converted"
	// OpenAlreadyConverted means AS-1 may already have converted the token, and
	// the session, holding a live refresh token, was returned as it was.
	OpenAlreadyConverted OpenKind = "already_converted"
	// OpenTokenless means the request carried no access token, or the broker
	// converts none, so the session was only paired with the reported owner.
	OpenTokenless OpenKind = "tokenless"
	// OpenSchedule means AS-1 exchanged the schedule's grant, its stored one
	// for a run or a pending one for its setup, for the session's refresh
	// token, a child of that grant.
	OpenSchedule OpenKind = "schedule"
	// OpenScheduleNoGrant means the schedule held no stored grant, so the
	// run's session opened without one, as a tokenless open does.
	OpenScheduleNoGrant OpenKind = "schedule_no_grant"
	// OpenScheduleAlreadyOpen means the host session's broker session,
	// opened from the same schedule, was open, and was returned as it was.
	OpenScheduleAlreadyOpen OpenKind = "schedule_already_open"
)

// ScheduleConsent is what a session opened from a schedule records of the
// schedule (credentials-and-lifecycle.md, "Scheduled-run session open",
// "Evidence"): the consent facts its run relies on, so an investigator reads
// who authorized the run, and until when, from its open record alone.
type ScheduleConsent struct {
	ScheduleID string
	// SetupID marks the session as the setup's own listing session, not a
	// run's; empty for a run.
	SetupID string
	// Owner is the schedule's recorded owner; zero when the broker holds
	// nothing for the schedule.
	Owner Owner
	// Definition is the definition the schedule runs, as setup named it.
	Definition DefinitionRef
	// Ceiling is the schedule's ceiling in Ceiling.String's form, and Tools
	// its tool list in ToolList.String's; both empty for a setup's session,
	// whose schedule has neither yet.
	Ceiling string
	Tools   string
	// Horizon is when the schedule's grant ends.
	Horizon time.Time
	// GrantRecord is the AuditID of the schedule's current setup or renewal
	// record, which verified Owner; empty for a setup's session, or while
	// the schedule has none.
	GrantRecord string
	// SourceJTI is the jti of the access token the schedule's grant was
	// converted from, which joins the session to AS-1's conversion record;
	// empty when the session was opened from no grant.
	SourceJTI string
	// EndCause is, on a refused open, the end of the schedule's authority
	// that refused it; empty otherwise, as for a refusal of anything else.
	// With GrantRecord, it records which grant ended and why. An open that
	// finds the schedule already revoked or deleted names no grant, as the
	// schedule holds none, and the ScheduleRevokedRecord names it instead; a
	// revocation or deletion while AS-1 exchanged the grant leaves
	// GrantRecord naming it.
	EndCause ScheduleEndCause
	// Trigger is what started a run, as mecak8s reported it; empty for a
	// setup's session, or when mecak8s reported none.
	Trigger ScheduleTrigger
}

// ScheduleEndCause is what ended a schedule's authority (audit.md, "Delivery, protection, and reconciliation": the broker
// records each scheduled-run end with its reason). The broker's reason tells
// the caller what to do next and is the same for several ends,
// ReasonSetupRequired among them; the cause tells an investigator which end
// it was.
type ScheduleEndCause string

const (
	// ScheduleEndHorizonReached means the schedule's grant reached its
	// horizon; its owner renews it.
	ScheduleEndHorizonReached ScheduleEndCause = "horizon_reached"
	// ScheduleEndChanged means the schedule changed since setup, in a field
	// its digest covers; its owner sets it up again.
	ScheduleEndChanged ScheduleEndCause = "schedule_changed"
	// ScheduleEndAS1Revoked means AS-1 reported the schedule's grant revoked
	// and the broker recorded no reason of its own for it.
	ScheduleEndAS1Revoked ScheduleEndCause = "as1_revoked"
	// ScheduleEndOwnerRevoked means the schedule's grants were revoked at the
	// broker without a deletion (RevokeSchedule), and it was not set up
	// again since.
	ScheduleEndOwnerRevoked ScheduleEndCause = "owner_revoked"
	// ScheduleEndDeleted means the schedule was deleted.
	ScheduleEndDeleted ScheduleEndCause = "deleted"
)

// ScheduleRevokeCause is why a ScheduleRevokedRecord dropped a schedule's
// grants: one of the two ends of its authority at the broker, or the drop of
// a pending setup, which ends nothing.
type ScheduleRevokeCause string

const (
	// ScheduleRevokeOwnerRevoked is a revocation without a deletion, as
	// ScheduleEndOwnerRevoked.
	ScheduleRevokeOwnerRevoked = ScheduleRevokeCause(ScheduleEndOwnerRevoked)
	// ScheduleRevokeDeleted is a deletion, or a revocation of a schedule
	// already deleted, as ScheduleEndDeleted.
	ScheduleRevokeDeleted = ScheduleRevokeCause(ScheduleEndDeleted)
	// ScheduleRevokeSetupCancelled means a pending setup was cancelled; it
	// does not end the schedule's stored grant.
	ScheduleRevokeSetupCancelled ScheduleRevokeCause = "setup_cancelled"
	// ScheduleRevokeSetupReplaced means a new setup replaced a pending one;
	// it does not end the schedule's stored grant.
	ScheduleRevokeSetupReplaced ScheduleRevokeCause = "setup_replaced"
)

// endedCause returns the cause of a schedule ended with reason: a deletion
// for ReasonScheduleEnded, the only reason the broker ends one with yet, and
// empty for any other.
func endedCause(reason Reason) ScheduleEndCause {
	if reason == ReasonScheduleEnded {
		return ScheduleEndDeleted
	}
	return ""
}

// ScheduleMark names the schedule a broker session was opened from, on every
// record of the session after its open (audit.md, "AuditEvent profile"), so
// a scheduled run's records never read as a fresh request of its owner; zero
// for a session opened for a user, or a record that names no session.
type ScheduleMark struct {
	ScheduleID string
	// SetupID marks the session as the setup's own listing session, not a
	// run's, so a setup's records do not read as a run's; empty for a run.
	SetupID string
	// GrantRecord is the AuditID of the schedule's setup or renewal record
	// the session was opened from, its current grant record then; empty for
	// a setup's session, or a run opened while the schedule held no grant.
	GrantRecord string
}

// scheduleMark returns the mark of s's records.
func (s *brokerSession) scheduleMark() ScheduleMark {
	if s.ScheduleID == "" {
		return ScheduleMark{}
	}
	m := ScheduleMark{ScheduleID: s.ScheduleID, SetupID: s.SetupID}
	if s.schedule != nil {
		m.GrantRecord = s.schedule.grantRecord
	}
	return m
}

// sessionMark returns the schedule mark of workload's session id, for the
// refusal of a request naming it that failed validation, and id with it so
// the marked record names the session the mark is of: zero and empty unless
// id is a scheduled session of workload the broker knows. Both are the
// broker's own, not the request's, so they are recorded although the
// request was not validated; a refusal naming a user's session still names
// no session.
func (b *Broker) sessionMark(workload Workload, id string) (string, ScheduleMark) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.byID[id]; ok && s.workload == workload {
		if m := s.scheduleMark(); m != (ScheduleMark{}) {
			return s.ID, m
		}
	}
	return "", ScheduleMark{}
}

// ReplacedGrant refers to a refresh token an open replaced, never by value:
// by the open record that stored it and that open's source token jti.
type ReplacedGrant struct {
	OpenRecord string
	SourceJTI  string
}

// SessionOpenRecord records an OpenSession call: a successful open, or a
// refused one with its reason (credentials-and-lifecycle.md step (3),
// "Evidence").
type SessionOpenRecord struct {
	RecordHeader
	Workload      Workload
	HostSessionID string
	Incarnation   string
	// ReportedOwner is the owner mecak8s reported.
	ReportedOwner Owner
	// SessionID is the broker session, when the open reached one.
	SessionID string
	// NewSession reports that this open created the broker session.
	NewSession bool
	// SessionRecord is the AuditID of the open that created the session;
	// empty when this open did.
	SessionRecord string
	// Kind is how a successful open treated the access token or the
	// schedule's grant; empty for a refusal.
	Kind OpenKind
	// TokenPresented reports that the request carried an access token.
	TokenPresented bool
	// SourceJTI is the access token's jti, read without verification; empty
	// when the token had none or could not be read.
	SourceJTI string
	// User is the session's user: the one AS-1 accepted, for OpenConverted,
	// or else the one an earlier open verified, whose AuditID is UserRecord.
	// In a session opened from a schedule it is the schedule's user and
	// UserRecord the schedule's grant record. Nil when no open verified one.
	User       *User
	UserRecord string
	// HardExpiry is the session's hard expiry AS-1 granted, for
	// OpenConverted and OpenSchedule.
	HardExpiry time.Time
	// Replaced is the refresh token a converting open replaced; nil when the
	// session held none.
	Replaced *ReplacedGrant
	// Schedule is the schedule an open naming one opened the session from;
	// nil for any other open. Facts the broker did not have, such as those
	// of a schedule that holds no grant, are zero. A refusal names only the
	// schedule and setup IDs, the end of the schedule's authority that
	// refused it, and, when it refused a grant the broker held, its Owner and
	// GrantRecord.
	Schedule *ScheduleConsent
}

// Header implements Record.
func (r *SessionOpenRecord) Header() RecordHeader { return r.header(TypeSessionOpen) }

// Subjects implements Record.
func (r *SessionOpenRecord) Subjects() Subjects {
	s := Subjects{}
	switch {
	case r.Schedule != nil:
		// A schedule's session never verifies its user itself: the user is
		// the schedule's, as its grant record verified them, or as reported.
		var u User
		if r.User != nil {
			u = *r.User
		}
		s.addUser(r.User != nil && r.UserRecord != "", u, ProvenanceFromRecord(r.UserRecord), r.ReportedOwner)
	case r.User != nil && r.UserRecord == "":
		s.addUser(true, *r.User, ProvenanceVerified, Owner{})
	case r.User != nil:
		s.addUser(true, *r.User, ProvenanceFromRecord(r.UserRecord), Owner{})
	default:
		s.addUser(false, User{}, "", r.ReportedOwner)
	}
	s.addWorkload(r.Workload)
	return s
}

func (*SessionOpenRecord) record() {}

// CloseCause is why a broker session closed.
type CloseCause string

const (
	// CloseRequested means mecak8s closed the session.
	CloseRequested CloseCause = "requested"
	// CloseHardExpiry means a lookup found the session past its hard expiry.
	CloseHardExpiry CloseCause = "hard_expiry"
	// CloseMismatchedAnswer means AS-1's answer at session open did not match the
	// request or could not be decoded.
	CloseMismatchedAnswer CloseCause = "mismatched_answer"
	// CloseGrantLost means AS-1 reported the session's refresh token revoked and
	// the session held no newer one.
	CloseGrantLost CloseCause = "grant_lost"
	// CloseOpenRefused means the open that created the session was refused,
	// or undone because its record was not accepted, so the session does not
	// stay open. The close refers to the refusal's record, which is queued
	// before it.
	CloseOpenRefused CloseCause = "open_refused"
)

// SessionCloseRecord records a broker session closing, once per session,
// from every close path (credentials-and-lifecycle.md step (3), "Session
// end").
type SessionCloseRecord struct {
	RecordHeader
	SessionID     string
	HostSessionID string
	ScheduleMark
	// Workload is the workload the session belongs to.
	Workload Workload
	Owner    Owner
	// ClosingReason is the reason later calls on the session fail with.
	ClosingReason Reason
	Cause         CloseCause
	// SessionRecord is the AuditID of the open that created the session: for
	// CloseOpenRefused, its refusal. That refusal is queued, so the sink may
	// refuse it, or the queue drop it, and the close then names a record the
	// trail does not hold (the #2848 shortcut on recordQueue).
	SessionRecord string
	// UserRecord is the AuditID of the open that verified the session's
	// user, and User that user; empty when none did.
	UserRecord string
	User       User
}

// Header implements Record.
func (r *SessionCloseRecord) Header() RecordHeader { return r.header(TypeSessionClose) }

// Subjects implements Record.
func (r *SessionCloseRecord) Subjects() Subjects {
	s := Subjects{}
	s.addUser(r.UserRecord != "", r.User, ProvenanceFromRecord(r.UserRecord), r.Owner)
	s.addWorkload(r.Workload)
	return s
}

func (*SessionCloseRecord) record() {}

// ScheduleSetupRecord records a schedule's setup or renewal
// (credentials-and-lifecycle.md, "Schedule setup", "Evidence"): a completed
// one, accepted before its grant is stored, which a scheduled run's records
// refer to as the schedule's grant record, or a refused one with its reason.
// One type covers both, marked by Renewal, so the trail keeps every grant
// record of a schedule in one stream.
type ScheduleSetupRecord struct {
	RecordHeader
	Workload   Workload
	ScheduleID string
	// SetupID is the setup the record completes or refuses; empty for a
	// refused begin, which made none.
	SetupID string
	// ReportedOwner is the owner the caller reported.
	ReportedOwner Owner
	// User is the user AS-1 accepted when it converted the setup's access
	// token, the schedule's owner among them; nil for a refusal.
	User *User
	// Renewal reports that the setup replaced the schedule's stored grant,
	// whose setup or renewal record is ReplacedRecord.
	Renewal        bool
	ReplacedRecord string
	// Definition is the definition the schedule runs.
	Definition DefinitionRef
	// Digest is the schedule's digest the setup stores, with its version,
	// which a run's open must carry.
	Digest ScheduleDigest
	// Ceiling is the schedule's ceiling in Ceiling.String's form, Tools its
	// tool list in ToolList.String's, and LeftOut the servers of the
	// definition's ceiling that listed no real tools at setup, sorted; all
	// empty for a refusal.
	Ceiling string
	Tools   string
	LeftOut []string
	// ListingProvenance marks Ceiling, Tools, and LeftOut, which follow from
	// the setup's listing: mecak8s ran it and reported what it found, so
	// they are ProvenanceReportedByMecak8s; empty for a refusal.
	ListingProvenance SubjectProvenance
	// Horizon is the horizon AS-1 granted; zero for a refusal.
	Horizon time.Time
	// SourceJTI is the converted access token's jti, read without
	// verification; empty when it had none or could not be read.
	SourceJTI string
}

// Header implements Record.
func (r *ScheduleSetupRecord) Header() RecordHeader { return r.header(TypeScheduleSetup) }

// Subjects implements Record.
func (r *ScheduleSetupRecord) Subjects() Subjects {
	s := Subjects{}
	var u User
	if r.User != nil {
		u = *r.User
	}
	s.addUser(r.User != nil, u, ProvenanceVerified, r.ReportedOwner)
	s.addWorkload(r.Workload)
	return s
}

func (*ScheduleSetupRecord) record() {}

// ScheduleRevokedRecord records the broker dropping a schedule's grants, as
// when the schedule is deleted or revoked, or only its pending setup's, when
// that setup is cancelled or replaced by a new one. It is recorded once the
// grants are dropped and is not waited for, as a close is not. A pending
// setup that lapses is not recorded.
type ScheduleRevokedRecord struct {
	RecordHeader
	Workload   Workload
	ScheduleID string
	// Cause is why the grants were dropped; Deleted derives from it.
	Cause ScheduleRevokeCause
	// Owner is the schedule's recorded owner; zero when the broker held
	// nothing for it.
	Owner Owner
	// GrantRecord is the setup or renewal record of the stored grant
	// dropped, User that grant's user, and SourceJTI the jti of the access
	// token it was converted from, which joins the revocation to AS-1's
	// conversion record; empty when none was dropped. A grant past its
	// horizon is still stored, so it is named here even when a
	// ScheduleExpiredRecord already recorded its end. A deletion of a
	// schedule that a revocation left revoked names the grant that
	// revocation dropped, since the deletion ends its authority, and
	// RevokeRecord names that revocation's record.
	GrantRecord  string
	User         User
	SourceJTI    string
	RevokeRecord string
	// PendingSetup is the setup ID of a pending setup dropped, and
	// PendingSourceJTI the jti of the access token its begin converted,
	// which joins the drop to AS-1's conversion record; empty when none was
	// pending.
	PendingSetup     string
	PendingSourceJTI string
}

// Deleted reports that the schedule is deleted, so marked ended. It is
// derived from Cause, the record's one statement of it, and kept for the
// deleted field consumers of the record's first profile read.
func (r *ScheduleRevokedRecord) Deleted() bool { return r.Cause == ScheduleRevokeDeleted }

// Header implements Record.
func (r *ScheduleRevokedRecord) Header() RecordHeader { return r.header(TypeScheduleRevoked) }

// Subjects implements Record. The owner is the one the broker recorded with
// the schedule's grants: taken from the grant record when a grant was
// stored, and otherwise, with no record to cite, as mecak8s reported it when
// the setup began, or unavailable when the broker held none.
func (r *ScheduleRevokedRecord) Subjects() Subjects {
	s := Subjects{}
	if r.GrantRecord != "" {
		s.addUser(true, r.User, ProvenanceFromRecord(r.GrantRecord), Owner{})
	} else {
		s.addUser(false, User{}, "", r.Owner)
	}
	s.addWorkload(r.Workload)
	return s
}

func (*ScheduleRevokedRecord) record() {}

// ScheduleExpiredRecord records a schedule's stored grant reaching its
// horizon, counted one clock skew early as a run's open counts it, so the
// end of the schedule's authority is recorded whether or not a run comes to
// find it (audit.md, "Delivery, protection, and reconciliation"). The broker
// runs no timer: it records the end at the first of its calls after the
// horizon that sweeps for it (an open of any session, or a call on any
// schedule), once per grant, and not for a grant a renewal replaced, a
// revocation dropped, or a deletion ended first; a host's scheduler calls
// FindSchedule at each stored setup horizon, within a tick of it, so the
// record is not left to unrelated traffic. Its At can precede Horizon by up
// to the clock skew. It is not waited for, as a close is not, and is
// queued again at the next sweep if the queue drops it. It is sent in order
// with the other queued records, so before the refusal, revocation, or close
// the end causes; a record the broker sends itself, not through the queue,
// such as a renewal's setup record or a session's open, may reach the sink
// first.
type ScheduleExpiredRecord struct {
	RecordHeader
	Workload   Workload
	ScheduleID string
	// Owner is the schedule's recorded owner.
	Owner Owner
	// GrantRecord is the setup or renewal record of the grant that reached
	// its horizon, User that grant's user, and SourceJTI the jti of the
	// access token it was converted from.
	GrantRecord string
	User        User
	SourceJTI   string
	// Horizon is the grant's horizon, as AS-1 granted it.
	Horizon time.Time
}

// Header implements Record.
func (r *ScheduleExpiredRecord) Header() RecordHeader { return r.header(TypeScheduleExpired) }

// Subjects implements Record. The owner and user are the grant's, taken
// from its record.
func (r *ScheduleExpiredRecord) Subjects() Subjects {
	s := Subjects{}
	s.addUser(r.GrantRecord != "", r.User, ProvenanceFromRecord(r.GrantRecord), r.Owner)
	s.addWorkload(r.Workload)
	return s
}

func (*ScheduleExpiredRecord) record() {}

// ScheduleRunReportRecord records what mecak8s reported of a scheduled
// run at the gateway (Service.ReportScheduleRun): a lapse that ended the run,
// with the server that lapsed, or the tools its schedule's setup recorded
// that its listing lacked. Its facts are reported by mecak8s; an accepted
// report was checked against the schedule's tool list. Like the run's other
// records it names its session's open and is marked with the schedule and
// the grant record the run was opened from, so a lineage walk from it reaches
// the schedule, its grant record, and the owner.
type ScheduleRunReportRecord struct {
	RecordHeader
	Workload Workload
	// SessionID is the run's broker session, HostSessionID its host
	// session, and SessionRecord the AuditID of the open that created it,
	// when the broker knows the session.
	SessionID     string
	HostSessionID string
	SessionRecord string
	ScheduleMark
	// Owner is the broker session's owner, as mecak8s reported it, as in
	// the other records; UserRecord and User are the schedule's grant record
	// and the user it verified, empty when none did.
	Owner      Owner
	UserRecord string
	User       User
	// Stage, LapsedServer, and MissingTools are as reported
	// (ReportScheduleRunRequest), MissingTools sorted.
	Stage        ScheduleRunStage
	LapsedServer string
	MissingTools []string
	// ReportProvenance marks the report's facts, which only mecak8s
	// observes: always reported by mecak8s.
	ReportProvenance SubjectProvenance
}

// Header implements Record.
func (r *ScheduleRunReportRecord) Header() RecordHeader { return r.header(TypeScheduleRunReport) }

// Subjects implements Record.
func (r *ScheduleRunReportRecord) Subjects() Subjects {
	s := Subjects{}
	s.addUser(r.UserRecord != "", r.User, ProvenanceFromRecord(r.UserRecord), r.Owner)
	s.addWorkload(r.Workload)
	return s
}

func (*ScheduleRunReportRecord) record() {}

// RegistrationRecord records a RegisterAgent call as a registration lineage
// event, or a refused registration with its reason (audit.md, "Lineage";
// credentials-and-lifecycle.md step (4), "Evidence"). Everything about the
// instance's place in the tree is reported by mecak8s; the agent's identity is
// the broker's own.
type RegistrationRecord struct {
	RecordHeader
	Workload  Workload
	SessionID string
	// ScheduleMark is the session's, when the broker knows the session.
	ScheduleMark
	// SessionRecord is the AuditID of the open that created the session.
	SessionRecord string
	HostSessionID string
	Owner         Owner
	Incarnation   string
	Definition    DefinitionRef
	// Agent and AgentID are the instance's SPIFFE ID and ag_ identifier;
	// zero for a refusal before the broker knew the instance.
	Agent   AgentRef
	AgentID string
	// New reports that the instance registered for the first time; Moved
	// that it moved from another broker session.
	New, Moved bool
	// PreviousRecord is the AuditID of the instance's previous accepted
	// registration; empty for a new instance.
	PreviousRecord string
	// Parent is the instance's creation parent; zero for a main agent.
	Parent              AgentRef
	ParentHostSessionID string
	// ParentRecord is the AuditID of the parent's latest accepted
	// registration.
	ParentRecord string
	// StandInParent reports that Parent stands in for the API request that
	// created the instance, as for a member of a team created over the API:
	// Parent is the root's main agent, which did not create the instance.
	StandInParent bool
	// CredentialExpiresAt is when the issued credential expires.
	CredentialExpiresAt time.Time
	// UserRecord is the AuditID of the open that verified the session's
	// user, and User that user; empty when none did.
	UserRecord string
	User       User
	// LineageProvenance marks the instance's place in the tree, which only
	// mecak8s observes: HostSessionID, Incarnation, Definition, Parent,
	// ParentHostSessionID, StandInParent, and the records they lead to. It
	// is always reported by mecak8s (audit.md, "Lineage").
	LineageProvenance SubjectProvenance
}

// Header implements Record.
func (r *RegistrationRecord) Header() RecordHeader { return r.header(TypeInstanceRegistered) }

// Subjects implements Record.
func (r *RegistrationRecord) Subjects() Subjects {
	s := Subjects{}
	s.addUser(r.UserRecord != "", r.User, ProvenanceFromRecord(r.UserRecord), r.Owner)
	s.addWorkload(r.Workload)
	// The broker gives the instance its identity; mecak8s reports which
	// instance (incarnation) it is.
	p := ProvenanceVerified
	if r.PreviousRecord != "" && r.Outcome != OutcomeSuccess {
		p = ProvenanceFromRecord(r.PreviousRecord)
	}
	s.addAgent(r.Agent, r.AgentID, p, r.Incarnation, ProvenanceReportedByMecak8s)
	return s
}

func (*RegistrationRecord) record() {}

// DelegationRecord records a ReportDelegation call as a delegation lineage
// event, or a refused report with its reason (audit.md, "Lineage";
// credentials-and-lifecycle.md, "Delegation report"). Every fact in it is
// reported by mecak8s; an accepted report was checked for consistency. An
// identical repeat of an accepted report makes no second record.
type DelegationRecord struct {
	RecordHeader
	Workload  Workload
	SessionID string
	// ScheduleMark is the session's, when the broker knows the session.
	ScheduleMark
	DelegationID string
	// DelegatingRun and DelegatingAgent delegate; DelegatingAgentID,
	// DelegatingInstance, and DelegatingRecord are the agent's ag_
	// identifier, incarnation, and latest accepted registration, when it is
	// registered to the session.
	DelegatingRun      string
	DelegatingAgent    AgentRef
	DelegatingAgentID  string
	DelegatingInstance string
	DelegatingRecord   string
	// DelegatingRunRecorded reports that, when the report was checked, the
	// broker had not seen the delegating run, so the report records it as a
	// root run of DelegatingAgent. A call of that run racing the report may
	// record the same run first; the run is the same either way.
	DelegatingRunRecorded bool
	// StandInDelegatingRun reports that DelegatingRun stands in for the API
	// request that started the work, as for the run of the root's main agent
	// mecak8s starts for each RunTeam call: the main agent did not delegate.
	StandInDelegatingRun bool
	// ParentDelegationRecord is the AuditID of the delegation the delegating
	// run itself acts under; empty for a root run.
	ParentDelegationRecord string
	// PreviousRecord is the AuditID of the latest accepted report of the
	// same delegation in an earlier broker session of the root host
	// session, as when mecak8s reports it again after a reopen; empty for a
	// first report.
	PreviousRecord string
	// ReceivingRun, its RunOwner, and ReceivingAgent receive the work;
	// ReceivingAgentID and ReceivingRecord as for the delegating agent.
	ReceivingRun     string
	ReceivingAgent   AgentRef
	ReceivingAgentID string
	ReceivingRecord  string
	RunOwner         Owner
	// UserRecord is the AuditID of the open that verified the session's
	// user, and User that user; empty when none did.
	UserRecord string
	User       User
	// Owner is the broker session's owner, as mecak8s reported it, as in
	// the other records.
	Owner Owner
	// LineageProvenance marks the delegation's facts, its runs, agents, run
	// owner, and stand-in mark, which only mecak8s observes. It is always reported by
	// mecak8s (audit.md, "Lineage").
	LineageProvenance SubjectProvenance
}

// Header implements Record.
func (r *DelegationRecord) Header() RecordHeader { return r.header(TypeDelegation) }

// Subjects implements Record. The acting agent is the delegating one, as
// mecak8s reported it.
func (r *DelegationRecord) Subjects() Subjects {
	s := Subjects{}
	s.addUser(r.UserRecord != "", r.User, ProvenanceFromRecord(r.UserRecord), r.Owner)
	s.addWorkload(r.Workload)
	s.addAgent(r.DelegatingAgent, r.DelegatingAgentID, ProvenanceReportedByMecak8s, r.DelegatingInstance, ProvenanceReportedByMecak8s)
	s.addRunOwner(r.RunOwner)
	return s
}

func (*DelegationRecord) record() {}

// header returns r's header with type typ.
func (r RecordHeader) header(typ string) RecordHeader {
	r.Type = typ
	return r
}

// refused sets r's refusal from err: its code and reason, and the outcome
// they make.
func (r *RecordHeader) refused(err error) {
	r.Code, r.Reason = CodeInternal, ""
	var e *Error
	if errors.As(err, &e) {
		r.Code, r.Reason = e.Code, e.Reason
	}
	r.Outcome = outcomeFor(r.Code, r.Reason)
}

// supersede returns h as the header of a refusal that follows h's accepted
// success record: a new AuditID, referring to the success.
func (r RecordHeader) supersede() RecordHeader {
	r.Supersedes, r.AuditID = r.AuditID, newAuditID()
	return r
}

// newAuditID returns a new record ID, in the lowercase base32 form of the
// broker's other identifiers.
func newAuditID() string {
	return "rec_" + strings.ToLower(rand.Text())
}

// DeliveryFailure is a record the sink refused or the broker dropped
// unsent: its AuditID and type, never its content, and the error. A record
// still being sent when Close gives up is reported as not confirmed, and its
// send then finishes on its own: the sink may still accept it, or refuse it,
// which reports it a second time with the sink's error.
type DeliveryFailure struct {
	AuditID string
	Type    string
	Err     error
}

// WithDeliveryFailures has the broker report each record its sink refuses to
// report, apart from the records, so a failing sink does not hide its own
// failure (audit.md, "Write order and failure"), and each record it drops
// unsent: past the queue's bound, or at Close. Without it, or with nil,
// refused records are reported nowhere but in the failing operation's
// error, and a refusal or close whose record is refused in none. report
// may be called with the broker's locks held, so it must return promptly
// and must not call the broker.
//
// Shortcut: delivery failures are reported to a callback, which mecak8s logs, not on a separate delivery-failure channel; removed by #2848.
func WithDeliveryFailures(report func(DeliveryFailure)) Option {
	return func(b *Broker) { b.deliveryFailures = report }
}

// recordTimeout bounds each send to the sink, so a slow sink fails a record
// an event waits for with record_not_accepted instead of holding the call,
// and holds a queued close or refusal no longer than this. A sink must honour
// its context's deadline.
const recordTimeout = 10 * time.Second

// record sends rec to the sink, if one is configured, within recordTimeout,
// and returns nil once it is accepted. A refused record is reported as a
// delivery failure, and the caller decides what the refusal means for its
// event.
func (b *Broker) record(ctx context.Context, rec Record) error {
	if b.recorder == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	err := b.recorder.Record(ctx, rec)
	if err != nil && b.deliveryFailures != nil {
		h := rec.Header()
		b.deliveryFailures(DeliveryFailure{AuditID: h.AuditID, Type: h.Type, Err: err})
	}
	return err
}

// newHeader returns the header of a new record of type typ.
func (b *Broker) newHeader(typ string) RecordHeader {
	return RecordHeader{AuditID: newAuditID(), Type: typ, At: b.sessions.now()}
}

// invalidRecord is a record of a refused request that failed validation;
// refused is RecordHeader's.
type invalidRecord interface {
	Record
	refused(err error)
}

// refuseInvalid records err as the refusal of a request that failed
// validation and returns err. rec names only the calling workload, and a
// scheduled session the request names that the broker knows as the
// workload's, with its schedule mark (sessionMark): the request's fields
// were not validated, so none of them is recorded (design steps (3) and (4) and "Delegation report", "Evidence":
// every refusal is recorded).
func (b *Broker) refuseInvalid(rec invalidRecord, err error) error {
	rec.refused(err)
	b.recordAnyway(rec)
	return err
}

// dropRecord reports rec, which the broker dropped unsent, as a delivery
// failure with err.
func (b *Broker) dropRecord(rec Record, err error) {
	if b.deliveryFailures != nil {
		h := rec.Header()
		b.deliveryFailures(DeliveryFailure{AuditID: h.AuditID, Type: h.Type, Err: err})
	}
}

// recordAnyway queues rec, a refusal, which takes effect whether or not its
// record is accepted, on the queue closes go through, so neither the caller
// nor a per-key lock it holds waits on the sink. A refused record is only
// reported as a delivery failure.
func (b *Broker) recordAnyway(rec Record) {
	b.sessions.queueRecord(rec)
}

// errNotRecorded is the error of an operation whose record the sink refused.
func errNotRecorded(what string) error {
	return ReasonError(ReasonRecordNotAccepted, "the "+what+" could not be recorded")
}

// errOpenNotRecorded is the error of an open whose record the sink refused.
// An open that converted the request's token spent it, so it fails as AS-1's
// token_used does and the client refreshes the token before opening again
// (credentials-and-lifecycle.md, "Error reasons").
func errOpenNotRecorded(converted bool) error {
	if converted {
		return NewError(CodeUnauthenticated, ReasonRecordNotAccepted, "the session open could not be recorded; refresh the access token and open again")
	}
	return errNotRecorded("session open")
}
