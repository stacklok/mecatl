package auditsink

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/stacklok/toolhive-core/audit"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// eventData is what a record contributes beyond its header and subjects.
type eventData struct {
	json        []byte
	target      map[string]string
	sessionID   string
	operationID string
	attemptID   string
}

// The Data structures, one per record type. Each names its version, and
// holds only references: credentials by (iss, jti), records by AuditID,
// never a credential, argument, or result value (audit.md, "Redaction").

// common is what every Data structure starts with: its version, and a
// refusal's code and reason.
type common struct {
	Version string `json:"version"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// credentialRef is a credential's (iss, jti); nil when there is none.
type credentialRef struct {
	Issuer string `json:"iss"`
	ID     string `json:"jti"`
}

func credRef(r ib.CredentialRef) *credentialRef {
	if r == (ib.CredentialRef{}) {
		return nil
	}
	return &credentialRef{Issuer: r.Issuer, ID: r.ID}
}

// definition is a definition reference.
type definition struct {
	Source   string `json:"source,omitempty"`
	Name     string `json:"name,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// callLineage is Data.lineage of a per-call event: the run, and references
// to the delegation event it runs under and to the acting instance's
// registration event (audit.md, "Creation and delegation").
type callLineage struct {
	Run                string `json:"run,omitempty"`
	Delegation         string `json:"delegation,omitempty"`
	DelegationRecord   string `json:"delegation_record,omitempty"`
	RegistrationRecord string `json:"registration_record,omitempty"`
}

type sessionOpenData struct {
	common
	SessionID      string           `json:"session_id,omitempty"`
	HostSessionID  string           `json:"host_session_id,omitempty"`
	Incarnation    string           `json:"incarnation,omitempty"`
	NewSession     bool             `json:"new_session"`
	SessionRecord  string           `json:"session_record,omitempty"`
	Kind           string           `json:"kind,omitempty"`
	TokenPresented bool             `json:"token_presented"`
	SourceJTI      string           `json:"source_jti,omitempty"`
	HardExpiry     *time.Time       `json:"hard_expiry,omitempty"`
	Replaced       *replacedGrantJS `json:"replaced,omitempty"`
	Schedule       *scheduleJS      `json:"schedule,omitempty"`
}

// scheduleJS is the schedule a session was opened from, with the consent
// facts its run relies on. Setup is always written, so a reader never
// mistakes a setup's listing session for a run.
type scheduleJS struct {
	ScheduleID  string      `json:"schedule_id"`
	Setup       bool        `json:"setup"`
	SetupID     string      `json:"setup_id,omitempty"`
	OwnerIssuer string      `json:"owner_iss,omitempty"`
	OwnerID     string      `json:"owner_id,omitempty"`
	Definition  *definition `json:"definition,omitempty"`
	Ceiling     string      `json:"ceiling,omitempty"`
	ToolList    string      `json:"tool_list,omitempty"`
	Horizon     *time.Time  `json:"horizon,omitempty"`
	GrantRecord string      `json:"grant_record,omitempty"`
	SourceJTI   string      `json:"source_jti,omitempty"`
	// EndCause is, on a refused open, the end of the schedule's authority
	// that refused it, such as horizon_reached.
	EndCause string `json:"end_cause,omitempty"`
	// Trigger is what started a scheduled run, timer or manual, as mecak8s
	// reported it.
	Trigger string `json:"trigger,omitempty"`
}

// scheduleSetupData is a schedule's setup or renewal record. Renewal is
// always written, so a reader never mistakes a renewal for a first setup.
type scheduleSetupData struct {
	common
	ScheduleID     string      `json:"schedule_id,omitempty"`
	SetupID        string      `json:"setup_id,omitempty"`
	Renewal        bool        `json:"renewal"`
	ReplacedRecord string      `json:"replaced_record,omitempty"`
	Definition     *definition `json:"definition,omitempty"`
	Digest         *digest     `json:"digest,omitempty"`
	Listing        *listing    `json:"listing,omitempty"`
	Horizon        *time.Time  `json:"horizon,omitempty"`
	SourceJTI      string      `json:"source_jti,omitempty"`
}

// listing is what a schedule's setup took from the listing mecak8s ran and
// reported: the schedule's ceiling, its tool list, and the servers left out,
// so Provenance covers all three.
type listing struct {
	Provenance string   `json:"provenance"`
	Ceiling    string   `json:"ceiling,omitempty"`
	ToolList   string   `json:"tool_list,omitempty"`
	LeftOut    []string `json:"left_out,omitempty"`
}

// listingOf returns r's listing; nil for a refusal, which has none.
func listingOf(r *ib.ScheduleSetupRecord) *listing {
	if r.ListingProvenance == "" {
		return nil
	}
	return &listing{Provenance: string(r.ListingProvenance), Ceiling: r.Ceiling, ToolList: r.Tools, LeftOut: r.LeftOut}
}

// digest is a schedule's digest and the version it was computed under.
type digest struct {
	Version string `json:"version"`
	Value   string `json:"value"`
}

func digestRef(d ib.ScheduleDigest) *digest {
	if d == (ib.ScheduleDigest{}) {
		return nil
	}
	return &digest{Version: d.Version, Value: d.Value}
}

type scheduleRevokedData struct {
	common
	ScheduleID   string `json:"schedule_id"`
	Deleted      bool   `json:"deleted"`
	Cause        string `json:"cause"`
	GrantRecord  string `json:"grant_record,omitempty"`
	SourceJTI    string `json:"source_jti,omitempty"`
	RevokeRecord string `json:"revoke_record,omitempty"`
	PendingSetup string `json:"pending_setup_id,omitempty"`
	PendingJTI   string `json:"pending_source_jti,omitempty"`
}

// scheduleExpiredData is a schedule grant reaching its horizon: the grant,
// by the record that stored it, and the horizon.
type scheduleExpiredData struct {
	common
	ScheduleID  string     `json:"schedule_id"`
	GrantRecord string     `json:"grant_record"`
	SourceJTI   string     `json:"source_jti,omitempty"`
	Horizon     *time.Time `json:"horizon"`
}

// scheduleRunReportData is what mecak8s reported of a scheduled run at the
// gateway: where it found it, and the server that lapsed or the recorded
// tools its listing lacked, all marked by Provenance.
type scheduleRunReportData struct {
	common
	SessionID     string      `json:"session_id,omitempty"`
	HostSessionID string      `json:"host_session_id,omitempty"`
	SessionRecord string      `json:"session_record,omitempty"`
	Schedule      *scheduleJS `json:"schedule,omitempty"`
	Provenance    string      `json:"provenance"`
	Stage         string      `json:"stage,omitempty"`
	LapsedServer  string      `json:"lapsed_server,omitempty"`
	MissingTools  []string    `json:"missing_tools,omitempty"`
}

type replacedGrantJS struct {
	OpenRecord string `json:"open_record"`
	SourceJTI  string `json:"source_jti,omitempty"`
}

type sessionCloseData struct {
	common
	SessionID     string      `json:"session_id"`
	HostSessionID string      `json:"host_session_id,omitempty"`
	Schedule      *scheduleJS `json:"schedule,omitempty"`
	ClosingReason string      `json:"closing_reason,omitempty"`
	Cause         string      `json:"cause"`
	SessionRecord string      `json:"session_record,omitempty"`
}

// registrationLineage is a registration's place in the creation tree and
// the definition it was created from, as mecak8s reported them, so
// Provenance covers both.
type registrationLineage struct {
	Provenance          string      `json:"provenance"`
	Definition          *definition `json:"definition,omitempty"`
	SessionRecord       string      `json:"session_record,omitempty"`
	HostSessionID       string      `json:"host_session_id,omitempty"`
	Parent              string      `json:"parent_spiffe_id,omitempty"`
	ParentHostSessionID string      `json:"parent_host_session_id,omitempty"`
	ParentRecord        string      `json:"parent_record,omitempty"`
	// StandInParent reports that Parent stands in for the API request that
	// created the instance; always written, so a reader never mistakes its
	// absence for a creation the parent made.
	StandInParent  bool   `json:"stand_in_parent"`
	PreviousRecord string `json:"previous_record,omitempty"`
}

type registrationData struct {
	common
	SessionID           string              `json:"session_id,omitempty"`
	Schedule            *scheduleJS         `json:"schedule,omitempty"`
	New                 bool                `json:"new"`
	Moved               bool                `json:"moved"`
	CredentialExpiresAt *time.Time          `json:"credential_expires_at,omitempty"`
	Lineage             registrationLineage `json:"lineage"`
}

// delegationParty is one side of a delegation, as mecak8s reported it.
type delegationParty struct {
	Run          string `json:"run,omitempty"`
	SPIFFEID     string `json:"agent_spiffe_id,omitempty"`
	ActorID      string `json:"agent_actor_id,omitempty"`
	Instance     string `json:"agent_instance_ref,omitempty"`
	Registration string `json:"registration_record,omitempty"`
}

type delegationLineage struct {
	Provenance            string          `json:"provenance"`
	Delegation            string          `json:"delegation,omitempty"`
	Delegating            delegationParty `json:"delegating"`
	DelegatingRunRecorded bool            `json:"delegating_run_recorded"`
	// StandInDelegatingRun reports that the delegating run stands in for the
	// API request that started the work; always written, as StandInParent.
	StandInDelegatingRun   bool            `json:"stand_in_delegating_run"`
	Receiving              delegationParty `json:"receiving"`
	ParentDelegationRecord string          `json:"parent_delegation_record,omitempty"`
	PreviousRecord         string          `json:"previous_record,omitempty"`
}

type delegationData struct {
	common
	SessionID string            `json:"session_id,omitempty"`
	Schedule  *scheduleJS       `json:"schedule,omitempty"`
	Lineage   delegationLineage `json:"lineage"`
}

// sessionSchedule returns the schedule m names, the one a record's session
// was opened from, marking a setup's listing session and naming the grant
// record the session was opened from; nil for a session opened for a user.
func sessionSchedule(m ib.ScheduleMark) *scheduleJS {
	if m.ScheduleID == "" {
		return nil
	}
	return &scheduleJS{ScheduleID: m.ScheduleID, Setup: m.SetupID != "", SetupID: m.SetupID, GrantRecord: m.GrantRecord}
}

type idjagData struct {
	common
	SessionID string         `json:"session_id,omitempty"`
	Schedule  *scheduleJS    `json:"schedule,omitempty"`
	IDJAG     *credentialRef `json:"id_jag,omitempty"`
	ExpiresAt *time.Time     `json:"expires_at,omitempty"`
	Lineage   callLineage    `json:"lineage"`
}

type decisionData struct {
	common
	SessionID         string      `json:"session_id,omitempty"`
	Schedule          *scheduleJS `json:"schedule,omitempty"`
	RejectedAttemptID string      `json:"rejected_attempt_id,omitempty"`
	ArgumentsSHA256   string      `json:"arguments_sha256,omitempty"`
	// CeilingEvaluated reports that the call reached the ceiling check;
	// Ceiling is the effective ceiling it was checked against.
	CeilingEvaluated         bool           `json:"ceiling_evaluated"`
	Ceiling                  string         `json:"ceiling,omitempty"`
	IDJAG                    *credentialRef `json:"id_jag,omitempty"`
	GatewayToken             *credentialRef `json:"gateway_token,omitempty"`
	GatewayTokenUnreferenced bool           `json:"gateway_token_unreferenced,omitempty"`
	CallEntryCheck           string         `json:"call_entry_check,omitempty"`
	Lineage                  callLineage    `json:"lineage"`
	TranscriptPoint          *transcriptRef `json:"transcript_point,omitempty"`
}

// transcriptRef is Data.transcript_point of a tool-call decision: the tool
// call mecak8s reported. With the host session and incarnation in the
// registration that Data.lineage references, it names the point in the
// transcript where the call was made; it is a reference, never transcript
// content (audit.md, "Transcript point").
type transcriptRef struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	Provenance string `json:"provenance"`
}

// transcriptPoint returns the transcript point of a decision on a call of
// method with toolCallID: unavailable for a tools/call that names no tool
// call, never left out silently, and nil for a tools/list, which has none.
func transcriptPoint(method, toolCallID string) *transcriptRef {
	switch {
	case method != string(ib.MethodToolsCall):
		return nil
	case toolCallID == "":
		return &transcriptRef{Provenance: string(ib.ProvenanceUnavailable)}
	default:
		return &transcriptRef{ToolCallID: toolCallID, Provenance: string(ib.ProvenanceReportedByMecak8s)}
	}
}

// callReportData is the Data of a reported dispatch, observed outcome, or
// refused report. DecisionRecord is the AuditID of the decision that issued
// the attempt, the join key; it and Lineage are empty for a report not
// joined to a decision, which Mismatch then names. Provenance marks the
// reported facts: the outcome, Cause, LateResult, and Follows.
type callReportData struct {
	common
	SessionID      string      `json:"session_id,omitempty"`
	Schedule       *scheduleJS `json:"schedule,omitempty"`
	DecisionRecord string      `json:"decision_record,omitempty"`
	Mismatch       string      `json:"mismatch,omitempty"`
	Cause          string      `json:"cause,omitempty"`
	Provenance     string      `json:"provenance"`
	Lineage        callLineage `json:"lineage"`
}

// outcomeData is a reported observed outcome's Data: a late result names
// the unknown outcome's record it follows.
type outcomeData struct {
	callReportData
	LateResult bool   `json:"late_result"`
	Follows    string `json:"follows,omitempty"`
}

// rejectedReportData is a refused report's Data: what the broker could
// read of the request, never the refused values.
type rejectedReportData struct {
	common
	SessionID  string      `json:"session_id,omitempty"`
	Schedule   *scheduleJS `json:"schedule,omitempty"`
	Mismatch   string      `json:"mismatch,omitempty"`
	Provenance string      `json:"provenance"`
}

// reportData returns r's Data and sets d's correlation IDs and, for a report
// joined to its decision, the decided call's target.
func reportData(c common, r *ib.CallReport, d *eventData) callReportData {
	d.operationID, d.attemptID = r.OperationID, r.AttemptID
	if r.DecisionRecord != "" {
		d.target = toolTarget(r.Method, r.Server, r.Tool)
	}
	return callReportData{
		common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), DecisionRecord: r.DecisionRecord, Mismatch: string(r.Mismatch),
		Cause: r.Cause, Provenance: string(r.ReportProvenance),
		Lineage: callLineage{Run: r.RunID, DelegationRecord: r.DelegationRecord, RegistrationRecord: r.RegistrationRecord},
	}
}

// dataOf returns rec's Data, version version, and its target and
// correlation IDs.
func dataOf(rec ib.Record, version string) (eventData, error) {
	h := rec.Header()
	c := common{Version: version, Code: string(h.Code), Reason: string(h.Reason)}
	var d eventData
	var v any
	switch r := rec.(type) {
	case *ib.SessionOpenRecord:
		od := sessionOpenData{
			common: c, SessionID: r.SessionID, HostSessionID: r.HostSessionID, Incarnation: r.Incarnation,
			NewSession: r.NewSession, SessionRecord: r.SessionRecord, Kind: string(r.Kind),
			TokenPresented: r.TokenPresented, SourceJTI: r.SourceJTI, HardExpiry: timeRef(r.HardExpiry),
		}
		if r.Replaced != nil {
			od.Replaced = &replacedGrantJS{OpenRecord: r.Replaced.OpenRecord, SourceJTI: r.Replaced.SourceJTI}
		}
		if sc := r.Schedule; sc != nil {
			od.Schedule = &scheduleJS{
				ScheduleID: sc.ScheduleID, Setup: sc.SetupID != "", SetupID: sc.SetupID,
				OwnerIssuer: sc.Owner.Issuer, OwnerID: sc.Owner.Subject, Definition: definitionRef(sc.Definition),
				Ceiling: sc.Ceiling, ToolList: sc.Tools, Horizon: timeRef(sc.Horizon), GrantRecord: sc.GrantRecord,
				SourceJTI: sc.SourceJTI, EndCause: string(sc.EndCause), Trigger: string(sc.Trigger),
			}
		}
		v = od
	case *ib.SessionCloseRecord:
		v = sessionCloseData{
			common: c, SessionID: r.SessionID, HostSessionID: r.HostSessionID, Schedule: sessionSchedule(r.ScheduleMark), ClosingReason: string(r.ClosingReason),
			Cause: string(r.Cause), SessionRecord: r.SessionRecord,
		}
	case *ib.RegistrationRecord:
		v = registrationData{
			common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), New: r.New, Moved: r.Moved,
			CredentialExpiresAt: timeRef(r.CredentialExpiresAt),
			Lineage: registrationLineage{
				Provenance: string(r.LineageProvenance), Definition: definitionRef(r.Definition), SessionRecord: r.SessionRecord, HostSessionID: r.HostSessionID,
				Parent: r.Parent.Subject, ParentHostSessionID: r.ParentHostSessionID, ParentRecord: r.ParentRecord,
				StandInParent: r.StandInParent, PreviousRecord: r.PreviousRecord,
			},
		}
	case *ib.DelegationRecord:
		v = delegationData{common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), Lineage: delegationLineage{
			Provenance: string(r.LineageProvenance), Delegation: r.DelegationID,
			Delegating: delegationParty{
				Run: r.DelegatingRun, SPIFFEID: r.DelegatingAgent.Subject, ActorID: r.DelegatingAgentID,
				Instance: r.DelegatingInstance, Registration: r.DelegatingRecord,
			},
			DelegatingRunRecorded: r.DelegatingRunRecorded,
			StandInDelegatingRun:  r.StandInDelegatingRun,
			Receiving: delegationParty{
				Run: r.ReceivingRun, SPIFFEID: r.ReceivingAgent.Subject, ActorID: r.ReceivingAgentID,
				Registration: r.ReceivingRecord,
			},
			ParentDelegationRecord: r.ParentDelegationRecord, PreviousRecord: r.PreviousRecord,
		}}
	case *ib.IDJAGRecord:
		d.operationID, d.attemptID = r.OperationID, r.AttemptID
		v = idjagData{
			common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), IDJAG: credRef(r.IDJAG), ExpiresAt: timeRef(r.ExpiresAt),
			Lineage: callLineage{Run: r.RunID, Delegation: r.DelegationID, DelegationRecord: r.DelegationRecord, RegistrationRecord: r.RegistrationRecord},
		}
	case *ib.DecisionRecord:
		d.operationID, d.attemptID = r.OperationID, r.AttemptID
		v = decisionData{
			common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), RejectedAttemptID: r.RejectedAttemptID, ArgumentsSHA256: r.ArgumentsSHA256,
			CeilingEvaluated: r.Ceiling != "", Ceiling: r.Ceiling, IDJAG: credRef(r.IDJAG), GatewayToken: credRef(r.GatewayToken),
			GatewayTokenUnreferenced: r.GatewayTokenUnreferenced, CallEntryCheck: string(r.CallEntryCheck),
			Lineage:         callLineage{Run: r.RunID, Delegation: r.DelegationID, DelegationRecord: r.DelegationRecord, RegistrationRecord: r.RegistrationRecord},
			TranscriptPoint: transcriptPoint(r.Method, r.ToolCallID),
		}
		d.target = toolTarget(r.Method, r.Server, r.Tool)
	case *ib.DispatchRecord:
		v = reportData(c, &r.CallReport, &d)
	case *ib.OutcomeRecord:
		v = outcomeData{callReportData: reportData(c, &r.CallReport, &d), LateResult: r.LateResult, Follows: r.Follows}
	case *ib.ReportRejectedRecord:
		d.operationID, d.attemptID = r.OperationID, r.AttemptID
		v = rejectedReportData{common: c, SessionID: r.SessionID, Schedule: sessionSchedule(r.ScheduleMark), Mismatch: string(r.Mismatch), Provenance: string(r.ReportProvenance)}
	case *ib.ScheduleSetupRecord:
		v = scheduleSetupData{
			common: c, ScheduleID: r.ScheduleID, SetupID: r.SetupID, Renewal: r.Renewal, ReplacedRecord: r.ReplacedRecord,
			Definition: definitionRef(r.Definition), Digest: digestRef(r.Digest), Listing: listingOf(r), Horizon: timeRef(r.Horizon), SourceJTI: r.SourceJTI,
		}
	case *ib.ScheduleRevokedRecord:
		v = scheduleRevokedData{common: c, ScheduleID: r.ScheduleID, Deleted: r.Deleted(), Cause: string(r.Cause), GrantRecord: r.GrantRecord, SourceJTI: r.SourceJTI, RevokeRecord: r.RevokeRecord, PendingSetup: r.PendingSetup, PendingJTI: r.PendingSourceJTI}
	case *ib.ScheduleExpiredRecord:
		v = scheduleExpiredData{common: c, ScheduleID: r.ScheduleID, GrantRecord: r.GrantRecord, SourceJTI: r.SourceJTI, Horizon: timeRef(r.Horizon)}
	case *ib.ScheduleRunReportRecord:
		v = scheduleRunReportData{
			common: c, SessionID: r.SessionID, HostSessionID: r.HostSessionID, SessionRecord: r.SessionRecord,
			Schedule: sessionSchedule(r.ScheduleMark), Provenance: string(r.ReportProvenance), Stage: string(r.Stage),
			LapsedServer: r.LapsedServer, MissingTools: r.MissingTools,
		}
	default:
		return eventData{}, fmt.Errorf("%w: no Data structure for %T", errProfile, rec)
	}
	d.sessionID = sessionOf(rec)
	b, err := json.Marshal(v)
	if err != nil {
		return eventData{}, fmt.Errorf("%w: %w", errProfile, err)
	}
	d.json = b
	return d, nil
}

// sessionOf returns the broker session rec names; empty for a refusal
// before a session was known.
func sessionOf(rec ib.Record) string {
	switch r := rec.(type) {
	case *ib.SessionOpenRecord:
		return r.SessionID
	case *ib.SessionCloseRecord:
		return r.SessionID
	case *ib.RegistrationRecord:
		return r.SessionID
	case *ib.DelegationRecord:
		return r.SessionID
	case *ib.IDJAGRecord:
		return r.SessionID
	case *ib.DecisionRecord:
		return r.SessionID
	case *ib.DispatchRecord:
		return r.SessionID
	case *ib.OutcomeRecord:
		return r.SessionID
	case *ib.ReportRejectedRecord:
		return r.SessionID
	case *ib.ScheduleRunReportRecord:
		return r.SessionID
	}
	return ""
}

// toolTarget returns a call's target in toolhive-core's keys: the tool, or
// the server for a tool listing, leaving out what a refusal before
// validation did not record.
func toolTarget(method, server, tool string) map[string]string {
	t := map[string]string{audit.TargetKeyType: audit.TargetTypeTool}
	if method == string(ib.MethodToolsList) {
		t[audit.TargetKeyType] = audit.TargetTypeServer
	}
	if method != "" {
		t[audit.TargetKeyMethod] = method
	}
	if tool != "" {
		t[audit.TargetKeyName] = tool
	}
	if server != "" {
		t[targetKeyServer] = server
	}
	return t
}

func definitionRef(r ib.DefinitionRef) *definition {
	if r == (ib.DefinitionRef{}) {
		return nil
	}
	return &definition{Source: r.Source, Name: r.Name, Revision: r.Revision}
}

func timeRef(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
