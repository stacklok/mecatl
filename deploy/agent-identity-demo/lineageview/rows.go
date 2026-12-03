package main

import (
	"cmp"
	"fmt"
	"strings"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// row is one record as /api/events lists it. Every field is always
// present, empty when unknown, so a table has stable columns.
type row struct {
	AuditID       string `json:"audit_id"`
	LoggedAt      string `json:"logged_at"`
	Type          string `json:"type"`
	Outcome       string `json:"outcome"`
	Component     string `json:"component"`
	UserID        string `json:"user_id"`
	OwnerID       string `json:"owner_id"`
	AgentActorID  string `json:"agent_actor_id"`
	AgentSPIFFEID string `json:"agent_spiffe_id"`
	Definition    string `json:"definition"`
	Tool          string `json:"tool"`
	Server        string `json:"server"`
	OperationID   string `json:"operation_id"`
	Run           string `json:"run"`
	SessionID     string `json:"session_id"`
	Bucket        string `json:"bucket"`
	Summary       string `json:"summary"`

	rec *record
}

// sessionRow is one broker session as /api/sessions lists it.
type sessionRow struct {
	SessionID     string `json:"session_id"`
	HostSessionID string `json:"host_session_id"`
	UserID        string `json:"user_id"`
	OwnerID       string `json:"owner_id"`
	OpenedAt      string `json:"opened_at"`
	Records       int    `json:"records"`
}

// The ToolHive gateway's tool-call record type.
const typeGatewayToolCall = "mcp_tool_call"

func (s *store) rowOf(r *record, v *view, hostSessions map[string]string) row {
	w := row{
		AuditID: r.AuditID, LoggedAt: timeText(r.LoggedAt), Type: r.Type, Outcome: r.Outcome, Component: r.Component,
		UserID: r.Subjects[ib.SubjectUserID], OwnerID: r.Subjects[ib.SubjectOwnerID],
		AgentActorID: r.Subjects[ib.SubjectAgentActorID], AgentSPIFFEID: r.agent(),
		Server: r.Target["server"], OperationID: r.operation(),
		Run:       cmp.Or(r.d.Lineage.Run, r.d.Lineage.Receiving.Run),
		SessionID: s.sessionOf(r, hostSessions), Bucket: r.bucket, rec: r,
	}
	if t := r.Target["type"]; t == "tool" || (t == "" && r.Target["name"] != "") {
		w.Tool = r.Target["name"]
	}
	if r.Type == ib.TypeInstanceRegistered {
		w.Definition = v.defByRecord[r.AuditID]
	}
	w.Definition = cmp.Or(w.Definition, v.defByRecord[r.d.Lineage.RegistrationRecord], v.defByAgent[w.AgentSPIFFEID])
	w.Summary = summary(r, &w, v)
	return w
}

// who names the acting agent of w for a sentence.
func who(w *row) string {
	if w.Definition != "" {
		return w.Definition
	}
	if w.AgentActorID != "" {
		return w.AgentActorID
	}
	if i := strings.LastIndex(w.AgentSPIFFEID, "/"); i >= 0 {
		return w.AgentSPIFFEID[i+1:]
	}
	return "an agent"
}

// callSummary is a short sentence about r, a record of one call; "" for
// another record.
func callSummary(r *record, w *row, why string) string {
	tool := cmp.Or(w.Tool, w.Server, "a tool")
	ok := r.Outcome == string(ib.OutcomeSuccess)
	switch r.Type {
	case ib.TypeToolDecision:
		switch r.Outcome {
		case string(ib.OutcomeSuccess):
			return fmt.Sprintf("%s was allowed %s", who(w), tool)
		case string(ib.OutcomeDenied):
			return fmt.Sprintf("%s was refused %s%s", who(w), tool, why)
		}
		return fmt.Sprintf("the broker could not decide %s's call to %s%s", who(w), tool, why)
	case ib.TypeIDJAG:
		if ok {
			return fmt.Sprintf("the broker obtained an ID-JAG for %s", who(w))
		}
		return fmt.Sprintf("no ID-JAG was obtained for %s%s", who(w), why)
	case ib.TypeToolDispatch:
		if ok {
			return fmt.Sprintf("%s dispatched %s", who(w), tool)
		}
		return fmt.Sprintf("%s did not dispatch %s%s", who(w), tool, parens(r.d.Cause))
	case ib.TypeToolOutcome:
		return fmt.Sprintf("%s's call to %s ended: %s%s", who(w), tool, r.Outcome, parens(r.d.Cause))
	case typeGatewayToolCall:
		return fmt.Sprintf("the gateway called %s for %s: %s", tool, who(w), r.Outcome)
	}
	return ""
}

// summary is a short sentence about r.
func summary(r *record, w *row, v *view) string {
	why := ""
	if reason := cmp.Or(r.d.Reason, r.d.Code); reason != "" {
		why = " (" + reason + ")"
	}
	if s := callSummary(r, w, why); s != "" {
		return s
	}
	ok := r.Outcome == string(ib.OutcomeSuccess)
	switch r.Type {
	case ib.TypeToolReportRejected:
		return fmt.Sprintf("a call report was rejected%s", parens(r.d.Mismatch))
	case ib.TypeInstanceRegistered:
		if ok {
			return fmt.Sprintf("%s registered as %s", cmp.Or(w.Definition, "an agent"), cmp.Or(w.AgentActorID, w.AgentSPIFFEID))
		}
		return fmt.Sprintf("a registration was refused%s", why)
	case ib.TypeDelegation:
		l := r.d.Lineage
		if ok {
			to := cmp.Or(v.defByAgent[l.Receiving.SPIFFEID], l.Receiving.ActorID, "an agent")
			return fmt.Sprintf("%s delegated run %s to %s's run %s (%s)", who(w), l.Delegating.Run, to, l.Receiving.Run, l.Delegation)
		}
		return fmt.Sprintf("a delegation report was refused%s", why)
	case ib.TypeSessionOpen:
		if ok {
			return fmt.Sprintf("session %s opened for %s", r.d.SessionID, cmp.Or(w.UserID, w.OwnerID, "an unknown owner"))
		}
		return fmt.Sprintf("a session open was refused%s", why)
	case ib.TypeSessionClose:
		return fmt.Sprintf("session %s closed%s", r.d.SessionID, parens(r.d.Cause))
	case "mecatl_api_request":
		return fmt.Sprintf("API %s %s: %s", r.Target["method"], r.Target["endpoint"], r.Outcome)
	case "mecatl_session_ownership_check":
		return fmt.Sprintf("ownership check of host session %s: %s", r.Target["name"], r.Outcome)
	case "mecatl_session_deleted":
		return fmt.Sprintf("host session %s deleted%s", r.Target["name"], parens(r.d.Cause))
	}
	return fmt.Sprintf("%s from %s: %s", r.Type, cmp.Or(r.Component, "an unknown component"), r.Outcome)
}

func parens(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
