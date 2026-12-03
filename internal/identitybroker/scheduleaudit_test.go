package identitybroker_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// expirations returns the records of schedule grants reaching their
// horizon, once the broker has sent the queued ones.
func (s *sink) expirations() []identitybroker.ScheduleExpiredRecord {
	s.wait()
	return s.ScheduleExpirations()
}

// findSchedule looks schedule up, which sweeps for grants past their
// horizon.
func (f *scheduleFixture) findSchedule(t *testing.T, schedule string) {
	t.Helper()
	if _, err := f.b.FindSchedule(context.Background(), testWorkload, identitybroker.FindScheduleRequest{ScheduleID: schedule}); err != nil {
		t.Fatalf("FindSchedule(%s): %v", schedule, err)
	}
}

// TestScheduleHorizonIsRecorded: a schedule's stored grant reaching its
// horizon, counted one clock skew early as a run's open counts it, is
// recorded once, naming the grant record it ends, at the broker's first open
// or schedule call after it, whether or not that call concerns the schedule
// or any run of it comes; a run's open past the horizon records it before
// its own refusal.
func TestScheduleHorizonIsRecorded(t *testing.T) {
	for name, sweep := range map[string]func(t *testing.T, f *scheduleFixture){
		// No run of the schedule comes: another schedule's call finds it.
		"another schedule's lookup": func(t *testing.T, f *scheduleFixture) { f.findSchedule(t, "sch-other") },
		"a user's session open": func(t *testing.T, f *scheduleFixture) {
			if _, err := f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
				HostSessionID: "hostRun58", Incarnation: incarnationOf("hostRun58"), Owner: f.owner(identityharness.Bob),
			}); err != nil {
				t.Fatalf("OpenSession: %v", err)
			}
		},
		"the run's open": func(t *testing.T, f *scheduleFixture) {
			_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
			wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
			wantScheduleEnd(t, err, identitybroker.ScheduleEndHorizonReached)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
			stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			f.clock.Set(stored.Horizon.Add(-identitybroker.ClockSkew - time.Second))
			f.findSchedule(t, testSchedule)
			if recs := f.sink.expirations(); len(recs) != 0 {
				t.Fatalf("expiry records %+v before the horizon, want none", recs)
			}

			f.clock.Set(stored.Horizon.Add(-identitybroker.ClockSkew))
			sweep(t, f)
			if recs := f.sink.expirations(); len(recs) != 1 {
				t.Fatalf("%d expiry records after the sweep, want 1", len(recs))
			}
			// Later sweeps record it no more.
			f.findSchedule(t, testSchedule)
			_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
			wantScheduleEnd(t, err, identitybroker.ScheduleEndHorizonReached)
			recs := f.sink.expirations()
			if len(recs) != 1 {
				t.Fatalf("%d expiry records, want 1", len(recs))
			}
			rec := recs[0]
			if rec.Outcome != identitybroker.OutcomeSuccess || rec.ScheduleID != testSchedule || rec.Workload != testWorkload ||
				rec.Owner != f.owner(identityharness.Alice) || rec.GrantRecord != done.Record || rec.User != stored.User ||
				rec.SourceJTI == "" || rec.SourceJTI != stored.SourceJTI || !rec.Horizon.Equal(stored.Horizon) {
				t.Fatalf("expiry record %+v, want the end of grant %s at %v", rec, done.Record, stored.Horizon)
			}
			if p := rec.Subjects()[identitybroker.SubjectUserID].Provenance; p != identitybroker.ProvenanceFromRecord(done.Record) {
				t.Fatalf("user provenance %q, want the grant record", p)
			}
			// The end is recorded before any run's refusal it causes.
			opens := f.sink.Opens()
			refusal := opens[len(opens)-1]
			if refusal.Schedule == nil || refusal.Schedule.EndCause != identitybroker.ScheduleEndHorizonReached || refusal.Schedule.GrantRecord != done.Record {
				t.Fatalf("refused open %+v, want the horizon end of %s", refusal.Schedule, done.Record)
			}
			sent := f.sink.sentOrder()
			if i, j := slices.Index(sent, rec.AuditID), slices.Index(sent, refusal.AuditID); i < 0 || j < 0 || i > j {
				t.Fatalf("records sent %v, want the expiry %s before the refusal %s", sent, rec.AuditID, refusal.AuditID)
			}
		})
	}
}

// TestScheduleHorizonIsNotRecordedForAnEndedGrant: a grant that a renewal
// replaced, or a revocation or deletion dropped, before its horizon ended
// then, with its own record, so its horizon is not recorded; a renewed
// grant's horizon is, naming the renewal record.
func TestScheduleHorizonIsNotRecordedForAnEndedGrant(t *testing.T) {
	for name, tc := range map[string]struct {
		end func(t *testing.T, f *scheduleFixture) string
	}{
		"renewed": {func(t *testing.T, f *scheduleFixture) string {
			return f.setUp(t, identityharness.Alice, f.clock.Now().Add(2*time.Hour)).Record
		}},
		"revoked": {func(t *testing.T, f *scheduleFixture) string { f.revoke(t, false); return "" }},
		"deleted": {func(t *testing.T, f *scheduleFixture) string { f.revoke(t, true); return "" }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
			first, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			renewal := tc.end(t, f)
			f.clock.Set(first.Horizon)
			f.findSchedule(t, testSchedule)
			if recs := f.sink.expirations(); len(recs) != 0 {
				t.Fatalf("expiry records %+v at the ended grant's horizon, want none", recs)
			}
			if renewal == "" {
				return
			}
			renewed, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			f.clock.Set(renewed.Horizon)
			f.findSchedule(t, testSchedule)
			if recs := f.sink.expirations(); len(recs) != 1 || recs[0].GrantRecord != renewal {
				t.Fatalf("expiry records %+v, want the renewed grant's, from %s", recs, renewal)
			}
		})
	}
}

// TestScheduledRunRecordsMarkTheirSchedule: every record of a run's session
// after its open, accepted or refused, names the schedule and the grant
// record the run was opened from, and every record of a setup's listing
// session names the setup, so a run's records never read as a fresh request
// of its owner and a setup's never as a run's.
func TestScheduledRunRecordsMarkTheirSchedule(t *testing.T) {
	f := newHarnessFixtureWith(t, harnessOptions{servers: []string{"calendar"}})
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)

	setup := f.beginSetup(t, identityharness.Alice)
	listing, err := f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{Owner: alice, ScheduleID: testSchedule, SetupID: setup.SetupID})
	if err != nil {
		t.Fatalf("setup's OpenSession: %v", err)
	}
	if _, err := f.b.RegisterAgent(ctx, testWorkload, mainAgent(listing)); err != nil {
		t.Fatalf("setup's RegisterAgent: %v", err)
	}
	if err := f.closeSession(listing.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	done := f.completeSetup(t, setup, identityharness.Alice, "github")

	s, root := f.startRun(t, "hostRun57")
	helper, err := f.b.RegisterAgent(ctx, testWorkload, identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: "hostRun57-helper", Owner: alice, Incarnation: "inc_bbcdefghijklmnopqrstuvwxya",
		Definition: mainAgent(s).Definition, Parent: root.Agent, ParentHostSessionID: s.HostSessionID,
	})
	if err != nil {
		t.Fatalf("helper's RegisterAgent: %v", err)
	}
	delegation := identitybroker.ReportDelegationRequest{
		SessionID: s.ID, DelegationID: "D1", DelegatingRun: "R42", DelegatingAgent: root.Agent,
		ReceivingRun: "R43", ReceivingAgent: helper.Agent, Owner: alice,
	}
	if err := f.b.ReportDelegation(ctx, testWorkload, delegation); err != nil {
		t.Fatalf("ReportDelegation: %v", err)
	}
	// Refusals once the session is known are marked as well.
	refusedDelegation := delegation
	refusedDelegation.ReceivingRun = "R44"
	if err := f.b.ReportDelegation(ctx, testWorkload, refusedDelegation); err == nil {
		t.Fatal("a conflicting delegation report passed")
	}
	refusedRegistration := mainAgent(s)
	refusedRegistration.Owner = f.owner(identityharness.Bob)
	if _, err := f.b.RegisterAgent(ctx, testWorkload, refusedRegistration); err == nil {
		t.Fatal("a registration for another owner passed")
	}
	// So are refusals of requests that fail validation, which name nothing
	// else of the request.
	invalidRegistration := mainAgent(s)
	invalidRegistration.Incarnation = "not-an-incarnation"
	if _, err := f.b.RegisterAgent(ctx, testWorkload, invalidRegistration); err == nil {
		t.Fatal("an invalid registration passed")
	}
	invalidDelegation := delegation
	invalidDelegation.DelegationID = ""
	if err := f.b.ReportDelegation(ctx, testWorkload, invalidDelegation); err == nil {
		t.Fatal("an invalid delegation report passed")
	}
	auth, err := f.authorize(ownerCall(s, root.Credential))
	if err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	if err := f.b.ReportCall(ctx, testWorkload, callReport(s.ID, "op-1", auth.AttemptID, success, success)); err != nil {
		t.Fatalf("ReportCall: %v", err)
	}
	if err := f.b.ReportCall(ctx, testWorkload, callReport(s.ID, "op-1", auth.AttemptID, success, "bogus")); err == nil {
		t.Fatal("a report outside the outcome set passed")
	}
	if err := f.closeSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	identitybroker.WaitRecords(f.b)

	run := identitybroker.ScheduleMark{ScheduleID: testSchedule, GrantRecord: done.Record}
	setupMark := identitybroker.ScheduleMark{ScheduleID: testSchedule, SetupID: setup.SetupID}
	marks := map[string]map[identitybroker.ScheduleMark]int{}
	note := func(typ, session string, m identitybroker.ScheduleMark, outcome identitybroker.DecisionOutcome) {
		// A validation refusal names no session, only the run's mark.
		if session == "" && m == run {
			session = s.ID
		}
		// The fixture's own user session records too; it is not a run's.
		if session != s.ID && session != listing.ID {
			if m != (identitybroker.ScheduleMark{}) {
				t.Errorf("%s record of user session %s marked %+v, want none", typ, session, m)
			}
			return
		}
		if want := map[string]identitybroker.ScheduleMark{s.ID: run, listing.ID: setupMark}[session]; m != want {
			t.Errorf("%s record (%s) of session %s marked %+v, want %+v", typ, outcome, session, m, want)
		}
		if marks[typ] == nil {
			marks[typ] = map[identitybroker.ScheduleMark]int{}
		}
		marks[typ][m]++
	}
	for _, r := range f.rec.Registrations() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.Delegations() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.Decisions() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.IDJAGs() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.Dispatches() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.Outcomes() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.ReportRejections() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	for _, r := range f.rec.Closes() {
		note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
	}
	// Each kind of record was made, accepted and refused, so none passes
	// for want of a record.
	for typ, want := range map[string]map[identitybroker.ScheduleMark]int{
		identitybroker.TypeInstanceRegistered: {setupMark: 1, run: 4},
		identitybroker.TypeDelegation:         {run: 3},
		identitybroker.TypeToolDecision:       {run: 1},
		identitybroker.TypeIDJAG:              {run: 1},
		identitybroker.TypeToolDispatch:       {run: 1},
		identitybroker.TypeToolOutcome:        {run: 1},
		identitybroker.TypeToolReportRejected: {run: 1},
		identitybroker.TypeSessionClose:       {setupMark: 1, run: 1},
	} {
		for m, n := range want {
			if marks[typ][m] != n {
				t.Errorf("%s records marked %+v: %d, want %d", typ, m, marks[typ][m], n)
			}
		}
	}
}
