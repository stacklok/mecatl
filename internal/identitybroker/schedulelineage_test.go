package identitybroker_test

import (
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
