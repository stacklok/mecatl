package identitybrokerintegration_test

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/conformance"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

// The schedule lifecycle against the real AS-1 and AS-2 (implementation.md,
// "Test schedule grants"). Listing at run start, fire records, and the
// client's setup screens belong to mecak8s and are tested there. The tests
// that read the broker's private state stay in the broker module, against a
// fake AS-2.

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
		// The schedule's stored grant is the refresh token AS-1 issued at
		// its setup's exchange, the one after the fixture's session open.
		grants := f.refreshTokens()
		if len(grants) != 2 {
			t.Fatalf("AS-1 issued %d refresh tokens, want the session open's and the setup's", len(grants))
		}
		stored := grants[1]
		if err := f.as1Server.RevokeGrant(t.Context(), stored); err != nil {
			t.Fatalf("AS-1 RevokeGrant: %v", err)
		}
		_, err := openNext(f)
		wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
	})
}
