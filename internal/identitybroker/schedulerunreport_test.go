package identitybroker_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// runReports returns the scheduled-run report records, once the broker has
// sent the queued ones.
func (s *sink) runReports() []identitybroker.ScheduleRunReportRecord {
	s.wait()
	return s.ScheduleRunReports()
}

// TestScheduledRunReportsAreRecordedWithTheRun: a run's lapse, with the
// server that lapsed and where the run found it, and the tools its listing
// lacked are recorded in the run's trail as mecak8s reported them: each
// record names the run's session and its open, is marked with the schedule
// and the grant record the run opened from, and takes the owner and user
// from that grant record. A closed run still takes a report.
func TestScheduledRunReportsAreRecordedWithTheRun(t *testing.T) {
	f := newScheduleFixture(t)
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	done := f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	s, err := openRun(f.b, testSchedule, alice)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	opens := f.sink.Opens()
	openRecord := opens[len(opens)-1].AuditID

	reports := []identitybroker.ReportScheduleRunRequest{
		{SessionID: s.ID, Stage: identitybroker.ScheduleRunListing, MissingTools: []string{"github." + listedTool}},
		{SessionID: s.ID, Stage: identitybroker.ScheduleRunListing, LapsedServer: "github"},
		{SessionID: s.ID, Stage: identitybroker.ScheduleRunCall, LapsedServer: "github"},
	}
	for i, req := range reports {
		if i == len(reports)-1 {
			// The run ended as the call found the lapse.
			if err := f.b.CloseSession(ctx, testWorkload, identitybroker.CloseSessionRequest{SessionID: s.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
				t.Fatalf("CloseSession: %v", err)
			}
		}
		if err := f.b.ReportScheduleRun(ctx, testWorkload, req); err != nil {
			t.Fatalf("ReportScheduleRun(%+v): %v", req, err)
		}
	}
	recs := f.sink.runReports()
	if len(recs) != len(reports) {
		t.Fatalf("%d report records, want %d", len(recs), len(reports))
	}
	for i, rec := range recs {
		want := reports[i]
		if rec.Outcome != identitybroker.OutcomeSuccess || rec.Workload != testWorkload ||
			rec.SessionID != s.ID || rec.HostSessionID != runHost || rec.SessionRecord != openRecord ||
			rec.ScheduleMark != (identitybroker.ScheduleMark{ScheduleID: testSchedule, GrantRecord: done.Record}) ||
			rec.Owner != alice || rec.UserRecord != done.Record || rec.User != stored.User ||
			rec.Stage != want.Stage || rec.LapsedServer != want.LapsedServer || !slices.Equal(rec.MissingTools, want.MissingTools) ||
			rec.ReportProvenance != identitybroker.ProvenanceReportedByMecak8s {
			t.Errorf("report %d recorded %+v, want %+v of the run's session, marked with its grant record", i, rec, want)
		}
		subjects := rec.Subjects()
		if p := subjects[identitybroker.SubjectUserID].Provenance; p != identitybroker.ProvenanceFromRecord(done.Record) {
			t.Errorf("report %d user provenance %q, want the grant record, never a fresh sign-in", i, p)
		}
	}
}

// TestScheduledRunReportsAreChecked: a report the broker cannot tie to a run
// opened from its schedule's grant, or that names a server or tool the
// schedule's tool list does not, is refused and recorded as refused; a
// refusal names the session and its mark only when the session is the
// workload's.
func TestScheduledRunReportsAreChecked(t *testing.T) {
	f := newScheduleFixture(t)
	ctx := context.Background()
	alice := f.owner(identityharness.Alice)
	done := f.setUp(t, identityharness.Alice, time.Now().Add(time.Hour))
	s, err := openRun(f.b, testSchedule, alice)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	// A run of a schedule never set up opens without a grant: it lists and
	// calls nothing, so it has nothing to report.
	noGrant, err := f.b.OpenSession(ctx, testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: "hostRun58", Incarnation: incarnationOf("hostRun58"), Owner: alice, ScheduleID: "sch-other", Digest: testDigest,
	})
	if err != nil || noGrant.HoldsRefreshToken {
		t.Fatalf("OpenSession without a grant = %+v, %v", noGrant, err)
	}
	intruder := identitybroker.Workload{Name: "system:serviceaccount:other:intruder"}
	marked := identitybroker.ScheduleMark{ScheduleID: testSchedule, GrantRecord: done.Record}
	for name, tc := range map[string]struct {
		workload identitybroker.Workload
		req      identitybroker.ReportScheduleRunRequest
		code     identitybroker.Code
		reason   identitybroker.Reason
		// session and mark are what the refusal names.
		session string
		mark    identitybroker.ScheduleMark
	}{
		"both a lapse and missing tools": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: identitybroker.ScheduleRunListing, LapsedServer: "github", MissingTools: []string{"github." + listedTool}},
			code: identitybroker.CodeInvalidArgument, session: s.ID, mark: marked,
		},
		"missing tools found on a call": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: identitybroker.ScheduleRunCall, MissingTools: []string{"github." + listedTool}},
			code: identitybroker.CodeInvalidArgument, session: s.ID, mark: marked,
		},
		"an unknown stage": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: "setup", LapsedServer: "github"},
			code: identitybroker.CodeInvalidArgument, session: s.ID, mark: marked,
		},
		"a server off the tool list": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: identitybroker.ScheduleRunCall, LapsedServer: "calendar"},
			code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonDenied, session: s.ID, mark: marked,
		},
		"a tool off the tool list": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: identitybroker.ScheduleRunListing, MissingTools: []string{"github." + listedTool, "github.delete_repo"}},
			code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonDenied, session: s.ID, mark: marked,
		},
		"a run without a grant": {
			workload: testWorkload, req: identitybroker.ReportScheduleRunRequest{SessionID: noGrant.ID, Stage: identitybroker.ScheduleRunCall, LapsedServer: "github"},
			code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonDenied, session: noGrant.ID,
			mark: identitybroker.ScheduleMark{ScheduleID: "sch-other"},
		},
		"another workload's report": {
			workload: intruder, req: identitybroker.ReportScheduleRunRequest{SessionID: s.ID, Stage: identitybroker.ScheduleRunCall, LapsedServer: "github"},
			code: identitybroker.CodePermissionDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(f.sink.runReports())
			err := f.b.ReportScheduleRun(ctx, tc.workload, tc.req)
			wantError(t, err, tc.code, tc.reason)
			recs := f.sink.runReports()
			if len(recs) != before+1 {
				t.Fatalf("%d report records after the refusal, want %d", len(recs), before+1)
			}
			rec := recs[len(recs)-1]
			if rec.Outcome == identitybroker.OutcomeSuccess || rec.Code != tc.code || rec.Workload != tc.workload ||
				rec.SessionID != tc.session || rec.ScheduleMark != tc.mark {
				t.Errorf("refusal recorded %+v, want code %s naming session %q marked %+v", rec, tc.code, tc.session, tc.mark)
			}
		})
	}
}
