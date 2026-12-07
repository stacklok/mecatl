package identitybroker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// gatewayEvent returns a gateway tool-call event naming gateway token jti
// and acting agent act, as the embedded gateway's audit logger writes it.
func gatewayEvent(t *testing.T, id, jti, act string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"audit_id": id, "type": "mcp_tool_call", "outcome": "success", "component": "vmcp-server",
		"logged_at": time.Now().UTC(), "subjects": map[string]string{identitybroker.SubjectGatewayTokenJTI: jti},
		"delegation": map[string]any{"chain": []map[string]string{{"iss": "https://as1.example.com", "sub": act}}, "truncated": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

// TestAuditWalkReachesAScheduledRunsOwner: in a scheduled run, main
// delegates to a helper that calls the gateway. From the helper's gateway
// event alone, the walk reaches the run's session, its schedule, the grant
// record the run was opened from, and the owner who consented there: the
// setup record for a run opened before a renewal, the renewal record, which
// names the setup it replaced, for one opened after. A run opened before
// the renewal keeps naming the setup, as it runs on that grant.
func TestAuditWalkReachesAScheduledRunsOwner(t *testing.T) {
	audit := &auditLines{}
	f := newHarnessFixtureWith(t, harnessOptions{audit: audit})
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	setup := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")

	type helperCall struct {
		op    string
		agent string
	}
	// run opens a run on host, registers a helper under its main agent,
	// delegates to it, and returns a function making the helper's calls.
	run := func(host, helperIncarnation string) func(op string) helperCall {
		s, root := f.startRun(t, host)
		helper, err := f.b.RegisterAgent(ctx, testWorkload, identitybroker.RegisterAgentRequest{
			SessionID: s.ID, HostSessionID: host + "-helper", Owner: alice, Incarnation: helperIncarnation,
			Definition: mainAgent(s).Definition, Parent: root.Agent, ParentHostSessionID: s.HostSessionID,
		})
		if err != nil {
			t.Fatalf("helper's RegisterAgent: %v", err)
		}
		if err := f.b.ReportDelegation(ctx, testWorkload, identitybroker.ReportDelegationRequest{
			SessionID: s.ID, DelegationID: "D1", DelegatingRun: "R42", DelegatingAgent: root.Agent,
			ReceivingRun: "R43", ReceivingAgent: helper.Agent, Owner: alice,
		}); err != nil {
			t.Fatalf("ReportDelegation: %v", err)
		}
		return func(op string) helperCall {
			req := ownerCall(s, helper.Credential)
			req.OperationID, req.RunID, req.DelegationID = op, "R43", "D1"
			if _, err := f.authorize(req); err != nil {
				t.Fatalf("helper's AuthorizeCall %s: %v", op, err)
			}
			return helperCall{op: op, agent: helper.Agent.Subject}
		}
	}
	first := run("hostRun57", "inc_gbcdefghijklmnopqrstuvwxya")
	beforeRenewal := first("op-before")
	renewal := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
	firstAfterRenewal := first("op-first-after")
	afterRenewal := run("hostRun58", "inc_hbcdefghijklmnopqrstuvwxya")("op-after")
	identitybroker.WaitRecords(f.b)

	lines := audit.bytes()
	gateway := map[string]helperCall{}
	for _, c := range []helperCall{beforeRenewal, firstAfterRenewal, afterRenewal} {
		dec := walk(t, lines, lineage.Start{OperationID: c.op}).Decision
		if dec == "" {
			t.Fatalf("no decision of %s", c.op)
		}
		id := "gw-event-" + c.op
		lines = append(lines, gatewayEvent(t, id, decisionToken(t, lines, dec), c.agent)...)
		gateway[id] = c
	}
	want := map[string]lineage.Schedule{
		beforeRenewal.op:     {ID: testSchedule, GrantRecord: setup.Record},
		firstAfterRenewal.op: {ID: testSchedule, GrantRecord: setup.Record},
		afterRenewal.op:      {ID: testSchedule, GrantRecord: renewal.Record, Renewal: true, Replaced: setup.Record},
	}
	for id, c := range gateway {
		trail := walk(t, lines, lineage.Start{Record: id})
		if !trail.Complete || len(trail.Creation.Links) != 2 || trail.Creation.Links[0].Agent != c.agent ||
			trail.Delegation == nil || len(trail.Delegation.Links) != 1 || trail.Delegation.Links[0].Delegation != "D1" {
			t.Fatalf("trail from %s's gateway event = %+v, want a complete one from the helper through D1 to main", c.op, trail)
		}
		s := trail.Session
		if s.Schedule == nil || *s.Schedule != want[c.op] || s.UserRecord != want[c.op].GrantRecord {
			t.Fatalf("%s's session schedule = %+v, user record %q; want %+v", c.op, s.Schedule, s.UserRecord, want[c.op])
		}
		if s.Owner == nil || s.Owner.ID != alice.Subject || s.Owner.Issuer != alice.Issuer || s.Owner.Provenance != identitybroker.ProvenanceVerified ||
			s.User == nil || s.User.ID != f.subjects[identityharness.Alice] || s.User.Provenance != identitybroker.ProvenanceVerified {
			t.Fatalf("%s's session owner %+v and user %+v, want Alice as the grant record verified her", c.op, s.Owner, s.User)
		}
	}
}

// runReportRecord returns the AuditID of the scheduled-run report of
// session in lines that names server as lapsed.
func runReportRecord(t *testing.T, lines []byte, session, server string) string {
	t.Helper()
	for line := range bytes.Lines(lines) {
		var ev struct {
			AuditID string `json:"audit_id"`
			Type    string `json:"type"`
			Data    struct {
				SessionID    string `json:"session_id"`
				LapsedServer string `json:"lapsed_server"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == identitybroker.TypeScheduleRunReport &&
			ev.Data.SessionID == session && ev.Data.LapsedServer == server {
			return ev.AuditID
		}
	}
	t.Fatalf("no report of session %s naming %s lapsed", session, server)
	return ""
}

// TestAuditWalkFromAScheduledRunsReport: from the record of a run's lapse
// alone, the walk reaches the run's session, its schedule, the grant record
// the run was opened from, and the owner who consented there, before and
// after a renewal; it follows no chain, as the report names no instance. A
// refused report's walk is never complete.
func TestAuditWalkFromAScheduledRunsReport(t *testing.T) {
	audit := &auditLines{}
	f := newHarnessFixtureWith(t, harnessOptions{audit: audit})
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	setup := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
	report := func(s identitybroker.Session, server string) error {
		return f.b.ReportScheduleRun(ctx, testWorkload, identitybroker.ReportScheduleRunRequest{
			SessionID: s.ID, Stage: identitybroker.ScheduleRunCall, LapsedServer: server,
		})
	}
	before, _ := f.startRun(t, "hostRun57")
	if err := report(before, "github"); err != nil {
		t.Fatalf("ReportScheduleRun: %v", err)
	}
	renewal := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
	after, _ := f.startRun(t, "hostRun58")
	if err := report(after, "github"); err != nil {
		t.Fatalf("ReportScheduleRun: %v", err)
	}
	if err := report(after, "calendar"); err == nil {
		t.Fatal("a report naming a server off the tool list passed")
	}
	identitybroker.WaitRecords(f.b)
	lines := audit.bytes()

	for _, c := range []struct {
		s    identitybroker.Session
		want lineage.Schedule
	}{
		{before, lineage.Schedule{ID: testSchedule, GrantRecord: setup.Record}},
		{after, lineage.Schedule{ID: testSchedule, GrantRecord: renewal.Record, Renewal: true, Replaced: setup.Record}},
	} {
		trail := walk(t, lines, lineage.Start{Record: runReportRecord(t, lines, c.s.ID, "github")})
		if !trail.Complete || trail.Creation != nil || trail.Delegation != nil {
			t.Fatalf("trail from %s's report = %+v, want a complete one with no chain", c.s.HostSessionID, trail)
		}
		s := trail.Session
		if s.SessionID != c.s.ID || s.HostSessionID != c.s.HostSessionID || s.Schedule == nil || *s.Schedule != c.want || s.UserRecord != c.want.GrantRecord {
			t.Fatalf("%s's session %+v, schedule %+v; want %+v", c.s.HostSessionID, s, s.Schedule, c.want)
		}
		if s.Owner == nil || s.Owner.ID != alice.Subject || s.Owner.Provenance != identitybroker.ProvenanceVerified ||
			s.User == nil || s.User.ID != f.subjects[identityharness.Alice] || s.User.Provenance != identitybroker.ProvenanceVerified {
			t.Fatalf("%s's owner %+v and user %+v, want Alice as the grant record verified her", c.s.HostSessionID, s.Owner, s.User)
		}
	}
	if refused := walk(t, lines, lineage.Start{Record: runReportRecord(t, lines, after.ID, "calendar")}); refused.Complete || refused.StartOutcome == "" {
		t.Fatalf("trail from a refused report = %+v, want it incomplete", refused)
	}
}
