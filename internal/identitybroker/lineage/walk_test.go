package lineage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

// trailLog writes broker records through the real audit sink, with the
// lineage each test sets, and gateway events as the embedded gateway's
// logger writes them.
type trailLog struct {
	t    *testing.T
	sink *auditsink.Sink
	buf  bytes.Buffer
	n    int
	at   time.Time
	// userOpen is the open that verified the session's user, verified,
	// which every later record names, as the broker's do; empty before one
	// did.
	userOpen string
	verified ib.User
	// mark is the schedule mark the decisions call writes carry.
	mark ib.ScheduleMark
}

func newLog(t *testing.T) *trailLog {
	l := &trailLog{t: t, at: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	l.sink = auditsink.New(&l.buf, auditsink.Origin{})
	return l
}

var (
	alice     = ib.Owner{Issuer: "https://login.example.com", Subject: "alice-204"}
	aliceUser = ib.User{Owner: alice, Issuer: "https://as1.example.com", Subject: "u-alice"}
)

// header returns the next record's header: a fresh AuditID, a later time,
// and outcome success.
func (l *trailLog) header() ib.RecordHeader {
	l.n++
	return ib.RecordHeader{AuditID: fmt.Sprintf("rec_%03d", l.n), At: l.at.Add(time.Duration(l.n) * time.Second), Outcome: ib.OutcomeSuccess}
}

func (l *trailLog) write(rec ib.Record) string {
	l.t.Helper()
	if err := l.sink.Record(context.Background(), rec); err != nil {
		l.t.Fatalf("Record: %v", err)
	}
	return rec.Header().AuditID
}

// open writes the session's open, which verifies Alice as its user.
func (l *trailLog) open() string {
	u := aliceUser
	l.userOpen, l.verified = l.write(&ib.SessionOpenRecord{
		RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenConverted, User: &u,
	}), aliceUser
	return l.userOpen
}

// user returns the user every record names and the open that verified them.
func (l *trailLog) user() (string, ib.User) {
	if l.userOpen == "" {
		return "", ib.User{}
	}
	return l.userOpen, l.verified
}

// reg is a registration to write.
type reg struct {
	agent, parent, parentRecord, session, previous string
	standIn                                        bool
}

func (l *trailLog) reg(r reg) string {
	userRecord, user := l.user()
	return l.write(&ib.RegistrationRecord{
		RecordHeader: l.header(), SessionID: "bs_1", UserRecord: userRecord, User: user, SessionRecord: r.session, HostSessionID: "host-" + r.agent, Owner: alice,
		Agent: ib.AgentRef{Subject: spiffe(r.agent)}, AgentID: r.agent, Definition: ib.DefinitionRef{Source: "global", Name: "reviewer"},
		New: r.previous == "", PreviousRecord: r.previous, Parent: ib.AgentRef{Subject: spiffeOrNone(r.parent)}, ParentRecord: r.parentRecord,
		StandInParent: r.standIn, LineageProvenance: ib.ProvenanceReportedByMecak8s,
	})
}

func spiffe(agent string) string { return "spiffe://agents.example.com/agent/" + agent }

func spiffeOrNone(agent string) string {
	if agent == "" {
		return ""
	}
	return spiffe(agent)
}

// deleg is a delegation to write.
type deleg struct {
	id, fromRun, from, toRun, to, toRecord, parent, previous string
	standIn, noRunOwner                                      bool
}

func (l *trailLog) deleg(d deleg) string {
	runOwner := alice
	if d.noRunOwner {
		runOwner = ib.Owner{}
	}
	userRecord, user := l.user()
	return l.write(&ib.DelegationRecord{
		RecordHeader: l.header(), SessionID: "bs_1", UserRecord: userRecord, User: user, DelegationID: d.id, Owner: alice, RunOwner: runOwner,
		DelegatingRun: d.fromRun, DelegatingAgent: ib.AgentRef{Subject: spiffe(d.from)},
		ReceivingRun: d.toRun, ReceivingAgent: ib.AgentRef{Subject: spiffe(d.to)}, ReceivingRecord: d.toRecord,
		ParentDelegationRecord: d.parent, PreviousRecord: d.previous, StandInDelegatingRun: d.standIn,
		LineageProvenance: ib.ProvenanceReportedByMecak8s,
	})
}

// call is a decision to write: agent calls as operation op.
type call struct {
	agent, op, jti, run, delegation, delegationRecord, registration string
}

func (l *trailLog) call(c call) string { return l.write(l.decision(c)) }

// decision returns the decision call writes.
func (l *trailLog) decision(c call) *ib.DecisionRecord {
	userRecord, user := l.user()
	return &ib.DecisionRecord{
		RecordHeader: l.header(), SessionID: "bs_1", ScheduleMark: l.mark, UserRecord: userRecord, User: user, OwnerVerified: userRecord != "", Owner: alice, RunOwner: alice, OperationID: c.op, AttemptID: "at-" + c.jti,
		Agent: ib.AgentRef{Subject: spiffe(c.agent)}, AgentID: c.agent,
		RunID: c.run, DelegationID: c.delegation, DelegationRecord: c.delegationRecord, RegistrationRecord: c.registration,
		Method: string(ib.MethodToolsCall), Server: "github", Tool: "github.issue_read",
		GatewayToken: ib.CredentialRef{Issuer: "https://as2.example.com", ID: c.jti},
	}
}

// joinedReport returns the call report of dec's attempt joined to dec, as the
// broker makes it: with dec's subjects and target.
func joinedReport(dec *ib.DecisionRecord) ib.CallReport {
	return ib.CallReport{
		SessionID: "bs_1", OperationID: dec.OperationID, AttemptID: dec.AttemptID,
		DecisionRecord: dec.AuditID, DecisionSubjects: dec.Subjects(),
		CallTarget: ib.CallTarget{
			Method: dec.Method, Server: dec.Server, Tool: dec.Tool, RunID: dec.RunID,
			RegistrationRecord: dec.RegistrationRecord, DelegationRecord: dec.DelegationRecord,
		},
		ReportProvenance: ib.ProvenanceReportedByMecak8s,
	}
}

// rollBack writes a refusal superseding id.
func (l *trailLog) rollBack(id string) string {
	h := l.header()
	h.Outcome, h.Code, h.Supersedes = ib.OutcomeError, ib.CodeUnavailable, id
	return l.write(&ib.DecisionRecord{RecordHeader: h, SessionID: "bs_1", Owner: alice, OperationID: "op-rolled", Method: string(ib.MethodToolsCall)})
}

// gateway writes a gateway event naming subjects and the acting agent act.
func (l *trailLog) gateway(id string, subjects map[string]string, act string) string {
	l.t.Helper()
	ev := map[string]any{
		"audit_id": id, "type": "mcp_tool_call", "outcome": "success", "component": "vmcp-server",
		"logged_at": l.at, "subjects": subjects,
	}
	if act != "" {
		ev["delegation"] = map[string]any{"chain": []map[string]string{{"iss": "https://as1.example.com", "sub": act}}, "truncated": false}
	}
	b, err := json.Marshal(ev)
	if err != nil {
		l.t.Fatal(err)
	}
	l.buf.Write(append(b, '\n'))
	return id
}

// walk reads the log and walks from start.
func (l *trailLog) walk(start lineage.Start) lineage.Trail {
	l.t.Helper()
	return walkLines(l.t, l.buf.Bytes(), start)
}

func walkLines(t *testing.T, lines []byte, start lineage.Start) lineage.Trail {
	t.Helper()
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(lines)); err != nil {
		t.Fatalf("Read: %v", err)
	}
	trail, err := x.Trace(start)
	if err != nil {
		t.Fatalf("Trace(%+v): %v", start, err)
	}
	return trail
}

func records(c *lineage.Chain) []string {
	var out []string
	for _, l := range c.Links {
		out = append(out, l.Record)
	}
	return out
}

// tree writes a session with main, its reviewer, and the reviewer's
// specialist, main's run R1 delegated to the reviewer's R2 and that to the
// specialist's R3, and the specialist's call op-1.
type tree struct {
	open, main, reviewer, specialist, d1, d2, decision string
}

func writeTree(l *trailLog) tree {
	var tr tree
	tr.open = l.open()
	tr.main = l.reg(reg{agent: "ag_main", session: tr.open})
	tr.reviewer = l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: tr.main, session: tr.open})
	tr.specialist = l.reg(reg{agent: "ag_spec", parent: "ag_rev", parentRecord: tr.reviewer, session: tr.open})
	tr.d1 = l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_rev", toRecord: tr.reviewer})
	tr.d2 = l.deleg(deleg{id: "D2", fromRun: "R2", from: "ag_rev", toRun: "R3", to: "ag_spec", toRecord: tr.specialist, parent: tr.d1})
	tr.decision = l.call(call{agent: "ag_spec", op: "op-1", jti: "gw-1", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	return tr
}

func TestATreeWalksToItsRootsAndUser(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	trail := l.walk(lineage.Start{Record: tr.decision})
	if !trail.Complete || trail.StartRecord != tr.decision {
		t.Fatalf("trail = %+v, want a complete one from %s", trail, tr.decision)
	}
	if got := records(trail.Delegation); !slices.Equal(got, []string{tr.d2, tr.d1}) || trail.Delegation.End != lineage.EndRoot || trail.Delegation.RootRun != "R1" || trail.Delegation.Run != "R3" {
		t.Fatalf("delegation chain = %+v, want D2, D1 from R3 to root run R1", trail.Delegation)
	}
	if got := records(trail.Creation); !slices.Equal(got, []string{tr.specialist, tr.reviewer, tr.main}) || trail.Creation.End != lineage.EndRoot {
		t.Fatalf("creation ancestry = %+v, want specialist, reviewer, main", trail.Creation)
	}
	s := trail.Session
	if s.Record != tr.open || s.SessionID != "bs_1" || s.User == nil || s.User.ID != "u-alice" || s.User.Provenance != "verified" || s.Owner.ID != alice.Subject {
		t.Fatalf("session = %+v, user %+v, want %s and verified user u-alice", s, s.User, tr.open)
	}
	if trail.Disagreements != nil {
		t.Fatalf("disagreements = %+v, want none", trail.Disagreements)
	}
}

func TestARootRunHasNoDelegations(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	dec := l.call(call{agent: "ag_main", op: "op-main", jti: "gw-main", run: "R1", registration: tr.main})
	trail := l.walk(lineage.Start{Record: dec})
	if !trail.Complete || len(trail.Delegation.Links) != 0 || trail.Delegation.End != lineage.EndRoot || trail.Delegation.RootRun != "R1" {
		t.Fatalf("main's call trail = %+v, delegation %+v; want root run R1 and no delegations", trail, trail.Delegation)
	}
}

// TestAGatewayEventJoinsItsDecision: a gateway event leads to the decision
// its token's jti names, not to a later attempt of the same operation; one
// with no jti leads to its operation's decision. A jti no decision names is
// unresolved rather than joined by operation, and its act.sub then leads to
// the agent's creation ancestry only. An act.sub the decision does not name
// is malformed.
func TestAGatewayEventJoinsItsDecision(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	retry := l.call(call{agent: "ag_spec", op: "op-1", jti: "gw-1b", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	byToken := l.gateway("gw_a", map[string]string{"gateway_token_jti": "gw-1", "operation_id": "op-1"}, spiffe("ag_spec"))
	byOperation := l.gateway("gw_b", map[string]string{"operation_id": "op-1"}, spiffe("ag_spec"))
	for start, want := range map[lineage.Start]string{
		{Record: byToken}: tr.decision, {GatewayTokenJTI: "gw-1"}: tr.decision,
		{Record: byOperation}: retry, {OperationID: "op-1"}: retry,
	} {
		trail := l.walk(start)
		if !trail.Complete || trail.Decision != want || len(trail.Delegation.Links) != 2 {
			t.Fatalf("walk from %+v = %+v, want the complete trail of decision %s", start, trail, want)
		}
	}

	unknown := l.gateway("gw_c", map[string]string{"gateway_token_jti": "gw-unknown", "operation_id": "op-1"}, spiffe("ag_spec"))
	actOnly := l.gateway("gw_d", map[string]string{"user_id": "u-alice"}, spiffe("ag_spec"))
	for _, start := range []string{unknown, actOnly} {
		trail := l.walk(lineage.Start{Record: start})
		if trail.Complete || trail.Decision != "" || trail.Session.Stop == nil {
			t.Fatalf("trail from %s = %+v, want no decision or session", start, trail)
		}
		if d := trail.Delegation; d.End != lineage.EndIncomplete || d.Stop.Reason != lineage.ReasonUnresolved {
			t.Fatalf("delegation from %s = %+v, want unresolved", start, d)
		}
		if got := records(trail.Creation); !slices.Equal(got, []string{tr.specialist, tr.reviewer, tr.main}) || trail.Creation.End != lineage.EndRoot {
			t.Fatalf("creation from %s = %+v, want specialist, reviewer, main", start, trail.Creation)
		}
	}
	if s := l.walk(lineage.Start{Record: unknown}).Delegation.Stop; !strings.Contains(s.Detail, "gw-unknown") {
		t.Fatalf("stop = %+v, want it to name the unmatched token", s)
	}

	// Two decisions naming one token: the join is malformed, not the first.
	twice := l.call(call{agent: "ag_main", op: "op-twice", jti: "gw-main-1", run: "R1", registration: tr.main})
	l.call(call{agent: "ag_main", op: "op-twice-2", jti: "gw-main-1", run: "R1", registration: tr.main})
	if s := l.walk(lineage.Start{GatewayTokenJTI: "gw-main-1"}).Delegation.Stop; s == nil || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("walk from a token two decisions name (one is %s) stops at %+v, want malformed", twice, s)
	}

	impostor := l.gateway("gw_e", map[string]string{"gateway_token_jti": "gw-1"}, spiffe("ag_rev"))
	trail := l.walk(lineage.Start{Record: impostor})
	if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.decision || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("trail with another acting agent = %+v, want malformed at %s", trail, tr.decision)
	}
}

// TestAMissingReferenceIsUnresolved: a record that names a delegation,
// parent, or session but no record of it, or names no registration or run,
// stops the chain as unresolved rather than ending it early.
func TestAMissingReferenceIsUnresolved(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	orphan := l.reg(reg{agent: "ag_orphan", parent: "ag_main", session: tr.open})
	sessionless := l.reg(reg{agent: "ag_nosession", parent: "ag_main", parentRecord: tr.main})
	for name, tc := range map[string]struct {
		start lineage.Start
		chain func(lineage.Trail) *lineage.Chain
	}{
		"delegation without its record": {
			lineage.Start{Record: l.call(call{agent: "ag_spec", op: "op-a", jti: "gw-a", run: "R3", delegation: "D2", registration: tr.specialist})},
			func(tr lineage.Trail) *lineage.Chain { return tr.Delegation },
		},
		"no run": {
			lineage.Start{Record: l.call(call{agent: "ag_main", op: "op-b", jti: "gw-b", registration: tr.main})},
			func(tr lineage.Trail) *lineage.Chain { return tr.Delegation },
		},
		"no registration": {
			lineage.Start{Record: l.call(call{agent: "ag_main", op: "op-c", jti: "gw-c", run: "R1"})},
			func(tr lineage.Trail) *lineage.Chain { return tr.Creation },
		},
		"parent without its record": {
			lineage.Start{Record: orphan},
			func(tr lineage.Trail) *lineage.Chain { return tr.Creation },
		},
	} {
		t.Run(name, func(t *testing.T) {
			trail := l.walk(tc.start)
			if c := tc.chain(trail); trail.Complete || c.End != lineage.EndIncomplete || c.Stop.Reason != lineage.ReasonUnresolved {
				t.Fatalf("trail = %+v, chain %+v; want unresolved", trail, c)
			}
		})
	}
	trail := l.walk(lineage.Start{Record: sessionless})
	if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Reason != lineage.ReasonUnresolved || trail.Creation.End != lineage.EndRoot {
		t.Fatalf("trail = %+v, session %+v; want the session unresolved", trail, s)
	}
}

// TestAnUnreadableSessionIsIncomplete: a session record that is missing,
// rolled back, of another type, or names no owner leaves the trail
// incomplete although both chains end at their roots.
func TestAnUnreadableSessionIsIncomplete(t *testing.T) {
	for name, tc := range map[string]struct {
		open   func(l *trailLog) string
		reason lineage.Reason
	}{
		"missing":     {func(*trailLog) string { return "rec_missing" }, lineage.ReasonUnresolved},
		"rolled back": {func(l *trailLog) string { id := l.open(); l.rollBack(id); return id }, lineage.ReasonUnresolved},
		"another type": {func(l *trailLog) string {
			return l.reg(reg{agent: "ag_other"})
		}, lineage.ReasonMalformed},
		"no owner": {func(l *trailLog) string {
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenTokenless})
		}, lineage.ReasonMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			open := tc.open(l)
			main := l.reg(reg{agent: "ag_main", session: open})
			dec := l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})
			trail := l.walk(lineage.Start{Record: dec})
			if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Record != open || s.Stop.Reason != tc.reason ||
				trail.Creation.End != lineage.EndRoot || trail.Delegation.End != lineage.EndRoot {
				t.Fatalf("trail = %+v, session %+v; want both chains at their roots and the session %s at %s", trail, s, tc.reason, open)
			}
		})
	}
}

// TestARecordThatDisagreesWithItsReferenceIsMalformed: a delegation that
// receives another run or agent than the one acting under it, a parent
// registration of another agent than its child names, and an earlier
// report of another delegation each stop the chain as malformed.
func TestARecordThatDisagreesWithItsReferenceIsMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	other := l.reg(reg{agent: "ag_other", parent: "ag_main", parentRecord: tr.main, session: tr.open})
	wrongRun := l.deleg(deleg{id: "D2", fromRun: "R2", from: "ag_rev", toRun: "R9", to: "ag_spec", toRecord: tr.specialist, parent: tr.d1})
	wrongParentRun := l.deleg(deleg{id: "D3", fromRun: "R7", from: "ag_rev", toRun: "R3", to: "ag_spec", toRecord: tr.specialist, parent: tr.d1})
	wrongParentAgent := l.deleg(deleg{id: "D3", fromRun: "R2", from: "ag_other", toRun: "R3", to: "ag_spec", toRecord: tr.specialist, parent: tr.d1})
	wrongPrevious := l.deleg(deleg{id: "D2", fromRun: "R2", from: "ag_rev", toRun: "R3", to: "ag_spec", toRecord: tr.specialist, parent: tr.d1, previous: tr.d1})
	misparented := l.reg(reg{agent: "ag_child", parent: "ag_rev", parentRecord: other, session: tr.open})
	for name, tc := range map[string]struct {
		call     call
		at       string
		creation bool
	}{
		"receiving run":       {call{agent: "ag_spec", op: "op-a", jti: "gw-a", run: "R3", delegation: "D2", delegationRecord: wrongRun, registration: tr.specialist}, wrongRun, false},
		"receiving agent":     {call{agent: "ag_other", op: "op-b", jti: "gw-b", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: other}, tr.d2, false},
		"parent's run":        {call{agent: "ag_spec", op: "op-c", jti: "gw-c", run: "R3", delegation: "D3", delegationRecord: wrongParentRun, registration: tr.specialist}, tr.d1, false},
		"parent's agent":      {call{agent: "ag_spec", op: "op-d", jti: "gw-d", run: "R3", delegation: "D3", delegationRecord: wrongParentAgent, registration: tr.specialist}, tr.d1, false},
		"previous delegation": {call{agent: "ag_spec", op: "op-e", jti: "gw-e", run: "R3", delegation: "D2", delegationRecord: wrongPrevious, registration: tr.specialist}, tr.d1, false},
		"parent registration": {call{agent: "ag_child", op: "op-f", jti: "gw-f", run: "R1", registration: misparented}, other, true},
	} {
		t.Run(name, func(t *testing.T) {
			trail := l.walk(lineage.Start{Record: l.call(tc.call)})
			c := trail.Delegation
			if tc.creation {
				c = trail.Creation
			}
			if trail.Complete || c.End != lineage.EndIncomplete || c.Stop.Record != tc.at || c.Stop.Reason != lineage.ReasonMalformed {
				t.Fatalf("chain = %+v, stop %+v; want malformed at %s", c, c.Stop, tc.at)
			}
		})
	}
}

// TestAnOperationWhoseDecisionsDisagreeIsMalformed: each decision of one
// operation must name the same run, delegation, and delegation record, and
// the same registration or one that a later registration of the agent in
// the same session, under the same parent, links to; one that differs in
// any of these makes the join malformed.
func TestAnOperationWhoseDecisionsDisagreeIsMalformed(t *testing.T) {
	for name, change := range map[string]func(l *trailLog, tr tree, c *call){
		"run":               func(_ *trailLog, _ tree, c *call) { c.run = "R9" },
		"delegation":        func(_ *trailLog, _ tree, c *call) { c.delegation = "D9" },
		"delegation record": func(_ *trailLog, tr tree, c *call) { c.delegationRecord = tr.d1 },
		"another agent":     func(_ *trailLog, tr tree, c *call) { c.registration = tr.reviewer },
		"an unlinked registration": func(l *trailLog, tr tree, c *call) {
			c.registration = l.reg(reg{agent: "ag_spec", parent: "ag_rev", parentRecord: tr.reviewer, session: tr.open})
		},
		"a linked registration in another session": func(l *trailLog, tr tree, c *call) {
			c.registration = l.reg(reg{agent: "ag_spec", parent: "ag_rev", parentRecord: tr.reviewer, session: "rec_other", previous: tr.specialist})
		},
		"a linked registration under another parent": func(l *trailLog, tr tree, c *call) {
			c.registration = l.reg(reg{agent: "ag_spec", parent: "ag_main", parentRecord: tr.main, session: tr.open, previous: tr.specialist})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			tr := writeTree(l)
			c := call{agent: "ag_spec", op: "op-1", jti: "gw-2", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist}
			change(l, tr, &c)
			newer := l.call(c)
			// The join stops at the newer decision, before its own chains.
			trail := l.walk(lineage.Start{OperationID: "op-1"})
			if s := trail.Delegation.Stop; trail.Complete || trail.Decision != "" || s == nil || s.Record != newer || s.Reason != lineage.ReasonMalformed {
				t.Fatalf("trail = %+v, stop %+v; want a malformed join at %s", trail, s, newer)
			}
		})
	}
}

// TestAStandInMarkEndsTheChainAtTheRunOwner: a member of a team created
// over the API is registered under main and delegated from a run of main,
// both marked; each chain ends at its mark, the delegation's at the user who
// ran the team.
func TestAStandInMarkEndsTheChainAtTheRunOwner(t *testing.T) {
	l := newLog(t)
	open := l.open()
	main := l.reg(reg{agent: "ag_main", session: open})
	member := l.reg(reg{agent: "ag_member", parent: "ag_main", parentRecord: main, session: open, standIn: true})
	d := l.deleg(deleg{id: "D1", fromRun: "R-team", from: "ag_main", toRun: "R2", to: "ag_member", toRecord: member, standIn: true})
	dec := l.call(call{agent: "ag_member", op: "op-m", jti: "gw-m", run: "R2", delegation: "D1", delegationRecord: d, registration: member})
	for _, start := range []string{dec, d} {
		trail := l.walk(lineage.Start{Record: start})
		if !trail.Complete || trail.Disagreements != nil {
			t.Fatalf("trail from %s = %+v, want complete with no disagreement", start, trail)
		}
		c := trail.Delegation
		if c.End != lineage.EndStandIn || !slices.Equal(records(c), []string{d}) || !c.Links[0].StandIn ||
			c.RunOwner == nil || c.RunOwner.ID != alice.Subject || c.RootRun != "" {
			t.Fatalf("delegation chain = %+v, want D1 ending at stand-in run owner %s", c, alice.Subject)
		}
		if cr := trail.Creation; cr.End != lineage.EndStandIn || !slices.Equal(records(cr), []string{member}) {
			t.Fatalf("creation = %+v, want the member alone, ending at its stand-in mark", cr)
		}
	}
	trail := l.walk(lineage.Start{Record: member})
	if trail.Delegation != nil || trail.Creation.End != lineage.EndStandIn || !trail.Complete {
		t.Fatalf("trail from the member's registration = %+v, want creation alone, ending at its stand-in mark", trail)
	}
}

// TestAStandInWithoutItsRunOwnerIsMalformed: the walk ends a stand-in chain
// at the run owner, so a stand-in delegation that names none is malformed.
func TestAStandInWithoutItsRunOwnerIsMalformed(t *testing.T) {
	l := newLog(t)
	open := l.open()
	main := l.reg(reg{agent: "ag_main", session: open})
	member := l.reg(reg{agent: "ag_member", parent: "ag_main", parentRecord: main, session: open, standIn: true})
	d := l.deleg(deleg{id: "D1", fromRun: "R-team", from: "ag_main", toRun: "R2", to: "ag_member", toRecord: member, standIn: true, noRunOwner: true})
	trail := l.walk(lineage.Start{Record: d})
	if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Record != d || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("delegation chain = %+v, want malformed at %s", trail.Delegation, d)
	}
}

// TestDisagreeingStandInMarksEndEachChainAtItsOwn: the broker does not check
// that a delegation's mark matches its receiving instance's, so each chain
// ends at its own mark and the walk names the disagreement.
func TestDisagreeingStandInMarksEndEachChainAtItsOwn(t *testing.T) {
	for _, delegationMark := range []bool{true, false} {
		t.Run(fmt.Sprintf("delegation marked %t", delegationMark), func(t *testing.T) {
			l := newLog(t)
			open := l.open()
			main := l.reg(reg{agent: "ag_main", session: open})
			member := l.reg(reg{agent: "ag_member", parent: "ag_main", parentRecord: main, session: open, standIn: !delegationMark})
			d := l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_member", toRecord: member, standIn: delegationMark})
			dec := l.call(call{agent: "ag_member", op: "op-m", jti: "gw-m", run: "R2", delegation: "D1", delegationRecord: d, registration: member})
			trail := l.walk(lineage.Start{Record: dec})
			want := []lineage.Disagreement{{Delegation: d, DelegationStandIn: delegationMark, Registration: member, RegistrationStandIn: !delegationMark}}
			if !slices.Equal(trail.Disagreements, want) {
				t.Fatalf("disagreements = %+v, want %+v", trail.Disagreements, want)
			}
			wantDelegation, wantCreation := lineage.EndRoot, lineage.EndStandIn
			creation := []string{member}
			if delegationMark {
				wantDelegation, wantCreation, creation = lineage.EndStandIn, lineage.EndRoot, []string{member, main}
			}
			if trail.Delegation.End != wantDelegation || trail.Creation.End != wantCreation || !slices.Equal(records(trail.Creation), creation) {
				t.Fatalf("delegation ends %s, creation %v ends %s; want %s, %v, %s",
					trail.Delegation.End, records(trail.Creation), trail.Creation.End, wantDelegation, creation, wantCreation)
			}
		})
	}
}

// TestAParentDelegationsDisagreementIsReported: a disagreement on a
// delegation above the first is reported too.
func TestAParentDelegationsDisagreementIsReported(t *testing.T) {
	l := newLog(t)
	open := l.open()
	main := l.reg(reg{agent: "ag_main", session: open})
	rev := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: main, session: open})
	spec := l.reg(reg{agent: "ag_spec", parent: "ag_rev", parentRecord: rev, session: open})
	d1 := l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_rev", toRecord: rev, standIn: true})
	d2 := l.deleg(deleg{id: "D2", fromRun: "R2", from: "ag_rev", toRun: "R3", to: "ag_spec", toRecord: spec, parent: d1})
	dec := l.call(call{agent: "ag_spec", op: "op-1", jti: "gw-1", run: "R3", delegation: "D2", delegationRecord: d2, registration: spec})
	trail := l.walk(lineage.Start{Record: dec})
	want := []lineage.Disagreement{{Delegation: d1, DelegationStandIn: true, Registration: rev}}
	if !slices.Equal(trail.Disagreements, want) || trail.Delegation.End != lineage.EndStandIn || trail.Creation.End != lineage.EndRoot {
		t.Fatalf("trail = %+v, want D1's disagreement, the delegation chain at its mark, creation at the root", trail)
	}
}

// TestRepeatedRecordsAreOneLink: a re-registration and a re-reported
// delegation each name the earlier record, and the walk follows both back
// as one link, recording when the first was written.
func TestRepeatedRecordsAreOneLink(t *testing.T) {
	l := newLog(t)
	open := l.open()
	main := l.reg(reg{agent: "ag_main", session: open})
	first := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: main, session: open})
	d1 := l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_rev", toRecord: first})
	again := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: main, session: open, previous: first})
	d1again := l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_rev", toRecord: again, previous: d1})
	dec := l.call(call{agent: "ag_rev", op: "op-r", jti: "gw-r", run: "R2", delegation: "D1", delegationRecord: d1again, registration: again})
	trail := l.walk(lineage.Start{Record: dec})
	if !trail.Complete || len(trail.Creation.Links) != 2 || len(trail.Delegation.Links) != 1 {
		t.Fatalf("trail = %+v, want the reviewer and main, and one delegation", trail)
	}
	r, d := trail.Creation.Links[0], trail.Delegation.Links[0]
	// The reviewer was first registered before D1 was first reported.
	if r.Record != again || !slices.Equal(r.Previous, []string{first}) || !r.FirstLoggedAt.Before(d.FirstLoggedAt) {
		t.Fatalf("reviewer link = %+v, want %s naming %s", r, again, first)
	}
	if d.Record != d1again || !slices.Equal(d.Previous, []string{d1}) {
		t.Fatalf("delegation link = %+v, want %s naming %s", d, d1again, d1)
	}

	// An earlier record of another agent or delegation is malformed.
	other := l.reg(reg{agent: "ag_other", parent: "ag_main", parentRecord: main, session: open})
	wrong := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: main, session: open, previous: other})
	trail = l.walk(lineage.Start{Record: wrong})
	if s := trail.Creation.Stop; s == nil || s.Record != other || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("creation = %+v, want malformed at %s", trail.Creation, other)
	}
}

// TestARolledBackRecordIsSkipped: a refusal superseding a record rolls it
// back; a decision rolled back joins no gateway event, a registration rolled
// back resolves no reference, and an agent's walk ignores it.
func TestARolledBackRecordIsSkipped(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	refusal := l.rollBack(tr.decision)
	trail := l.walk(lineage.Start{GatewayTokenJTI: "gw-1"})
	if trail.Complete || trail.Delegation.Stop == nil || trail.Delegation.Stop.Reason != lineage.ReasonUnresolved {
		t.Fatalf("walk from the rolled-back decision's token = %+v, want unresolved", trail)
	}
	// Its chains are whole, but it took no effect, so the trail is not
	// complete.
	if trail := l.walk(lineage.Start{Record: tr.decision}); trail.RolledBackBy != refusal || trail.Complete || trail.Session.Stop != nil ||
		trail.Creation.End != lineage.EndRoot || trail.Delegation.End != lineage.EndRoot {
		t.Fatalf("walk from the rolled-back decision = %+v, want whole chains, marked rolled back by %s and not complete", trail, refusal)
	}

	late := l.reg(reg{agent: "ag_late", parent: "ag_main", parentRecord: tr.main, session: tr.open})
	l.rollBack(late)
	child := l.reg(reg{agent: "ag_child", parent: "ag_late", parentRecord: late, session: tr.open})
	trail = l.walk(lineage.Start{Record: child})
	if s := trail.Creation.Stop; s == nil || s.Record != late || s.Reason != lineage.ReasonUnresolved || !strings.Contains(s.Detail, "rolled it back") {
		t.Fatalf("creation = %+v, want unresolved at rolled-back %s", trail.Creation, late)
	}
	trail = l.walk(lineage.Start{Agent: spiffe("ag_late")})
	if trail.Creation.Stop == nil || trail.Creation.Stop.Reason != lineage.ReasonUnresolved {
		t.Fatalf("walk from the rolled-back agent = %+v, want no registration", trail.Creation)
	}
}

// TestCyclesAndDeepChainsAreTruncated: a cycle, or a chain past the nesting
// cap, stops the walk as truncated, never as a complete shorter chain.
func TestCyclesAndDeepChainsAreTruncated(t *testing.T) {
	t.Run("delegation cycle", func(t *testing.T) {
		l := newLog(t)
		tr := writeTree(l)
		// rec_008 names rec_009 as its parent delegation, which names rec_008.
		d := l.deleg(deleg{id: "DA", fromRun: "RB", from: "ag_rev", toRun: "RA", to: "ag_spec", toRecord: tr.specialist, parent: "rec_009"})
		l.deleg(deleg{id: "DB", fromRun: "RA", from: "ag_spec", toRun: "RB", to: "ag_rev", toRecord: tr.reviewer, parent: d})
		trail := l.walk(lineage.Start{Record: d})
		if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Reason != lineage.ReasonTruncated || s.Record != d {
			t.Fatalf("delegation chain = %+v, want truncated at %s", trail.Delegation, d)
		}
	})
	t.Run("previous cycle", func(t *testing.T) {
		l := newLog(t)
		open := l.open()
		// rec_002 names rec_003 as its previous registration, which names rec_002.
		a := l.reg(reg{agent: "ag_a", session: open, previous: "rec_003"})
		l.reg(reg{agent: "ag_a", session: open, previous: a})
		trail := l.walk(lineage.Start{Record: a})
		if s := trail.Creation.Stop; trail.Complete || s == nil || s.Reason != lineage.ReasonTruncated || s.Record != a {
			t.Fatalf("creation = %+v, want truncated at %s", trail.Creation, a)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		l := newLog(t)
		open := l.open()
		// rec_002 names rec_003 as its parent, which names rec_002.
		a := l.reg(reg{agent: "ag_a", parent: "ag_b", parentRecord: "rec_003", session: open})
		l.reg(reg{agent: "ag_b", parent: "ag_a", parentRecord: a, session: open})
		trail := l.walk(lineage.Start{Record: a})
		if s := trail.Creation.Stop; trail.Complete || s == nil || s.Reason != lineage.ReasonTruncated || s.Record != a {
			t.Fatalf("creation = %+v, want truncated at %s", trail.Creation, a)
		}
	})
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d past the cap", extra), func(t *testing.T) {
			l := newLog(t)
			open := l.open()
			parent := l.reg(reg{agent: "ag_0", session: open})
			run, delegation := "R0", ""
			for i := 1; i <= lineage.MaxLevels+extra; i++ {
				agent := fmt.Sprintf("ag_%d", i)
				parent = l.reg(reg{agent: agent, parent: fmt.Sprintf("ag_%d", i-1), parentRecord: parent, session: open})
				next := fmt.Sprintf("R%d", i)
				delegation = l.deleg(deleg{id: fmt.Sprintf("D%d", i), fromRun: run, from: fmt.Sprintf("ag_%d", i-1), toRun: next, to: agent, toRecord: parent, parent: delegation})
				run = next
			}
			dec := l.call(call{agent: fmt.Sprintf("ag_%d", lineage.MaxLevels+extra), op: "op-deep", jti: "gw-deep", run: run, delegation: fmt.Sprintf("D%d", lineage.MaxLevels+extra), delegationRecord: delegation, registration: parent})
			trail := l.walk(lineage.Start{Record: dec})
			if extra == 0 {
				if !trail.Complete || len(trail.Creation.Links) != lineage.MaxLevels+1 || len(trail.Delegation.Links) != lineage.MaxLevels {
					t.Fatalf("trail at the cap = %+v, want complete", trail)
				}
				return
			}
			for _, c := range []*lineage.Chain{trail.Delegation, trail.Creation} {
				if c.End != lineage.EndIncomplete || c.Stop.Reason != lineage.ReasonTruncated {
					t.Fatalf("chain past the cap = %+v, want truncated", c)
				}
			}
		})
	}
}

// TestNeitherOrderNorRepeatsMatter: the same records read in reverse, from
// two sources, with lines repeated, walk to the same trail; a torn line
// written again whole reads as the whole record.
func TestNeitherOrderNorRepeatsMatter(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	want, _ := json.Marshal(l.walk(lineage.Start{Record: tr.decision}))

	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	slices.Reverse(lines)
	torn := lines[len(lines)/2]
	shuffled := append([][]byte{torn[:len(torn)/3], []byte("\n"), []byte("plain log output\n")}, lines...)
	shuffled = append(shuffled, lines[:2]...)
	x := lineage.NewIndex()
	half := len(shuffled) / 2
	for _, part := range [][][]byte{shuffled[:half], shuffled[half:]} {
		if err := x.Read(bytes.NewReader(bytes.Join(part, nil))); err != nil {
			t.Fatal(err)
		}
	}
	trail, err := x.Trace(lineage.Start{Record: tr.decision})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(trail); !bytes.Equal(got, want) {
		t.Fatalf("trail from reordered sources = %s, want %s", got, want)
	}
	// The torn copy read after the whole line changes nothing either.
	if err := x.Read(bytes.NewReader(append(torn[:len(torn)/3:len(torn)/3], '\n'))); err != nil {
		t.Fatal(err)
	}
	if trail, _ := x.Trace(lineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail after a torn copy = %+v, want complete", trail)
	}
}

// TestARecordSentAgainIsOneRecord: the sink sends a record again with the
// same AuditID and logged_at, as after a write it could not confirm; only
// the logger's time differs, and the walk reads it as one record.
func TestARecordSentAgainIsOneRecord(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	time.Sleep(2 * time.Millisecond)
	if err := l.sink.Record(context.Background(), &ib.RegistrationRecord{
		RecordHeader: ib.RecordHeader{AuditID: tr.reviewer, At: l.at.Add(3 * time.Second), Outcome: ib.OutcomeSuccess},
		SessionID:    "bs_1", SessionRecord: tr.open, HostSessionID: "host-ag_rev", Owner: alice, UserRecord: tr.open, User: aliceUser,
		Agent: ib.AgentRef{Subject: spiffe("ag_rev")}, AgentID: "ag_rev", Definition: ib.DefinitionRef{Source: "global", Name: "reviewer"},
		New: true, Parent: ib.AgentRef{Subject: spiffe("ag_main")}, ParentRecord: tr.main, LineageProvenance: ib.ProvenanceReportedByMecak8s,
	}); err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(l.buf.Bytes(), []byte(`"audit_id":"`+tr.reviewer+`"`)); n != 2 {
		t.Fatalf("the reviewer's registration was written %d times, want 2", n)
	}
	if trail := l.walk(lineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail = %+v, creation %+v; want complete", trail, trail.Creation)
	}
}

// TestUnreadableRecordsAreMalformed: a torn line, two different records with
// one AuditID, a record missing its stand-in mark, and a reference to a
// record of another type each stop the chain as malformed.
func TestUnreadableRecordsAreMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	edit := func(id string, f func([]byte) []byte) []byte {
		var out []byte
		for _, line := range lines {
			if bytes.Contains(line, []byte(`"audit_id":"`+id+`"`)) {
				line = f(line)
			}
			out = append(out, line...)
		}
		return out
	}
	for name, logged := range map[string][]byte{
		"torn": edit(tr.reviewer, func(b []byte) []byte { return append(b[:len(b)/2:len(b)/2], '\n') }),
		"duplicate": edit(tr.reviewer, func(b []byte) []byte {
			return append(slices.Clone(b), bytes.Replace(b, []byte("ag_rev"), []byte("ag_xxx"), 1)...)
		}),
		"unmarked": edit(tr.reviewer, func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"stand_in_parent":false`), []byte(`"x":false`), 1)
		}),
		"wrong type": edit(tr.reviewer, func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"type":"mecatl_instance_registered"`), []byte(`"type":"mecatl_delegation"`), 1)
		}),
		"another component": edit(tr.reviewer, func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"component":"mecatl-broker"`), []byte(`"component":"mecak8s"`), 1)
		}),
		"a refusal": edit(tr.reviewer, func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"outcome":"success"`), []byte(`"outcome":"denied"`), 1)
		}),
		"unknown version": edit(tr.reviewer, func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"version":"mecatl_instance_registered/1"`), []byte(`"version":"mecatl_instance_registered/2"`), 1)
		}),
	} {
		t.Run(name, func(t *testing.T) {
			trail := walkLines(t, logged, lineage.Start{Record: tr.decision})
			if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.reviewer || s.Reason != lineage.ReasonMalformed {
				t.Fatalf("creation = %+v, want malformed at %s", trail.Creation, tr.reviewer)
			}
			if !slices.Equal(records(trail.Creation), []string{tr.specialist}) {
				t.Fatalf("creation links = %v, want only the specialist before the stop", records(trail.Creation))
			}
		})
	}
}

func TestAnUnreadableStartDelegationStopsBothChains(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	torn := bytes.ReplaceAll(l.buf.Bytes(), []byte(`"stand_in_delegating_run":false,"receiving"`), []byte(`"receiving"`))
	trail := walkLines(t, torn, lineage.Start{Record: tr.d2})
	for _, c := range []*lineage.Chain{trail.Delegation, trail.Creation} {
		if c.Stop == nil || c.Stop.Record != tr.d2 || c.Stop.Reason != lineage.ReasonMalformed {
			t.Fatalf("chain = %+v, want malformed at the start delegation %s", c, tr.d2)
		}
	}
	if trail.Session == nil || trail.Session.Stop != trail.Creation.Stop {
		t.Fatalf("session = %+v, want the creation ancestry's stop", trail.Session)
	}
}

func TestAWalkNeedsOneReadableStart(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	l.gateway("gw_none", map[string]string{"user_id": "u-alice"}, "")
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(l.buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	for _, start := range []lineage.Start{
		{},
		{Record: tr.decision, OperationID: "op-1"},
		{Record: "rec_missing"},
		{Record: tr.open},
		{Record: "gw_none"},
	} {
		if _, err := x.Trace(start); !errors.Is(err, lineage.ErrStart) {
			t.Errorf("Trace(%+v) = %v, want ErrStart", start, err)
		}
	}
}

func TestReadRefusesAnOverlongLine(t *testing.T) {
	err := lineage.NewIndex().Read(strings.NewReader(strings.Repeat("x", 17<<20)))
	if !errors.Is(err, lineage.ErrLineTooLong) {
		t.Fatalf("Read = %v, want ErrLineTooLong", err)
	}
}

// TestOnlyTheBrokerRollsBack: a mecatl.supersedes from another component
// does not roll a broker record back.
func TestOnlyTheBrokerRollsBack(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	_, _ = fmt.Fprintf(&l.buf, `{"audit_id":"gw_x","type":"mcp_tool_call","component":"vmcp-server","outcome":"error","metadata":{"extra":{"mecatl.supersedes":%q}}}`+"\n", tr.reviewer)
	if trail := l.walk(lineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail = %+v, creation %+v; want complete", trail, trail.Creation)
	}
}

// TestUnparseableCallDataStopsBothChains: a decision whose data does not
// parse stops both chains at it.
func TestUnparseableCallDataStopsBothChains(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	broken := bytes.ReplaceAll(l.buf.Bytes(), []byte(`"lineage":{"run":"R3"`), []byte(`"lineage":{"run":3`))
	trail := walkLines(t, broken, lineage.Start{Record: tr.decision})
	for _, c := range []*lineage.Chain{trail.Delegation, trail.Creation} {
		if c.Stop == nil || c.Stop.Record != tr.decision || c.Stop.Reason != lineage.ReasonMalformed {
			t.Fatalf("chain = %+v, want malformed at %s", c, tr.decision)
		}
	}
}

// TestAnAgentWalksFromItsLatestRegistration: a walk from an agent alone
// follows its latest registration, which names the earlier one.
func TestAnAgentWalksFromItsLatestRegistration(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	again := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: tr.main, session: tr.open, previous: tr.reviewer})
	trail := l.walk(lineage.Start{Agent: spiffe("ag_rev")})
	if got := trail.Creation.Links; len(got) != 2 || got[0].Record != again || !slices.Equal(got[0].Previous, []string{tr.reviewer}) {
		t.Fatalf("creation = %+v, want %s naming %s, then main", trail.Creation, again, tr.reviewer)
	}
	if trail.Complete || trail.Session.Stop == nil || trail.Delegation.Stop == nil {
		t.Fatalf("trail = %+v, want the session and run unresolved", trail)
	}
}

// TestTheFirstRegistrationMustBeOfTheActingAgent: a call, or a delegation
// start, that names the registration of another agent than the one acting
// or receiving stops the creation ancestry as malformed at it.
func TestTheFirstRegistrationMustBeOfTheActingAgent(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	dec := l.call(call{agent: "ag_spec", op: "op-x", jti: "gw-x", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.reviewer})
	trail := l.walk(lineage.Start{Record: dec})
	if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.reviewer || s.Reason != lineage.ReasonMalformed ||
		!strings.Contains(s.Detail, spiffe("ag_spec")) {
		t.Fatalf("creation = %+v, stop %+v; want malformed at %s, naming the acting agent", trail.Creation, s, tr.reviewer)
	}
	if trail.Session == nil || trail.Session.Stop != trail.Creation.Stop {
		t.Fatalf("session = %+v, want it stopped where the creation ancestry stopped", trail.Session)
	}
}

// TestADelegationsReceivingRegistrationMustBeOfItsReceivingAgent: a
// delegation, or a parent delegation, whose receiving registration is of
// another agent than its receiving agent stops the chain at it; a
// delegation start then stops both chains there.
func TestADelegationsReceivingRegistrationMustBeOfItsReceivingAgent(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	start := l.deleg(deleg{id: "D9", fromRun: "R1", from: "ag_main", toRun: "R9", to: "ag_spec", toRecord: tr.reviewer})
	trail := l.walk(lineage.Start{Record: start})
	for _, c := range []*lineage.Chain{trail.Delegation, trail.Creation} {
		if s := c.Stop; trail.Complete || s == nil || s.Record != start || s.Reason != lineage.ReasonMalformed || !strings.Contains(s.Detail, tr.reviewer) {
			t.Fatalf("chain = %+v, stop %+v; want malformed at %s, naming %s", c, s, start, tr.reviewer)
		}
	}
	parent := l.deleg(deleg{id: "D1", fromRun: "R1", from: "ag_main", toRun: "R2", to: "ag_rev", toRecord: tr.main})
	child := l.deleg(deleg{id: "D2", fromRun: "R2", from: "ag_rev", toRun: "R3", to: "ag_spec", toRecord: tr.specialist, parent: parent})
	dec := l.call(call{agent: "ag_spec", op: "op-p", jti: "gw-p", run: "R3", delegation: "D2", delegationRecord: child, registration: tr.specialist})
	if s := l.walk(lineage.Start{Record: dec}).Delegation.Stop; s == nil || s.Record != parent || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("delegation chain stops at %+v, want malformed at the parent %s", s, parent)
	}
}

// TestACallsDelegationMustBeTheOneItsRecordReports: a call that names one
// delegation but the record of another stops the chain at that record.
func TestACallsDelegationMustBeTheOneItsRecordReports(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	dec := l.call(call{agent: "ag_spec", op: "op-d", jti: "gw-d", run: "R3", delegation: "D9", delegationRecord: tr.d2, registration: tr.specialist})
	if s := l.walk(lineage.Start{Record: dec}).Delegation.Stop; s == nil || s.Record != tr.d2 || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("delegation chain stops at %+v, want malformed at %s", s, tr.d2)
	}
}

// TestEveryVersionOfAConflictIsSearched: when two different records share
// an AuditID, a decision that only the later version names still makes the
// join malformed, whichever order the lines arrive in.
func TestEveryVersionOfAConflictIsSearched(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	var decision []byte
	for _, line := range lines {
		if bytes.Contains(line, []byte(`"audit_id":"`+tr.decision+`"`)) {
			decision = line
		}
	}
	other := bytes.ReplaceAll(decision, []byte(`"gw-1"`), []byte(`"gw-later"`))
	for name, extra := range map[string][][]byte{"later version second": {decision, other}, "later version first": {other, decision}} {
		t.Run(name, func(t *testing.T) {
			var out []byte
			for _, line := range lines {
				if !bytes.Equal(line, decision) {
					out = append(out, line...)
				}
			}
			for _, line := range extra {
				out = append(out, line...)
			}
			for _, jti := range []string{"gw-1", "gw-later"} {
				trail := walkLines(t, out, lineage.Start{GatewayTokenJTI: jti})
				if s := trail.Delegation.Stop; s == nil || s.Record != tr.decision || s.Reason != lineage.ReasonMalformed {
					t.Fatalf("walk from %s stops at %+v, want malformed at %s", jti, s, tr.decision)
				}
			}
		})
	}
}

// TestADecisionWhoseDataDoesNotParseMakesTheJoinMalformed: a successful
// decision whose envelope reads but whose data does not parse may be the
// decision of its token or operation, so the join is malformed rather than
// joining an earlier attempt or none.
func TestADecisionWhoseDataDoesNotParseMakesTheJoinMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	retry := l.call(call{agent: "ag_spec", op: "op-1", jti: "gw-1b", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	var out []byte
	for line := range bytes.Lines(l.buf.Bytes()) {
		if bytes.Contains(line, []byte(`"audit_id":"`+retry+`"`)) {
			line = bytes.Replace(line, []byte(`"lineage":{"run":"R3"`), []byte(`"lineage":{"run":3`), 1)
		}
		out = append(out, line...)
	}
	for _, start := range []lineage.Start{{OperationID: "op-1"}, {GatewayTokenJTI: "gw-1b"}} {
		trail := walkLines(t, out, start)
		if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Record != retry || s.Reason != lineage.ReasonMalformed {
			t.Fatalf("walk from %+v = %+v, stop %+v; want malformed at %s", start, trail, s, retry)
		}
	}
}

// TestASessionOfAnotherSessionOrOwnerIsMalformed: an open of another broker
// session, or of another owner, than the registration names is malformed,
// so the trail names no user.
func TestASessionOfAnotherSessionOrOwnerIsMalformed(t *testing.T) {
	bob := ib.Owner{Issuer: alice.Issuer, Subject: "bob-17"}
	for name, open := range map[string]func(l *trailLog) string{
		"session": func(l *trailLog) string {
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_2", NewSession: true, Kind: ib.OpenConverted,
				User: &ib.User{Owner: alice, Issuer: "https://as1.example.com", Subject: "u-alice"}})
		},
		"owner": func(l *trailLog) string {
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenConverted,
				User: &ib.User{Owner: bob, Issuer: "https://as1.example.com", Subject: "u-bob"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			o := open(l)
			main := l.reg(reg{agent: "ag_main", session: o})
			trail := l.walk(lineage.Start{Record: l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})})
			if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Record != o || s.Stop.Reason != lineage.ReasonMalformed || s.Owner != nil || s.User != nil {
				t.Fatalf("session = %+v, want malformed at %s with no owner or user", s, o)
			}
		})
	}
}

// TestAWalkThatReachesNoRegistrationStopsTheSession: when the walk stops
// before a registration, the session carries the same stop.
func TestAWalkThatReachesNoRegistrationStopsTheSession(t *testing.T) {
	l := newLog(t)
	writeTree(l)
	for name, start := range map[string]lineage.Start{
		"no registration":      {Record: l.call(call{agent: "ag_main", op: "op-n", jti: "gw-n", run: "R1"})},
		"another acting agent": {Record: l.gateway("gw_e", map[string]string{"gateway_token_jti": "gw-1"}, spiffe("ag_rev"))},
		"missing registration": {Record: l.call(call{agent: "ag_main", op: "op-m", jti: "gw-m", run: "R1", registration: "rec_missing"})},
	} {
		t.Run(name, func(t *testing.T) {
			trail := l.walk(start)
			if s := trail.Session; trail.Complete || s == nil || s.Stop == nil || s.Stop != trail.Creation.Stop {
				t.Fatalf("session = %+v, creation %+v; want the creation ancestry's stop", s, trail.Creation)
			}
		})
	}
}

// TestValidJSONThatIsNotAnEventIsMalformed: a line that is valid JSON but
// does not fit an audit event is malformed, and said to be so rather than
// torn.
func TestValidJSONThatIsNotAnEventIsMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	var out []byte
	for line := range bytes.Lines(l.buf.Bytes()) {
		if bytes.Contains(line, []byte(`"audit_id":"`+tr.reviewer+`"`)) {
			line = bytes.Replace(line, []byte(`"outcome":"success"`), []byte(`"outcome":1`), 1)
		}
		out = append(out, line...)
	}
	trail := walkLines(t, out, lineage.Start{Record: tr.decision})
	if s := trail.Creation.Stop; s == nil || s.Record != tr.reviewer || s.Reason != lineage.ReasonMalformed ||
		!strings.Contains(s.Detail, "not an audit event") || strings.Contains(s.Detail, "valid JSON") {
		t.Fatalf("creation stop = %+v, want malformed at %s as not an audit event", s, tr.reviewer)
	}
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Trace(lineage.Start{Record: tr.reviewer}); !errors.Is(err, lineage.ErrStart) || !strings.Contains(err.Error(), "not an audit event") {
		t.Fatalf("Trace from it = %v, want ErrStart saying it is not an audit event", err)
	}
}

// TestAnAgentWalkStopsAtAnUnreadableRegistration: a walk from an agent
// stops at a registration of the agent it cannot read, as that may be the
// latest, and passes over a refused one, which registered nothing.
func TestAnAgentWalkStopsAtAnUnreadableRegistration(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	again := l.reg(reg{agent: "ag_rev", parent: "ag_main", parentRecord: tr.main, session: tr.open, previous: tr.reviewer})
	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	edit := func(f func([]byte) []byte) []byte {
		var out []byte
		for _, line := range lines {
			if bytes.Contains(line, []byte(`"audit_id":"`+again+`"`)) {
				line = f(line)
			}
			out = append(out, line...)
		}
		return out
	}
	for name, logged := range map[string][]byte{
		"torn": edit(func(b []byte) []byte {
			return append(b[:bytes.Index(b, []byte(`"metadata"`)):bytes.Index(b, []byte(`"metadata"`))], '\n')
		}),
		"two records": edit(func(b []byte) []byte {
			return append(slices.Clone(b), bytes.Replace(b, []byte(`"host-ag_rev"`), []byte(`"host-other"`), 1)...)
		}),
		"not an event": edit(func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"outcome":"success"`), []byte(`"outcome":1`), 1)
		}),
	} {
		t.Run(name, func(t *testing.T) {
			trail := walkLines(t, logged, lineage.Start{Agent: spiffe("ag_rev")})
			if s := trail.Creation.Stop; s == nil || s.Record != again || s.Reason != lineage.ReasonMalformed {
				t.Fatalf("creation = %+v, stop %+v; want malformed at %s", trail.Creation, s, again)
			}
		})
	}

	refused := edit(func(b []byte) []byte {
		return bytes.Replace(b, []byte(`"outcome":"success"`), []byte(`"outcome":"denied"`), 1)
	})
	trail := walkLines(t, refused, lineage.Start{Agent: spiffe("ag_rev")})
	if got := records(trail.Creation); !slices.Equal(got, []string{tr.reviewer, tr.main}) || trail.Creation.End != lineage.EndRoot {
		t.Fatalf("creation past a refused registration = %+v, want the earlier one, then main", trail.Creation)
	}
}

// TestOnlyAReadableRefusalRollsBack: a mecatl.supersedes on a successful
// broker record, or on a refusal whose AuditID two records share, rolls
// nothing back.
func TestOnlyAReadableRefusalRollsBack(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	h := l.header()
	h.Supersedes = tr.reviewer
	l.write(&ib.DecisionRecord{RecordHeader: h, SessionID: "bs_1", Owner: alice, OperationID: "op-s", Method: string(ib.MethodToolsCall)})
	if trail := l.walk(lineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail past a success naming the reviewer = %+v, creation %+v; want complete", trail, trail.Creation)
	}

	refusal := l.rollBack(tr.specialist)
	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	var out []byte
	for _, line := range lines {
		out = append(out, line...)
		if bytes.Contains(line, []byte(`"audit_id":"`+refusal+`"`)) {
			out = append(out, bytes.Replace(line, []byte(`"op-rolled"`), []byte(`"op-other"`), 1)...)
		}
	}
	if trail := walkLines(t, out, lineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail past a conflicting refusal = %+v, creation %+v; want complete", trail, trail.Creation)
	}
}

func TestReadNamesTheOverlongLine(t *testing.T) {
	err := lineage.NewIndex().Read(strings.NewReader("{}\n\n" + strings.Repeat("x", 17<<20)))
	if !errors.Is(err, lineage.ErrLineTooLong) || !strings.Contains(err.Error(), "line 3") || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("Read = %v, want ErrLineTooLong naming line 3 and the limit", err)
	}
}

// signIn writes an open of the session that verifies user, as a sign-in
// after a tokenless open or a new grant does; later records name it.
func (l *trailLog) signIn(creating string, user ib.User) string {
	u := user
	l.userOpen, l.verified = l.write(&ib.SessionOpenRecord{
		RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", SessionRecord: creating, Kind: ib.OpenConverted, User: &u,
	}), user
	return l.userOpen
}

// TestTheUserIsTheOneTheStartRecordNames: a session opened without a token
// verifies its user at a later sign-in, and a new grant may verify another
// user ID; each trail reports the user its own record names, from the open
// that verified them, and the owner from that open.
func TestTheUserIsTheOneTheStartRecordNames(t *testing.T) {
	first := aliceUser
	l := newLog(t)
	creating := l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenTokenless, ReportedOwner: alice})
	main := l.reg(reg{agent: "ag_main", session: creating})
	signedIn := l.signIn(creating, first)
	before := l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})
	second := ib.User{Owner: alice, Issuer: first.Issuer, Subject: "u-alice-2"}
	regranted := l.signIn(creating, second)
	after := l.call(call{agent: "ag_main", op: "op-2", jti: "gw-2", run: "R1", registration: main})

	for start, want := range map[string]struct {
		userRecord, user string
	}{before: {signedIn, first.Subject}, after: {regranted, second.Subject}} {
		trail := l.walk(lineage.Start{Record: start})
		s := trail.Session
		if !trail.Complete || s.Record != creating || s.UserRecord != want.userRecord || s.User == nil || s.User.ID != want.user ||
			s.User.Issuer != first.Issuer || s.User.Provenance != ib.ProvenanceVerified ||
			s.Owner.ID != alice.Subject || s.Owner.Issuer != alice.Issuer || s.Owner.Provenance != ib.ProvenanceVerified {
			t.Fatalf("session from %s = %+v, owner %+v, user %+v; want user %s from %s, and the verified owner", start, s, s.Owner, s.User, want.user, want.userRecord)
		}
	}
	// The registration was made before the sign-in: no user, and the owner
	// the tokenless open reported.
	trail := l.walk(lineage.Start{Record: main})
	if s := trail.Session; !trail.Complete || s.UserRecord != "" || s.User != nil || s.Owner.ID != alice.Subject || s.Owner.Provenance != ib.ProvenanceReportedByMecak8s {
		t.Fatalf("session from the registration = %+v, owner %+v; want the reported owner and no user", s, s.Owner)
	}
}

// TestAUserOpenThatDisagreesIsMalformed: the open a record names for its
// user must exist, be of the same session, name the same owner and user,
// and have verified them.
func TestAUserOpenThatDisagreesIsMalformed(t *testing.T) {
	first := aliceUser
	bob := ib.Owner{Issuer: alice.Issuer, Subject: "bob-17"}
	otherIdP := ib.Owner{Issuer: "https://login.example.net", Subject: alice.Subject}
	// signIn writes a sign-in of the session verifying u.
	signIn := func(u ib.User) func(l *trailLog, creating string) string {
		return func(l *trailLog, creating string) string {
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", SessionRecord: creating, Kind: ib.OpenConverted, User: &u})
		}
	}
	for name, tc := range map[string]struct {
		userOpen func(l *trailLog, creating string) string
		// named is the user the decision names; first when zero.
		named  ib.User
		reason lineage.Reason
	}{
		"missing": {userOpen: func(*trailLog, string) string { return "rec_missing" }, reason: lineage.ReasonUnresolved},
		"another session": {userOpen: func(l *trailLog, _ string) string {
			u := first
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-other", SessionID: "bs_9", NewSession: true, Kind: ib.OpenConverted, User: &u})
		}, reason: lineage.ReasonMalformed},
		"another user":        {userOpen: signIn(ib.User{Owner: alice, Issuer: first.Issuer, Subject: "u-mallory"}), reason: lineage.ReasonMalformed},
		"another user issuer": {userOpen: signIn(ib.User{Owner: alice, Issuer: "https://as1.example.net", Subject: first.Subject}), reason: lineage.ReasonMalformed},
		"the record's other owner": {userOpen: signIn(first), named: ib.User{Owner: bob, Issuer: first.Issuer, Subject: first.Subject},
			reason: lineage.ReasonMalformed},
		"the record's other owner issuer": {userOpen: signIn(first), named: ib.User{Owner: otherIdP, Issuer: first.Issuer, Subject: first.Subject},
			reason: lineage.ReasonMalformed},
		"another owner": {userOpen: signIn(ib.User{Owner: bob, Issuer: first.Issuer, Subject: "u-bob"}),
			named: ib.User{Owner: bob, Issuer: first.Issuer, Subject: "u-bob"}, reason: lineage.ReasonMalformed},
		"another owner issuer": {userOpen: signIn(ib.User{Owner: otherIdP, Issuer: first.Issuer, Subject: first.Subject}),
			named: ib.User{Owner: otherIdP, Issuer: first.Issuer, Subject: first.Subject}, reason: lineage.ReasonMalformed},
		"not verifying": {userOpen: func(l *trailLog, creating string) string {
			u := first
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", SessionRecord: creating, Kind: ib.OpenTokenless, User: &u, UserRecord: creating})
		}, reason: lineage.ReasonMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			creating := l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenTokenless, ReportedOwner: alice})
			main := l.reg(reg{agent: "ag_main", session: creating})
			named := first
			if tc.named != (ib.User{}) {
				named = tc.named
			}
			l.userOpen, l.verified = tc.userOpen(l, creating), named
			dec := l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})
			trail := l.walk(lineage.Start{Record: dec})
			if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Record != l.userOpen || s.Stop.Reason != tc.reason || s.User != nil {
				t.Fatalf("session = %+v, stop %+v; want %s at %s and no user", s, s.Stop, tc.reason, l.userOpen)
			}
		})
	}
}

// TestARefusedStartIsNeverComplete: a refused decision still names its
// lineage, which the broker never accepted, so its trail says so and is
// not complete.
func TestARefusedStartIsNeverComplete(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	h := l.header()
	h.Outcome, h.Code = ib.OutcomeDenied, ib.CodePermissionDenied
	userRecord, user := l.user()
	denied := l.write(&ib.DecisionRecord{
		RecordHeader: h, SessionID: "bs_1", Owner: alice, OwnerVerified: true, UserRecord: userRecord, User: user, RunOwner: alice, OperationID: "op-7",
		Agent: ib.AgentRef{Subject: spiffe("ag_main")}, AgentID: "ag_main", RunID: "R7", RegistrationRecord: tr.main, Method: string(ib.MethodToolsCall),
	})
	trail := l.walk(lineage.Start{Record: denied})
	if trail.Complete || trail.StartOutcome != string(ib.OutcomeDenied) || trail.Delegation.RootRun != "R7" || trail.Session.Stop != nil {
		t.Fatalf("trail from a refused decision = %+v, want its lineage, marked refused and not complete", trail)
	}
}

// TestAnOperationRetriedAfterARenewalJoins: a retry that renewed its
// credential names the agent's newer registration, which names the earlier
// one; its operation still joins its latest decision. A registration of
// another agent does not.
func TestAnOperationRetriedAfterARenewalJoins(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	l.call(call{agent: "ag_spec", op: "op-r", jti: "gw-r1", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	renewed := l.reg(reg{agent: "ag_spec", parent: "ag_rev", parentRecord: tr.reviewer, session: tr.open, previous: tr.specialist})
	retry := l.call(call{agent: "ag_spec", op: "op-r", jti: "gw-r2", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: renewed})
	if trail := l.walk(lineage.Start{OperationID: "op-r"}); !trail.Complete || trail.Decision != retry {
		t.Fatalf("trail of the retried operation = %+v, want the complete trail of %s", trail, retry)
	}
	l.call(call{agent: "ag_spec", op: "op-r", jti: "gw-r3", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.reviewer})
	if s := l.walk(lineage.Start{OperationID: "op-r"}).Delegation.Stop; s == nil || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("operation with another registration stops at %+v, want malformed", s)
	}
}

// TestADamagedDecisionMakesTheJoinMalformed: an unreadable record that may
// be the decision a gateway token or operation names makes the join
// malformed, rather than leading to another decision or none.
func TestADamagedDecisionMakesTheJoinMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	newer := l.call(call{agent: "ag_spec", op: "op-1", jti: "gw-1b", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	var out []byte
	for line := range bytes.Lines(l.buf.Bytes()) {
		if bytes.Contains(line, []byte(`"audit_id":"`+newer+`"`)) {
			line = bytes.Replace(line, []byte(`"outcome":"success"`), []byte(`"outcome":1`), 1)
		}
		out = append(out, line...)
	}
	for _, start := range []lineage.Start{{OperationID: "op-1"}, {GatewayTokenJTI: "gw-1b"}} {
		trail := walkLines(t, out, start)
		if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Record != newer || s.Reason != lineage.ReasonMalformed {
			t.Fatalf("walk from %+v stops at %+v, want malformed at the damaged %s", start, s, newer)
		}
	}
	if trail := walkLines(t, out, lineage.Start{GatewayTokenJTI: "gw-1"}); !trail.Complete || trail.Decision != tr.decision {
		t.Fatalf("walk from the other token = %+v, want the complete trail of %s", trail, tr.decision)
	}
}

// TestAGatewayEventOfAnotherOperationIsMalformed: an event whose token's
// decision names another operation than the event does is malformed.
func TestAGatewayEventOfAnotherOperationIsMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	ev := l.gateway("gw_o", map[string]string{"gateway_token_jti": "gw-1", "operation_id": "op-other"}, spiffe("ag_spec"))
	trail := l.walk(lineage.Start{Record: ev})
	if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.decision || s.Reason != lineage.ReasonMalformed {
		t.Fatalf("trail = %+v, stop %+v; want malformed at %s", trail, s, tr.decision)
	}
}

// TestARecordAppendedToATornFragmentIsRead: a writer that restarts after a
// torn write appends its next record to the fragment on the same line;
// that record is read, and the fragment is kept as torn.
func TestARecordAppendedToATornFragmentIsRead(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	fragment := []byte(`{"time":"2026-11-30T12:00:00Z","level":"AUDIT","msg":"audit_event","audit_id":"rec_lost","type":"mecatl_tool_dec`)
	out := bytes.Replace(l.buf.Bytes(), []byte(`{"time":`), append(fragment, []byte(`{"time":`)...), 1)
	if bytes.Count(out, []byte("\n")) != bytes.Count(l.buf.Bytes(), []byte("\n")) || !bytes.HasPrefix(out, fragment) {
		t.Fatal("the fragment did not join the first line")
	}
	if trail := walkLines(t, out, lineage.Start{Record: tr.decision}); !trail.Complete || trail.Session.Record != tr.open {
		t.Fatalf("trail = %+v, session %+v; want complete through the open after the fragment", trail, trail.Session)
	}
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Trace(lineage.Start{Record: "rec_lost"}); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("Trace from the fragment = %v, want it torn", err)
	}
}

// TestACallReportWalksThroughItsDecision: a dispatch or observed outcome
// joined to its decision names the decision for its subjects; the walk
// follows it to the user, and a failed dispatch or outcome is not a
// refusal. A report whose subjects disagree with its decision's is
// malformed.
func TestACallReportWalksThroughItsDecision(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	dec := l.decision(call{agent: "ag_spec", op: "op-r", jti: "gw-r", run: "R3", delegation: "D2", delegationRecord: tr.d2, registration: tr.specialist})
	l.write(dec)
	h := l.header()
	h.Outcome = ib.OutcomeFailure
	dispatch := l.write(&ib.DispatchRecord{RecordHeader: h, CallReport: joinedReport(dec)})
	h = l.header()
	h.Outcome = ib.OutcomeError
	outcome := l.write(&ib.OutcomeRecord{RecordHeader: h, CallReport: joinedReport(dec)})
	for _, start := range []string{dispatch, outcome} {
		trail := l.walk(lineage.Start{Record: start})
		if s := trail.Session; !trail.Complete || trail.StartOutcome != "" || s.UserRecord != tr.open || s.User == nil || s.User.ID != "u-alice" ||
			!slices.Equal(records(trail.Creation), []string{tr.specialist, tr.reviewer, tr.main}) {
			t.Fatalf("trail from %s = %+v, session %+v; want complete, with the user of %s", start, trail, s, tr.open)
		}
	}

	forged := joinedReport(dec)
	forged.DecisionSubjects = maps.Clone(forged.DecisionSubjects)
	forged.DecisionSubjects[ib.SubjectUserID] = ib.Subject{Value: "u-mallory", Provenance: ib.ProvenanceVerified}
	bad := l.write(&ib.DispatchRecord{RecordHeader: l.header(), CallReport: forged})
	if s := l.walk(lineage.Start{Record: bad}).Session; s.Stop == nil || s.Stop.Record != dec.AuditID || s.Stop.Reason != lineage.ReasonMalformed || s.User != nil {
		t.Fatalf("session from a report naming another user = %+v, want malformed at %s", s, dec.AuditID)
	}
}

// TestRecoveringAnAppendedRecordIsBounded: a long line of record starts
// that is not valid JSON is read quickly and kept as torn, not searched
// from every start.
func TestRecoveringAnAppendedRecordIsBounded(t *testing.T) {
	line := []byte(`{"time":"t","audit_id":"rec_x",` + strings.Repeat(`{"time":`, 1<<20) + "\n")
	x := lineage.NewIndex()
	start := time.Now()
	if err := x.Read(bytes.NewReader(line)); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("reading one torn line of a million record starts took %v", took)
	}
	if _, err := x.Trace(lineage.Start{Record: "rec_x"}); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("Trace = %v, want the line kept as torn", err)
	}
}

// grant writes a completed setup of schedule, or a renewal replacing
// replaced, that verified Alice; with unverified, it names her as mecak8s
// reported her instead.
func (l *trailLog) grant(schedule, replaced string, unverified bool) string {
	u := aliceUser
	rec := &ib.ScheduleSetupRecord{
		RecordHeader: l.header(), ScheduleID: schedule, SetupID: "setup-" + schedule, User: &u, ReportedOwner: alice,
		Renewal: replaced != "", ReplacedRecord: replaced, Definition: ib.DefinitionRef{Source: "global", Name: "reviewer"},
	}
	if unverified {
		rec.User = nil
	}
	return l.write(rec)
}

// runOpen writes the open of a run of schedule from grant record grant, and
// has every later record name grantNamed as its user's record.
func (l *trailLog) runOpen(schedule, grant, grantNamed string) string {
	u := aliceUser
	open := l.write(&ib.SessionOpenRecord{
		RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenSchedule,
		User: &u, UserRecord: grant, Schedule: &ib.ScheduleConsent{ScheduleID: schedule, Owner: alice, GrantRecord: grant},
	})
	l.userOpen, l.verified = grantNamed, aliceUser
	return open
}

// TestAScheduledRunsGrantRecordMustBeItsOwn: a scheduled run's records take
// their owner from the schedule's grant record they name, which must be a
// grant record of the run's schedule, the one the run was opened from, and
// must have verified the owner.
func TestAScheduledRunsGrantRecordMustBeItsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		write func(l *trailLog) (open, grantNamed string)
		stop  string
		// atCall stops the walk at the call's decision, not the grant
		// record.
		atCall bool
	}{
		"its own": {write: func(l *trailLog) (string, string) {
			g := l.grant("nightly", "", false)
			return l.runOpen("nightly", g, g), g
		}},
		"of another schedule": {write: func(l *trailLog) (string, string) {
			g := l.grant("weekly", "", false)
			return l.runOpen("nightly", g, g), g
		}, stop: "of schedule \"weekly\""},
		"its own, which the call's mark names": {write: func(l *trailLog) (string, string) {
			g := l.grant("nightly", "", false)
			l.mark = ib.ScheduleMark{ScheduleID: "nightly", GrantRecord: g}
			return l.runOpen("nightly", g, g), g
		}},
		"its own, but the call's mark names another": {write: func(l *trailLog) (string, string) {
			g := l.grant("nightly", "", false)
			l.mark = ib.ScheduleMark{ScheduleID: "nightly", GrantRecord: l.grant("nightly", g, false)}
			return l.runOpen("nightly", g, g), g
		}, stop: "the record is marked with schedule", atCall: true},
		"of another workload": {write: func(l *trailLog) (string, string) {
			u := aliceUser
			g := l.write(&ib.ScheduleSetupRecord{
				RecordHeader: l.header(), Workload: ib.Workload{Name: "other-workload", Verified: true}, ScheduleID: "nightly",
				SetupID: "setup-nightly", User: &u, ReportedOwner: alice, Definition: ib.DefinitionRef{Source: "global", Name: "reviewer"},
			})
			return l.runOpen("nightly", g, g), g
		}, stop: "the grant record names \"other-workload\""},
		"not the one the run opened from": {write: func(l *trailLog) (string, string) {
			first := l.grant("nightly", "", false)
			renewal := l.grant("nightly", first, false)
			return l.runOpen("nightly", first, renewal), renewal
		}, stop: "opened from grant record"},
		"that did not verify the owner": {write: func(l *trailLog) (string, string) {
			g := l.grant("nightly", "", true)
			open := l.runOpen("nightly", g, g)
			l.verified = ib.User{Owner: alice}
			return open, g
		}, stop: "did not verify the owner"},
		"a session open": {write: func(l *trailLog) (string, string) {
			g := l.grant("nightly", "", false)
			open := l.runOpen("nightly", g, g)
			l.userOpen = open
			return open, open
		}, stop: "not a broker \"mecatl_schedule_setup\" record"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			open, grantNamed := tc.write(l)
			main := l.reg(reg{agent: "ag_main", session: open})
			dec := l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})
			trail := l.walk(lineage.Start{Record: dec})
			s := trail.Session
			if tc.stop == "" {
				if !trail.Complete || s.Schedule == nil || s.Schedule.ID != "nightly" || s.Schedule.GrantRecord != grantNamed ||
					s.Owner.Provenance != ib.ProvenanceVerified || s.User == nil || s.User.ID != aliceUser.Subject {
					t.Fatalf("trail = %+v, session %+v; want complete, with the schedule and Alice from %s", trail, s, grantNamed)
				}
				return
			}
			at := grantNamed
			if tc.atCall {
				at = dec
			}
			if trail.Complete || s.Stop == nil || s.Stop.Reason != lineage.ReasonMalformed || s.Stop.Record != at || !strings.Contains(s.Stop.Detail, tc.stop) {
				t.Fatalf("session = %+v, stop %+v; want malformed at %s, saying %q", s, s.Stop, at, tc.stop)
			}
		})
	}
}
