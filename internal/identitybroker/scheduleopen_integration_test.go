package identitybroker_test

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// TestScheduledRunCallsTheGatewayForTheScheduleOwner: a run's session holds
// the child of Alice's schedule grant, so a call of the run's root, whose
// run owner is Alice, gets a gateway token through the real AS-1 and AS-2,
// with an ID-JAG for Alice whose records refer to the schedule's setup
// record; a run owner other than the schedule's is denied. A run of a
// schedule never set up holds no grant, and its calls fail with no_grant.
// The gateway routes calendar, which the definition grants but the
// schedule's ceiling does not, as a server added after setup: the run
// starts, and its calendar calls are denied by the root's ceiling.
func TestScheduledRunCallsTheGatewayForTheScheduleOwner(t *testing.T) {
	f := newHarnessFixtureWith(t, harnessOptions{servers: []string{"calendar"}})
	alice := f.owner(identityharness.Alice)
	ctx := context.Background()
	setupRecord := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github").Record

	s, err := openRun(f.b, testSchedule, alice)
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want the run's session holding a grant", s, err)
	}
	reg, err := f.b.RegisterAgent(ctx, testWorkload, mainAgent(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	if _, err := f.authorize(ownerCall(s, reg.Credential)); err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	issued := f.issued(t)
	if sub := issued[len(issued)-1]["sub"]; sub != f.subjects[identityharness.Alice] {
		t.Fatalf("ID-JAG sub = %v, want Alice's", sub)
	}
	jags := f.rec.IDJAGs()
	if jag := jags[len(jags)-1]; jag.SessionID != s.ID || jag.Owner != alice || jag.UserRecord != setupRecord {
		t.Fatalf("ID-JAG record %+v, want Alice's from the schedule's setup record", jag)
	}
	if d := f.rec.Decisions(); d[len(d)-1].UserRecord != setupRecord {
		t.Fatalf("decision record %+v, want Alice's from the schedule's setup record %s", d[len(d)-1], setupRecord)
	}

	calendar := ownerCall(s, reg.Credential)
	calendar.Server, calendar.Tool, calendar.OperationID = "calendar", "calendar.list_events", "op-cal"
	_, err = f.authorize(calendar)
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, reg.Credential)
	wantDetail(t, err, "tool limit")
	if d := f.rec.Decisions(); d[len(d)-1].Ceiling != githubOnly.String() {
		t.Fatalf("decision %+v, want the denial under the schedule's ceiling %q", d[len(d)-1], githubOnly)
	}

	other := ownerCall(s, reg.Credential)
	other.RunID, other.RunOwner, other.OperationID = "R43", f.owner(identityharness.Bob), "op-2"
	_, err = f.authorize(other)
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, reg.Credential)

	// A schedule never set up: its run opens with no grant.
	unset, err := f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: "hostRun58", Incarnation: incarnationOf("hostRun58"), Owner: alice, ScheduleID: "sch-unset",
	})
	if err != nil || unset.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want the run's session holding no grant", unset, err)
	}
	unsetReg, err := f.b.RegisterAgent(ctx, testWorkload, mainAgent(unset))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	_, err = f.authorize(ownerCall(unset, unsetReg.Credential))
	wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonNoGrant, unsetReg.Credential)
}

// TestScheduledRunCallsOnlyTheToolList: in a run, every instance, the root
// and a helper alike, may call only the tools on the schedule's tool list. A
// call of a tool its ceiling allows but setup did not list, as one a server
// added after setup, is refused before AS-1 is called, with the refusal
// recorded; listings stay allowed. A renewal listing the tool takes it in for
// the runs that follow.
func TestScheduledRunCallsOnlyTheToolList(t *testing.T) {
	f := newHarnessFixture(t)
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
	s, root := f.startRun(t, "hostRun57")

	helper, err := f.b.RegisterAgent(ctx, testWorkload, identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: "hostRun57-reviewer", Owner: alice, Incarnation: "inc_hbcdefghijklmnopqrstuvwxya",
		Definition: conformance.ReviewerDefinition, Parent: root.Agent, ParentHostSessionID: s.HostSessionID,
	})
	if err != nil {
		t.Fatalf("RegisterAgent helper: %v", err)
	}
	if err := f.b.ReportDelegation(ctx, testWorkload, identitybroker.ReportDelegationRequest{
		SessionID: s.ID, Owner: alice, DelegationID: "D1",
		DelegatingRun: "R42", DelegatingAgent: root.Agent, ReceivingRun: "R43", ReceivingAgent: helper.Agent,
	}); err != nil {
		t.Fatalf("ReportDelegation: %v", err)
	}
	call := func(reg identitybroker.Registration, run, delegation, method, tool string) identitybroker.AuthorizeCallRequest {
		req := ownerCall(s, reg.Credential)
		req.RunID, req.DelegationID, req.OperationID = run, delegation, "op-"+run+"-"+method+"-"+tool
		if method == identitybroker.MethodToolsList {
			req.Method, req.Tool, req.ArgumentsSHA256, req.ToolCallID = method, "", "", ""
		} else {
			req.Tool = "github." + tool
		}
		return req
	}

	for name, tc := range map[string]struct {
		reg             identitybroker.Registration
		run, delegation string
	}{
		"the root": {root, "R42", ""}, "a helper": {helper, "R43", "D1"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := f.authorize(call(tc.reg, tc.run, tc.delegation, identitybroker.MethodToolsCall, listedTool)); err != nil {
				t.Fatalf("AuthorizeCall of a listed tool: %v", err)
			}
			if _, err := f.authorize(call(tc.reg, tc.run, tc.delegation, identitybroker.MethodToolsList, "")); err != nil {
				t.Fatalf("AuthorizeCall of a listing: %v", err)
			}
			before := f.as1.Count(identityharness.KindExchange)
			req := call(tc.reg, tc.run, tc.delegation, identitybroker.MethodToolsCall, "issue_write")
			_, err := f.authorize(req)
			wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, root.Credential, helper.Credential)
			wantDetail(t, err, "tool list")
			if f.as1.Count(identityharness.KindExchange) != before {
				t.Fatal("a tool off the tool list reached AS-1")
			}
			if d := f.rec.Decisions(); d[len(d)-1].Reason != identitybroker.ReasonDenied || d[len(d)-1].Tool != req.Tool || d[len(d)-1].SessionID != s.ID {
				t.Fatalf("decision %+v, want the refusal of %s recorded", d[len(d)-1], req.Tool)
			}
		})
	}

	renewal := f.beginSetup(t, identityharness.Alice)
	if _, err := f.b.CompleteScheduleSetup(ctx, testWorkload, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: testSchedule, SetupID: renewal.SetupID, Owner: alice,
		ListedTools: map[string][]string{"github": {listedTool, "issue_write"}},
	}); err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	next, nextRoot := f.startRun(t, "hostRun58")
	req := ownerCall(next, nextRoot.Credential)
	req.Tool, req.OperationID = "github.issue_write", "op-renewed"
	if _, err := f.authorize(req); err != nil {
		t.Fatalf("AuthorizeCall of a tool the renewal listed: %v", err)
	}
	// The run opened before the renewal keeps the tool list it opened with.
	old := call(root, "R42", "", identitybroker.MethodToolsCall, "issue_write")
	old.OperationID = "op-after-renewal"
	_, err = f.authorize(old)
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, root.Credential)
	wantDetail(t, err, "tool list")
}

// TestScheduledRunToolListIsPerServer: a tool listed on one server of the
// schedule's tool list is not callable on another server it lists, though
// both are in the schedule's ceiling; the refusal is recorded and never
// reaches AS-1.
func TestScheduledRunToolListIsPerServer(t *testing.T) {
	f := newHarnessFixtureWith(t, harnessOptions{servers: []string{"calendar"}})
	setup := f.beginSetup(t, identityharness.Alice)
	if _, err := f.b.CompleteScheduleSetup(context.Background(), testWorkload, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: testSchedule, SetupID: setup.SetupID, Owner: f.owner(identityharness.Alice),
		ListedTools: map[string][]string{"github": {listedTool}, "calendar": {"list_events"}},
	}); err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	s, root := f.startRun(t, "hostRun57")
	call := func(server, tool, op string) identitybroker.AuthorizeCallRequest {
		req := ownerCall(s, root.Credential)
		req.Server, req.Tool, req.OperationID = server, server+"."+tool, op
		return req
	}
	if _, err := f.authorize(call("calendar", "list_events", "op-cal")); err != nil {
		t.Fatalf("AuthorizeCall of calendar's listed tool: %v", err)
	}
	before := f.as1.Count(identityharness.KindExchange)
	req := call("calendar", listedTool, "op-cross")
	_, err := f.authorize(req)
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, root.Credential)
	wantDetail(t, err, "tool list")
	if f.as1.Count(identityharness.KindExchange) != before {
		t.Fatal("a tool listed only on another server reached AS-1")
	}
	if d := f.rec.Decisions(); d[len(d)-1].Reason != identitybroker.ReasonDenied || d[len(d)-1].Server != "calendar" || d[len(d)-1].Tool != req.Tool {
		t.Fatalf("decision %+v, want the refusal of %s on calendar recorded", d[len(d)-1], req.Tool)
	}
}
