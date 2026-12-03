package identitybroker_test

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// definitionCeiling is the conformance definitions' ceiling, github and
// calendar, which the main agent's definition grants.
var definitionCeiling = identitybroker.NewCeiling(identitybroker.CeilingServer{Server: "github"}, identitybroker.CeilingServer{Server: "calendar"})

// TestScheduleRootRegistersTheSchedulesDefinition: the root of a run's
// session runs the definition setup recorded, by source and name, at the
// revision the broker loaded now, and its ceiling is that revision's
// narrowed to the schedule's: calendar, in the definition but not the
// schedule's ceiling, as a server connected after setup, stays out while the
// run starts. Another definition is refused. The root of a setup's session
// gets the definition's own ceiling, and a run without a grant records no
// definition to hold its root to.
func TestScheduleRootRegistersTheSchedulesDefinition(t *testing.T) {
	ctx := context.Background()
	register := func(t *testing.T, b *identitybroker.Broker, s identitybroker.Session, def identitybroker.DefinitionRef) (identitybroker.Registration, error) {
		t.Helper()
		req := mainAgent(s)
		req.Definition = def
		return b.RegisterAgent(ctx, testWorkload, req)
	}
	wantCeiling := func(t *testing.T, b *identitybroker.Broker, reg identitybroker.Registration, want identitybroker.Ceiling) {
		t.Helper()
		if got := identitybroker.AgentCeiling(b, reg.Agent); got.String() != want.String() {
			t.Fatalf("root's ceiling %q, want %q", got, want)
		}
	}

	t.Run("a run", func(t *testing.T) {
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
		// The loader has loaded another revision of system/main since setup.
		identitybroker.SetScheduleRevision(f.b, testWorkload, testSchedule, "v0")
		s, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		_, err = register(t, f.b, s, conformance.ReviewerDefinition)
		wantError(t, err, identitybroker.CodePermissionDenied, "")
		reg, err := register(t, f.b, s, conformance.MainDefinition)
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		wantCeiling(t, f.b, reg, githubOnly)
		// Registering again keeps the ceiling, and another definition is
		// still refused.
		again, err := register(t, f.b, s, conformance.MainDefinition)
		if err != nil || again.Agent != reg.Agent {
			t.Fatalf("RegisterAgent again = %+v, %v; want the same root", again, err)
		}
		_, err = register(t, f.b, s, conformance.ReviewerDefinition)
		wantError(t, err, identitybroker.CodePermissionDenied, "")
	})

	t.Run("a revision narrower than the schedule", func(t *testing.T) {
		// The revision loaded now dropped drive, which the schedule's ceiling
		// held at setup: the root gets neither more than the revision grants
		// nor more than the schedule's.
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
		identitybroker.SetScheduleCeiling(f.b, testWorkload, testSchedule, identitybroker.NewCeiling(
			identitybroker.CeilingServer{Server: "github"}, identitybroker.CeilingServer{Server: "calendar"}, identitybroker.CeilingServer{Server: "drive"},
		))
		s, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		reg, err := register(t, f.b, s, conformance.MainDefinition)
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		wantCeiling(t, f.b, reg, definitionCeiling)
	})

	t.Run("a root registered before the run", func(t *testing.T) {
		// The run's host session incarnation registered its root in a user's
		// session first, with the definition's whole ceiling; moving into
		// the run keeps that ceiling, and the run's calls are held to the
		// schedule's as well. The gateway routes calendar, so only a
		// ceiling refuses a call to it.
		sk := newSink()
		of := startOpenFixture(t, nil, identitybroker.ClockSkew, append(sk.options(), identitybroker.WithIDJAGIssuer(&fakeIssuer{}),
			identitybroker.WithGateway(identitybroker.Gateway{Issuer: as2Issuer, Resource: as2Resource, Servers: []string{"github", "calendar"}}))...)
		sk.queued = func() { identitybroker.WaitRecords(of.b) }
		f := &scheduleFixture{openFixture: of, sink: sk}
		alice := f.owner(identityharness.Alice)
		user, err := f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{HostSessionID: runHost, Incarnation: runIncarnation, Owner: alice})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		first, err := register(t, f.b, user, conformance.MainDefinition)
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		wantCeiling(t, f.b, first, definitionCeiling)
		if err := f.b.CloseSession(ctx, testWorkload, identitybroker.CloseSessionRequest{SessionID: user.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
		s, err := openRun(f.b, testSchedule, alice)
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		reg, err := register(t, f.b, s, conformance.MainDefinition)
		if err != nil || reg.Agent != first.Agent {
			t.Fatalf("RegisterAgent = %+v, %v; want the same root moved into the run", reg, err)
		}
		call := ownerCall(s, reg.Credential)
		call.Server, call.Tool = "calendar", "calendar."+listedTool
		_, err = f.b.AuthorizeCall(ctx, testWorkload, call)
		wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, reg.Credential)
		wantDetail(t, err, "tool limit")
		f.sink.wait()
		if d := f.sink.Decisions(); d[len(d)-1].Ceiling != githubOnly.String() {
			t.Fatalf("decision ceiling %q, want the schedule's %q", d[len(d)-1].Ceiling, githubOnly)
		}
		// The tool list does not cover listings: only the schedule's
		// ceiling keeps the run from listing calendar.
		list := listCall(s, reg.Credential)
		list.Server, list.OperationID = "calendar", "op-list"
		_, err = f.b.AuthorizeCall(ctx, testWorkload, list)
		wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, reg.Credential)
		wantDetail(t, err, "tool limit")
		// A github call passes both ceilings and the tool list, and stops
		// only for want of a bound AS-2.
		call = ownerCall(s, reg.Credential)
		call.OperationID = "op-2"
		_, err = f.b.AuthorizeCall(ctx, testWorkload, call)
		wantError(t, err, identitybroker.CodeUnavailable, "", reg.Credential)
		// The instance's own ceiling outlives the run unchanged.
		wantCeiling(t, f.b, reg, definitionCeiling)
	})

	t.Run("setup's listing", func(t *testing.T) {
		f := newScheduleFixture(t)
		setup := f.mustBegin(t, identityharness.Alice)
		s, err := f.openSetup(setup.SetupID, f.owner(identityharness.Alice))
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		_, err = register(t, f.b, s, conformance.ReviewerDefinition)
		wantError(t, err, identitybroker.CodePermissionDenied, "")
		reg, err := register(t, f.b, s, conformance.MainDefinition)
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		wantCeiling(t, f.b, reg, definitionCeiling)
	})

	t.Run("a run without a grant", func(t *testing.T) {
		f := newScheduleFixture(t)
		s, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		reg, err := register(t, f.b, s, conformance.ReviewerDefinition)
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		if got := identitybroker.AgentCeiling(f.b, reg.Agent); got.String() == "none" {
			t.Fatal("the root of a run without a grant has no ceiling")
		}
	})
}
