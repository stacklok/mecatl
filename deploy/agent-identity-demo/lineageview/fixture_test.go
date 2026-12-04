package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// fixture is an audit trail written through the broker's real audit sink,
// as lineage/walk_test.go writes one, with mecak8s and gateway records
// written as their recorders do.
type fixture struct {
	t    *testing.T
	sink *auditsink.Sink
	buf  bytes.Buffer
	n    int
	at   time.Time

	// AuditIDs and operations the tests look for.
	open, mainReg, reviewerReg, d1, allowed, denied, orphan, gateway, ownership, bobOpen, bobDecision string
}

var (
	alice     = ib.Owner{Issuer: "https://login.example.com", Subject: "alice-204"}
	aliceUser = ib.User{Owner: alice, Issuer: "https://as1.example.com", Subject: "u-alice"}
	bob       = ib.Owner{Issuer: "https://login.example.com", Subject: "bob-7"}
	bobUser   = ib.User{Owner: bob, Issuer: "https://as1.example.com", Subject: "u-bob"}
)

func spiffe(agent string) string { return "spiffe://agents.example.com/agent/" + agent }

func (f *fixture) header() ib.RecordHeader {
	f.n++
	return ib.RecordHeader{AuditID: fmt.Sprintf("rec_%03d", f.n), At: f.at.Add(time.Duration(f.n) * time.Second), Outcome: ib.OutcomeSuccess}
}

func (f *fixture) write(rec ib.Record) string {
	f.t.Helper()
	if err := f.sink.Record(context.Background(), rec); err != nil {
		f.t.Fatalf("Record: %v", err)
	}
	return rec.Header().AuditID
}

// line writes one event as JSON, as the gateway's and mecak8s's loggers do.
func (f *fixture) line(ev map[string]any) string {
	f.t.Helper()
	f.n++
	ev["logged_at"] = f.at.Add(time.Duration(f.n) * time.Second)
	b, err := json.Marshal(ev)
	if err != nil {
		f.t.Fatal(err)
	}
	f.buf.Write(append(b, '\n'))
	return ev["audit_id"].(string)
}

func (f *fixture) reg(session, open string, user ib.User, agent, def, parent, parentRecord string) string {
	var p ib.AgentRef
	if parent != "" {
		p = ib.AgentRef{Subject: spiffe(parent)}
	}
	return f.write(&ib.RegistrationRecord{
		RecordHeader: f.header(), SessionID: session, UserRecord: open, User: user, SessionRecord: open, HostSessionID: "host-" + agent,
		Owner: user.Owner, Agent: ib.AgentRef{Subject: spiffe(agent)}, AgentID: agent, Definition: ib.DefinitionRef{Source: "global", Name: def},
		New: true, Parent: p, ParentRecord: parentRecord, LineageProvenance: ib.ProvenanceReportedByMecak8s,
	})
}

// call is a decision of agent in session.
type call struct {
	session, open        string
	user                 ib.User
	agent, op, jti, tool string
	run, delegation      string
	delegationRecord     string
	registration         string
	outcome              ib.DecisionOutcome
	args, method         string
	// at, when set, is the decision's time: another call made at once.
	at time.Time
}

func (f *fixture) decision(c call) *ib.DecisionRecord {
	h := f.header()
	if !c.at.IsZero() {
		h.At = c.at
	}
	if c.outcome != "" {
		h.Outcome = c.outcome
	}
	d := &ib.DecisionRecord{
		RecordHeader: h, SessionID: c.session, UserRecord: c.open, User: c.user, OwnerVerified: true, Owner: c.user.Owner, RunOwner: c.user.Owner,
		OperationID: c.op, AttemptID: "at-" + c.op, Agent: ib.AgentRef{Subject: spiffe(c.agent)}, AgentID: c.agent,
		RunID: c.run, DelegationID: c.delegation, DelegationRecord: c.delegationRecord, RegistrationRecord: c.registration,
		Method: cmp.Or(c.method, string(ib.MethodToolsCall)), Server: "github", Tool: c.tool, ArgumentsSHA256: c.args,
	}
	if c.jti != "" {
		d.GatewayToken = ib.CredentialRef{Issuer: "https://as2.example.com", ID: c.jti}
	}
	if h.Outcome == ib.OutcomeDenied {
		d.Code, d.Reason = ib.CodePermissionDenied, ib.ReasonDenied
	}
	f.write(d)
	return d
}

func report(d *ib.DecisionRecord) ib.CallReport {
	return ib.CallReport{
		SessionID: d.SessionID, OperationID: d.OperationID, AttemptID: d.AttemptID,
		DecisionRecord: d.AuditID, DecisionSubjects: d.Subjects(),
		CallTarget: ib.CallTarget{
			Method: d.Method, Server: d.Server, Tool: d.Tool, RunID: d.RunID,
			RegistrationRecord: d.RegistrationRecord, DelegationRecord: d.DelegationRecord,
		},
		ReportProvenance: ib.ProvenanceReportedByMecak8s,
	}
}

// newFixture writes Alice's session bs_1, where main lists the github tools
// (op-list) and delegates run R1 to
// repo-reviewer's R2, which is allowed one call (op-allowed: ID-JAG,
// dispatch, outcome, gateway record), refused another (op-denied), and
// makes a call whose registration record is missing (op-orphan); and Bob's
// session bs_2 with two calls made at once, with different arguments, to a
// tool whose name holds markup.
func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, at: time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC)}
	f.sink = auditsink.New(&f.buf, auditsink.Origin{})
	u := aliceUser
	f.open = f.write(&ib.SessionOpenRecord{
		RecordHeader: f.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenConverted, User: &u,
	})
	f.mainReg = f.reg("bs_1", f.open, aliceUser, "ag_main", "main", "", "")
	f.reviewerReg = f.reg("bs_1", f.open, aliceUser, "ag_rev", "repo-reviewer", "ag_main", f.mainReg)
	f.d1 = f.write(&ib.DelegationRecord{
		RecordHeader: f.header(), SessionID: "bs_1", UserRecord: f.open, User: aliceUser, DelegationID: "D1", Owner: alice, RunOwner: alice,
		DelegatingRun: "R1", DelegatingAgent: ib.AgentRef{Subject: spiffe("ag_main")},
		ReceivingRun: "R2", ReceivingAgent: ib.AgentRef{Subject: spiffe("ag_rev")}, ReceivingRecord: f.reviewerReg,
		LineageProvenance: ib.ProvenanceReportedByMecak8s,
	})
	// main lists the github tools, as each session's main agent does.
	f.decision(call{session: "bs_1", open: f.open, user: aliceUser, agent: "ag_main", op: "op-list", run: "R1", registration: f.mainReg, method: string(ib.MethodToolsList)})
	alicesCall := call{session: "bs_1", open: f.open, user: aliceUser, agent: "ag_rev", run: "R2", delegation: "D1", delegationRecord: f.d1, registration: f.reviewerReg}

	c := alicesCall
	c.op, c.jti, c.tool = "op-allowed", "gw-1", "github.pull_request_read"
	dec := f.decision(c)
	f.allowed = dec.AuditID
	f.write(&ib.IDJAGRecord{
		RecordHeader: f.header(), SessionID: "bs_1", Agent: dec.Agent, AgentID: dec.AgentID, RunID: "R2", DelegationID: "D1",
		RunOwner: alice, Owner: alice, UserRecord: f.open, User: aliceUser, RegistrationRecord: f.reviewerReg, DelegationRecord: f.d1,
		OperationID: "op-allowed", AttemptID: dec.AttemptID, IDJAG: ib.CredentialRef{Issuer: "https://as1.example.com", ID: "jag-1"},
	})
	f.gateway = f.line(map[string]any{
		"audit_id": "gw_rec_1", "type": typeGatewayToolCall, "outcome": "success", "component": "vmcp-server",
		"subjects":   map[string]string{"gateway_token_jti": "gw-1", "operation_id": "op-allowed", "user_id": "u-alice"},
		"target":     map[string]string{"type": "tool", "name": "github.pull_request_read", "method": "tools/call"},
		"delegation": map[string]any{"chain": []map[string]string{{"iss": "https://as1.example.com", "sub": spiffe("ag_rev")}}},
	})
	f.write(&ib.DispatchRecord{RecordHeader: f.header(), CallReport: report(dec)})
	f.write(&ib.OutcomeRecord{RecordHeader: f.header(), CallReport: report(dec)})

	c = alicesCall
	c.op, c.tool, c.outcome = "op-denied", "github.merge_pull_request", ib.OutcomeDenied
	f.denied = f.decision(c).AuditID

	c = alicesCall
	c.op, c.jti, c.tool, c.registration = "op-orphan", "gw-3", "github.get_file_contents", "rec_missing"
	f.orphan = f.decision(c).AuditID

	f.ownership = f.line(map[string]any{
		"audit_id": "rec_k8s_own", "type": "mecatl_session_ownership_check", "outcome": "success", "component": ib.ComponentMecak8s,
		"subjects": map[string]string{"owner_id": "alice-204"},
		"target":   map[string]string{"type": "session", "name": "host-main"},
		"data":     map[string]string{"version": "mecatl_session_ownership_check/1", "api_request": "rec_k8s_api"},
	})
	f.line(map[string]any{
		"audit_id": "rec_k8s_api", "type": "mecatl_api_request", "outcome": "success", "component": ib.ComponentMecak8s,
		"subjects": map[string]string{"owner_id": "alice-204"},
		"target":   map[string]string{"type": "api", "method": "POST", "endpoint": "/v1/sessions"},
	})
	f.buf.WriteString("not an audit event\n")

	bu := bobUser
	f.bobOpen = f.write(&ib.SessionOpenRecord{
		RecordHeader: f.header(), HostSessionID: "host-bob", SessionID: "bs_2", NewSession: true, Kind: ib.OpenConverted, User: &bu,
	})
	bobReg := f.reg("bs_2", f.bobOpen, bobUser, "ag_bob", "main", "", "")
	bobs := call{
		session: "bs_2", open: f.bobOpen, user: bobUser, agent: "ag_bob", op: "op-bob", jti: "gw-bob",
		tool: "<script>alert(1)</script>", run: "R7", registration: bobReg, args: "aaaa1111aaaa1111",
	}
	d := f.decision(bobs)
	f.bobDecision = d.AuditID
	// Bob's agent makes a second call to the same tool at once, with other
	// arguments.
	bobs.op, bobs.jti, bobs.args, bobs.at = "op-bob-2", "gw-bob-2", "bbbb2222bbbb2222", d.At.Add(40*time.Millisecond)
	f.decision(bobs)
	return f
}

// TestWriteFixture writes the fixture to $LINEAGEVIEW_FIXTURE_OUT, for a
// local run with --file; it does nothing otherwise.
func TestWriteFixture(t *testing.T) {
	out := os.Getenv("LINEAGEVIEW_FIXTURE_OUT")
	if out == "" {
		t.Skip("LINEAGEVIEW_FIXTURE_OUT is not set")
	}
	if err := os.WriteFile(out, newFixture(t).buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}
