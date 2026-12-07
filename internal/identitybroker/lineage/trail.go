package lineage

import (
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// Trail is what a walk found: the acting agent's delegation chain and
// creation ancestry, and its session. Each chain ends at its root, at a
// stand-in mark, or where the walk could not go on; a partial chain is never
// reported as complete.
type Trail struct {
	// StartRecord is the AuditID the walk started from; empty for a start
	// by gateway token, operation, or agent.
	StartRecord string `json:"start,omitempty"`
	// RolledBackBy is the refusal that rolled back the start record, when
	// one did.
	RolledBackBy string `json:"rolled_back_by,omitempty"`
	// StartOutcome is the outcome of a broker start record that is not a
	// success: the broker refused what the record names, so its lineage was
	// never accepted.
	StartOutcome string `json:"start_outcome,omitempty"`
	// Decision is the broker decision the walk joined a gateway record,
	// token, or operation to.
	Decision string `json:"decision,omitempty"`
	// Complete reports that the walk reached the session and its owner,
	// that every chain it followed ended at its root or at a stand-in mark
	// with its run owner, and that the start record was neither rolled back
	// nor refused.
	Complete bool `json:"complete"`
	// Delegation is the execution delegation chain, from the acting run up;
	// nil for a walk from a registration, which names no run.
	Delegation *Chain `json:"delegation,omitempty"`
	// Creation is the creation ancestry, from the acting instance up.
	Creation *Chain `json:"creation,omitempty"`
	// Session is the session the acting instance's registration names. A
	// walk from an agent alone stops it as unresolved: the agent matches
	// every registration of the instance rather than one session.
	Session *Session `json:"session,omitempty"`
	// Disagreements are delegations whose stand-in mark differs from the
	// mark on the receiving instance's registration. The broker does not
	// check that they match, so each chain ends at its own mark.
	Disagreements []Disagreement `json:"stand_in_disagreements,omitempty"`

	// sessionStart reports a walk from a record of the session itself, a
	// scheduled run's report, which names no instance or run: it has no
	// chain to follow, so it is complete once it reaches the session and its
	// owner.
	sessionStart bool
}

// End is how a chain ends.
type End string

// The ends of a chain.
const (
	// EndRoot is the root: the session's main agent, or a run no other run
	// delegated.
	EndRoot End = "root"
	// EndStandIn is a stand-in mark: the parent or delegating run stands in
	// for the API request that created the team, so the chain ends there,
	// at the delegation's run owner.
	EndStandIn End = "stand_in"
	// EndIncomplete is a reference the walk could not follow; Stop says
	// which and why.
	EndIncomplete End = "incomplete"
)

// Reason is why a chain is incomplete.
type Reason string

// The reasons a chain is incomplete (audit.md, "Lineage").
const (
	// ReasonUnresolved is a reference no record answers, or only one a
	// refusal rolled back.
	ReasonUnresolved Reason = "unresolved"
	// ReasonMalformed is a record that does not parse, is not the type or
	// outcome the reference expects, or disagrees with the record that
	// names it.
	ReasonMalformed Reason = "malformed"
	// ReasonTruncated is a walk stopped on a cycle or past the nesting cap.
	ReasonTruncated Reason = "truncated"
)

// MaxLevels is the most child levels below the root a walk follows, the
// nesting cap of credentials-and-lifecycle.md step (4). A deeper chain is
// truncated.
const MaxLevels = 8

// Chain is one chain of lineage records, from the acting agent or run up.
type Chain struct {
	// Run is the acting run, for a delegation chain.
	Run string `json:"run,omitempty"`
	// Links are the records followed, the acting one first.
	Links []Link `json:"links"`
	End   End    `json:"end"`
	// RootRun is the root run a delegation chain ends at.
	RootRun string `json:"root_run,omitempty"`
	// RunOwner is the delegation's run owner where a delegation chain ends
	// at a stand-in mark: the user who ran the team.
	RunOwner *Identity `json:"run_owner,omitempty"`
	// Stop is where and why an incomplete chain stopped.
	Stop *Stop `json:"stop,omitempty"`
}

// Link is one registration or delegation. Records reported again, after a
// reopen, a move, or to renew a credential, name the earlier one; the walk
// treats them as one.
type Link struct {
	// Type is the record type: mecatl_instance_registered or
	// mecatl_delegation.
	Type string `json:"type"`
	// Record is the AuditID the walk followed to it.
	Record string `json:"record"`
	// Previous are the earlier records of the same registration or
	// delegation, newest first.
	Previous []string `json:"previous_records,omitempty"`
	// FirstLoggedAt is when the earliest of them was recorded.
	FirstLoggedAt time.Time `json:"first_logged_at,omitzero"`
	// Provenance is how the broker knows the link, as the record marks it,
	// such as reported:mecak8s.
	Provenance ib.SubjectProvenance `json:"provenance"`
	// StandIn is the record's stand-in mark.
	StandIn bool `json:"stand_in"`

	// Of a registration: the instance and its definition.
	Agent      string `json:"agent_spiffe_id,omitempty"`
	AgentID    string `json:"agent_actor_id,omitempty"`
	Definition string `json:"definition,omitempty"`

	// Of a delegation: its ID, and the delegating and receiving runs.
	Delegation      string `json:"delegation,omitempty"`
	DelegatingRun   string `json:"delegating_run,omitempty"`
	DelegatingAgent string `json:"delegating_agent_spiffe_id,omitempty"`
	ReceivingRun    string `json:"receiving_run,omitempty"`
	ReceivingAgent  string `json:"receiving_agent_spiffe_id,omitempty"`
}

// Stop is where a chain stopped: the AuditID the walk could not follow, and
// why.
type Stop struct {
	Record string `json:"record,omitempty"`
	Reason Reason `json:"reason"`
	Detail string `json:"detail"`
}

// Session is the broker session the acting instance is registered to.
type Session struct {
	// Record is the AuditID of the open that created the session.
	Record        string `json:"record"`
	SessionID     string `json:"session_id,omitempty"`
	HostSessionID string `json:"host_session_id,omitempty"`
	// UserRecord is the AuditID of the open that verified the session's
	// user, as the record the walk started from names it: the user can sign
	// in after the session opened, or again with a new grant. For a
	// scheduled run it is the schedule's grant record, its setup or renewal
	// record. Empty when the session had no verified user when that record
	// was made.
	UserRecord string `json:"user_record,omitempty"`
	// Owner is the identity sessions belong to, from the record UserRecord
	// names or else from the open that created the session, and User the
	// signed-in user, from the record UserRecord names.
	Owner *Identity `json:"owner,omitempty"`
	User  *Identity `json:"user,omitempty"`
	// Schedule is the schedule the session was opened from; nil for a
	// session opened for a user.
	Schedule *Schedule `json:"schedule,omitempty"`
	// Stop is why the walk could not read the open.
	Stop *Stop `json:"stop,omitempty"`
}

// Schedule is the schedule a session was opened from, and the grant record
// of the owner's consent its records name.
type Schedule struct {
	ID string `json:"schedule_id"`
	// Setup marks a setup's listing session, not a run.
	Setup bool `json:"setup,omitempty"`
	// GrantRecord is the schedule's grant record the run was opened from:
	// its setup record, or the renewal record that replaced it. Empty for a
	// run opened while the schedule held no grant, or a setup's session.
	GrantRecord string `json:"grant_record,omitempty"`
	// Renewal reports that GrantRecord is a renewal, and Replaced the grant
	// record it replaced, which leads back to the first setup.
	Renewal  bool   `json:"renewal,omitempty"`
	Replaced string `json:"replaced_record,omitempty"`
}

// Identity is an issuer and subject, and how the record knows them.
type Identity struct {
	Issuer     string               `json:"iss,omitempty"`
	ID         string               `json:"id"`
	Provenance ib.SubjectProvenance `json:"provenance,omitempty"`
}

// Disagreement is a delegation and the receiving instance's registration
// whose stand-in marks differ.
type Disagreement struct {
	Delegation          string `json:"delegation_record"`
	DelegationStandIn   bool   `json:"stand_in_delegating_run"`
	Registration        string `json:"registration_record"`
	RegistrationStandIn bool   `json:"stand_in_parent"`
}
