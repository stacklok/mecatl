package identitybrokerintegration_test

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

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
	f.closeBroker(t)
	if d := f.rec.Decisions(); d[len(d)-1].Reason != identitybroker.ReasonDenied || d[len(d)-1].Server != "calendar" || d[len(d)-1].Tool != req.Tool {
		t.Fatalf("decision %+v, want the refusal of %s on calendar recorded", d[len(d)-1], req.Tool)
	}
}
