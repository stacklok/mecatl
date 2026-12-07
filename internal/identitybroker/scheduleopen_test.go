package identitybroker_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

const (
	// runHost and runIncarnation are a scheduled run's host session.
	runHost        = "hostRun57"
	runIncarnation = "inc_cbcdefghijklmnopqrstuvwxya"
)

// githubOnly is the schedule ceiling the tests store: the definition's
// ceiling narrowed to github, as if calendar listed no real tools at setup.
var githubOnly = identitybroker.NewCeiling(identitybroker.CeilingServer{Server: "github"})

// scheduleFixture is an openFixture recording to a sink.
type scheduleFixture struct {
	*openFixture
	sink *sink
}

func newScheduleFixture(t *testing.T) *scheduleFixture {
	t.Helper()
	sk := newSink()
	f := startOpenFixture(t, nil, identitybroker.ClockSkew, sk.options()...)
	sk.queued = func() { identitybroker.WaitRecords(f.b) }
	return &scheduleFixture{openFixture: f, sink: sk}
}

// setUp sets testSchedule up for user with horizon, completing the setup as
// if only github listed real tools, so the schedule's ceiling is githubOnly.
func (f *openFixture) setUp(t *testing.T, user string, horizon time.Time) identitybroker.CompletedScheduleSetup {
	t.Helper()
	setup, err := f.begin(t, user, horizon)
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	done, err := f.complete(setup.SetupID, f.owner(user), "github")
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	return done
}

// openRun opens a run of schedule for owner on runHost, carrying testDigest.
func openRun(b *identitybroker.Broker, schedule string, owner identitybroker.Owner) (identitybroker.Session, error) {
	return openRunDigest(b, schedule, owner, testDigest)
}

func openRunDigest(b *identitybroker.Broker, schedule string, owner identitybroker.Owner, digest identitybroker.ScheduleDigest) (identitybroker.Session, error) {
	return b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: runHost, Incarnation: runIncarnation, Owner: owner, ScheduleID: schedule, Digest: digest,
	})
}

// TestScheduledRunOpensFromTheScheduleGrant: a run's open exchanges the
// stored schedule grant at the real AS-1 for a child that issues ID-JAGs and
// ends no later than the schedule's horizon, held for the schedule's owner;
// its record carries the consent facts and takes the user from the
// schedule's grant record, not from a sign-in.
func TestScheduledRunOpensFromTheScheduleGrant(t *testing.T) {
	for name, tc := range map[string]struct {
		horizon time.Duration
		capped  bool // by AS-1's ID-JAG maximum rather than the horizon
	}{
		"ending at the horizon":       {horizon: as1servertest.IDJAGMaxLifetime / 2},
		"ending at AS-1's ID-JAG cap": {horizon: as1servertest.ScheduleGrantMaxLifetime, capped: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			alice := f.owner(identityharness.Alice)
			setupRecord := f.setUp(t, identityharness.Alice, time.Now().Add(tc.horizon)).Record
			stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			before := f.called()
			start := time.Now()
			s, err := openRun(f.b, testSchedule, alice)
			end := time.Now()
			if err != nil {
				t.Fatalf("OpenSession: %v", err)
			}
			if !s.HoldsRefreshToken || s.Owner != alice || s.ScheduleID != testSchedule || s.SetupID != "" {
				t.Fatalf("session = %+v, want Alice's run of the schedule holding a refresh token", s)
			}
			if got := f.called(); got.requests != before.requests+1 || got.conversions != before.conversions+1 || got.refusals != before.refusals {
				t.Fatalf("AS-1 saw %+v after %+v, want one exchange it granted", got, before)
			}
			held, _ := identitybroker.SessionGrant(f.b, s.ID)
			if held.RefreshToken.IsZero() || held.RefreshToken == stored.RefreshToken || held.VerifiedOwner != alice {
				t.Fatalf("held grant %+v, want a new refresh token for Alice", held)
			}
			if tc.capped {
				earliest, latest := start.Add(as1servertest.IDJAGMaxLifetime).Truncate(time.Second), end.Add(as1servertest.IDJAGMaxLifetime+time.Second)
				if held.ExpiresAt.Before(earliest) || held.ExpiresAt.After(latest) {
					t.Fatalf("child expires %v, want AS-1's ID-JAG cap, between %v and %v", held.ExpiresAt, earliest, latest)
				}
			} else if !held.ExpiresAt.Equal(stored.Horizon) {
				t.Fatalf("child expires %v, want the schedule's horizon %v", held.ExpiresAt, stored.Horizon)
			}
			if again, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule); again != stored {
				t.Fatal("the run's open changed the schedule's stored grant")
			}

			opens := f.sink.Opens()
			rec := opens[len(opens)-1]
			want := identitybroker.ScheduleConsent{
				ScheduleID: testSchedule, Owner: alice, Definition: conformance.MainDefinition,
				Ceiling: githubOnly.String(), Tools: "github=" + listedTool, Horizon: stored.Horizon, GrantRecord: setupRecord,
				SourceJTI: stored.SourceJTI,
			}
			if s.Tools == nil || s.Tools.String() != want.Tools {
				t.Fatalf("session tools %v, want the schedule's tool list %s", s.Tools, want.Tools)
			}
			if rec.Outcome != identitybroker.OutcomeSuccess || rec.Kind != identitybroker.OpenSchedule || rec.TokenPresented ||
				rec.Schedule == nil || *rec.Schedule != want || !rec.HardExpiry.Equal(held.ExpiresAt) ||
				rec.User == nil || *rec.User != stored.User || rec.UserRecord != setupRecord {
				t.Fatalf("open record %+v (schedule %+v), want the run's consent facts %+v", rec, rec.Schedule, want)
			}
			if p := rec.Subjects()[identitybroker.SubjectUserID].Provenance; p != identitybroker.ProvenanceFromRecord(setupRecord) {
				t.Fatalf("user provenance %q, want the schedule's setup record", p)
			}

			// A repeated open returns the run's session as it is.
			again, err := openRun(f.b, testSchedule, alice)
			if err != nil || !conformance.SameSession(again, s) || f.called().conversions != before.conversions+1 {
				t.Fatalf("repeated open = %+v, %v; want the same session and no exchange", again, err)
			}
			if last := f.sink.Opens(); last[len(last)-1].Kind != identitybroker.OpenScheduleAlreadyOpen || *last[len(last)-1].Schedule != want {
				t.Fatalf("repeated open record %+v, want it already open with the same facts", last[len(last)-1])
			}
			// One repeated after the schedule changed is refused, and leaves
			// the run's session as it was.
			_, err = openRunDigest(f.b, testSchedule, alice, editedDigest)
			wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
			f.sink.wait()
			wantScheduleEnd(t, err, identitybroker.ScheduleEndChanged)
			if last := f.sink.Opens(); *last[len(last)-1].Schedule != (identitybroker.ScheduleConsent{
				ScheduleID: testSchedule, Owner: alice, GrantRecord: setupRecord, EndCause: identitybroker.ScheduleEndChanged,
			}) {
				t.Fatalf("refused repeated open record %+v, want it to name the grant record it ends", last[len(last)-1].Schedule)
			}
			if again, err := openRun(f.b, testSchedule, alice); err != nil || !conformance.SameSession(again, s) {
				t.Fatalf("open after the refused one = %+v, %v; want the run's session", again, err)
			}
			// Neither a user's open nor another schedule's opens the run's
			// session.
			_, err = f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
				HostSessionID: runHost, Incarnation: runIncarnation, Owner: alice,
			})
			wantError(t, err, identitybroker.CodeAlreadyExists, "")
			_, err = openRun(f.b, "sch-other", alice)
			wantError(t, err, identitybroker.CodeAlreadyExists, "")

			if err := f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{SessionID: s.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
				t.Fatalf("CloseSession: %v", err)
			}
			if _, ok := identitybroker.SessionGrant(f.b, s.ID); ok {
				t.Fatal("the closed run's session still holds its refresh token")
			}
		})
	}
}

// TestScheduledRunToolsAreTheCallersOwn: each view of a run's session holds
// its own tool list, so a caller replacing one changes no later view.
func TestScheduledRunToolsAreTheCallersOwn(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	s, err := openRun(f.b, testSchedule, alice)
	if err != nil || s.Tools == nil {
		t.Fatalf("OpenSession = %+v, %v; want a run with a tool list", s, err)
	}
	want := s.Tools.String()
	*s.Tools = identitybroker.ToolList{}
	again, err := openRun(f.b, testSchedule, alice)
	if err != nil || again.Tools == nil || again.Tools.String() != want {
		t.Fatalf("repeated open = %+v, %v; want tools %q", again, err, want)
	}
	*again.Tools = identitybroker.ToolList{}
	if found, ok := findSession(t, f.b, runHost); !ok || found.Tools == nil || found.Tools.String() != want {
		t.Fatalf("FindSession = %+v, %v; want tools %q", found, ok, want)
	}
}

// TestScheduledRunOpenRefusals: the broker's checks refuse a run's open in
// the design's order without calling AS-1, and the refusal is recorded
// naming the schedule, the end of its authority that refused it, and, when
// it refuses the owner's stored grant, the owner and the grant record it
// ends.
func TestScheduledRunOpenRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, f *scheduleFixture)
		owner   string
		digest  *identitybroker.ScheduleDigest // testDigest when nil
		code    identitybroker.Code
		reason  identitybroker.Reason
		// endsGrant: the refusal ends the stored grant's authority.
		endsGrant bool
		// end is the end of the schedule's authority that refuses the run;
		// empty for a refusal by anything else.
		end identitybroker.ScheduleEndCause
	}{
		"another owner": {owner: identityharness.Bob, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonOwnerMismatch},
		"another owner and another digest": {
			owner: identityharness.Bob, digest: &editedDigest,
			code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonOwnerMismatch,
		},
		// The schedule changed since setup.
		"another digest value": {
			owner: identityharness.Alice, digest: &editedDigest,
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSetupRequired, endsGrant: true,
			end: identitybroker.ScheduleEndChanged,
		},
		// The run's digest was computed under another version than setup's.
		"another digest version": {
			owner: identityharness.Alice, digest: &identitybroker.ScheduleDigest{Version: "2", Value: testDigest.Value},
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSetupRequired, endsGrant: true,
			end: identitybroker.ScheduleEndChanged,
		},
		"no digest": {
			owner: identityharness.Alice, digest: &identitybroker.ScheduleDigest{},
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSetupRequired, endsGrant: true,
			end: identitybroker.ScheduleEndChanged,
		},
		"another owner of a deleted schedule": {
			prepare: func(t *testing.T, f *scheduleFixture) { f.revoke(t, true) }, owner: identityharness.Bob,
			code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonOwnerMismatch,
		},
		"a deleted schedule": {
			prepare: func(t *testing.T, f *scheduleFixture) { f.revoke(t, true) }, owner: identityharness.Alice,
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonScheduleEnded, end: identitybroker.ScheduleEndDeleted,
		},
		"a revoked schedule": {
			prepare: func(t *testing.T, f *scheduleFixture) { f.revoke(t, false) }, owner: identityharness.Alice,
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSetupRequired, end: identitybroker.ScheduleEndOwnerRevoked,
		},
		"a grant past its horizon": {
			prepare: func(_ *testing.T, f *scheduleFixture) {
				stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
				// The horizon is counted one clock skew early.
				f.clock.Set(stored.Horizon.Add(-identitybroker.ClockSkew))
			},
			owner: identityharness.Alice, code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSetupRequired, endsGrant: true,
			end: identitybroker.ScheduleEndHorizonReached,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			done := f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			before := f.called()
			digest := testDigest
			if tc.digest != nil {
				digest = *tc.digest
			}
			_, err := openRunDigest(f.b, testSchedule, f.owner(tc.owner), digest)
			wantError(t, err, tc.code, tc.reason)
			wantScheduleEnd(t, err, tc.end)
			if f.called() != before {
				t.Fatalf("AS-1 saw %+v, want %+v", f.called(), before)
			}
			wantNoSession(t, f.openFixture, runHost)
			opens := f.sink.Opens()
			rec := opens[len(opens)-1]
			want := identitybroker.ScheduleConsent{ScheduleID: testSchedule, EndCause: tc.end}
			if tc.endsGrant {
				want.Owner, want.GrantRecord = f.owner(identityharness.Alice), done.Record
			}
			if rec.Reason != tc.reason || rec.Schedule == nil || *rec.Schedule != want || rec.User != nil {
				t.Fatalf("refusal record %+v (schedule %+v), want the refusal naming %+v", rec, rec.Schedule, want)
			}
		})
	}
}

// TestScheduledRunWithoutAGrantOpensWithoutOne: a run of a schedule that
// holds no stored grant, as one never set up or with only a setup pending,
// opens as a tokenless open does, without calling AS-1 and whatever digest
// it carries, and says so.
func TestScheduledRunWithoutAGrantOpensWithoutOne(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	f.mustBegin(t, identityharness.Alice) // a pending setup is never used for runs
	before := f.called()
	s, err := openRunDigest(f.b, testSchedule, alice, identitybroker.ScheduleDigest{})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if s.HoldsRefreshToken || s.ScheduleID != testSchedule || s.Tools != nil || f.called() != before {
		t.Fatalf("session = %+v, AS-1 saw %+v; want the run's session holding no grant and no exchange", s, f.called())
	}
	opens := f.sink.Opens()
	rec := opens[len(opens)-1]
	if rec.Kind != identitybroker.OpenScheduleNoGrant || rec.Schedule == nil ||
		*rec.Schedule != (identitybroker.ScheduleConsent{ScheduleID: testSchedule, Owner: alice}) || rec.User != nil {
		t.Fatalf("open record %+v, want a run opened without a grant", rec)
	}
	if p := rec.Subjects()[identitybroker.SubjectOwnerID].Provenance; p != identitybroker.ProvenanceReportedByMecak8s {
		t.Fatalf("owner provenance %q, want the reported owner", p)
	}
}

// TestScheduledRunOpenRecordsItsTrigger: a run's open records what started
// the run, a timer or a manual fire, whether it opens from the grant, opens
// without one, or is refused; a run of either takes the same checks.
func TestScheduledRunOpenRecordsItsTrigger(t *testing.T) {
	open := func(f *scheduleFixture, host string, digest identitybroker.ScheduleDigest, trigger identitybroker.ScheduleTrigger) (identitybroker.SessionOpenRecord, error) {
		_, err := f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
			HostSessionID: host, Incarnation: runIncarnation, Owner: f.owner(identityharness.Alice),
			ScheduleID: testSchedule, Digest: digest, Trigger: trigger,
		})
		opens := f.sink.Opens()
		return opens[len(opens)-1], err
	}
	for _, trigger := range []identitybroker.ScheduleTrigger{identitybroker.ScheduleTriggerTimer, identitybroker.ScheduleTriggerManual} {
		t.Run(string(trigger), func(t *testing.T) {
			f := newScheduleFixture(t)
			if rec, err := open(f, "fire-without-grant", testDigest, trigger); err != nil || rec.Kind != identitybroker.OpenScheduleNoGrant || rec.Schedule.Trigger != trigger {
				t.Fatalf("open without a grant = %v, record %+v (schedule %+v); want it recording the %s trigger", err, rec, rec.Schedule, trigger)
			}
			f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
			if rec, err := open(f, "fire-granted", testDigest, trigger); err != nil || rec.Kind != identitybroker.OpenSchedule || rec.Schedule.Trigger != trigger {
				t.Fatalf("open from the grant = %v, record %+v (schedule %+v); want it recording the %s trigger", err, rec, rec.Schedule, trigger)
			}
			rec, err := open(f, "fire-edited", editedDigest, trigger)
			wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
			if rec.Schedule == nil || rec.Schedule.Trigger != trigger {
				t.Fatalf("refusal record %+v (schedule %+v), want it recording the %s trigger", rec, rec.Schedule, trigger)
			}
		})
	}
}

// TestScheduledRunOpenResendsALostExchange: a lost exchange response is
// resent once with a new client assertion; the first child is orphaned.
func TestScheduledRunOpenResendsALostExchange(t *testing.T) {
	f := newScheduleFixture(t)
	f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
	before := f.called()
	f.as1.Faults.LoseNextExchangeResponse()
	s, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want the resent exchange's grant held", s, err)
	}
	reqs := f.as1.Faults.Requests()[before.requests:]
	if len(reqs) != 2 || reqs[0].Fault != as1servertest.FaultLost || !reqs[1].Converted() ||
		reqs[0].ClientAssertion == reqs[1].ClientAssertion {
		t.Fatalf("AS-1 saw %+v, want the lost exchange and its resend with a new assertion", reqs)
	}
}

// TestScheduledRunOpenRetriesARecordNotAccepted: a run's open whose record
// is not accepted discards the child and is tried once more with a new one;
// when that record is not accepted either, the run does not start.
func TestScheduledRunOpenRetriesARecordNotAccepted(t *testing.T) {
	refuseOpens := func(f *scheduleFixture, n int) {
		f.sink.wait()
		f.sink.mu.Lock()
		defer f.sink.mu.Unlock()
		f.sink.refuse = func(rec identitybroker.Record) bool {
			if rec.Header().Type != identitybroker.TypeSessionOpen || rec.Header().Outcome != identitybroker.OutcomeSuccess || n == 0 {
				return false
			}
			n--
			return true
		}
	}
	t.Run("accepted the second time", func(t *testing.T) {
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
		before := f.called()
		refuseOpens(f, 1)
		s, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		if err != nil || !s.HoldsRefreshToken {
			t.Fatalf("OpenSession = %+v, %v; want the retried open's session", s, err)
		}
		if got := f.called().conversions - before.conversions; got != 2 {
			t.Fatalf("AS-1 granted %d children, want 2", got)
		}
	})
	t.Run("refused both times", func(t *testing.T) {
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
		before := f.called()
		refuseOpens(f, 2)
		_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		wantError(t, err, identitybroker.CodeUnavailable, identitybroker.ReasonRecordNotAccepted)
		if got := f.called().conversions - before.conversions; got != 2 {
			t.Fatalf("AS-1 granted %d children, want 2", got)
		}
		wantNoSession(t, f.openFixture, runHost)
	})
}

// TestScheduledRunOpenMapsAS1Refusals: AS-1's refusals of the schedule grant
// map as the design's failures table says; grant_invalid before the horizon
// is not the owner's to act on (scheduleExchangeError's test covers it past
// the horizon).
func TestScheduledRunOpenMapsAS1Refusals(t *testing.T) {
	for reason, want := range map[string]struct {
		code   identitybroker.Code
		reason identitybroker.Reason
		end    identitybroker.ScheduleEndCause
	}{
		"revoked":       {identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired, identitybroker.ScheduleEndAS1Revoked},
		"grant_invalid": {identitybroker.CodeInternal, "", ""},
		"not_issuable":  {identitybroker.CodeInternal, "", ""},
	} {
		t.Run(reason, func(t *testing.T) {
			f := newScheduleFixture(t)
			done := f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
			f.as1.Faults.FailNextExchange(as1servertest.Fault{Error: "invalid_request", Reason: reason})
			_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
			wantError(t, err, want.code, want.reason)
			wantScheduleEnd(t, err, want.end)
			wantNoSession(t, f.openFixture, runHost)
			// The refusal names the grant record whose grant AS-1 refused,
			// and the end, if it was one.
			f.sink.wait()
			opens := f.sink.Opens()
			if c := opens[len(opens)-1].Schedule; c == nil || c.Owner != f.owner(identityharness.Alice) || c.GrantRecord != done.Record || c.EndCause != want.end {
				t.Fatalf("refusal record schedule %+v, want Alice and the grant record %s", c, done.Record)
			}
		})
	}
}

// TestScheduledRunOpenNeedsSetupWhenTheGrantLapsesDuringIt: a run's open
// whose schedule's horizon passes while AS-1 exchanges the grant, which AS-1
// then refuses with grant_invalid, needs setup again.
func TestScheduledRunOpenNeedsSetupWhenTheGrantLapsesDuringIt(t *testing.T) {
	f := newScheduleFixture(t)
	gate := f.gate(t, childExchange)
	setup := f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	done := make(chan error, 1)
	go func() {
		_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		done <- err
	}()
	receive(t, gate.entered)
	f.clock.Set(stored.Horizon)
	f.as1.Faults.FailNextExchange(as1servertest.Fault{Error: "invalid_request", Reason: "grant_invalid"})
	gate.release <- struct{}{}
	err := receive(t, done)
	wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
	wantScheduleEnd(t, err, identitybroker.ScheduleEndHorizonReached)
	wantNoSession(t, f.openFixture, runHost)
	// The horizon passed during the exchange, so the open records it before
	// its refusal, which names the end and the grant record it ended.
	recs := f.sink.expirations()
	if len(recs) != 1 || recs[0].GrantRecord != setup.Record {
		t.Fatalf("expiry records %+v, want the end of %s", recs, setup.Record)
	}
	opens := f.sink.Opens()
	refusal := opens[len(opens)-1]
	if c := refusal.Schedule; c == nil || c.EndCause != identitybroker.ScheduleEndHorizonReached || c.GrantRecord != setup.Record {
		t.Fatalf("refused open %+v, want the horizon end of %s", c, setup.Record)
	}
	sent := f.sink.sentOrder()
	if i, j := slices.Index(sent, recs[0].AuditID), slices.Index(sent, refusal.AuditID); i < 0 || j < 0 || i > j {
		t.Fatalf("records sent %v, want the expiry %s before the refusal %s", sent, recs[0].AuditID, refusal.AuditID)
	}
}

// childExchange holds a gatedAS1's exchanges of a schedule's grant for a
// session's child.
func childExchange(req identitybroker.TokenExchange) bool {
	return req.SubjectTokenType == identitybroker.TokenTypeRefreshToken
}

// TestScheduledRunOpenAsksForAChildWithoutAnExpiry: a run's open presents
// the stored schedule grant as a refresh token and asks for a child that
// issues only ID-JAGs, with no expires_at, so AS-1 ends it at the schedule's
// horizon or its ID-JAG maximum.
func TestScheduledRunOpenAsksForAChildWithoutAnExpiry(t *testing.T) {
	f := newScheduleFixture(t)
	gate := f.gate(t, func(identitybroker.TokenExchange) bool { return false })
	f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	if _, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice)); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	sent := gate.exchanges()
	req := sent[len(sent)-1]
	if req.SubjectToken != stored.RefreshToken || req.SubjectTokenType != identitybroker.TokenTypeRefreshToken ||
		req.Grant.Type != identitybroker.ExchangeGrantType || !slices.Equal(req.Grant.IssuableTokenTypes, []string{identitybroker.TokenTypeIDJAG}) ||
		!req.Grant.ExpiresAt.IsZero() {
		t.Fatalf("the run's exchange asked for %+v of type %q, want a child of the schedule grant issuing ID-JAGs with no expiry", req.Grant, req.SubjectTokenType)
	}
}

// TestScheduledRunOpenRacingItsSchedule: a run's open whose schedule is
// deleted or revoked, or whose host session is closed, while AS-1 exchanges the
// schedule's grant is refused, never recorded as opened, and does not hold
// the child AS-1 issued.
func TestScheduledRunOpenRacingItsSchedule(t *testing.T) {
	for name, tc := range map[string]struct {
		during func(t *testing.T, f *scheduleFixture)
		reason identitybroker.Reason
		end    identitybroker.ScheduleEndCause
	}{
		"deleted": {during: func(t *testing.T, f *scheduleFixture) { f.revoke(t, true) }, reason: identitybroker.ReasonScheduleEnded, end: identitybroker.ScheduleEndDeleted},
		"revoked": {during: func(t *testing.T, f *scheduleFixture) { f.revoke(t, false) }, reason: identitybroker.ReasonSetupRequired, end: identitybroker.ScheduleEndOwnerRevoked},
		"closed": {during: func(t *testing.T, f *scheduleFixture) {
			if err := f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{
				RootHostSessionID: runHost, RootHostIncarnation: runIncarnation, Reason: identitybroker.ReasonSessionClosed,
			}); err != nil {
				t.Fatalf("CloseSession: %v", err)
			}
		}, reason: identitybroker.ReasonSessionClosed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			gate := f.gate(t, childExchange)
			f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
			before := f.called()
			done := make(chan error, 1)
			go func() {
				_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
				done <- err
			}()
			receive(t, gate.entered)
			tc.during(t, f)
			gate.release <- struct{}{}
			err := receive(t, done)
			wantError(t, err, identitybroker.CodeFailedPrecondition, tc.reason)
			wantScheduleEnd(t, err, tc.end)
			if got := f.called().conversions - before.conversions; got != 1 {
				t.Fatalf("AS-1 granted %d children, want the one the open discarded", got)
			}
			wantNoSession(t, f.openFixture, runHost)
			for _, rec := range f.sink.Opens() {
				if rec.HostSessionID == runHost && rec.Outcome == identitybroker.OutcomeSuccess {
					t.Fatalf("open record %+v, want the run's open recorded only as refused", rec)
				}
				if rec.HostSessionID == runHost && tc.end != "" && (rec.Schedule == nil || rec.Schedule.EndCause != tc.end) {
					t.Fatalf("refused open's schedule %+v, want the end %q", rec.Schedule, tc.end)
				}
			}
		})
	}
}

// TestScheduledRunOpenRefusesAMismatchedAnswer: AS-1 exchanges the schedule
// grant, and the child it echoes is not the one asked for, so the broker
// holds nothing, closes the session as for a mismatched answer, and leaves
// the schedule's stored grant as it was.
func TestScheduledRunOpenRefusesAMismatchedAnswer(t *testing.T) {
	for name, echo := range map[string]func(horizon time.Time) []as1servertest.ExchangeGrant{
		"a child outliving the horizon": func(horizon time.Time) []as1servertest.ExchangeGrant {
			return []as1servertest.ExchangeGrant{idjagEcho(horizon.Add(time.Hour))}
		},
		"a child issuing refresh tokens": func(horizon time.Time) []as1servertest.ExchangeGrant {
			g := idjagEcho(horizon)
			g.IssuableTokenTypes = []string{identitybroker.TokenTypeRefreshToken}
			return []as1servertest.ExchangeGrant{g}
		},
		"no echo": func(time.Time) []as1servertest.ExchangeGrant { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
			stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			f.as1.Faults.ReplaceNextExchangeEcho(echo(stored.Horizon)...)
			_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
			wantError(t, err, identitybroker.CodeInternal, "")
			wantNoSession(t, f.openFixture, runHost)
			if again, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule); again != stored {
				t.Fatal("the refused open changed the schedule's stored grant")
			}
			closes := f.sink.Closes()
			if c := closes[len(closes)-1]; c.HostSessionID != runHost || c.Cause != identitybroker.CloseMismatchedAnswer {
				t.Fatalf("close record %+v, want the run's session closed for a mismatched answer", c)
			}
		})
	}
}

// TestSetupListingOpenNotRecordedIsNotRetried: a setup's listing open whose
// record is not accepted fails at once, without exchanging the pending grant
// again as a run's open would: the client opens it again.
func TestSetupListingOpenNotRecordedIsNotRetried(t *testing.T) {
	f := newScheduleFixture(t)
	setup := f.mustBegin(t, identityharness.Alice)
	f.sink.refusingSuccesses(identitybroker.TypeSessionOpen)
	before := f.called()
	_, err := f.openSetup(setup.SetupID, f.owner(identityharness.Alice))
	wantError(t, err, identitybroker.CodeUnavailable, identitybroker.ReasonRecordNotAccepted)
	if got := f.called().conversions - before.conversions; got != 1 {
		t.Fatalf("AS-1 granted %d children, want 1", got)
	}
}

// openSetup opens the listing session of testSchedule's setup id for owner.
func (f *openFixture) openSetup(id string, owner identitybroker.Owner) (identitybroker.Session, error) {
	return f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		Owner: owner, ScheduleID: testSchedule, SetupID: id,
	})
}

// TestSetupListingSessionOpensFromThePendingGrant: setup's own listing
// session opens from the pending setup's grant, in a host session and
// incarnation the broker allocates, with a refresh token that ends no later
// than the setup would lapse, and its record marks it as setup's. A
// repeated open, as after a lost response, returns the same session without
// exchanging again; another owner's open is refused as a setup of a
// schedule recorded for another owner is.
func TestSetupListingSessionOpensFromThePendingGrant(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	setup := f.mustBegin(t, identityharness.Alice)
	_, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)

	before := f.called()
	_, err := f.openSetup(setup.SetupID, f.owner(identityharness.Bob))
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonSessionOwned)
	if f.called() != before {
		t.Fatalf("AS-1 saw %+v, want %+v: another owner's open reached AS-1", f.called(), before)
	}

	s, err := f.openSetup(setup.SetupID, alice)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if !s.HoldsRefreshToken || s.ScheduleID != testSchedule || s.SetupID != setup.SetupID || s.Owner != alice ||
		!strings.HasPrefix(s.HostSessionID, "setup_") || !strings.HasPrefix(s.Incarnation, "inc_") {
		t.Fatalf("session = %+v, want setup's listing session holding a grant", s)
	}
	if held, _ := identitybroker.SessionGrant(f.b, s.ID); held.ExpiresAt.After(setup.ExpiresAt) {
		t.Fatalf("setup's session grant expires %v, after the setup lapses at %v", held.ExpiresAt, setup.ExpiresAt)
	}
	rec := lastSuccessfulOpen(t, f.sink)
	want := identitybroker.ScheduleConsent{
		ScheduleID: testSchedule, SetupID: setup.SetupID, Owner: alice, Definition: conformance.MainDefinition, Horizon: pending.Horizon,
		SourceJTI: pending.SourceJTI,
	}
	if rec.Kind != identitybroker.OpenSchedule || rec.Schedule == nil || *rec.Schedule != want || rec.HostSessionID != s.HostSessionID {
		t.Fatalf("open record %+v (schedule %+v), want setup's session with %+v", rec, rec.Schedule, want)
	}
	// Its root registers with the allocated host session and incarnation.
	if _, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(s)); err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	// Opening it again returns the same session.
	exchanged := f.called().conversions
	again, err := f.openSetup(setup.SetupID, alice)
	if err != nil || !conformance.SameSession(again, s) || f.called().conversions != exchanged {
		t.Fatalf("second open = %+v, %v; want the same session %+v and no exchange", again, err, s)
	}
	if last := lastSuccessfulOpen(t, f.sink); last.Kind != identitybroker.OpenScheduleAlreadyOpen || last.Schedule == nil || *last.Schedule != want {
		t.Fatalf("repeated open record %+v, want it already open with the same facts", last)
	}
	_, err = f.openSetup(setup.SetupID, f.owner(identityharness.Bob))
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonSessionOwned)

	_, err = f.openSetup("su_unknown", alice)
	wantError(t, err, identitybroker.CodeFailedPrecondition, "")

	if err := f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{SessionID: s.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if _, ok := identitybroker.SessionGrant(f.b, s.ID); ok {
		t.Fatal("the closed setup session still holds its refresh token")
	}
}

// lastSuccessfulOpen returns the last open record s holds whose open
// succeeded. A refused open's record is queued, not waited for, so it can
// reach the sink after a later open's record: the last record is not
// necessarily the last open's.
func lastSuccessfulOpen(t *testing.T, s *sink) identitybroker.SessionOpenRecord {
	t.Helper()
	opens := s.Opens()
	for i := len(opens) - 1; i >= 0; i-- {
		if opens[i].Outcome == identitybroker.OutcomeSuccess {
			return opens[i]
		}
	}
	t.Fatalf("open records %+v, want a successful open", opens)
	return identitybroker.SessionOpenRecord{}
}

// listCall is a tools/list of github by s's root, whose credential is
// credential.
func listCall(s identitybroker.Session, credential identitybroker.Token) identitybroker.AuthorizeCallRequest {
	req := ownerCall(s, credential)
	req.Method, req.Tool, req.ArgumentsSHA256, req.ToolCallID = identitybroker.MethodToolsList, "", "", ""
	return req
}

// startSetupListing begins a setup of testSchedule for Alice, opens its
// listing session, and registers the session's root.
func (f *scheduleFixture) startSetupListing(t *testing.T) (identitybroker.ScheduleSetup, identitybroker.Session, identitybroker.Registration) {
	t.Helper()
	setup := f.mustBegin(t, identityharness.Alice)
	s, err := f.openSetup(setup.SetupID, f.owner(identityharness.Alice))
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want setup's session holding a grant", s, err)
	}
	reg, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	return setup, s, reg
}

// TestSetupListingSessionEndsWithItsSetup: once its setup is no longer
// pending, a setup's listing session holds no refresh token and authorizes
// no call, and the setup's session does not open again. Completing,
// cancelling, replacing, and revoking the setup close the session at once; a
// setup that lapses or is otherwise lost closes it at its next call.
func TestSetupListingSessionEndsWithItsSetup(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		end func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup)
		// lazily: the session is closed at its next call, not by end.
		lazily bool
	}{
		"completed": {end: func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			if _, err := f.complete(setup.SetupID, f.owner(identityharness.Alice), "github"); err != nil {
				t.Fatalf("CompleteScheduleSetup: %v", err)
			}
		}},
		"completion not recorded": {end: func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			f.sink.refusingSuccesses(identitybroker.TypeScheduleSetup)
			_, err := f.complete(setup.SetupID, f.owner(identityharness.Alice), "github")
			wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonRecordNotAccepted)
			f.sink.refusing("")
		}},
		"cancelled": {end: func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			if err := f.b.CancelScheduleSetup(ctx, testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: setup.SetupID}); err != nil {
				t.Fatalf("CancelScheduleSetup: %v", err)
			}
		}},
		"replaced": {end: func(t *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) {
			f.mustBegin(t, identityharness.Alice)
		}},
		"revoked": {end: func(t *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) {
			f.revoke(t, false)
		}},
		"deleted": {end: func(t *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) {
			f.revoke(t, true)
		}},
		"lapsed": {end: func(_ *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			f.clock.Set(setup.ExpiresAt)
		}, lazily: true},
		"lost": {end: func(_ *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) {
			identitybroker.DropPendingSetup(f.b, testWorkload, testSchedule)
		}, lazily: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			setup, s, reg := f.startSetupListing(t)
			tc.end(t, f, setup)
			if _, held := identitybroker.SessionGrant(f.b, s.ID); held && !tc.lazily {
				t.Fatal("the setup's session still holds its refresh token once the setup ended")
			}
			_, err := f.b.AuthorizeCall(ctx, testWorkload, listCall(s, reg.Credential))
			wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed, reg.Credential)
			if _, held := identitybroker.SessionGrant(f.b, s.ID); held {
				t.Fatal("the setup's session still holds its refresh token after a call once the setup ended")
			}
			// Refused as closed or as not pending, without calling AS-1.
			before := f.called()
			_, err = f.openSetup(setup.SetupID, f.owner(identityharness.Alice))
			if e := (*identitybroker.Error)(nil); !errors.As(err, &e) || e.Code != identitybroker.CodeFailedPrecondition || f.called() != before {
				t.Fatalf("open once the setup ended = %v, AS-1 saw %+v after %+v; want FAILED_PRECONDITION", err, f.called(), before)
			}
		})
	}
}

// TestSetupListingSessionOnlyLists: a setup's listing session refuses every
// call but a listing, and its decision records name the schedule and mark
// the session as setup's.
func TestSetupListingSessionOnlyLists(t *testing.T) {
	f := newScheduleFixture(t)
	setup, s, reg := f.startSetupListing(t)
	_, err := f.b.AuthorizeCall(context.Background(), testWorkload, ownerCall(s, reg.Credential))
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied, reg.Credential)
	wantDetail(t, err, "only lists tools")
	f.sink.wait()
	decisions := f.sink.Decisions()
	if d := decisions[len(decisions)-1]; d.SessionID != s.ID || d.ScheduleID != testSchedule || d.SetupID != setup.SetupID {
		t.Fatalf("decision %+v, want it to name the schedule and the setup", d)
	}
}

// TestOpenSessionScheduleRequestValidation: an open names a schedule or
// carries an access token, a setup's open names no host session, and only a
// run's open carries a digest, whole and bounded.
func TestOpenSessionScheduleRequestValidation(t *testing.T) {
	valid := identitybroker.OpenSessionRequest{HostSessionID: runHost, Incarnation: runIncarnation, Owner: testOwner, ScheduleID: testSchedule, Digest: testDigest}
	for name, edit := range map[string]func(*identitybroker.OpenSessionRequest){
		"a schedule and an access token": func(r *identitybroker.OpenSessionRequest) { r.AccessToken = identitybroker.NewToken("t") },
		"a setup without a schedule": func(r *identitybroker.OpenSessionRequest) {
			r.ScheduleID, r.HostSessionID, r.Incarnation, r.SetupID, r.Digest = "", "", "", "su_1", identitybroker.ScheduleDigest{}
		},
		"a setup naming a host session": func(r *identitybroker.OpenSessionRequest) { r.SetupID = "su_1" },
		"a blank schedule ID":           func(r *identitybroker.OpenSessionRequest) { r.ScheduleID = " " },
		"a digest without a schedule":   func(r *identitybroker.OpenSessionRequest) { r.ScheduleID = "" },
		"a setup with a digest": func(r *identitybroker.OpenSessionRequest) {
			r.HostSessionID, r.Incarnation, r.SetupID = "", "", "su_1"
		},
		"a digest without a version": func(r *identitybroker.OpenSessionRequest) { r.Digest.Version = "" },
		"a digest without a value":   func(r *identitybroker.OpenSessionRequest) { r.Digest.Value = "" },
		"a spaced digest":            func(r *identitybroker.OpenSessionRequest) { r.Digest.Value = "sha256 abc" },
		"an overlong digest":         func(r *identitybroker.OpenSessionRequest) { r.Digest.Value = strings.Repeat("a", 257) },
		"an unknown trigger":         func(r *identitybroker.OpenSessionRequest) { r.Trigger = "cron" },
		"a trigger without a schedule": func(r *identitybroker.OpenSessionRequest) {
			r.ScheduleID, r.Digest, r.Trigger = "", identitybroker.ScheduleDigest{}, identitybroker.ScheduleTriggerTimer
		},
		"a setup with a trigger": func(r *identitybroker.OpenSessionRequest) {
			r.HostSessionID, r.Incarnation, r.SetupID, r.Digest = "", "", "su_1", identitybroker.ScheduleDigest{}
			r.Trigger = identitybroker.ScheduleTriggerManual
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := valid
			edit(&r)
			var e *identitybroker.Error
			if err := r.Validate(); !errors.As(err, &e) || e.Code != identitybroker.CodeInvalidArgument {
				t.Fatalf("Validate = %v, want INVALID_ARGUMENT", err)
			}
		})
	}
	setup := identitybroker.OpenSessionRequest{Owner: testOwner, ScheduleID: testSchedule, SetupID: "su_1"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate(run) = %v", err)
	}
	if err := setup.Validate(); err != nil {
		t.Fatalf("Validate(setup) = %v", err)
	}
	for _, trigger := range []identitybroker.ScheduleTrigger{identitybroker.ScheduleTriggerTimer, identitybroker.ScheduleTriggerManual} {
		r := valid
		r.Trigger = trigger
		if err := r.Validate(); err != nil {
			t.Fatalf("Validate(run started by %s) = %v", trigger, err)
		}
	}
	// A run of a schedule mecak8s holds no digest for carries none.
	valid.Digest = identitybroker.ScheduleDigest{}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate(run without a digest) = %v", err)
	}
}
