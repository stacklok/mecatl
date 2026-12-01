package auditlineage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/auditlineage"
	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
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
}

func newLog(t *testing.T) *trailLog {
	l := &trailLog{t: t, at: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	l.sink = auditsink.New(&l.buf, auditsink.Origin{})
	return l
}

var alice = ib.Owner{Issuer: "https://login.example.com", Subject: "alice-204"}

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

func (l *trailLog) open() string {
	return l.write(&ib.SessionOpenRecord{
		RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenConverted,
		User: &ib.User{Owner: alice, Issuer: "https://as1.example.com", Subject: "u-alice"},
	})
}

// reg is a registration to write.
type reg struct {
	agent, parent, parentRecord, session, previous string
	standIn                                        bool
}

func (l *trailLog) reg(r reg) string {
	return l.write(&ib.RegistrationRecord{
		RecordHeader: l.header(), SessionID: "bs_1", SessionRecord: r.session, HostSessionID: "host-" + r.agent, Owner: alice,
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
	return l.write(&ib.DelegationRecord{
		RecordHeader: l.header(), SessionID: "bs_1", DelegationID: d.id, Owner: alice, RunOwner: runOwner,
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

func (l *trailLog) call(c call) string {
	return l.write(&ib.DecisionRecord{
		RecordHeader: l.header(), SessionID: "bs_1", Owner: alice, RunOwner: alice, OperationID: c.op, AttemptID: "at-" + c.jti,
		Agent: ib.AgentRef{Subject: spiffe(c.agent)}, AgentID: c.agent,
		RunID: c.run, DelegationID: c.delegation, DelegationRecord: c.delegationRecord, RegistrationRecord: c.registration,
		Method: string(ib.MethodToolsCall), Server: "github", Tool: "github.issue_read",
		GatewayToken: ib.CredentialRef{Issuer: "https://as2.example.com", ID: c.jti},
	})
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
func (l *trailLog) walk(start auditlineage.Start) auditlineage.Trail {
	l.t.Helper()
	return walkLines(l.t, l.buf.Bytes(), start)
}

func walkLines(t *testing.T, lines []byte, start auditlineage.Start) auditlineage.Trail {
	t.Helper()
	x := auditlineage.NewIndex()
	if err := x.Read(bytes.NewReader(lines)); err != nil {
		t.Fatalf("Read: %v", err)
	}
	trail, err := x.Trace(start)
	if err != nil {
		t.Fatalf("Trace(%+v): %v", start, err)
	}
	return trail
}

func records(c *auditlineage.Chain) []string {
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
	trail := l.walk(auditlineage.Start{Record: tr.decision})
	if !trail.Complete || trail.StartRecord != tr.decision {
		t.Fatalf("trail = %+v, want a complete one from %s", trail, tr.decision)
	}
	if got := records(trail.Delegation); !slices.Equal(got, []string{tr.d2, tr.d1}) || trail.Delegation.End != auditlineage.EndRoot || trail.Delegation.RootRun != "R1" || trail.Delegation.Run != "R3" {
		t.Fatalf("delegation chain = %+v, want D2, D1 from R3 to root run R1", trail.Delegation)
	}
	if got := records(trail.Creation); !slices.Equal(got, []string{tr.specialist, tr.reviewer, tr.main}) || trail.Creation.End != auditlineage.EndRoot {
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
	trail := l.walk(auditlineage.Start{Record: dec})
	if !trail.Complete || len(trail.Delegation.Links) != 0 || trail.Delegation.End != auditlineage.EndRoot || trail.Delegation.RootRun != "R1" {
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
	for start, want := range map[auditlineage.Start]string{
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
		trail := l.walk(auditlineage.Start{Record: start})
		if trail.Complete || trail.Decision != "" || trail.Session.Stop == nil {
			t.Fatalf("trail from %s = %+v, want no decision or session", start, trail)
		}
		if d := trail.Delegation; d.End != auditlineage.EndIncomplete || d.Stop.Reason != auditlineage.ReasonUnresolved {
			t.Fatalf("delegation from %s = %+v, want unresolved", start, d)
		}
		if got := records(trail.Creation); !slices.Equal(got, []string{tr.specialist, tr.reviewer, tr.main}) || trail.Creation.End != auditlineage.EndRoot {
			t.Fatalf("creation from %s = %+v, want specialist, reviewer, main", start, trail.Creation)
		}
	}
	if s := l.walk(auditlineage.Start{Record: unknown}).Delegation.Stop; !strings.Contains(s.Detail, "gw-unknown") {
		t.Fatalf("stop = %+v, want it to name the unmatched token", s)
	}

	// Two decisions naming one token: the join is malformed, not the first.
	twice := l.call(call{agent: "ag_main", op: "op-twice", jti: "gw-main-1", run: "R1", registration: tr.main})
	l.call(call{agent: "ag_main", op: "op-twice-2", jti: "gw-main-1", run: "R1", registration: tr.main})
	if s := l.walk(auditlineage.Start{GatewayTokenJTI: "gw-main-1"}).Delegation.Stop; s == nil || s.Reason != auditlineage.ReasonMalformed {
		t.Fatalf("walk from a token two decisions name (one is %s) stops at %+v, want malformed", twice, s)
	}

	impostor := l.gateway("gw_e", map[string]string{"gateway_token_jti": "gw-1"}, spiffe("ag_rev"))
	trail := l.walk(auditlineage.Start{Record: impostor})
	if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.decision || s.Reason != auditlineage.ReasonMalformed {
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
		start auditlineage.Start
		chain func(auditlineage.Trail) *auditlineage.Chain
	}{
		"delegation without its record": {
			auditlineage.Start{Record: l.call(call{agent: "ag_spec", op: "op-a", jti: "gw-a", run: "R3", delegation: "D2", registration: tr.specialist})},
			func(tr auditlineage.Trail) *auditlineage.Chain { return tr.Delegation },
		},
		"no run": {
			auditlineage.Start{Record: l.call(call{agent: "ag_main", op: "op-b", jti: "gw-b", registration: tr.main})},
			func(tr auditlineage.Trail) *auditlineage.Chain { return tr.Delegation },
		},
		"no registration": {
			auditlineage.Start{Record: l.call(call{agent: "ag_main", op: "op-c", jti: "gw-c", run: "R1"})},
			func(tr auditlineage.Trail) *auditlineage.Chain { return tr.Creation },
		},
		"parent without its record": {
			auditlineage.Start{Record: orphan},
			func(tr auditlineage.Trail) *auditlineage.Chain { return tr.Creation },
		},
	} {
		t.Run(name, func(t *testing.T) {
			trail := l.walk(tc.start)
			if c := tc.chain(trail); trail.Complete || c.End != auditlineage.EndIncomplete || c.Stop.Reason != auditlineage.ReasonUnresolved {
				t.Fatalf("trail = %+v, chain %+v; want unresolved", trail, c)
			}
		})
	}
	trail := l.walk(auditlineage.Start{Record: sessionless})
	if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Reason != auditlineage.ReasonUnresolved || trail.Creation.End != auditlineage.EndRoot {
		t.Fatalf("trail = %+v, session %+v; want the session unresolved", trail, s)
	}
}

// TestAnUnreadableSessionIsIncomplete: a session record that is missing,
// rolled back, of another type, or names no owner leaves the trail
// incomplete although both chains end at their roots.
func TestAnUnreadableSessionIsIncomplete(t *testing.T) {
	for name, tc := range map[string]struct {
		open   func(l *trailLog) string
		reason auditlineage.Reason
	}{
		"missing":     {func(*trailLog) string { return "rec_missing" }, auditlineage.ReasonUnresolved},
		"rolled back": {func(l *trailLog) string { id := l.open(); l.rollBack(id); return id }, auditlineage.ReasonUnresolved},
		"another type": {func(l *trailLog) string {
			return l.reg(reg{agent: "ag_other"})
		}, auditlineage.ReasonMalformed},
		"no owner": {func(l *trailLog) string {
			return l.write(&ib.SessionOpenRecord{RecordHeader: l.header(), HostSessionID: "host-main", SessionID: "bs_1", NewSession: true, Kind: ib.OpenTokenless})
		}, auditlineage.ReasonMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			open := tc.open(l)
			main := l.reg(reg{agent: "ag_main", session: open})
			dec := l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})
			trail := l.walk(auditlineage.Start{Record: dec})
			if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Record != open || s.Stop.Reason != tc.reason ||
				trail.Creation.End != auditlineage.EndRoot || trail.Delegation.End != auditlineage.EndRoot {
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
			trail := l.walk(auditlineage.Start{Record: l.call(tc.call)})
			c := trail.Delegation
			if tc.creation {
				c = trail.Creation
			}
			if trail.Complete || c.End != auditlineage.EndIncomplete || c.Stop.Record != tc.at || c.Stop.Reason != auditlineage.ReasonMalformed {
				t.Fatalf("chain = %+v, stop %+v; want malformed at %s", c, c.Stop, tc.at)
			}
		})
	}
}

func TestAnOperationWhoseDecisionsDisagreeIsMalformed(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	l.call(call{agent: "ag_main", op: "op-1", jti: "gw-2", run: "R1", registration: tr.main})
	trail := l.walk(auditlineage.Start{OperationID: "op-1"})
	if trail.Complete || trail.Delegation.Stop == nil || trail.Delegation.Stop.Reason != auditlineage.ReasonMalformed {
		t.Fatalf("trail = %+v, want a malformed join", trail)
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
		trail := l.walk(auditlineage.Start{Record: start})
		if !trail.Complete || trail.Disagreements != nil {
			t.Fatalf("trail from %s = %+v, want complete with no disagreement", start, trail)
		}
		c := trail.Delegation
		if c.End != auditlineage.EndStandIn || !slices.Equal(records(c), []string{d}) || !c.Links[0].StandIn ||
			c.RunOwner == nil || c.RunOwner.ID != alice.Subject || c.RootRun != "" {
			t.Fatalf("delegation chain = %+v, want D1 ending at stand-in run owner %s", c, alice.Subject)
		}
		if cr := trail.Creation; cr.End != auditlineage.EndStandIn || !slices.Equal(records(cr), []string{member}) {
			t.Fatalf("creation = %+v, want the member alone, ending at its stand-in mark", cr)
		}
	}
	trail := l.walk(auditlineage.Start{Record: member})
	if trail.Delegation != nil || trail.Creation.End != auditlineage.EndStandIn || !trail.Complete {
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
	trail := l.walk(auditlineage.Start{Record: d})
	if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Record != d || s.Reason != auditlineage.ReasonMalformed {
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
			trail := l.walk(auditlineage.Start{Record: dec})
			want := []auditlineage.Disagreement{{Delegation: d, DelegationStandIn: delegationMark, Registration: member, RegistrationStandIn: !delegationMark}}
			if !slices.Equal(trail.Disagreements, want) {
				t.Fatalf("disagreements = %+v, want %+v", trail.Disagreements, want)
			}
			wantDelegation, wantCreation := auditlineage.EndRoot, auditlineage.EndStandIn
			creation := []string{member}
			if delegationMark {
				wantDelegation, wantCreation, creation = auditlineage.EndStandIn, auditlineage.EndRoot, []string{member, main}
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
	trail := l.walk(auditlineage.Start{Record: dec})
	want := []auditlineage.Disagreement{{Delegation: d1, DelegationStandIn: true, Registration: rev}}
	if !slices.Equal(trail.Disagreements, want) || trail.Delegation.End != auditlineage.EndStandIn || trail.Creation.End != auditlineage.EndRoot {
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
	trail := l.walk(auditlineage.Start{Record: dec})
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
	trail = l.walk(auditlineage.Start{Record: wrong})
	if s := trail.Creation.Stop; s == nil || s.Record != other || s.Reason != auditlineage.ReasonMalformed {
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
	trail := l.walk(auditlineage.Start{GatewayTokenJTI: "gw-1"})
	if trail.Complete || trail.Delegation.Stop == nil || trail.Delegation.Stop.Reason != auditlineage.ReasonUnresolved {
		t.Fatalf("walk from the rolled-back decision's token = %+v, want unresolved", trail)
	}
	// Its chains are whole, but it took no effect, so the trail is not
	// complete.
	if trail := l.walk(auditlineage.Start{Record: tr.decision}); trail.RolledBackBy != refusal || trail.Complete || trail.Session.Stop != nil ||
		trail.Creation.End != auditlineage.EndRoot || trail.Delegation.End != auditlineage.EndRoot {
		t.Fatalf("walk from the rolled-back decision = %+v, want whole chains, marked rolled back by %s and not complete", trail, refusal)
	}

	late := l.reg(reg{agent: "ag_late", parent: "ag_main", parentRecord: tr.main, session: tr.open})
	l.rollBack(late)
	child := l.reg(reg{agent: "ag_child", parent: "ag_late", parentRecord: late, session: tr.open})
	trail = l.walk(auditlineage.Start{Record: child})
	if s := trail.Creation.Stop; s == nil || s.Record != late || s.Reason != auditlineage.ReasonUnresolved || !strings.Contains(s.Detail, "rolled it back") {
		t.Fatalf("creation = %+v, want unresolved at rolled-back %s", trail.Creation, late)
	}
	trail = l.walk(auditlineage.Start{Agent: spiffe("ag_late")})
	if trail.Creation.Stop == nil || trail.Creation.Stop.Reason != auditlineage.ReasonUnresolved {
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
		trail := l.walk(auditlineage.Start{Record: d})
		if s := trail.Delegation.Stop; trail.Complete || s == nil || s.Reason != auditlineage.ReasonTruncated || s.Record != d {
			t.Fatalf("delegation chain = %+v, want truncated at %s", trail.Delegation, d)
		}
	})
	t.Run("previous cycle", func(t *testing.T) {
		l := newLog(t)
		open := l.open()
		// rec_002 names rec_003 as its previous registration, which names rec_002.
		a := l.reg(reg{agent: "ag_a", session: open, previous: "rec_003"})
		l.reg(reg{agent: "ag_a", session: open, previous: a})
		trail := l.walk(auditlineage.Start{Record: a})
		if s := trail.Creation.Stop; trail.Complete || s == nil || s.Reason != auditlineage.ReasonTruncated || s.Record != a {
			t.Fatalf("creation = %+v, want truncated at %s", trail.Creation, a)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		l := newLog(t)
		open := l.open()
		// rec_002 names rec_003 as its parent, which names rec_002.
		a := l.reg(reg{agent: "ag_a", parent: "ag_b", parentRecord: "rec_003", session: open})
		l.reg(reg{agent: "ag_b", parent: "ag_a", parentRecord: a, session: open})
		trail := l.walk(auditlineage.Start{Record: a})
		if s := trail.Creation.Stop; trail.Complete || s == nil || s.Reason != auditlineage.ReasonTruncated || s.Record != a {
			t.Fatalf("creation = %+v, want truncated at %s", trail.Creation, a)
		}
	})
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d past the cap", extra), func(t *testing.T) {
			l := newLog(t)
			open := l.open()
			parent := l.reg(reg{agent: "ag_0", session: open})
			run, delegation := "R0", ""
			for i := 1; i <= auditlineage.MaxLevels+extra; i++ {
				agent := fmt.Sprintf("ag_%d", i)
				parent = l.reg(reg{agent: agent, parent: fmt.Sprintf("ag_%d", i-1), parentRecord: parent, session: open})
				next := fmt.Sprintf("R%d", i)
				delegation = l.deleg(deleg{id: fmt.Sprintf("D%d", i), fromRun: run, from: fmt.Sprintf("ag_%d", i-1), toRun: next, to: agent, toRecord: parent, parent: delegation})
				run = next
			}
			dec := l.call(call{agent: fmt.Sprintf("ag_%d", auditlineage.MaxLevels+extra), op: "op-deep", jti: "gw-deep", run: run, delegation: "Dn", delegationRecord: delegation, registration: parent})
			trail := l.walk(auditlineage.Start{Record: dec})
			if extra == 0 {
				if !trail.Complete || len(trail.Creation.Links) != auditlineage.MaxLevels+1 || len(trail.Delegation.Links) != auditlineage.MaxLevels {
					t.Fatalf("trail at the cap = %+v, want complete", trail)
				}
				return
			}
			for _, c := range []*auditlineage.Chain{trail.Delegation, trail.Creation} {
				if c.End != auditlineage.EndIncomplete || c.Stop.Reason != auditlineage.ReasonTruncated {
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
	want, _ := json.Marshal(l.walk(auditlineage.Start{Record: tr.decision}))

	lines := slices.Collect(bytes.Lines(l.buf.Bytes()))
	slices.Reverse(lines)
	torn := lines[len(lines)/2]
	shuffled := append([][]byte{torn[:len(torn)/3], []byte("\n"), []byte("plain log output\n")}, lines...)
	shuffled = append(shuffled, lines[:2]...)
	x := auditlineage.NewIndex()
	half := len(shuffled) / 2
	for _, part := range [][][]byte{shuffled[:half], shuffled[half:]} {
		if err := x.Read(bytes.NewReader(bytes.Join(part, nil))); err != nil {
			t.Fatal(err)
		}
	}
	trail, err := x.Trace(auditlineage.Start{Record: tr.decision})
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
	if trail, _ := x.Trace(auditlineage.Start{Record: tr.decision}); !trail.Complete {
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
		SessionID:    "bs_1", SessionRecord: tr.open, HostSessionID: "host-ag_rev", Owner: alice,
		Agent: ib.AgentRef{Subject: spiffe("ag_rev")}, AgentID: "ag_rev", Definition: ib.DefinitionRef{Source: "global", Name: "reviewer"},
		New: true, Parent: ib.AgentRef{Subject: spiffe("ag_main")}, ParentRecord: tr.main, LineageProvenance: ib.ProvenanceReportedByMecak8s,
	}); err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(l.buf.Bytes(), []byte(`"audit_id":"`+tr.reviewer+`"`)); n != 2 {
		t.Fatalf("the reviewer's registration was written %d times, want 2", n)
	}
	if trail := l.walk(auditlineage.Start{Record: tr.decision}); !trail.Complete {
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
			trail := walkLines(t, logged, auditlineage.Start{Record: tr.decision})
			if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.reviewer || s.Reason != auditlineage.ReasonMalformed {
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
	trail := walkLines(t, torn, auditlineage.Start{Record: tr.d2})
	for _, c := range []*auditlineage.Chain{trail.Delegation, trail.Creation} {
		if c.Stop == nil || c.Stop.Record != tr.d2 || c.Stop.Reason != auditlineage.ReasonMalformed {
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
	x := auditlineage.NewIndex()
	if err := x.Read(bytes.NewReader(l.buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	for _, start := range []auditlineage.Start{
		{},
		{Record: tr.decision, OperationID: "op-1"},
		{Record: "rec_missing"},
		{Record: tr.open},
		{Record: "gw_none"},
	} {
		if _, err := x.Trace(start); !errors.Is(err, auditlineage.ErrStart) {
			t.Errorf("Trace(%+v) = %v, want ErrStart", start, err)
		}
	}
}

func TestReadRefusesAnOverlongLine(t *testing.T) {
	err := auditlineage.NewIndex().Read(strings.NewReader(strings.Repeat("x", 17<<20)))
	if !errors.Is(err, auditlineage.ErrLineTooLong) {
		t.Fatalf("Read = %v, want ErrLineTooLong", err)
	}
}

// TestOnlyTheBrokerRollsBack: a mecatl.supersedes from another component
// does not roll a broker record back.
func TestOnlyTheBrokerRollsBack(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	_, _ = fmt.Fprintf(&l.buf, `{"audit_id":"gw_x","type":"mcp_tool_call","component":"vmcp-server","outcome":"success","metadata":{"extra":{"mecatl.supersedes":%q}}}`+"\n", tr.reviewer)
	if trail := l.walk(auditlineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail = %+v, creation %+v; want complete", trail, trail.Creation)
	}
}

// TestUnparseableCallDataStopsBothChains: a decision whose data does not
// parse stops both chains at it.
func TestUnparseableCallDataStopsBothChains(t *testing.T) {
	l := newLog(t)
	tr := writeTree(l)
	broken := bytes.ReplaceAll(l.buf.Bytes(), []byte(`"lineage":{"run":"R3"`), []byte(`"lineage":{"run":3`))
	trail := walkLines(t, broken, auditlineage.Start{Record: tr.decision})
	for _, c := range []*auditlineage.Chain{trail.Delegation, trail.Creation} {
		if c.Stop == nil || c.Stop.Record != tr.decision || c.Stop.Reason != auditlineage.ReasonMalformed {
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
	trail := l.walk(auditlineage.Start{Agent: spiffe("ag_rev")})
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
	d := l.deleg(deleg{id: "D9", fromRun: "R1", from: "ag_main", toRun: "R9", to: "ag_spec", toRecord: tr.reviewer})
	for _, start := range []string{dec, d} {
		trail := l.walk(auditlineage.Start{Record: start})
		if s := trail.Creation.Stop; trail.Complete || s == nil || s.Record != tr.reviewer || s.Reason != auditlineage.ReasonMalformed ||
			!strings.Contains(s.Detail, spiffe("ag_spec")) {
			t.Fatalf("creation from %s = %+v, stop %+v; want malformed at %s, naming the acting agent", start, trail.Creation, s, tr.reviewer)
		}
		if trail.Session == nil || trail.Session.Stop != trail.Creation.Stop {
			t.Fatalf("session from %s = %+v, want it stopped where the creation ancestry stopped", start, trail.Session)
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
			trail := l.walk(auditlineage.Start{Record: l.call(call{agent: "ag_main", op: "op-1", jti: "gw-1", run: "R1", registration: main})})
			if s := trail.Session; trail.Complete || s.Stop == nil || s.Stop.Record != o || s.Stop.Reason != auditlineage.ReasonMalformed || s.Owner != nil || s.User != nil {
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
	for name, start := range map[string]auditlineage.Start{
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
	trail := walkLines(t, out, auditlineage.Start{Record: tr.decision})
	if s := trail.Creation.Stop; s == nil || s.Record != tr.reviewer || s.Reason != auditlineage.ReasonMalformed ||
		!strings.Contains(s.Detail, "not an audit event") || strings.Contains(s.Detail, "valid JSON") {
		t.Fatalf("creation stop = %+v, want malformed at %s as not an audit event", s, tr.reviewer)
	}
	x := auditlineage.NewIndex()
	if err := x.Read(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Trace(auditlineage.Start{Record: tr.reviewer}); !errors.Is(err, auditlineage.ErrStart) || !strings.Contains(err.Error(), "not an audit event") {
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
			trail := walkLines(t, logged, auditlineage.Start{Agent: spiffe("ag_rev")})
			if s := trail.Creation.Stop; s == nil || s.Record != again || s.Reason != auditlineage.ReasonMalformed {
				t.Fatalf("creation = %+v, stop %+v; want malformed at %s", trail.Creation, s, again)
			}
		})
	}

	refused := edit(func(b []byte) []byte {
		return bytes.Replace(b, []byte(`"outcome":"success"`), []byte(`"outcome":"denied"`), 1)
	})
	trail := walkLines(t, refused, auditlineage.Start{Agent: spiffe("ag_rev")})
	if got := records(trail.Creation); !slices.Equal(got, []string{tr.reviewer, tr.main}) || trail.Creation.End != auditlineage.EndRoot {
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
	if trail := l.walk(auditlineage.Start{Record: tr.decision}); !trail.Complete {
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
	if trail := walkLines(t, out, auditlineage.Start{Record: tr.decision}); !trail.Complete {
		t.Fatalf("trail past a conflicting refusal = %+v, creation %+v; want complete", trail, trail.Creation)
	}
}

func TestReadNamesTheOverlongLine(t *testing.T) {
	err := auditlineage.NewIndex().Read(strings.NewReader("{}\n\n" + strings.Repeat("x", 17<<20)))
	if !errors.Is(err, auditlineage.ErrLineTooLong) || !strings.Contains(err.Error(), "line 3") || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("Read = %v, want ErrLineTooLong naming line 3 and the limit", err)
	}
}
