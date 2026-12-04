package identitybroker_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// setupRecords returns the schedule setup records f's sink accepted, once
// the queued refusals are sent.
func (f *scheduleFixture) setupRecords() []identitybroker.ScheduleSetupRecord {
	f.sink.wait()
	return f.sink.ScheduleSetups()
}

// TestScheduleSetupCompletes: completing a setup narrows the definition's
// ceiling to the servers that listed real tools, records the setup with its
// facts before the grant is stored, the listing's marked as mecak8s reported
// them, and stores the pending grant with that record; the servers left out
// are returned.
func TestScheduleSetupCompletes(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	token := f.token(t, identityharness.Alice)
	setup, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	_, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	// The record is sent before anything is stored (write order).
	var storedWhileRecorded bool
	f.sink.mu.Lock()
	f.sink.refuse = func(rec identitybroker.Record) bool {
		if rec.Header().Type == identitybroker.TypeScheduleSetup {
			stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			storedWhileRecorded = !stored.RefreshToken.IsZero()
		}
		return false
	}
	f.sink.mu.Unlock()

	done, err := f.complete(setup.SetupID, alice, "github", "unrouted")
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	if storedWhileRecorded {
		t.Fatal("the grant was stored before its setup record was accepted")
	}
	if done.ScheduleID != testSchedule || done.Renewal || done.Ceiling.String() != githubOnly.String() ||
		!slices.Equal(done.LeftOut, []string{"calendar"}) || done.Definition != conformance.MainDefinition || !done.Horizon.Equal(setup.Horizon) {
		t.Fatalf("completed = %+v, want github only, calendar left out", done)
	}
	recs := f.setupRecords()
	if len(recs) != 1 {
		t.Fatalf("%d setup records, want 1", len(recs))
	}
	rec := recs[0]
	if rec.AuditID != done.Record || rec.Outcome != identitybroker.OutcomeSuccess || rec.ScheduleID != testSchedule ||
		rec.SetupID != setup.SetupID || rec.Renewal || rec.ReplacedRecord != "" || rec.ReportedOwner != alice ||
		rec.User == nil || *rec.User != pending.User || rec.Definition != conformance.MainDefinition || rec.Digest != testDigest ||
		rec.Ceiling != githubOnly.String() || !slices.Equal(rec.LeftOut, []string{"calendar"}) ||
		!rec.Horizon.Equal(setup.Horizon) || rec.SourceJTI != jti(t, token) {
		t.Fatalf("setup record %+v, want the setup's facts", rec)
	}
	// mecak8s ran the listing the ceiling and tool list follow from.
	if rec.ListingProvenance != identitybroker.ProvenanceReportedByMecak8s {
		t.Fatalf("listing provenance %q, want reported by mecak8s", rec.ListingProvenance)
	}
	if p := rec.Subjects()[identitybroker.SubjectUserID].Provenance; p != identitybroker.ProvenanceVerified {
		t.Fatalf("user provenance %q, want verified", p)
	}
	status := f.schedule(t)
	if status.Pending != nil || status.Grant == nil || status.Grant.Record != rec.AuditID || status.Grant.Ceiling.String() != githubOnly.String() {
		t.Fatalf("schedule = %+v, want the grant stored with its setup record", status)
	}
	if stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule); stored.RefreshToken != pending.RefreshToken {
		t.Fatal("the stored grant is not the setup's")
	}
	// A setup completes once.
	_, err = f.complete(setup.SetupID, alice, "github")
	wantError(t, err, identitybroker.CodeFailedPrecondition, "")
}

// TestScheduleSetupKeepsTheListedTools: completing a setup stores, records,
// and returns the schedule's tool list, the tools each server listed that
// the definition's ceiling allows, other than the gateway's sign-in tool; a
// server that listed only its sign-in tool is left out of the ceiling and the
// list, and one the definition does not grant is dropped.
func TestScheduleSetupKeepsTheListedTools(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	setup := f.mustBegin(t, identityharness.Alice)
	done, err := f.completeTools(setup.SetupID, alice, map[string][]string{
		"github":   {listedTool, "issue_write", identitybroker.GatewaySignInTool},
		"calendar": {identitybroker.GatewaySignInTool}, "unrouted": {"read"},
	})
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	const want = "github=issue_write," + listedTool
	if done.Tools.String() != want || done.Ceiling.String() != githubOnly.String() || !slices.Equal(done.LeftOut, []string{"calendar"}) {
		t.Fatalf("completed = %+v, want github's two tools only, calendar left out", done)
	}
	if recs := f.setupRecords(); recs[len(recs)-1].Tools != want {
		t.Fatalf("setup record tool list %q, want %q", recs[len(recs)-1].Tools, want)
	}
	if s := f.schedule(t); s.Grant == nil || s.Grant.Tools.String() != want {
		t.Fatalf("schedule = %+v, want the tool list stored", s)
	}
	// A client outside the package rebuilds the tool list it was returned.
	if rebuilt := identitybroker.NewToolList(done.Tools.Servers()...); !reflect.DeepEqual(rebuilt, done.Tools) {
		t.Fatalf("NewToolList(%s.Servers()...) = %s, want the same list", done.Tools, rebuilt)
	}
}

// TestScheduleRenewalReplacesTheStoredGrant: a renewal's record names the
// grant record it replaces, and its grant, with the servers connected since,
// replaces the stored one.
func TestScheduleRenewalReplacesTheStoredGrant(t *testing.T) {
	f := newScheduleFixture(t)
	alice := f.owner(identityharness.Alice)
	first := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	old, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	renewal := f.mustBegin(t, identityharness.Alice)
	_, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	done, err := f.complete(renewal.SetupID, alice, "github", "calendar")
	if err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	if !done.Renewal || len(done.LeftOut) != 0 || done.Ceiling.String() != definitionCeiling.String() || done.Record == first.Record {
		t.Fatalf("completed = %+v, want a renewal taking calendar in", done)
	}
	recs := f.setupRecords()
	if rec := recs[len(recs)-1]; !rec.Renewal || rec.ReplacedRecord != first.Record || rec.AuditID != done.Record {
		t.Fatalf("renewal record %+v, want it to name the replaced record %s", rec, first.Record)
	}
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	if stored.RefreshToken != pending.RefreshToken || stored.RefreshToken == old.RefreshToken {
		t.Fatal("the renewal's grant did not replace the stored one")
	}
}

// TestScheduleSetupRecordNotAccepted: a setup or renewal whose record the
// sink does not accept stores nothing, drops the pending grant, and fails as
// a converted open does, so the client refreshes its token; a renewal leaves
// the stored grant in use. The refusal supersedes the record.
func TestScheduleSetupRecordNotAccepted(t *testing.T) {
	check := func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
		t.Helper()
		f.sink.refusingSuccesses(identitybroker.TypeScheduleSetup)
		_, err := f.complete(setup.SetupID, f.owner(identityharness.Alice), "github")
		wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonRecordNotAccepted)
		recs := f.setupRecords()
		refusal := recs[len(recs)-1]
		if refusal.Outcome != identitybroker.OutcomeError || refusal.Reason != identitybroker.ReasonRecordNotAccepted ||
			refusal.Supersedes == "" || refusal.SetupID != setup.SetupID || refusal.User != nil || refusal.Ceiling != "" || refusal.Tools != "" || refusal.ListingProvenance != "" {
			t.Fatalf("refusal %+v, want one superseding the setup record and storing nothing", refusal)
		}
		if s := f.schedule(t); s.Pending != nil {
			t.Fatalf("schedule = %+v, want the pending setup dropped", s)
		}
	}
	t.Run("setup", func(t *testing.T) {
		f := newScheduleFixture(t)
		check(t, f, f.mustBegin(t, identityharness.Alice))
		wantNothingHeld(t, f.openFixture)
		// A setup with a fresh token succeeds once the sink recovers.
		f.sink.refusing("")
		f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	})
	t.Run("renewal", func(t *testing.T) {
		f := newScheduleFixture(t)
		first := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
		check(t, f, f.mustBegin(t, identityharness.Alice))
		if again, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule); again != stored {
			t.Fatal("a failed renewal changed the stored grant")
		}
		if s := f.schedule(t); s.Grant == nil || s.Grant.Record != first.Record {
			t.Fatalf("schedule = %+v, want the first grant still stored", s)
		}
	})
}

// TestScheduleSetupCompletionRefusals: a completion by another owner, of a
// setup not pending, or of a deleted schedule changes nothing, and each
// refusal is recorded.
func TestScheduleSetupCompletionRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, f *scheduleFixture)
		owner   string
		setupID string
		code    identitybroker.Code
		reason  identitybroker.Reason
	}{
		"another owner": {owner: identityharness.Bob, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonSessionOwned},
		"another setup": {owner: identityharness.Alice, setupID: "su_unknown", code: identitybroker.CodeFailedPrecondition},
		"a cancelled setup": {
			prepare: func(t *testing.T, f *scheduleFixture) {
				if err := f.b.CancelScheduleSetup(context.Background(), testWorkload, identitybroker.CancelScheduleSetupRequest{
					ScheduleID: testSchedule, SetupID: f.schedule(t).Pending.SetupID,
				}); err != nil {
					t.Fatalf("CancelScheduleSetup: %v", err)
				}
			},
			owner: identityharness.Alice, code: identitybroker.CodeFailedPrecondition,
		},
		"a deleted schedule": {
			prepare: func(t *testing.T, f *scheduleFixture) { f.revoke(t, true) }, owner: identityharness.Alice,
			code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonScheduleEnded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			setup := f.mustBegin(t, identityharness.Alice)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			id := setup.SetupID
			if tc.setupID != "" {
				id = tc.setupID
			}
			_, err := f.complete(id, f.owner(tc.owner), "github")
			wantError(t, err, tc.code, tc.reason)
			if s := f.schedule(t); s.Grant != nil {
				t.Fatalf("schedule = %+v, want no grant stored", s)
			}
			recs := f.setupRecords()
			if len(recs) != 1 || recs[0].Code != tc.code || recs[0].Reason != tc.reason || recs[0].ScheduleID != testSchedule || recs[0].User != nil {
				t.Fatalf("setup records %+v, want the refusal", recs)
			}
		})
	}
}

// TestScheduleSetupEndedDuringCompletion: a setup cancelled, or a schedule
// deleted, while the setup's record is sent stores nothing, and the
// completion is refused with a refusal superseding that record.
func TestScheduleSetupEndedDuringCompletion(t *testing.T) {
	for name, tc := range map[string]struct {
		end    func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup)
		reason identitybroker.Reason
	}{
		"cancelled": {end: func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			if err := f.b.CancelScheduleSetup(context.Background(), testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: setup.SetupID}); err != nil {
				t.Fatalf("CancelScheduleSetup: %v", err)
			}
		}},
		"deleted": {end: func(t *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) { f.revoke(t, true) }, reason: identitybroker.ReasonScheduleEnded},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			setup := f.mustBegin(t, identityharness.Alice)
			var ended sync.Once
			f.sink.mu.Lock()
			f.sink.refuse = func(rec identitybroker.Record) bool {
				if h := rec.Header(); h.Type == identitybroker.TypeScheduleSetup && h.Outcome == identitybroker.OutcomeSuccess {
					// The completion is sending its record.
					ended.Do(func() { tc.end(t, f, setup) })
				}
				return false
			}
			f.sink.mu.Unlock()

			_, err := f.complete(setup.SetupID, f.owner(identityharness.Alice), "github")
			wantError(t, err, identitybroker.CodeFailedPrecondition, tc.reason)
			if s := f.schedule(t); s.Grant != nil || s.Pending != nil {
				t.Fatalf("schedule = %+v, want nothing stored", s)
			}
			recs := f.setupRecords()
			if len(recs) != 2 {
				t.Fatalf("%d setup records, want the completion and its refusal", len(recs))
			}
			success, refusal := recs[0], recs[1]
			if success.Outcome != identitybroker.OutcomeSuccess || refusal.Supersedes != success.AuditID ||
				refusal.Outcome == identitybroker.OutcomeSuccess || refusal.Reason != tc.reason || refusal.User != nil || refusal.Ceiling != "" || refusal.Tools != "" || refusal.ListingProvenance != "" {
				t.Fatalf("records %+v then %+v, want the completion superseded by its refusal", success, refusal)
			}
		})
	}
}

// TestScheduleSetupBeginRefusalIsRecorded: a begin the broker refuses is
// recorded as a setup refused, naming the token's jti, read unverified.
func TestScheduleSetupBeginRefusalIsRecorded(t *testing.T) {
	f := newScheduleFixture(t)
	token := f.token(t, identityharness.Alice)
	_, err := f.beginWith(f.owner(identityharness.Bob), token, f.clock.Now().Add(time.Hour))
	wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonOwnerMismatch, token)
	recs := f.setupRecords()
	if len(recs) != 1 || recs[0].Outcome != identitybroker.OutcomeDenied || recs[0].Reason != identitybroker.ReasonOwnerMismatch ||
		recs[0].SourceJTI != jti(t, token) || recs[0].ReportedOwner != f.owner(identityharness.Bob) || recs[0].User != nil || recs[0].SetupID != "" {
		t.Fatalf("setup records %+v, want the refused begin", recs)
	}
}

// TestRevokeScheduleIsRecorded: a revocation records the grant record and
// pending setup it dropped, whether the schedule was deleted, and its cause:
// a deletion, or the owner's revocation.
func TestRevokeScheduleIsRecorded(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		t.Run(fmt.Sprintf("deleted=%t", deleted), func(t *testing.T) {
			f := newScheduleFixture(t)
			done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
			renewal := f.mustBegin(t, identityharness.Alice)
			stored, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			f.revoke(t, deleted)
			f.sink.wait()
			revs := f.sink.ScheduleRevocations()
			if len(revs) != 1 {
				t.Fatalf("%d revocation records, want 1", len(revs))
			}
			cause := identitybroker.ScheduleRevokeOwnerRevoked
			if deleted {
				cause = identitybroker.ScheduleRevokeDeleted
			}
			rec := revs[0]
			if rec.Outcome != identitybroker.OutcomeSuccess || rec.ScheduleID != testSchedule || rec.Deleted() != deleted || rec.Cause != cause ||
				rec.Owner != f.owner(identityharness.Alice) || rec.GrantRecord != done.Record || rec.SourceJTI == "" || rec.SourceJTI != stored.SourceJTI ||
				rec.PendingSetup != renewal.SetupID || rec.PendingSourceJTI != pending.SourceJTI {
				t.Fatalf("revocation record %+v, want the end (%s) of the stored grant %s and the pending renewal", rec, cause, done.Record)
			}
			if p := rec.Subjects()[identitybroker.SubjectOwnerID].Provenance; p != identitybroker.ProvenanceFromRecord(done.Record) {
				t.Fatalf("owner provenance %q, want the grant record", p)
			}
		})
	}
}

// TestRevokingADeletedScheduleRecordsTheDeletion: a revocation without a
// deletion of a schedule already deleted leaves it deleted, and its record
// names that end, not an owner's revocation.
func TestRevokingADeletedScheduleRecordsTheDeletion(t *testing.T) {
	f := newScheduleFixture(t)
	f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	f.revoke(t, true)
	f.revoke(t, false)
	f.sink.wait()
	revs := f.sink.ScheduleRevocations()
	if len(revs) != 2 || revs[1].Cause != identitybroker.ScheduleRevokeDeleted || !revs[1].Deleted() {
		t.Fatalf("revocation records %+v, want the second to name the deletion still in force", revs)
	}
	_, err := openRun(f.b, testSchedule, f.owner(identityharness.Alice))
	wantScheduleEnd(t, err, identitybroker.ScheduleEndDeleted)
}

// TestADeletionAfterARevocationNamesTheGrant: the server revokes a
// schedule before deleting it, so the deletion finds no grant left. Its
// record still names the grant the revocation dropped, whose authority the
// deletion ends, and that revocation; a second revocation without a
// deletion, or a second deletion, names neither, and a setup in between
// forgets the dropped grant.
func TestADeletionAfterARevocationNamesTheGrant(t *testing.T) {
	t.Run("revoke then delete", func(t *testing.T) {
		f := newScheduleFixture(t)
		done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.revoke(t, false)
		f.revoke(t, false)
		f.revoke(t, true)
		f.revoke(t, true)
		f.sink.wait()
		revs := f.sink.ScheduleRevocations()
		if len(revs) != 4 {
			t.Fatalf("%d revocation records, want 4", len(revs))
		}
		first, again, deleted := revs[0], revs[1], revs[2]
		if repeat := revs[3]; repeat.GrantRecord != "" || repeat.RevokeRecord != "" {
			t.Fatalf("a repeated deletion %+v, want no grant named: the first deletion ended it", repeat)
		}
		if first.Cause != identitybroker.ScheduleRevokeOwnerRevoked || first.GrantRecord != done.Record || first.RevokeRecord != "" {
			t.Fatalf("revocation %+v, want the owner's, dropping %s", first, done.Record)
		}
		if again.GrantRecord != "" || again.RevokeRecord != "" {
			t.Fatalf("second revocation %+v, want no grant named", again)
		}
		if deleted.Cause != identitybroker.ScheduleRevokeDeleted || deleted.GrantRecord != done.Record || deleted.RevokeRecord != first.AuditID ||
			deleted.SourceJTI == "" || deleted.SourceJTI != first.SourceJTI || deleted.User != first.User {
			t.Fatalf("deletion %+v, want it to name %s and the revocation %s that dropped it", deleted, done.Record, first.AuditID)
		}
		if p := deleted.Subjects()[identitybroker.SubjectUserID].Provenance; p != identitybroker.ProvenanceFromRecord(done.Record) {
			t.Fatalf("deletion user provenance %q, want the grant record", p)
		}
	})
	t.Run("revoke, set up again, revoke, delete", func(t *testing.T) {
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.revoke(t, false)
		again := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.revoke(t, false)
		f.revoke(t, true)
		f.sink.wait()
		revs := f.sink.ScheduleRevocations()
		if deleted := revs[len(revs)-1]; deleted.GrantRecord != again.Record || deleted.RevokeRecord != revs[len(revs)-2].AuditID {
			t.Fatalf("deletion %+v, want the second grant %s and the revocation before it", deleted, again.Record)
		}
	})
	t.Run("set up again, then delete", func(t *testing.T) {
		f := newScheduleFixture(t)
		f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.revoke(t, false)
		again := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.revoke(t, true)
		f.sink.wait()
		revs := f.sink.ScheduleRevocations()
		if deleted := revs[len(revs)-1]; deleted.GrantRecord != again.Record || deleted.RevokeRecord != "" {
			t.Fatalf("deletion %+v, want the stored grant %s, with no earlier revocation named", deleted, again.Record)
		}
	})
}

// TestDroppedSetupIsRecorded: a pending setup cancelled, or replaced by a new
// begin, already converted the owner's token at AS-1, so its drop is
// recorded, naming the setup and the converted token's jti, and leaving the
// stored grant out of it. Cancelling a setup no longer pending records
// nothing more.
func TestDroppedSetupIsRecorded(t *testing.T) {
	cancel := func(t *testing.T, f *scheduleFixture, id string) {
		t.Helper()
		if err := f.b.CancelScheduleSetup(context.Background(), testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: id}); err != nil {
			t.Fatalf("CancelScheduleSetup: %v", err)
		}
	}
	for name, tc := range map[string]struct {
		drop  func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup)
		cause identitybroker.ScheduleRevokeCause
	}{
		"cancelled": {func(t *testing.T, f *scheduleFixture, setup identitybroker.ScheduleSetup) {
			cancel(t, f, setup.SetupID)
		}, identitybroker.ScheduleRevokeSetupCancelled},
		"replaced": {func(t *testing.T, f *scheduleFixture, _ identitybroker.ScheduleSetup) {
			f.mustBegin(t, identityharness.Alice)
		}, identitybroker.ScheduleRevokeSetupReplaced},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScheduleFixture(t)
			f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
			renewal := f.mustBegin(t, identityharness.Alice)
			_, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			tc.drop(t, f, renewal)
			cancel(t, f, renewal.SetupID)
			f.sink.wait()
			revs := f.sink.ScheduleRevocations()
			if len(revs) != 1 {
				t.Fatalf("%d revocation records, want 1", len(revs))
			}
			rec := revs[0]
			if rec.Outcome != identitybroker.OutcomeSuccess || rec.ScheduleID != testSchedule || rec.Deleted() || rec.Cause != tc.cause || rec.Owner != f.owner(identityharness.Alice) ||
				rec.GrantRecord != "" || rec.PendingSetup != renewal.SetupID || rec.PendingSourceJTI == "" || rec.PendingSourceJTI != pending.SourceJTI {
				t.Fatalf("record %+v, want the drop of pending setup %s alone", rec, renewal.SetupID)
			}
			if s := f.schedule(t); s.Grant == nil {
				t.Fatalf("schedule = %+v, want the stored grant kept", s)
			}
		})
	}
}

// TestRevokeScheduleWithoutAGrantRecord: a revocation of a schedule with
// only a setup pending has no grant record to cite, so its owner is marked
// as mecak8s reported it when the setup began, never verified, and the
// user's own keys are unavailable; with nothing held, the owner is
// unavailable too.
func TestRevokeScheduleWithoutAGrantRecord(t *testing.T) {
	f := newScheduleFixture(t)
	f.mustBegin(t, identityharness.Alice)
	f.revoke(t, true)
	f.sink.wait()
	revs := f.sink.ScheduleRevocations()
	subjects := revs[len(revs)-1].Subjects()
	if o := subjects[identitybroker.SubjectOwnerID]; o.Value != f.owner(identityharness.Alice).Subject || o.Provenance != identitybroker.ProvenanceReportedByMecak8s {
		t.Fatalf("owner %+v, want Alice as mecak8s reported her", o)
	}
	if u := subjects[identitybroker.SubjectUserID]; u.Provenance != identitybroker.ProvenanceUnavailable {
		t.Fatalf("user %+v, want it unavailable", u)
	}

	if err := f.b.RevokeSchedule(context.Background(), testWorkload, identitybroker.RevokeScheduleRequest{ScheduleID: "sch-never"}); err != nil {
		t.Fatalf("RevokeSchedule: %v", err)
	}
	f.sink.wait()
	revs = f.sink.ScheduleRevocations()
	if o := revs[len(revs)-1].Subjects()[identitybroker.SubjectOwnerID]; o.Provenance != identitybroker.ProvenanceUnavailable {
		t.Fatalf("owner %+v, want it unavailable", o)
	}
}
