package auditsink_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/toolhive-core/audit"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

var (
	at     = time.Date(2026, 11, 28, 9, 30, 0, 123, time.FixedZone("CET", 3600))
	origin = auditsink.Origin{Replica: "mecak8s-0", Deployment: "https://broker.example.com", TrustDomain: "agents.example.com"}
	owner  = ib.Owner{Issuer: "https://idp.example.com", Subject: "alice-204"}
	user   = ib.User{Owner: owner, Issuer: "https://as1.example.com", Subject: "u-alice-91", ClientID: "mecatui"}
	wl     = ib.Workload{Name: "system:serviceaccount:mecatl:mecak8s", Verified: true, Issuer: "https://kubernetes.default.svc"}
	agent  = ib.AgentRef{Subject: "spiffe://agents.example.com/agent/ag_7hq2x9"}
	parent = ib.AgentRef{Subject: "spiffe://agents.example.com/agent/ag_main01"}
)

// samples returns one record of each type, every field set.
func samples() []ib.Record {
	h := func(typ string) ib.RecordHeader {
		return ib.RecordHeader{AuditID: "rec_" + typ, Type: typ, At: at, Outcome: ib.OutcomeSuccess}
	}
	return []ib.Record{
		&ib.SessionOpenRecord{
			RecordHeader: h(ib.TypeSessionOpen), Workload: wl, HostSessionID: "A42", Incarnation: "inc-1",
			ReportedOwner: owner, SessionID: "bs_1", NewSession: true, Kind: ib.OpenConverted, TokenPresented: true,
			SourceJTI: "jti-src", User: &user, HardExpiry: at.Add(8 * time.Hour),
			Replaced: &ib.ReplacedGrant{OpenRecord: "rec_old", SourceJTI: "jti-old"},
		},
		&ib.SessionCloseRecord{
			RecordHeader: h(ib.TypeSessionClose), SessionID: "bs_1", HostSessionID: "A42", ScheduleMark: runMark, Workload: wl, Owner: owner,
			ClosingReason: ib.ReasonSessionClosed, Cause: ib.CloseRequested, SessionRecord: "rec_open", UserRecord: "rec_open", User: user,
		},
		&ib.RegistrationRecord{
			RecordHeader: h(ib.TypeInstanceRegistered), Workload: wl, SessionID: "bs_1", ScheduleMark: runMark, SessionRecord: "rec_open",
			HostSessionID: "A42-child", Owner: owner, Incarnation: "inc-2",
			Definition: ib.DefinitionRef{Source: "global", Name: "reviewer", Revision: "r1"},
			Agent:      agent, AgentID: "ag_7hq2x9", New: true, Parent: parent, ParentHostSessionID: "A42", ParentRecord: "rec_reg_main",
			CredentialExpiresAt: at.Add(time.Hour), UserRecord: "rec_open", User: user, LineageProvenance: ib.ProvenanceReportedByMecak8s,
		},
		&ib.DelegationRecord{
			RecordHeader: h(ib.TypeDelegation), Workload: wl, SessionID: "bs_1", ScheduleMark: runMark, DelegationID: "D42",
			DelegatingRun: "R41", DelegatingAgent: parent, DelegatingAgentID: "ag_main01", DelegatingInstance: "inc-1",
			DelegatingRecord: "rec_reg_main", ParentDelegationRecord: "rec_del_parent",
			ReceivingRun: "R42", ReceivingAgent: agent, ReceivingAgentID: "ag_7hq2x9", ReceivingRecord: "rec_reg",
			RunOwner: owner, UserRecord: "rec_open", User: user, Owner: owner, LineageProvenance: ib.ProvenanceReportedByMecak8s,
		},
		&ib.IDJAGRecord{
			RecordHeader: h(ib.TypeIDJAG), SessionID: "bs_1", ScheduleMark: setupMark, Workload: wl, Agent: agent, AgentID: "ag_7hq2x9",
			RunID: "R42", DelegationID: "D42", RunOwner: owner, Owner: owner, UserRecord: "rec_open", User: user,
			AgentInstance: "inc-2", RegistrationRecord: "rec_reg", DelegationRecord: "rec_del",
			OperationID: "op-pr42-001", AttemptID: "att-1", IDJAG: ib.CredentialRef{Issuer: "https://as1.example.com", ID: "jag-pr42-001"},
			ExpiresAt: at.Add(time.Minute),
		},
		decision(),
		dispatch(),
		&ib.OutcomeRecord{
			RecordHeader: h(ib.TypeToolOutcome), CallReport: report(), LateResult: true, Follows: "rec_unknown",
		},
		&ib.ReportRejectedRecord{
			RecordHeader: ib.RecordHeader{
				AuditID: "rec_" + ib.TypeToolReportRejected, Type: ib.TypeToolReportRejected, At: at,
				Outcome: ib.OutcomeDenied, Code: ib.CodeInvalidArgument,
			},
			CallReport: ib.CallReport{
				Workload: wl, SessionID: "bs_1", ScheduleMark: runMark, OperationID: "op-pr42-001", AttemptID: "att-1",
				Mismatch: ib.MismatchOutcomeNotInSet, ReportProvenance: ib.ProvenanceReportedByMecak8s,
			},
		},
		scheduleSetup(),
		&ib.ScheduleRevokedRecord{
			RecordHeader: h(ib.TypeScheduleRevoked), Workload: wl, ScheduleID: "sch-nightly-7", Cause: ib.ScheduleRevokeDeleted,
			Owner: owner, GrantRecord: "rec_renewal", User: user, SourceJTI: "jti-1", PendingSetup: "su_2", PendingSourceJTI: "jti-2",
		},
		&ib.ScheduleExpiredRecord{
			RecordHeader: h(ib.TypeScheduleExpired), Workload: wl, ScheduleID: "sch-nightly-7", Owner: owner,
			GrantRecord: "rec_renewal", User: user, SourceJTI: "jti-1", Horizon: at.Add(7 * 24 * time.Hour),
		},
		scheduleRunReport(),
	}
}

// scheduleRunReport is a run's report of a lapse found on a call.
func scheduleRunReport() *ib.ScheduleRunReportRecord {
	return &ib.ScheduleRunReportRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_" + ib.TypeScheduleRunReport, Type: ib.TypeScheduleRunReport, At: at, Outcome: ib.OutcomeSuccess},
		Workload:     wl, SessionID: "A57", HostSessionID: "sched--nightly-1", SessionRecord: "rec_open",
		ScheduleMark: ib.ScheduleMark{ScheduleID: "sch-nightly-7", GrantRecord: "rec_renewal"},
		Owner:        owner, UserRecord: "rec_renewal", User: user,
		Stage: ib.ScheduleRunCall, LapsedServer: "github", ReportProvenance: ib.ProvenanceReportedByMecak8s,
	}
}

// TestScheduleRunReportsCarryTheirFacts pins a scheduled run's report: its
// Data names the run's session, its open, its schedule mark, where the run
// found what it reports, and the lapsed server or the missing tools, all
// marked as reported by mecak8s; its owner and user are the grant record's.
func TestScheduleRunReportsCarryTheirFacts(t *testing.T) {
	lapse := scheduleRunReport()
	missing := scheduleRunReport()
	missing.Stage, missing.LapsedServer, missing.MissingTools = ib.ScheduleRunListing, "", []string{"github.list_issues", "github.search"}
	for _, c := range []struct {
		rec  *ib.ScheduleRunReportRecord
		want string
	}{
		{lapse, `"session_id":"A57","host_session_id":"sched--nightly-1","session_record":"rec_open","schedule":{"schedule_id":"sch-nightly-7","setup":false,"grant_record":"rec_renewal"},"provenance":"reported:mecak8s","stage":"call","lapsed_server":"github"}`},
		{missing, `"provenance":"reported:mecak8s","stage":"listing","missing_tools":["github.list_issues","github.search"]}`},
	} {
		ev, err := auditsink.Event(c.rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*ev.Data), c.want) {
			t.Errorf("Data %s, want it to hold %s", *ev.Data, c.want)
		}
		prov := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string)
		if prov[ib.SubjectOwnerID] != "record:rec_renewal" || prov[ib.SubjectUserID] != "record:rec_renewal" {
			t.Errorf("owner and user provenance %q, %q, want the grant record", prov[ib.SubjectOwnerID], prov[ib.SubjectUserID])
		}
	}
	// A refused report is denied; nothing else fits its profile.
	refused := scheduleRunReport()
	refused.Outcome, refused.Code, refused.Reason = ib.OutcomeDenied, ib.CodePermissionDenied, ib.ReasonDenied
	if _, err := auditsink.Event(refused, origin); err != nil {
		t.Errorf("Event(refused report) = %v", err)
	}
	refused.Outcome = ib.OutcomeError
	if _, err := auditsink.Event(refused, origin); err == nil {
		t.Error("Event(report with outcome error) = nil, want a profile error")
	}
}

// runMark marks a scheduled run's records, and setupMark a setup's listing
// session's.
var (
	runMark   = ib.ScheduleMark{ScheduleID: "sch-nightly-7", GrantRecord: "rec_renewal"}
	setupMark = ib.ScheduleMark{ScheduleID: "sch-nightly-7", SetupID: "su_1"}
)

// scheduleSetup returns a renewal record of a schedule, every field set.
func scheduleSetup() *ib.ScheduleSetupRecord {
	return &ib.ScheduleSetupRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_renewal", Type: ib.TypeScheduleSetup, At: at, Outcome: ib.OutcomeSuccess},
		Workload:     wl, ScheduleID: "sch-nightly-7", SetupID: "su_1", ReportedOwner: owner, User: &user,
		Renewal: true, ReplacedRecord: "rec_setup", Definition: ib.DefinitionRef{Source: "system", Name: "main", Revision: "v1"},
		Digest:  ib.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"},
		Ceiling: "github", Tools: "github=create_issue,list_issues", LeftOut: []string{"calendar"}, ListingProvenance: ib.ProvenanceReportedByMecak8s, Horizon: at.Add(7 * 24 * time.Hour), SourceJTI: "jti-setup",
	}
}

// report returns a call report joined to decision().
func report() ib.CallReport {
	dec := decision()
	return ib.CallReport{
		Workload: wl, SessionID: "bs_1", ScheduleMark: dec.ScheduleMark, OperationID: "op-pr42-001", AttemptID: "att-1",
		DecisionRecord: dec.AuditID, DecisionSubjects: dec.Subjects(),
		CallTarget: ib.CallTarget{
			Method: dec.Method, Server: dec.Server, Tool: dec.Tool, RunID: dec.RunID,
			RegistrationRecord: dec.RegistrationRecord, DelegationRecord: dec.DelegationRecord,
		},
		Cause: "denied", ReportProvenance: ib.ProvenanceReportedByMecak8s,
	}
}

// dispatch returns a reported dispatch joined to decision().
func dispatch() *ib.DispatchRecord {
	return &ib.DispatchRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_" + ib.TypeToolDispatch, Type: ib.TypeToolDispatch, At: at, Outcome: ib.OutcomeSuccess},
		CallReport:   report(),
	}
}

func decision() *ib.DecisionRecord {
	return &ib.DecisionRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_decision", Type: ib.TypeToolDecision, At: at, Outcome: ib.OutcomeSuccess},
		SessionID:    "bs_1", ScheduleMark: runMark, Workload: wl, Owner: owner, OwnerVerified: true, UserRecord: "rec_open", User: user,
		Agent: agent, AgentID: "ag_7hq2x9", AgentInstance: "inc-2", RegistrationRecord: "rec_reg",
		RunID: "R42", DelegationID: "D42", DelegationRecord: "rec_del", RunOwner: owner,
		OperationID: "op-pr42-001", AttemptID: "att-1", Method: "tools/call", Server: "github", Tool: "pull_request_read",
		ToolCallID: "toolu_pr42", ArgumentsSHA256: "abc123", Ceiling: "github:[pull_request_read]",
		IDJAG:          ib.CredentialRef{Issuer: "https://as1.example.com", ID: "jag-pr42-001"},
		GatewayToken:   ib.CredentialRef{Issuer: "https://as2.example.com", ID: "access-pr42-001"},
		CallEntryCheck: ib.CallEntryEqual,
	}
}

// lines returns the records written to buf, each decoded.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("record %q is not JSON: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func record(t *testing.T, s *auditsink.Sink, rec ib.Record) {
	t.Helper()
	if err := s.Record(context.Background(), rec); err != nil {
		t.Fatalf("Record(%s) = %v", rec.Header().Type, err)
	}
}

// TestEveryRecordTypeHasAProfile fails when the broker gains a record type
// the sink does not write: samples must hold one of each type that
// implements Record in the broker's package.
func TestEveryRecordTypeHasAProfile(t *testing.T) {
	declared := recordTypes(t)
	var sampled []string
	for _, rec := range samples() {
		name := strings.TrimPrefix(fmt.Sprintf("%T", rec), "*identitybroker.")
		sampled = append(sampled, name)
		if _, err := auditsink.Event(rec, origin); err != nil {
			t.Errorf("Event(%s) = %v", name, err)
		}
	}
	slices.Sort(sampled)
	if !slices.Equal(declared, sampled) {
		t.Fatalf("record types %v, samples %v: give the new type a profile and a sample", declared, sampled)
	}
}

// recordTypes returns the types in the broker's package with a record()
// method, which only Record implementations have.
func recordTypes(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "..")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	fset := token.NewFileSet()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			// Record's marker method takes nothing; the broker's own
			// record method sends one.
			if !ok || fn.Recv == nil || fn.Name.Name != "record" || fn.Type.Params.NumFields() != 0 {
				continue
			}
			typ := fn.Recv.List[0].Type
			if star, ok := typ.(*ast.StarExpr); ok {
				typ = star.X
			}
			names = append(names, typ.(*ast.Ident).Name)
		}
	}
	slices.Sort(names)
	return names
}

// TestJSONAndSlogFieldsMatch pins that each field means the same in the
// AuditEvent's JSON and in the logger's slog output, which name some fields
// differently (implementation.md, "Audit profile checks").
func TestJSONAndSlogFieldsMatch(t *testing.T) {
	for _, rec := range samples() {
		t.Run(rec.Header().Type, func(t *testing.T) {
			ev, err := auditsink.Event(rec, origin)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			var j map[string]any
			if err := json.Unmarshal(raw, &j); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			record(t, auditsink.New(&buf, origin), rec)
			got := lines(t, &buf)
			if len(got) != 1 {
				t.Fatalf("wrote %d records, want 1", len(got))
			}
			s := got[0]
			if s["level"] != "AUDIT" || s["msg"] != "audit_event" {
				t.Errorf("level %v msg %v, want toolhive-core's AUDIT audit_event", s["level"], s["msg"])
			}
			meta := j["metadata"].(map[string]any)
			pairs := []struct {
				name        string
				json, slogv any
			}{
				{"audit ID", meta["auditId"], s["audit_id"]},
				{"type", j["type"], s["type"]},
				{"logged at", j["loggedAt"], s["logged_at"]},
				{"outcome", j["outcome"], s["outcome"]},
				{"component", j["component"], s["component"]},
				{"source", j["source"], s["source"]},
				{"subjects", j["subjects"], s["subjects"]},
				{"target", j["target"], s["target"]},
				{"extra", meta["extra"], s["metadata"].(map[string]any)["extra"]},
				{"data", j["data"], s["data"]},
			}
			for _, p := range pairs {
				if !jsonEqual(t, p.json, p.slogv) {
					t.Errorf("%s: JSON %v, slog %v", p.name, p.json, p.slogv)
				}
			}
			if _, ok := s["delegation"]; ok {
				t.Error("a broker record carries a delegation chain; only a recorder that validated an act chain fills it")
			}
			extra := meta["extra"].(map[string]any)
			if extra[auditsink.ExtraOccurredAt] != at.Format(time.RFC3339Nano) {
				t.Errorf("occurred_at %v, want %s with its offset", extra[auditsink.ExtraOccurredAt], at.Format(time.RFC3339Nano))
			}
			if j["loggedAt"] != at.UTC().Format(time.RFC3339Nano) {
				t.Errorf("loggedAt %v, want the record's time in UTC", j["loggedAt"])
			}
		})
	}
}

// jsonEqual reports whether a and b are the same JSON value, a null member
// meaning the same as an absent one: the JSON form leaves out an empty
// source extra that slog writes as null.
func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	a, b = dropNulls(a), dropNulls(b)
	ja, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(ja, jb)
}

func dropNulls(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := map[string]any{}
	for k, e := range m {
		if e != nil {
			out[k] = dropNulls(e)
		}
	}
	return out
}

// TestResendKeepsAuditIDAndLoggedAt pins that sending a record again writes
// the same AuditID and LoggedAt, so ingestion can remove the duplicate.
func TestResendKeepsAuditIDAndLoggedAt(t *testing.T) {
	var buf bytes.Buffer
	s := auditsink.New(&buf, origin)
	rec := decision()
	record(t, s, rec)
	time.Sleep(2 * time.Millisecond)
	record(t, s, rec)
	got := lines(t, &buf)
	if len(got) != 2 {
		t.Fatalf("wrote %d records, want 2", len(got))
	}
	for _, k := range []string{"audit_id", "logged_at"} {
		if got[0][k] != got[1][k] || got[0][k] == nil {
			t.Errorf("%s: first %v, re-sent %v", k, got[0][k], got[1][k])
		}
	}
	if got[0]["audit_id"] != rec.AuditID {
		t.Errorf("audit_id %v, want the broker's %s", got[0]["audit_id"], rec.AuditID)
	}
}

// TestProvenanceMarks pins the marks of a missing identity, a reported-only
// identity, and an unauthenticated denial, and that an unverified identity
// never appears as user_id.
func TestProvenanceMarks(t *testing.T) {
	missing := decision()
	missing.UserRecord, missing.User, missing.OwnerVerified = "", ib.User{}, false
	denied := &ib.DecisionRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_denied", Type: ib.TypeToolDecision, At: at, Outcome: ib.OutcomeDenied, Code: ib.CodeUnauthenticated},
		Workload:     ib.Workload{Name: "claims-to-be-mecak8s"}, Owner: owner, OperationID: "op-1",
	}
	cases := []struct {
		name string
		rec  ib.Record
		want map[string]string
	}{
		{"verified", decision(), map[string]string{
			ib.SubjectUserID: "record:rec_open", ib.SubjectOwnerID: "record:rec_open", ib.SubjectWorkloadSubject: "verified",
			ib.SubjectAgentSPIFFEID: "verified", ib.SubjectAgentInstanceRef: "credential-verified", ib.SubjectRunOwnerID: "reported:mecak8s",
		}},
		{"missing user", missing, map[string]string{
			ib.SubjectUserID: "unavailable", ib.SubjectUserIssuer: "unavailable", ib.SubjectOwnerID: "reported:mecak8s",
		}},
		{"unauthenticated denial", denied, map[string]string{
			ib.SubjectUserID: "unavailable", ib.SubjectOwnerID: "reported:mecak8s",
			ib.SubjectWorkloadSubject: "reported:mecak8s", ib.SubjectWorkloadIssuer: "unavailable",
			ib.SubjectAgentSPIFFEID: "unavailable", ib.SubjectAgentActorID: "unavailable", ib.SubjectAgentInstanceRef: "unavailable",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, err := auditsink.Event(c.rec, origin)
			if err != nil {
				t.Fatal(err)
			}
			prov := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string)
			for k, want := range c.want {
				if prov[k] != want {
					t.Errorf("provenance[%s] = %q, want %q", k, prov[k], want)
				}
			}
			for k := range c.rec.Subjects() {
				if _, ok := prov[k]; !ok {
					t.Errorf("subject %s has no provenance mark", k)
				}
			}
			if prov[ib.SubjectUserID] != "verified" && !strings.HasPrefix(prov[ib.SubjectUserID], "record:") {
				if v, ok := ev.Subjects[ib.SubjectUserID]; ok {
					t.Errorf("unverified user_id %q in Subjects", v)
				}
			}
		})
	}
}

// TestOutcomesOutsideTheTypesSetAreRejected pins audit.md's fixed outcome
// sets: the sink refuses, and writes nothing for, any other outcome.
func TestOutcomesOutsideTheTypesSetAreRejected(t *testing.T) {
	sets := map[string][]ib.DecisionOutcome{
		ib.TypeSessionClose:       {ib.OutcomeSuccess},
		ib.TypeToolDispatch:       {ib.OutcomeSuccess, ib.OutcomeFailure},
		ib.TypeToolOutcome:        {ib.OutcomeSuccess, ib.OutcomeFailure, ib.OutcomeError, ib.OutcomeUnknown},
		ib.TypeToolReportRejected: {ib.OutcomeDenied},
		ib.TypeScheduleRevoked:    {ib.OutcomeSuccess},
		ib.TypeScheduleExpired:    {ib.OutcomeSuccess},
		ib.TypeScheduleRunReport:  {ib.OutcomeSuccess, ib.OutcomeDenied},
	}
	for _, rec := range samples() {
		allowed, ok := sets[rec.Header().Type]
		if !ok {
			allowed = []ib.DecisionOutcome{ib.OutcomeSuccess, ib.OutcomeDenied, ib.OutcomeError}
		}
		for _, o := range []ib.DecisionOutcome{ib.OutcomeSuccess, ib.OutcomeDenied, ib.OutcomeError, "failure", "unknown", ""} {
			withOutcome(rec, o)
			var buf bytes.Buffer
			err := auditsink.New(&buf, origin).Record(context.Background(), rec)
			if slices.Contains(allowed, o) {
				if err != nil {
					t.Errorf("%s with %q: %v", rec.Header().Type, o, err)
				}
				continue
			}
			if !errors.Is(err, auditsink.ErrNotWritten) || buf.Len() != 0 {
				t.Errorf("%s with %q: err %v, wrote %d bytes; want refused and nothing written", rec.Header().Type, o, err, buf.Len())
			}
		}
	}
}

// withOutcome sets rec's outcome.
func withOutcome(rec ib.Record, o ib.DecisionOutcome) {
	switch r := rec.(type) {
	case *ib.SessionOpenRecord:
		r.Outcome = o
	case *ib.SessionCloseRecord:
		r.Outcome = o
	case *ib.RegistrationRecord:
		r.Outcome = o
	case *ib.DelegationRecord:
		r.Outcome = o
	case *ib.IDJAGRecord:
		r.Outcome = o
	case *ib.DecisionRecord:
		r.Outcome = o
	case *ib.DispatchRecord:
		r.Outcome = o
	case *ib.OutcomeRecord:
		r.Outcome = o
	case *ib.ReportRejectedRecord:
		r.Outcome = o
	case *ib.ScheduleSetupRecord:
		r.Outcome = o
	case *ib.ScheduleRevokedRecord:
		r.Outcome = o
	case *ib.ScheduleExpiredRecord:
		r.Outcome = o
	case *ib.ScheduleRunReportRecord:
		r.Outcome = o
	}
}

// dataKeys are the keys each type's Data may hold, and Target's keys.
var dataKeys = map[string][]string{
	ib.TypeSessionOpen:        {"version", "code", "reason", "session_id", "host_session_id", "incarnation", "new_session", "session_record", "kind", "token_presented", "source_jti", "hard_expiry", "replaced", "schedule"},
	ib.TypeSessionClose:       {"version", "code", "reason", "session_id", "host_session_id", "schedule", "closing_reason", "cause", "session_record"},
	ib.TypeInstanceRegistered: {"version", "code", "reason", "session_id", "schedule", "new", "moved", "credential_expires_at", "lineage"},
	ib.TypeDelegation:         {"version", "code", "reason", "session_id", "schedule", "lineage"},
	ib.TypeIDJAG:              {"version", "code", "reason", "session_id", "schedule", "id_jag", "expires_at", "lineage"},
	ib.TypeToolDecision:       {"version", "code", "reason", "session_id", "schedule", "rejected_attempt_id", "arguments_sha256", "ceiling_evaluated", "ceiling", "id_jag", "gateway_token", "gateway_token_unreferenced", "call_entry_check", "lineage", "transcript_point"},
	ib.TypeToolDispatch:       {"version", "code", "reason", "session_id", "schedule", "decision_record", "mismatch", "cause", "provenance", "lineage"},
	ib.TypeToolOutcome:        {"version", "code", "reason", "session_id", "schedule", "decision_record", "mismatch", "cause", "provenance", "lineage", "late_result", "follows"},
	ib.TypeToolReportRejected: {"version", "code", "reason", "session_id", "schedule", "mismatch", "provenance"},
	ib.TypeScheduleSetup:      {"version", "code", "reason", "schedule_id", "setup_id", "renewal", "replaced_record", "definition", "digest", "listing", "horizon", "source_jti"},
	ib.TypeScheduleRevoked:    {"version", "code", "reason", "schedule_id", "deleted", "cause", "grant_record", "source_jti", "revoke_record", "pending_setup_id", "pending_source_jti"},
	ib.TypeScheduleExpired:    {"version", "code", "reason", "schedule_id", "grant_record", "source_jti", "horizon"},
	ib.TypeScheduleRunReport:  {"version", "code", "reason", "session_id", "host_session_id", "session_record", "schedule", "provenance", "stage", "lapsed_server", "missing_tools"},
}

// targetTypes are the types whose events may carry a Target.
var targetTypes = []string{ib.TypeToolDecision, ib.TypeToolDispatch, ib.TypeToolOutcome}

// subjectKeys are the Subjects keys each type may carry, and lineageKeys
// the keys of each type's Data.lineage.
var (
	userKeys        = []string{"owner_iss", "owner_id", "user_iss", "user_id", "user_client_id", "user_client_iss", "workload_iss", "workload_sub"}
	agentKeys       = append(slices.Clone(userKeys), "agent_spiffe_id", "agent_actor_id", "agent_instance_ref")
	runOwnerKeys    = append(slices.Clone(agentKeys), "run_owner_iss", "run_owner_id")
	callLineageKeys = []string{"run", "delegation", "delegation_record", "registration_record"}
	subjectKeys     = map[string][]string{
		ib.TypeSessionOpen: userKeys, ib.TypeSessionClose: userKeys, ib.TypeInstanceRegistered: agentKeys,
		ib.TypeDelegation: runOwnerKeys, ib.TypeIDJAG: runOwnerKeys, ib.TypeToolDecision: runOwnerKeys,
		ib.TypeToolDispatch: runOwnerKeys, ib.TypeToolOutcome: runOwnerKeys, ib.TypeToolReportRejected: runOwnerKeys,
		ib.TypeScheduleSetup: userKeys, ib.TypeScheduleRevoked: userKeys, ib.TypeScheduleExpired: userKeys,
		ib.TypeScheduleRunReport: userKeys,
	}
	lineageKeys = map[string][]string{
		ib.TypeInstanceRegistered: {"provenance", "definition", "session_record", "host_session_id", "parent_spiffe_id", "parent_host_session_id", "parent_record", "stand_in_parent", "previous_record"},
		ib.TypeDelegation:         {"provenance", "delegation", "delegating", "delegating_run_recorded", "stand_in_delegating_run", "receiving", "parent_delegation_record", "previous_record"},
		ib.TypeIDJAG:              callLineageKeys,
		ib.TypeToolDecision:       callLineageKeys,
		ib.TypeToolDispatch:       callLineageKeys,
		ib.TypeToolOutcome:        callLineageKeys,
	}
)

// TestDataIsVersionedAndAllowlisted pins that Data is JSON naming its
// structure's version, and that Data, Subjects, and Target hold only the
// keys allowed for the type.
func TestDataIsVersionedAndAllowlisted(t *testing.T) {
	for _, rec := range samples() {
		typ := rec.Header().Type
		ev, err := auditsink.Event(rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatalf("%s Data is not JSON: %v", typ, err)
		}
		if data["version"] != typ+"/1" {
			t.Errorf("%s Data version %v", typ, data["version"])
		}
		for k := range data {
			if !slices.Contains(dataKeys[typ], k) {
				t.Errorf("%s Data key %q is not allowlisted", typ, k)
			}
		}
		for k := range ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string) {
			if !slices.Contains(subjectKeys[typ], k) {
				t.Errorf("%s Subjects key %q is not allowlisted", typ, k)
			}
		}
		if lineage, ok := data["lineage"].(map[string]any); ok {
			for k := range lineage {
				if !slices.Contains(lineageKeys[typ], k) {
					t.Errorf("%s Data.lineage key %q is not allowlisted", typ, k)
				}
			}
		}
		for k := range ev.Target {
			if !slices.Contains(targetTypes, typ) || !slices.Contains([]string{"type", "name", "method", "server"}, k) {
				t.Errorf("%s Target key %q is not allowlisted", typ, k)
			}
		}
		if ev.Metadata.Extra[auditsink.ExtraProfile] != auditsink.Profile {
			t.Errorf("%s profile %v", typ, ev.Metadata.Extra[auditsink.ExtraProfile])
		}
	}
}

// TestScheduledOpenCarriesItsConsentFacts pins the open record of a session
// opened from a schedule: its Data names the schedule and the consent facts
// the run relies on, marks whether the session is the setup's, and its user
// is the schedule's, taken from the schedule's grant record, never verified
// by the open itself.
func TestScheduledOpenCarriesItsConsentFacts(t *testing.T) {
	for _, setupID := range []string{"", "su_1"} {
		rec := &ib.SessionOpenRecord{
			RecordHeader: ib.RecordHeader{AuditID: "rec_run", Type: ib.TypeSessionOpen, At: at, Outcome: ib.OutcomeSuccess},
			Workload:     wl, HostSessionID: "A57", Incarnation: "inc-1", ReportedOwner: owner, SessionID: "bs_57", NewSession: true,
			Kind: ib.OpenSchedule, User: &user, UserRecord: "rec_setup", HardExpiry: at.Add(time.Hour),
			Schedule: &ib.ScheduleConsent{
				ScheduleID: "sch-nightly-7", SetupID: setupID, Owner: owner,
				Definition: ib.DefinitionRef{Source: "system", Name: "main", Revision: "v1"},
				Ceiling:    "github", Tools: "github=create_issue", Horizon: at.Add(48 * time.Hour), GrantRecord: "rec_setup",
				SourceJTI: "jti-setup",
			},
		}
		if setupID == "" {
			// A run's open names what started it; a setup's names nothing.
			rec.Schedule.Trigger = ib.ScheduleTriggerManual
		}
		ev, err := auditsink.Event(rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			Schedule map[string]any `json:"schedule"`
		}
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		want := []string{"schedule_id", "setup", "owner_iss", "owner_id", "definition", "ceiling", "tool_list", "horizon", "grant_record", "source_jti"}
		if setupID != "" {
			want = append(want, "setup_id")
		} else {
			want = append(want, "trigger")
			if data.Schedule["trigger"] != "manual" {
				t.Errorf("trigger %v, want manual", data.Schedule["trigger"])
			}
		}
		if got := slices.Sorted(maps.Keys(data.Schedule)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Errorf("schedule keys %v, want %v", got, want)
		}
		if data.Schedule["setup"] != (setupID != "") || data.Schedule["grant_record"] != "rec_setup" || data.Schedule["source_jti"] != "jti-setup" || data.Schedule["ceiling"] != "github" || data.Schedule["tool_list"] != "github=create_issue" {
			t.Errorf("schedule %v", data.Schedule)
		}
		if p := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string); p[ib.SubjectUserID] != "record:rec_setup" || p[ib.SubjectOwnerID] != "record:rec_setup" {
			t.Errorf("provenance %v, want the user from the schedule's grant record", p)
		}
	}
}

// TestSessionRecordsMarkTheirSchedule pins the Data of every record of a
// session opened from a schedule after its open: each names the schedule,
// marks whether the session is a setup's listing, so a setup's records do not
// read as a run's, and names the grant record the session was opened from; a
// session opened for a user names none.
func TestSessionRecordsMarkTheirSchedule(t *testing.T) {
	for _, tc := range []struct {
		mark ib.ScheduleMark
		want map[string]any
	}{
		{setupMark, map[string]any{"schedule_id": "sch-nightly-7", "setup": true, "setup_id": "su_1"}},
		{runMark, map[string]any{"schedule_id": "sch-nightly-7", "setup": false, "grant_record": "rec_renewal"}},
		{ib.ScheduleMark{}, nil},
	} {
		var marked int
		for _, rec := range samples() {
			if !withMark(rec, tc.mark) {
				continue
			}
			marked++
			ev, err := auditsink.Event(rec, origin)
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Schedule map[string]any `json:"schedule"`
			}
			if err := json.Unmarshal(*ev.Data, &data); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(data.Schedule, tc.want) {
				t.Errorf("%s schedule = %v, want %v", rec.Header().Type, data.Schedule, tc.want)
			}
		}
		// Every type but the open, which carries the consent facts, and the
		// schedule's own records.
		if want := len(samples()) - 4; marked != want {
			t.Fatalf("marked %d record types, want %d", marked, want)
		}
	}
}

// withMark sets rec's schedule mark, and reports whether its type has one.
func withMark(rec ib.Record, m ib.ScheduleMark) bool {
	switch r := rec.(type) {
	case *ib.SessionCloseRecord:
		r.ScheduleMark = m
	case *ib.RegistrationRecord:
		r.ScheduleMark = m
	case *ib.DelegationRecord:
		r.ScheduleMark = m
	case *ib.IDJAGRecord:
		r.ScheduleMark = m
	case *ib.DecisionRecord:
		r.ScheduleMark = m
	case *ib.DispatchRecord:
		r.ScheduleMark = m
	case *ib.OutcomeRecord:
		r.ScheduleMark = m
	case *ib.ReportRejectedRecord:
		r.ScheduleMark = m
	case *ib.ScheduleRunReportRecord:
		r.ScheduleMark = m
	default:
		return false
	}
	return true
}

// TestScheduleEndsCarryTheirCause pins how the ends of a schedule's
// authority read: a refused open names the end that refused it with the
// grant record it ended, a revocation names its cause, and a grant reaching
// its horizon names the grant and the horizon.
func TestScheduleEndsCarryTheirCause(t *testing.T) {
	refused := &ib.SessionOpenRecord{
		RecordHeader: ib.RecordHeader{
			AuditID: "rec_refused", Type: ib.TypeSessionOpen, At: at,
			Outcome: ib.OutcomeDenied, Code: ib.CodeFailedPrecondition, Reason: ib.ReasonSetupRequired,
		},
		Workload: wl, HostSessionID: "A57", Incarnation: "inc-1", ReportedOwner: owner,
		Schedule: &ib.ScheduleConsent{ScheduleID: "sch-nightly-7", Owner: owner, GrantRecord: "rec_renewal", EndCause: ib.ScheduleEndHorizonReached},
	}
	revoked := &ib.ScheduleRevokedRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_revoked", Type: ib.TypeScheduleRevoked, At: at, Outcome: ib.OutcomeSuccess},
		Workload:     wl, ScheduleID: "sch-nightly-7", Cause: ib.ScheduleRevokeOwnerRevoked, Owner: owner, GrantRecord: "rec_renewal", User: user,
	}
	expired := &ib.ScheduleExpiredRecord{
		RecordHeader: ib.RecordHeader{AuditID: "rec_expired", Type: ib.TypeScheduleExpired, At: at, Outcome: ib.OutcomeSuccess},
		Workload:     wl, ScheduleID: "sch-nightly-7", Owner: owner, GrantRecord: "rec_renewal", User: user, SourceJTI: "jti-1", Horizon: at,
	}
	for _, tc := range []struct {
		rec  ib.Record
		want string
	}{
		{refused, `"schedule":{"schedule_id":"sch-nightly-7","setup":false,"owner_iss":"https://idp.example.com","owner_id":"alice-204","grant_record":"rec_renewal","end_cause":"horizon_reached"}`},
		{revoked, `"schedule_id":"sch-nightly-7","deleted":false,"cause":"owner_revoked","grant_record":"rec_renewal"`},
		{expired, `"schedule_id":"sch-nightly-7","grant_record":"rec_renewal","source_jti":"jti-1","horizon":"2026-11-28T08:30:00.000000123Z"`},
	} {
		ev, err := auditsink.Event(tc.rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*ev.Data), tc.want) {
			t.Errorf("%s Data %s, want it to hold %s", tc.rec.Header().Type, *ev.Data, tc.want)
		}
		// The owner and user are the grant record's, never verified anew.
		prov := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string)
		if tc.rec != refused && prov[ib.SubjectUserID] != "record:rec_renewal" {
			t.Errorf("%s user provenance %q, want the grant record", tc.rec.Header().Type, prov[ib.SubjectUserID])
		}
	}
}

// TestARevocationsDeletedFollowsItsCause pins that the deleted field, kept
// for the record's first profile, is derived from its cause, so the two
// never disagree.
func TestARevocationsDeletedFollowsItsCause(t *testing.T) {
	for _, cause := range []ib.ScheduleRevokeCause{
		ib.ScheduleRevokeOwnerRevoked, ib.ScheduleRevokeDeleted, ib.ScheduleRevokeSetupCancelled, ib.ScheduleRevokeSetupReplaced,
	} {
		ev, err := auditsink.Event(&ib.ScheduleRevokedRecord{
			RecordHeader: ib.RecordHeader{AuditID: "rec_revoked", Type: ib.TypeScheduleRevoked, At: at, Outcome: ib.OutcomeSuccess},
			Workload:     wl, ScheduleID: "sch-nightly-7", Cause: cause, Owner: owner,
		}, origin)
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Deleted bool   `json:"deleted"`
			Cause   string `json:"cause"`
		}
		if err := json.Unmarshal(*ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Cause != string(cause) || d.Deleted != (cause == ib.ScheduleRevokeDeleted) {
			t.Errorf("cause %s: Data deleted %v, cause %q; want deleted only for a deletion", cause, d.Deleted, d.Cause)
		}
	}
}

// TestScheduleGrantRecordsCarryTheirFacts pins a schedule's setup or
// renewal record, which the schedule's runs refer to: its Data holds the
// facts the design's "Schedule setup" evidence names, the ceiling, tool
// list, and servers left out marked together as reported by mecak8s, which
// ran the listing, and none for a refusal; writes renewal even when false;
// and its user is the one AS-1 accepted, verified; and the revocation record
// takes its user from the grant record it ended.
func TestScheduleGrantRecordsCarryTheirFacts(t *testing.T) {
	setup := scheduleSetup()
	first := scheduleSetup()
	first.Renewal, first.ReplacedRecord = false, ""
	for _, c := range []struct {
		rec  *ib.ScheduleSetupRecord
		want map[string]any
	}{
		{setup, map[string]any{"renewal": true, "replaced_record": "rec_setup"}},
		{first, map[string]any{"renewal": false, "replaced_record": nil}},
	} {
		ev, err := auditsink.Event(c.rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		for k, want := range c.want {
			if data[k] != want {
				t.Errorf("%s = %v, want %v", k, data[k], want)
			}
		}
		if data["schedule_id"] != "sch-nightly-7" || data["source_jti"] != "jti-setup" ||
			data["horizon"] == nil || data["definition"] == nil ||
			fmt.Sprint(data["digest"]) != "map[value:sha256-0f1e2d3c version:1]" {
			t.Errorf("data %v", data)
		}
		const listing = "map[ceiling:github left_out:[calendar] provenance:reported:mecak8s tool_list:github=create_issue,list_issues]"
		if got := fmt.Sprint(data["listing"]); got != listing {
			t.Errorf("listing %s, want %s", got, listing)
		}
		if p := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string); p[ib.SubjectUserID] != "verified" || ev.Subjects[ib.SubjectUserID] != user.Subject {
			t.Errorf("user %q marked %q, want AS-1's verified user", ev.Subjects[ib.SubjectUserID], p[ib.SubjectUserID])
		}
	}
	refusal := scheduleSetup()
	refusal.Outcome, refusal.Code, refusal.Reason = ib.OutcomeError, ib.CodeUnavailable, ib.ReasonRecordNotAccepted
	refusal.User, refusal.Ceiling, refusal.Tools, refusal.LeftOut, refusal.ListingProvenance = nil, "", "", nil, ""
	ev, err := auditsink.Event(refusal, origin)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(*ev.Data), `"listing"`) {
		t.Errorf("refusal data %s, want no listing", *ev.Data)
	}
	ev, err = auditsink.Event(samples()[10], origin)
	if err != nil {
		t.Fatal(err)
	}
	if p := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string); p[ib.SubjectOwnerID] != "record:rec_renewal" {
		t.Errorf("revocation owner marked %q, want the grant record", p[ib.SubjectOwnerID])
	}
	var revoked map[string]any
	if err := json.Unmarshal(*ev.Data, &revoked); err != nil {
		t.Fatal(err)
	}
	if revoked["grant_record"] != "rec_renewal" || revoked["source_jti"] != "jti-1" || revoked["pending_source_jti"] != "jti-2" {
		t.Errorf("revocation data %v, want the dropped grant's record and source jti and the pending setup's jti", revoked)
	}
}

// TestDecisionCarriesItsCorrelationAndLineage pins the decision's operation
// and attempt IDs, its target, and its lineage references.
func TestDecisionCarriesItsCorrelationAndLineage(t *testing.T) {
	ev, err := auditsink.Event(decision(), origin)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Metadata.Extra[auditsink.ExtraOperationID] != "op-pr42-001" || ev.Metadata.Extra[auditsink.ExtraAttemptID] != "att-1" {
		t.Errorf("correlation %v", ev.Metadata.Extra)
	}
	want := map[string]string{"type": "tool", "name": "pull_request_read", "method": "tools/call", "server": "github"}
	if !maps.Equal(ev.Target, want) {
		t.Errorf("target %v, want %v", ev.Target, want)
	}
	var data struct {
		Lineage map[string]string `json:"lineage"`
		Token   map[string]string `json:"gateway_token"`
	}
	if err := json.Unmarshal(*ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Lineage["run"] != "R42" || data.Lineage["delegation_record"] != "rec_del" || data.Lineage["registration_record"] != "rec_reg" {
		t.Errorf("lineage %v", data.Lineage)
	}
	if data.Token["iss"] != "https://as2.example.com" || data.Token["jti"] != "access-pr42-001" {
		t.Errorf("gateway token reference %v", data.Token)
	}
}

// TestAJoinedReportNamesItsDecisionAndCall pins that a reported dispatch
// and outcome carry the decision's AuditID as the join key, the decided
// call as Target and Data.lineage, the decision's subjects marked as taken
// from its record, and the reported facts marked as reported by mecak8s.
func TestAJoinedReportNamesItsDecisionAndCall(t *testing.T) {
	for _, rec := range []ib.Record{samples()[6], samples()[7]} {
		typ := rec.Header().Type
		ev, err := auditsink.Event(rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"type": "tool", "name": "pull_request_read", "method": "tools/call", "server": "github"}
		if !maps.Equal(ev.Target, want) {
			t.Errorf("%s target %v, want %v", typ, ev.Target, want)
		}
		if ev.Metadata.Extra[auditsink.ExtraOperationID] != "op-pr42-001" || ev.Metadata.Extra[auditsink.ExtraAttemptID] != "att-1" {
			t.Errorf("%s correlation %v", typ, ev.Metadata.Extra)
		}
		if ev.Subjects[ib.SubjectUserID] != user.Subject || ev.Subjects[ib.SubjectAgentSPIFFEID] != agent.Subject {
			t.Errorf("%s subjects %v, want the decision's", typ, ev.Subjects)
		}
		if p := ev.Metadata.Extra[auditsink.ExtraProvenance].(map[string]string); p[ib.SubjectUserID] != "record:rec_decision" {
			t.Errorf("%s user_id provenance %q, want the decision's record", typ, p[ib.SubjectUserID])
		}
		var data struct {
			DecisionRecord string            `json:"decision_record"`
			Cause          string            `json:"cause"`
			Provenance     string            `json:"provenance"`
			Lineage        map[string]string `json:"lineage"`
		}
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.DecisionRecord != "rec_decision" || data.Cause != "denied" || data.Provenance != "reported:mecak8s" {
			t.Errorf("%s data %+v", typ, data)
		}
		wantLineage := map[string]string{"run": "R42", "delegation_record": "rec_del", "registration_record": "rec_reg"}
		if !maps.Equal(data.Lineage, wantLineage) {
			t.Errorf("%s lineage %v, want %v", typ, data.Lineage, wantLineage)
		}
	}
}

// TestALateResultNamesWhatItFollows pins a late outcome's late_result and
// follows, and that an ordinary outcome writes late_result false.
func TestALateResultNamesWhatItFollows(t *testing.T) {
	late := samples()[7].(*ib.OutcomeRecord)
	plain := *late
	plain.LateResult, plain.Follows = false, ""
	for _, c := range []struct {
		rec     *ib.OutcomeRecord
		late    bool
		follows string
	}{{late, true, "rec_unknown"}, {&plain, false, ""}} {
		ev, err := auditsink.Event(c.rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data["late_result"] != c.late {
			t.Errorf("late_result %v, want %v", data["late_result"], c.late)
		}
		if f, _ := data["follows"].(string); f != c.follows {
			t.Errorf("follows %q, want %q", f, c.follows)
		}
	}
}

// TestAnUnjoinedReportHasNoTarget pins that a report not joined to a
// decision, a mismatch or a refused report, names no call: no Target, no
// decision_record, and no lineage reference, while data.mismatch says why.
func TestAnUnjoinedReportHasNoTarget(t *testing.T) {
	unjoined := dispatch()
	unjoined.CallReport = ib.CallReport{
		Workload: wl, SessionID: "bs_1", OperationID: "op-pr42-001", AttemptID: "att-9", Owner: owner,
		Mismatch: ib.MismatchAttemptUnknown, ReportProvenance: ib.ProvenanceReportedByMecak8s,
	}
	for _, rec := range []ib.Record{unjoined, samples()[8]} {
		typ := rec.Header().Type
		ev, err := auditsink.Event(rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Target != nil {
			t.Errorf("%s target %v, want none", typ, ev.Target)
		}
		if _, ok := ev.Subjects[ib.SubjectUserID]; ok {
			t.Errorf("%s user_id %q without a decision", typ, ev.Subjects[ib.SubjectUserID])
		}
		var data map[string]any
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data["mismatch"] == nil || data["mismatch"] == "" || data["decision_record"] != nil {
			t.Errorf("%s data %v, want a mismatch and no decision_record", typ, data)
		}
		if lineage, _ := data["lineage"].(map[string]any); len(lineage) != 0 {
			t.Errorf("%s lineage %v, want none", typ, lineage)
		}
	}
}

// TestRegistrationRecordsItsLineage pins the registration lineage event:
// the instance's ag_ identifier and SPIFFE ID, and its creation parent's
// registration AuditID, marked as reported by mecak8s.
func TestRegistrationRecordsItsLineage(t *testing.T) {
	ev, err := auditsink.Event(samples()[2], origin)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != "mecatl_instance_registered" || ev.Subjects["agent_actor_id"] != "ag_7hq2x9" || ev.Subjects["agent_spiffe_id"] != agent.Subject {
		t.Errorf("type %s subjects %v", ev.Type, ev.Subjects)
	}
	var data struct {
		Lineage map[string]any `json:"lineage"`
	}
	if err := json.Unmarshal(*ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Lineage["parent_record"] != "rec_reg_main" || data.Lineage["parent_spiffe_id"] != parent.Subject || data.Lineage["provenance"] != "reported:mecak8s" {
		t.Errorf("lineage %v", data.Lineage)
	}
	// mecak8s reports the definition too, so it sits under the lineage's
	// provenance.
	if def, _ := data.Lineage["definition"].(map[string]any); def["name"] != "reviewer" {
		t.Errorf("lineage definition %v, want the reported reviewer definition", data.Lineage["definition"])
	}
}

// TestLineageRecordsCarryTheStandInMark pins that the stand-in marks reach
// the lineage events, under the lineage's mecak8s provenance, and that an
// unmarked record says false rather than leaving the mark out, so a reader
// never mistakes a missing key for a parent that created the instance or a
// run that delegated.
func TestLineageRecordsCarryTheStandInMark(t *testing.T) {
	lineageOf := func(rec ib.Record) map[string]any {
		t.Helper()
		ev, err := auditsink.Event(rec, origin)
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			Lineage map[string]any `json:"lineage"`
		}
		if err := json.Unmarshal(*ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		return data.Lineage
	}
	reg, del := samples()[2].(*ib.RegistrationRecord), samples()[3].(*ib.DelegationRecord)
	for _, c := range []struct {
		rec  ib.Record
		key  string
		mark func(bool)
	}{
		{reg, "stand_in_parent", func(v bool) { reg.StandInParent = v }},
		{del, "stand_in_delegating_run", func(v bool) { del.StandInDelegatingRun = v }},
	} {
		for _, v := range []bool{false, true} {
			c.mark(v)
			lineage := lineageOf(c.rec)
			if got, ok := lineage[c.key]; !ok || got != v {
				t.Errorf("%s lineage %s = %v (present %t), want %t", c.rec.Header().Type, c.key, got, ok, v)
			}
			if lineage["provenance"] != "reported:mecak8s" {
				t.Errorf("%s lineage provenance %v, want reported:mecak8s", c.rec.Header().Type, lineage["provenance"])
			}
		}
	}
}

// TestSupersedingRefusal pins that a refusal following an earlier record
// names it, with its own outcome, code, and reason.
func TestSupersedingRefusal(t *testing.T) {
	rec := decision()
	rec.AuditID, rec.Supersedes = "rec_refusal", "rec_decision"
	rec.Outcome, rec.Code, rec.Reason = ib.OutcomeError, ib.CodeUnavailable, ib.ReasonRecordNotAccepted
	ev, err := auditsink.Event(rec, origin)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Metadata.Extra[auditsink.ExtraSupersedes] != "rec_decision" || ev.Outcome != audit.OutcomeError {
		t.Errorf("extra %v outcome %s", ev.Metadata.Extra, ev.Outcome)
	}
	var data map[string]any
	_ = json.Unmarshal(*ev.Data, &data)
	if data["code"] != "UNAVAILABLE" || data["reason"] != "record_not_accepted" {
		t.Errorf("data %v", data)
	}
}

// failingWriter fails every write.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// shortWriter accepts only part of each write, without an error.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

// syncingWriter records writes and fails Sync with err.
type syncingWriter struct {
	bytes.Buffer
	syncs int
	err   error
}

func (w *syncingWriter) Sync() error { w.syncs++; return w.err }

// TestAFailedWriteIsReported pins that the sink reports a destination's
// failure, which toolhive-core's logger drops: a write error, a short write,
// and a failed sync.
func TestAFailedWriteIsReported(t *testing.T) {
	boom := errors.New("disk full")
	for name, w := range map[string]io.Writer{
		"write error": failingWriter{err: boom},
		"short write": shortWriter{},
		"sync error":  &syncingWriter{err: boom},
	} {
		t.Run(name, func(t *testing.T) {
			err := auditsink.New(w, origin).Record(context.Background(), decision())
			if !errors.Is(err, auditsink.ErrNotWritten) {
				t.Fatalf("Record = %v, want ErrNotWritten", err)
			}
		})
	}
	w := &syncingWriter{}
	record(t, auditsink.New(w, origin), decision())
	if w.syncs != 1 || w.Len() == 0 {
		t.Errorf("syncs %d, wrote %d bytes; want the record written and synced once", w.syncs, w.Len())
	}
	// A failure does not stick: the next record is written.
	flaky := &flakyWriter{failures: 1}
	s := auditsink.New(flaky, origin)
	if err := s.Record(context.Background(), decision()); err == nil {
		t.Fatal("first write succeeded")
	}
	record(t, s, decision())
}

// flakyWriter fails its first failures writes.
type flakyWriter struct {
	failures int
	bytes.Buffer
}

func (w *flakyWriter) Write(p []byte) (int, error) {
	if w.failures > 0 {
		w.failures--
		return 0, errors.New("collector restarting")
	}
	return w.Buffer.Write(p)
}

// blockingWriter blocks every write until release is closed.
type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// TestAStuckDestinationFailsWithinTheDeadline pins that a record the
// destination does not accept in time is reported as not written, and that
// a record waiting behind it fails within its own deadline, so a lossless
// sink that stops accepting blocks the broker's events instead of dropping
// records. The stuck write completes later, as an unconfirmed record.
func TestAStuckDestinationFailsWithinTheDeadline(t *testing.T) {
	w := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	s := auditsink.New(w, origin)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Record(ctx, decision()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stuck write: %v, want the deadline", err)
	}
	<-w.started
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if err := s.Record(ctx2, decision()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("record behind a stuck write: %v, want the deadline", err)
	}
	close(w.release)
	record(t, s, decision())
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := strings.Count(w.buf.String(), "\n"); n != 2 {
		t.Errorf("destination holds %d records, want the unconfirmed one and the last", n)
	}
}

// TestConcurrentRecordsAreWholeLines pins that concurrent records never
// interleave: each is one JSON line.
func TestConcurrentRecordsAreWholeLines(t *testing.T) {
	var buf bytes.Buffer
	s := auditsink.New(&buf, origin)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { record(t, s, decision()) })
	}
	wg.Wait()
	if got := lines(t, &buf); len(got) != 32 {
		t.Fatalf("wrote %d records, want 32", len(got))
	}
}

// TestAToolListingTargetsItsServer pins that a tools/list decision targets
// the server it lists, not a tool.
func TestAToolListingTargetsItsServer(t *testing.T) {
	rec := decision()
	rec.Method, rec.Tool = ib.MethodToolsList, ""
	ev, err := auditsink.Event(rec, origin)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"type": "server", "method": "tools/list", "server": "github"}
	if !maps.Equal(ev.Target, want) {
		t.Fatalf("target %v, want %v", ev.Target, want)
	}
}

// TestADecisionNamesItsTranscriptPoint pins that a tool-call decision
// names the tool call mecak8s reported, marked as reported, and a tools/list
// decision names none (audit.md, "Transcript point").
func TestADecisionNamesItsTranscriptPoint(t *testing.T) {
	ev, err := auditsink.Event(decision(), origin)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		TranscriptPoint map[string]string `json:"transcript_point"`
	}
	if err := json.Unmarshal(*ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"tool_call_id": "toolu_pr42", "provenance": string(ib.ProvenanceReportedByMecak8s)}
	if !maps.Equal(data.TranscriptPoint, want) {
		t.Fatalf("transcript_point %v, want %v", data.TranscriptPoint, want)
	}

	unnamed := decision()
	unnamed.ToolCallID = ""
	ev, err = auditsink.Event(unnamed, origin)
	if err != nil {
		t.Fatal(err)
	}
	data.TranscriptPoint = nil
	if err := json.Unmarshal(*ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"provenance": string(ib.ProvenanceUnavailable)}; !maps.Equal(data.TranscriptPoint, want) {
		t.Fatalf("a tools/call naming no tool call has transcript_point %v, want %v", data.TranscriptPoint, want)
	}

	list := decision()
	list.Method, list.Tool, list.ToolCallID = ib.MethodToolsList, "", ""
	ev, err = auditsink.Event(list, origin)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(*ev.Data), "transcript_point") {
		t.Fatalf("a tools/list decision names a transcript point: %s", *ev.Data)
	}
}

// TestAnEndedContextWritesNothing pins that a record whose context already
// ended is reported as not written and is not written.
func TestAnEndedContextWritesNothing(t *testing.T) {
	var buf bytes.Buffer
	s := auditsink.New(&buf, origin)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 {
		if err := s.Record(ctx, decision()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Record = %v, want the cancellation", err)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("wrote %d bytes for records whose context had ended", buf.Len())
	}
}

// TestAnAppendedEventIsNotSynced pins that an event nothing waits on is
// written without a sync of its own, while a broker record is synced.
func TestAnAppendedEventIsNotSynced(t *testing.T) {
	w := &syncingWriter{}
	s := auditsink.New(w, auditsink.Origin{})
	ev := audit.NewAuditEventWithID("rec_appended", "mecatl_api_request", audit.EventSource{Type: audit.SourceTypeNetwork}, audit.OutcomeSuccess, nil, "mecak8s")
	if err := s.AppendEvent(t.Context(), ev); err != nil || w.syncs != 0 {
		t.Fatalf("AppendEvent = %v with %d syncs, want written unsynced", err, w.syncs)
	}
	if err := s.Record(t.Context(), decision()); err != nil || w.syncs != 1 {
		t.Fatalf("Record = %v with %d syncs, want one sync", err, w.syncs)
	}
	if n := strings.Count(w.String(), "\n"); n != 2 || !strings.Contains(w.String(), "rec_appended") {
		t.Fatalf("output %q, want the appended event and the record", w.String())
	}
}
