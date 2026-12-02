package identitybroker_test

import (
	"context"
	"testing"
	"time"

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
	setup, err := f.b.BeginScheduleSetup(ctx, testWorkload, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: testSchedule, Owner: alice, AccessToken: identitybroker.NewToken(f.accessToken(identityharness.Alice)),
		Horizon: time.Now().Add(time.Hour), Definition: conformance.MainDefinition,
	})
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	done, err := f.b.CompleteScheduleSetup(ctx, testWorkload, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: testSchedule, SetupID: setup.SetupID, Owner: alice, ListedServers: []string{"github"},
	})
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	setupRecord := done.Record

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
		HostSessionID: "hostRun58", Incarnation: "inc_dbcdefghijklmnopqrstuvwxya", Owner: alice, ScheduleID: "sch-unset",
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
