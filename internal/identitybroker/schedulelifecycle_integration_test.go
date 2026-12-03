package identitybroker_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// The schedule lifecycle against the real AS-1 and AS-2 (implementation.md,
// "Test schedule grants"). Listing at run start, fire records, and the
// client's setup screens belong to mecak8s and are tested there.

// beginSetup begins a setup, or renewal, of testSchedule for user with a
// fresh access token and an hour's horizon.
func (f *harnessFixture) beginSetup(t *testing.T, user string) identitybroker.ScheduleSetup {
	t.Helper()
	setup, err := f.b.BeginScheduleSetup(context.Background(), testWorkload, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: testSchedule, Owner: f.owner(user), AccessToken: identitybroker.NewToken(f.accessToken(user)),
		Horizon: time.Now().Add(time.Hour), Definition: conformance.MainDefinition, Digest: testDigest,
	})
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	return setup
}

// completeSetup completes setup for user with listed as the servers that
// listed real tools, each listing listedTool.
func (f *harnessFixture) completeSetup(t *testing.T, setup identitybroker.ScheduleSetup, user string, listed ...string) identitybroker.CompletedScheduleSetup {
	t.Helper()
	done, err := f.b.CompleteScheduleSetup(context.Background(), testWorkload, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: testSchedule, SetupID: setup.SetupID, Owner: f.owner(user), ListedTools: listedTools(listed...),
	})
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	return done
}

// startRun opens a run of testSchedule for Alice on host and registers its
// root.
func (f *harnessFixture) startRun(t *testing.T, host string) (identitybroker.Session, identitybroker.Registration) {
	t.Helper()
	s, err := f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: host, Incarnation: incarnationOf(host), Owner: f.owner(identityharness.Alice), ScheduleID: testSchedule, Digest: testDigest,
	})
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession(%s) = %+v, %v; want a run holding a grant", host, s, err)
	}
	reg, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	return s, reg
}

// incarnationOf returns a distinct, well-formed incarnation for each run
// host the tests use.
func incarnationOf(host string) string {
	return map[string]string{
		"hostRun57": "inc_cbcdefghijklmnopqrstuvwxya", "hostRun58": "inc_dbcdefghijklmnopqrstuvwxya",
		"hostRun59": "inc_ebcdefghijklmnopqrstuvwxya", "hostRun60": "inc_fbcdefghijklmnopqrstuvwxya",
	}[host]
}

// runCall authorizes a github call of run s's root as operation op.
func (f *harnessFixture) runCall(s identitybroker.Session, reg identitybroker.Registration, op string) error {
	req := ownerCall(s, reg.Credential)
	req.OperationID = op
	_, err := f.authorize(req)
	return err
}

// lastOpen returns the last session open record.
func (f *harnessFixture) lastOpen(t *testing.T) identitybroker.SessionOpenRecord {
	t.Helper()
	identitybroker.WaitRecords(f.b)
	opens := f.rec.Opens()
	if len(opens) == 0 {
		t.Fatal("no open records")
	}
	return opens[len(opens)-1]
}

// TestScheduleSetupThenRunAgainstAS1: setup lists in a session of its own,
// opened from the pending grant and marked as setup's; completing it with
// the servers that listed real tools narrows the ceiling and records the
// setup; a run then opens from the stored grant, its gateway call passes,
// its records refer to the setup record, and closing it drops its grant.
func TestScheduleSetupThenRunAgainstAS1(t *testing.T) {
	f := newHarnessFixtureWith(t, harnessOptions{servers: []string{"calendar"}})
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	setup := f.beginSetup(t, identityharness.Alice)

	listing, err := f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{Owner: alice, ScheduleID: testSchedule, SetupID: setup.SetupID})
	if err != nil || !listing.HoldsRefreshToken {
		t.Fatalf("setup's OpenSession = %+v, %v; want a session holding the pending grant's child", listing, err)
	}
	if rec := f.lastOpen(t); rec.Schedule == nil || rec.Schedule.SetupID != setup.SetupID || rec.Schedule.GrantRecord != "" {
		t.Fatalf("setup's open record %+v, want it marked as setup's", rec)
	}
	reg, err := f.b.RegisterAgent(ctx, testWorkload, mainAgent(listing))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	list := ownerCall(listing, reg.Credential)
	list.OperationID, list.Method, list.Tool, list.ArgumentsSHA256, list.ToolCallID = "op-list", identitybroker.MethodToolsList, "", "", ""
	if _, err := f.authorize(list); err != nil {
		t.Fatalf("setup's listing AuthorizeCall: %v", err)
	}
	// The listing's records name the schedule and mark it as setup's.
	if jags := f.rec.IDJAGs(); jags[len(jags)-1].ScheduleID != testSchedule || jags[len(jags)-1].SetupID != setup.SetupID {
		t.Fatalf("setup's ID-JAG record %+v, want it marked as setup's", jags[len(jags)-1])
	}
	if d := f.rec.Decisions(); d[len(d)-1].ScheduleID != testSchedule || d[len(d)-1].SetupID != setup.SetupID {
		t.Fatalf("setup's decision record %+v, want it marked as setup's", d[len(d)-1])
	}
	if err := f.closeSession(listing.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if status, _ := f.b.FindSchedule(ctx, testWorkload, identitybroker.FindScheduleRequest{ScheduleID: testSchedule}); status.Grant != nil {
		t.Fatalf("schedule = %+v, want no grant before setup completes", status)
	}

	// calendar, routed and in the definition's ceiling, listed only its
	// sign-in tool, so the caller leaves it out.
	done := f.completeSetup(t, setup, identityharness.Alice, "github")
	if done.Ceiling.String() != githubOnly.String() || !slices.Equal(done.LeftOut, []string{"calendar"}) || done.Renewal {
		t.Fatalf("completed = %+v, want github only, calendar left out", done)
	}

	s, run := f.startRun(t, "hostRun57")
	if rec := f.lastOpen(t); rec.Schedule == nil || rec.Schedule.SetupID != "" || rec.Schedule.GrantRecord != done.Record || rec.UserRecord != done.Record {
		t.Fatalf("run's open record %+v, want it to refer to the setup record %s", rec, done.Record)
	}
	if err := f.runCall(s, run, "op-run"); err != nil {
		t.Fatalf("run's AuthorizeCall: %v", err)
	}
	if jags := f.rec.IDJAGs(); jags[len(jags)-1].SessionID != s.ID || jags[len(jags)-1].UserRecord != done.Record ||
		jags[len(jags)-1].ScheduleID != testSchedule || jags[len(jags)-1].SetupID != "" {
		t.Fatalf("ID-JAG record %+v, want the run's, from the setup record", jags[len(jags)-1])
	}
	if d := f.rec.Decisions(); d[len(d)-1].ScheduleID != testSchedule || d[len(d)-1].SetupID != "" {
		t.Fatalf("run's decision record %+v, want it to name the schedule, not a setup", d[len(d)-1])
	}
	if err := f.closeSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if _, ok := identitybroker.SessionGrant(f.b, s.ID); ok {
		t.Fatal("the closed run still holds its refresh token")
	}
}

// TestScheduleRenewalAgainstAS1: a renewal stores a new grant, taking in the
// server connected since, and leaves the run opened from the old grant
// working; a new run opens from the new grant, so it keeps working once the
// old grant is revoked at AS-1, which stops the old run's child.
func TestScheduleRenewalAgainstAS1(t *testing.T) {
	f := newHarnessFixtureWith(t, harnessOptions{servers: []string{"calendar"}})
	first := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
	oldGrant, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	oldRun, oldReg := f.startRun(t, "hostRun57")

	// Alice connected calendar, and renews.
	renewed := f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github", "calendar")
	if !renewed.Renewal || len(renewed.LeftOut) != 0 || renewed.Ceiling.String() != definitionCeiling.String() {
		t.Fatalf("renewal = %+v, want calendar taken in", renewed)
	}
	if recs := f.rec.ScheduleSetups(); recs[len(recs)-1].ReplacedRecord != first.Record {
		t.Fatalf("renewal record %+v, want it to name %s", recs[len(recs)-1], first.Record)
	}
	if err := f.runCall(oldRun, oldReg, "op-old-1"); err != nil {
		t.Fatalf("the earlier run's AuthorizeCall after the renewal: %v", err)
	}

	newRun, newReg := f.startRun(t, "hostRun58")
	if rec := f.lastOpen(t); rec.Schedule.GrantRecord != renewed.Record || rec.Schedule.Ceiling != definitionCeiling.String() {
		t.Fatalf("new run's open record %+v, want the renewal's facts", rec.Schedule)
	}
	if got := identitybroker.AgentCeiling(f.b, newReg.Agent); got.String() != definitionCeiling.String() {
		t.Fatalf("new run's root ceiling %q, want calendar in", got)
	}

	if err := f.as1Server.RevokeGrant(t.Context(), oldGrant.RefreshToken.Value()); err != nil {
		t.Fatalf("AS-1 RevokeGrant: %v", err)
	}
	if err := f.runCall(newRun, newReg, "op-new-1"); err != nil {
		t.Fatalf("the new run's AuthorizeCall: %v", err)
	}
	f.startRun(t, "hostRun59")
	// The old grant's child stops with it.
	wantError(t, f.runCall(oldRun, oldReg, "op-old-2"), identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed, oldReg.Credential)
}

// TestScheduleEndsAgainstAS1: a deleted schedule's next run fails with
// schedule_ended before AS-1 is called while a run already open keeps
// working; a schedule revoked without a deletion fails its next run with
// setup_required before AS-1 is called, keeps its owner, and runs again once
// its owner sets it up again; and a grant AS-1 revoked fails the next run
// with setup_required.
func TestScheduleEndsAgainstAS1(t *testing.T) {
	ctx := context.Background()
	setUp := func(t *testing.T) *harnessFixture {
		t.Helper()
		f := newHarnessFixture(t)
		f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
		return f
	}
	openNext := func(f *harnessFixture) (identitybroker.Session, error) {
		return f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{
			HostSessionID: "hostRun60", Incarnation: incarnationOf("hostRun60"), Owner: f.owner(identityharness.Alice), ScheduleID: testSchedule, Digest: testDigest,
		})
	}

	t.Run("deleted", func(t *testing.T) {
		f := setUp(t)
		s, reg := f.startRun(t, "hostRun57")
		if err := f.b.RevokeSchedule(ctx, testWorkload, identitybroker.RevokeScheduleRequest{ScheduleID: testSchedule, Deleted: true}); err != nil {
			t.Fatalf("RevokeSchedule: %v", err)
		}
		before := f.as1.Count(identityharness.KindExchange)
		_, err := openNext(f)
		wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonScheduleEnded)
		if f.as1.Count(identityharness.KindExchange) != before {
			t.Fatal("the deleted schedule's run reached AS-1")
		}
		if err := f.runCall(s, reg, "op-open-run"); err != nil {
			t.Fatalf("the run already open: AuthorizeCall = %v", err)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		f := setUp(t)
		s, reg := f.startRun(t, "hostRun57")
		if err := f.b.RevokeSchedule(ctx, testWorkload, identitybroker.RevokeScheduleRequest{ScheduleID: testSchedule}); err != nil {
			t.Fatalf("RevokeSchedule: %v", err)
		}
		before := f.as1.Count(identityharness.KindExchange)
		_, err := openNext(f)
		wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
		if f.as1.Count(identityharness.KindExchange) != before {
			t.Fatal("the revoked schedule's run reached AS-1")
		}
		if err := f.runCall(s, reg, "op-open-run"); err != nil {
			t.Fatalf("the run already open: AuthorizeCall = %v", err)
		}
		// Setting it up again gives its next runs a grant.
		f.completeSetup(t, f.beginSetup(t, identityharness.Alice), identityharness.Alice, "github")
		f.startRun(t, "hostRun58")
	})
	t.Run("revoked at AS-1", func(t *testing.T) {
		f := setUp(t)
		stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
		if err := f.as1Server.RevokeGrant(t.Context(), stored.RefreshToken.Value()); err != nil {
			t.Fatalf("AS-1 RevokeGrant: %v", err)
		}
		_, err := openNext(f)
		wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
	})
}
