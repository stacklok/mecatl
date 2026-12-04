package identitybroker_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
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

// TestScheduleHorizonIsRecordedByTheScheduleCallAfterIt: each call on the
// schedule records a horizon passed before it first, so a revocation,
// deletion, or renewal that would replace or drop the grant does not lose its
// end; a revocation names the grant it dropped after the end.
func TestScheduleHorizonIsRecordedByTheScheduleCallAfterIt(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		// renew begins a renewal before the horizon, for call to act on.
		renew bool
		call  func(t *testing.T, f *scheduleFixture, renewal string)
		// cause is the revocation's, if call revokes.
		cause identitybroker.ScheduleRevokeCause
	}{
		"a revocation": {call: func(t *testing.T, f *scheduleFixture, _ string) { f.revoke(t, false) }, cause: identitybroker.ScheduleRevokeOwnerRevoked},
		"a deletion":   {call: func(t *testing.T, f *scheduleFixture, _ string) { f.revoke(t, true) }, cause: identitybroker.ScheduleRevokeDeleted},
		"a renewal's begin": {call: func(t *testing.T, f *scheduleFixture, _ string) {
			if _, err := f.begin(t, identityharness.Alice, f.clock.Now().Add(time.Hour)); err != nil {
				t.Fatalf("BeginScheduleSetup: %v", err)
			}
		}},
		"a renewal's completion": {renew: true, call: func(t *testing.T, f *scheduleFixture, renewal string) {
			if _, err := f.complete(renewal, f.owner(identityharness.Alice), "github"); err != nil {
				t.Fatalf("CompleteScheduleSetup: %v", err)
			}
		}},
		"a renewal's cancel": {renew: true, call: func(t *testing.T, f *scheduleFixture, renewal string) {
			if err := f.b.CancelScheduleSetup(ctx, testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: renewal}); err != nil {
				t.Fatalf("CancelScheduleSetup: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(5*time.Minute))
			stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			var renewal string
			if tc.renew {
				renewal = f.mustBegin(t, identityharness.Alice).SetupID
			}
			f.clock.Set(stored.Horizon.Add(-identitybroker.ClockSkew))
			tc.call(t, f, renewal)
			recs := f.sink.expirations()
			if len(recs) != 1 || recs[0].GrantRecord != done.Record {
				t.Fatalf("expiry records %+v, want the end of %s", recs, done.Record)
			}
			if tc.cause == "" {
				return
			}
			revs := f.sink.ScheduleRevocations()
			rev := revs[len(revs)-1]
			if rev.Cause != tc.cause || rev.GrantRecord != done.Record {
				t.Fatalf("revocation %+v, want %q dropping %s", rev, tc.cause, done.Record)
			}
			sent := f.sink.sentOrder()
			if i, j := slices.Index(sent, recs[0].AuditID), slices.Index(sent, rev.AuditID); i < 0 || j < 0 || i > j {
				t.Fatalf("records sent %v, want the expiry %s before the revocation %s", sent, recs[0].AuditID, rev.AuditID)
			}
		})
	}
}

// TestADroppedHorizonRecordIsQueuedAgain: a grant's expiry record that a
// full queue drops is reported as a delivery failure, and the grant is not
// marked recorded, so the next sweep after the queue drains records it;
// later sweeps then record nothing more.
func TestADroppedHorizonRecordIsQueuedAgain(t *testing.T) {
	f := newScheduleFixture(t)
	done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	stalled, release := make(chan struct{}), make(chan struct{})
	var stall sync.Once
	f.sink.mu.Lock()
	f.sink.refuse = func(rec identitybroker.Record) bool {
		// The first denied call's refusal holds the drainer, so the others
		// wait queued.
		if rec.Header().Type == identitybroker.TypeToolDecision {
			stall.Do(func() { close(stalled); <-release })
		}
		return false
	}
	f.sink.mu.Unlock()
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	denied := func(i int) identitybroker.Record {
		return &identitybroker.DecisionRecord{RecordHeader: identitybroker.RecordHeader{
			AuditID: fmt.Sprintf("rec_denied_%04d", i), Type: identitybroker.TypeToolDecision, Outcome: identitybroker.OutcomeDenied,
		}}
	}
	identitybroker.QueueRecords(f.b, denied(0))
	receive(t, stalled)
	for i := range identitybroker.MaxQueuedRecords - identitybroker.CloseReserve {
		identitybroker.QueueRecords(f.b, denied(i+1))
	}

	f.clock.Set(stored.Horizon)
	f.findSchedule(t, testSchedule)
	f.sink.mu.Lock()
	var dropped []identitybroker.DeliveryFailure
	for _, failure := range f.sink.failures {
		if failure.Type == identitybroker.TypeScheduleExpired {
			dropped = append(dropped, failure)
		}
	}
	f.sink.mu.Unlock()
	if len(dropped) != 1 {
		t.Fatalf("expiry delivery failures %+v, want the one the full queue dropped", dropped)
	}

	close(release)
	released = true
	if recs := f.sink.expirations(); len(recs) != 0 {
		t.Fatalf("expiry records %+v before the next sweep, want none", recs)
	}
	f.findSchedule(t, testSchedule)
	f.findSchedule(t, testSchedule)
	recs := f.sink.expirations()
	if len(recs) != 1 || recs[0].GrantRecord != done.Record || recs[0].AuditID == dropped[0].AuditID {
		t.Fatalf("expiry records %+v, want one, queued again for %s under a new AuditID", recs, done.Record)
	}
}

// TestARenewalRecordsTheHorizonItsGrantReachedMeanwhile: a renewal's
// completion sweeps before it sends its record, and the grant it replaces
// may reach its horizon while the record is sent; that grant is no longer
// stored at the next sweep, so the completion records its end itself, once.
func TestARenewalRecordsTheHorizonItsGrantReachedMeanwhile(t *testing.T) {
	f := newScheduleFixture(t)
	done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(5*time.Minute))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	renewal := f.mustBegin(t, identityharness.Alice)
	f.sink.mu.Lock()
	f.sink.refuse = func(rec identitybroker.Record) bool {
		// The renewal's record takes until past the old grant's horizon.
		if r, ok := rec.(*identitybroker.ScheduleSetupRecord); ok && r.Renewal {
			f.clock.Set(stored.Horizon)
		}
		return false
	}
	f.sink.mu.Unlock()
	if _, err := f.complete(renewal.SetupID, f.owner(identityharness.Alice), "github"); err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	f.findSchedule(t, testSchedule)
	recs := f.sink.expirations()
	if len(recs) != 1 || recs[0].GrantRecord != done.Record || !recs[0].Horizon.Equal(stored.Horizon) {
		t.Fatalf("expiry records %+v, want one for the replaced grant %s", recs, done.Record)
	}
}

// TestScheduleHorizonIsRecordedOnceByConcurrentSweeps: calls racing past a
// horizon record it once between them.
func TestScheduleHorizonIsRecordedOnceByConcurrentSweeps(t *testing.T) {
	f := newScheduleFixture(t)
	f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	f.clock.Set(stored.Horizon)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = f.b.FindSchedule(context.Background(), testWorkload, identitybroker.FindScheduleRequest{ScheduleID: testSchedule})
			_, _ = openRun(f.b, testSchedule, f.owner(identityharness.Alice))
		})
	}
	wg.Wait()
	if recs := f.sink.expirations(); len(recs) != 1 {
		t.Fatalf("%d expiry records from racing sweeps, want 1", len(recs))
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
	// And a report cancelled while it waits for the session's report lock.
	release := identitybroker.HoldReportLock(f.b, s.ID)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cancelledDelegation := delegation
	cancelledDelegation.DelegationID = "D2"
	err = f.b.ReportDelegation(cancelled, testWorkload, cancelledDelegation)
	release()
	if err == nil {
		t.Fatal("a delegation report cancelled waiting for its lock passed")
	}
	auth, err := f.authorize(ownerCall(s, root.Credential))
	if err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	invalidCall := ownerCall(s, root.Credential)
	invalidCall.ArgumentsSHA256 = "not-a-digest"
	if _, err := f.authorize(invalidCall); err == nil {
		t.Fatal("an invalid call authorization passed")
	}
	if err := f.b.ReportCall(ctx, testWorkload, callReport(s.ID, "op-1", auth.AttemptID, success, success)); err != nil {
		t.Fatalf("ReportCall: %v", err)
	}
	if err := f.b.ReportCall(ctx, testWorkload, callReport(s.ID, "op-1", auth.AttemptID, success, "bogus")); err == nil {
		t.Fatal("a report outside the outcome set passed")
	}
	// Another workload's refusals naming the run's session take nothing of
	// it.
	intruder := identitybroker.Workload{Name: "system:serviceaccount:other:intruder"}
	if _, err := f.b.RegisterAgent(ctx, intruder, invalidRegistration); err == nil {
		t.Fatal("another workload's invalid registration passed")
	}
	if err := f.b.ReportDelegation(ctx, intruder, invalidDelegation); err == nil {
		t.Fatal("another workload's invalid delegation report passed")
	}
	if _, err := f.b.AuthorizeCall(ctx, intruder, invalidCall); err == nil {
		t.Fatal("another workload's invalid call authorization passed")
	}
	if err := f.b.ReportCall(ctx, intruder, callReport(s.ID, "op-1", auth.AttemptID, success, "bogus")); err == nil {
		t.Fatal("another workload's invalid report passed")
	}
	if err := f.closeSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	identitybroker.WaitRecords(f.b)

	run := identitybroker.ScheduleMark{ScheduleID: testSchedule, GrantRecord: done.Record}
	setupMark := identitybroker.ScheduleMark{ScheduleID: testSchedule, SetupID: setup.SetupID}
	marks := map[string]map[identitybroker.ScheduleMark]int{}
	intruded := 0
	// foreign checks a record of intruder's, which must be unmarked.
	foreign := func(w identitybroker.Workload, typ string, m identitybroker.ScheduleMark) bool {
		if w != intruder {
			return false
		}
		intruded++
		if m != (identitybroker.ScheduleMark{}) {
			t.Errorf("another workload's %s record marked %+v, want none", typ, m)
		}
		return true
	}
	note := func(typ, session string, m identitybroker.ScheduleMark, outcome identitybroker.DecisionOutcome) {
		// A marked record names its session, a validation refusal's too:
		// the broker knows the session, so it is no longer unvalidated.
		if session == "" && m != (identitybroker.ScheduleMark{}) {
			t.Errorf("%s record (%s) marked %+v names no session", typ, outcome, m)
			return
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
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.Delegations() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.Decisions() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.IDJAGs() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.Dispatches() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.Outcomes() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.ReportRejections() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	for _, r := range f.rec.Closes() {
		if !foreign(r.Workload, r.Header().Type, r.ScheduleMark) {
			note(r.Header().Type, r.SessionID, r.ScheduleMark, r.Outcome)
		}
	}
	if intruded != 4 {
		t.Errorf("%d records of another workload's refusals, want 4", intruded)
	}
	// Each kind of record was made, accepted and refused, so none passes
	// for want of a record.
	for typ, want := range map[string]map[identitybroker.ScheduleMark]int{
		identitybroker.TypeInstanceRegistered: {setupMark: 1, run: 4},
		identitybroker.TypeDelegation:         {run: 4},
		identitybroker.TypeToolDecision:       {run: 2},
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
