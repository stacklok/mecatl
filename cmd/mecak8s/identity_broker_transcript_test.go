package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// transcriptAt reads host's transcript at the point an audit record names,
// as token, and returns the status and the decoded body.
func transcriptAt(t *testing.T, api, token, host, incarnation, toolCall string) (int, transcriptPointBody) {
	t.Helper()
	q := url.Values{"incarnation": {incarnation}, "tool_call_id": {toolCall}}
	status, raw := apiCall(t, http.MethodGet, api+"/v1/sessions/"+url.PathEscape(host)+"/transcript?"+q.Encode(), token, "")
	var body transcriptPointBody
	if status == http.StatusOK {
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatalf("transcript response %s: %v", raw, err)
		}
	}
	return status, body
}

type transcriptPointBody struct {
	Messages []struct {
		ToolCalls []struct {
			ID string `json:"id"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Point struct {
		ToolCallID   string `json:"tool_call_id"`
		Status       string `json:"status"`
		MessageIndex int    `json:"message_index"`
	} `json:"point"`
}

// TestIdentityBrokerGatewayRecordLeadsToTheTranscript pins the investigation
// path the audit design gives (implementation.md, "Audit profile checks"):
// from a helper's gateway record, the operation ID and gateway token lead to
// the broker's decision; its transcript point, with the host session and
// incarnation in the helper's registration, leads Alice to the message in the
// helper's transcript that made the call. Bob gets nothing, a reference to
// another incarnation shows no conversation, and once Alice deletes her
// session its reference leads to a deletion record saying why.
func TestIdentityBrokerGatewayRecordLeadsToTheTranscript(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, gatewayTurn("main-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("child-call"), scriptText, scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 1)

	// The decision and registration were accepted before the call was
	// dispatched, so they are in the file already.
	records := map[string]auditLine{}
	decisions := map[string]auditLine{} // by gateway token jti
	for _, ev := range readAuditFile(t, d.auditFile) {
		records[ev.AuditID] = ev
		if ev.Component == auditsink.Component && ev.Type == identitybroker.TypeToolDecision && ev.Outcome == "success" && ev.Data.GatewayToken.ID != "" {
			decisions[ev.Data.GatewayToken.ID] = ev
		}
	}
	type point struct {
		decision, registration auditLine
	}
	byCall := map[string]point{}
	for _, decision := range decisions {
		reg, ok := records[decision.Data.Lineage.RegistrationRecord]
		if !ok {
			t.Fatalf("decision %s names registration %q, which is not in the file", decision.AuditID, decision.Data.Lineage.RegistrationRecord)
		}
		tp := decision.Data.TranscriptPoint
		if tp.Provenance != string(identitybroker.ProvenanceReportedByMecak8s) {
			t.Fatalf("decision %s transcript point %+v, want one reported by mecak8s", decision.AuditID, tp)
		}
		byCall[tp.ToolCallID] = point{decision: decision, registration: reg}
	}
	helper, ok := byCall["child-call"]
	if !ok || helper.registration.Data.Lineage.ParentRecord == "" {
		t.Fatalf("no helper decision names the helper's tool call: %v", byCall)
	}
	main := byCall["main-call"]
	if main.registration.Data.Lineage.HostSessionID != d.session {
		t.Fatalf("the main agent's registration names host session %q, want %q", main.registration.Data.Lineage.HostSessionID, d.session)
	}
	host := helper.registration.Data.Lineage.HostSessionID
	incarnation := helper.registration.Subjects[identitybroker.SubjectAgentInstanceRef]
	if host == "" || host == d.session || incarnation == "" {
		t.Fatalf("the helper's registration names host session %q, incarnation %q", host, incarnation)
	}

	q := url.Values{"incarnation": {incarnation}, "tool_call_id": {"child-call"}}
	_, helperTranscript := apiCall(t, http.MethodGet, d.api+"/v1/sessions/"+url.PathEscape(host)+"/transcript?"+q.Encode(), d.alice, "")
	status, body := transcriptAt(t, d.api, d.alice, host, incarnation, "child-call")
	if status != http.StatusOK || body.Point.Status != "transcript" || body.Point.ToolCallID != "child-call" ||
		body.Point.MessageIndex >= len(body.Messages) || len(body.Messages[body.Point.MessageIndex].ToolCalls) == 0 ||
		body.Messages[body.Point.MessageIndex].ToolCalls[0].ID != "child-call" {
		t.Fatalf("Alice's read of the helper's transcript point: status %d, %+v", status, body)
	}
	bob := d.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Bob}).Value()
	if status, _ := transcriptAt(t, d.api, bob, host, incarnation, "child-call"); status != http.StatusNotFound {
		t.Fatalf("Bob's read of Alice's helper's transcript point: status %d, want 404", status)
	}
	status, body = transcriptAt(t, d.api, d.alice, host, string(session.NewIncarnationID()), "child-call")
	if status != http.StatusOK || body.Point.Status != "other_incarnation" || len(body.Messages) != 0 {
		t.Fatalf("a reference to another incarnation: status %d, %+v", status, body)
	}

	// Alice deletes her session: its reference now finds nothing, and the
	// deletion record names the session, its incarnation, and why.
	mainIncarnation := main.registration.Subjects[identitybroker.SubjectAgentInstanceRef]
	if status, resp := apiCall(t, http.MethodPost, d.api+"/v1/sessions/"+d.session+"/delete", d.alice, "{}"); status/100 != 2 {
		t.Fatalf("Alice deletes her session: status %d: %s", status, resp)
	}
	if status, _ := transcriptAt(t, d.api, d.alice, d.session, mainIncarnation, "main-call"); status != http.StatusNotFound {
		t.Fatalf("a read of the deleted session's transcript: status %d, want 404", status)
	}
	// Close sends the records still queued.
	d.built.Close()

	var gatewayJoined bool
	var deletions []auditLine
	for _, ev := range append(readAuditFile(t, d.auditFile), readAuditFile(t, gatewayAuditFile(d.auditFile))...) {
		switch {
		case ev.Component == "vmcp-server" && ev.Type == "mcp_tool_call" && ev.Subjects["gateway_token_jti"] == helper.decision.Data.GatewayToken.ID:
			gatewayJoined = ev.Subjects["operation_id"] == helper.decision.extra(auditsink.ExtraOperationID)
		case ev.Type == apiaudit.TypeSessionDeleted:
			deletions = append(deletions, ev)
		}
	}
	// No record holds transcript content: the prompts, the tool's
	// arguments, or its result. Positive control: Alice's transcript read
	// returned the helper's prompt.
	raw, err := os.ReadFile(d.auditFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"call the calendar", `"a":1`, `{"a": 1}`} {
		if strings.Contains(string(raw), content) {
			t.Fatalf("an audit record holds transcript content %q", content)
		}
	}
	if !strings.Contains(helperTranscript, "call the calendar") {
		t.Fatalf("the helper's transcript lacks its prompt, so the content scan proves nothing: %s", helperTranscript)
	}
	if !gatewayJoined {
		t.Fatal("no gateway record of the helper's call leads to its decision by gateway token and operation ID")
	}
	if len(deletions) != 1 {
		t.Fatalf("%d deletion records, want Alice's one", len(deletions))
	}
	del := deletions[0]
	if del.Target["name"] != d.session || del.Data.Incarnation != mainIncarnation || del.Data.Cause != apiaudit.DeletionOwner ||
		del.Data.APIRequest == "" || del.Subjects[identitybroker.SubjectOwnerID] != main.decision.Subjects[identitybroker.SubjectOwnerID] {
		t.Fatalf("deletion record %+v, want Alice's delete of %s (%s)", del, d.session, mainIncarnation)
	}
}
