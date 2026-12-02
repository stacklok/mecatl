package identitybroker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

// The tests in this file are implementation.md's lineage checks (#2844): a
// broker records through the real audit sink, and the trail is walked from
// the audit lines alone. A child cannot delegate in the agent loop, so the
// chains are built by calling the broker as mecak8s would.

// auditLines is an audit destination the tests read back.
type auditLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (a *auditLines) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.Write(p)
}

func (a *auditLines) bytes() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return bytes.Clone(a.buf.Bytes())
}

// lineageFixture is a broker recording to an audit file, with its session's
// main agent registered.
type lineageFixture struct {
	perCallFixture
	audit *auditLines
	main  identitybroker.Registration
}

// newLineage starts a broker writing to audit, as a broker process does
// after a restart when audit is shared.
func newLineage(t *testing.T, audit *auditLines) lineageFixture {
	t.Helper()
	f := newPerCall(t, identitybroker.WithRecorder(auditsink.New(audit, auditsink.Origin{})))
	// openGranted registered the main agent; registering it again returns
	// its registration, so the test holds its SPIFFE ID.
	main, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(f.s))
	if err != nil {
		t.Fatalf("RegisterAgent main: %v", err)
	}
	return lineageFixture{perCallFixture: f, audit: audit, main: main}
}

// register registers a child of parent from the main definition.
func (f lineageFixture) register(t *testing.T, host, incarnation string, parent identitybroker.AgentRef, parentHost string) identitybroker.Registration {
	t.Helper()
	reg, err := f.b.RegisterAgent(context.Background(), testWorkload, identitybroker.RegisterAgentRequest{
		SessionID: f.s.ID, HostSessionID: host, Owner: testOwner, Incarnation: incarnation,
		Definition: conformance.MainDefinition, Parent: parent, ParentHostSessionID: parentHost,
	})
	if err != nil {
		t.Fatalf("RegisterAgent %s: %v", host, err)
	}
	return reg
}

// delegate reports delegation id from run from of from to run to of to.
func (f lineageFixture) delegate(t *testing.T, id, fromRun string, from identitybroker.AgentRef, toRun string, to identitybroker.AgentRef) {
	t.Helper()
	if err := f.b.ReportDelegation(context.Background(), testWorkload, identitybroker.ReportDelegationRequest{
		SessionID: f.s.ID, DelegationID: id, DelegatingRun: fromRun, DelegatingAgent: from,
		ReceivingRun: toRun, ReceivingAgent: to, Owner: testOwner,
	}); err != nil {
		t.Fatalf("ReportDelegation %s: %v", id, err)
	}
}

// call authorizes operation op by reg in run, under delegation (empty for a
// root run).
func (f lineageFixture) call(t *testing.T, op string, reg identitybroker.Registration, run, delegation string) {
	t.Helper()
	req := callRequest(f.s.ID, reg.Credential)
	req.OperationID, req.RunID, req.DelegationID = op, run, delegation
	if _, err := f.authorize(req); err != nil {
		t.Fatalf("AuthorizeCall %s: %v", op, err)
	}
}

// threeLevels registers main's reviewer and the reviewer's specialist,
// delegates main run R42 to the reviewer's R43 and that to the
// specialist's R44, and has the specialist call as operation op.
func (f lineageFixture) threeLevels(t *testing.T, op string) (reviewer, specialist identitybroker.Registration) {
	t.Helper()
	reviewer = f.register(t, "hostS-reviewer", "inc_rbcdefghijklmnopqrstuvwxya", f.main.Agent, f.s.HostSessionID)
	specialist = f.register(t, "hostS-specialist", "inc_sbcdefghijklmnopqrstuvwxya", reviewer.Agent, "hostS-reviewer")
	f.delegate(t, "D42", "R42", f.main.Agent, "R43", reviewer.Agent)
	f.delegate(t, "D43", "R43", reviewer.Agent, "R44", specialist.Agent)
	f.call(t, op, specialist, "R44", "D43")
	return reviewer, specialist
}

// walk walks lines from start.
func walk(t *testing.T, lines []byte, start lineage.Start) lineage.Trail {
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

// agents returns the SPIFFE IDs of c's registrations, acting one first.
func agents(c *lineage.Chain) []string {
	var out []string
	for _, l := range c.Links {
		out = append(out, l.Agent)
	}
	return out
}

// delegations returns the delegation IDs of c's links, acting one first.
func delegations(c *lineage.Chain) []string {
	var out []string
	for _, l := range c.Links {
		out = append(out, l.Delegation)
	}
	return out
}

// wantThreeLevels fails t unless trail is the specialist's complete
// three-level trail in f's session.
func (f lineageFixture) wantThreeLevels(t *testing.T, trail lineage.Trail, reviewer, specialist identitybroker.Registration) {
	t.Helper()
	if !trail.Complete {
		t.Fatalf("trail %+v is not complete", trail)
	}
	d := trail.Delegation
	if d.End != lineage.EndRoot || d.Run != "R44" || d.RootRun != "R42" || strings.Join(delegations(d), ",") != "D43,D42" {
		t.Fatalf("delegation chain = %+v, want D43 then D42 from run R44 to root run R42", d)
	}
	// The run and delegation IDs repeat across brokers; the agents do not.
	if l := d.Links; l[0].ReceivingAgent != specialist.Agent.Subject || l[0].DelegatingAgent != reviewer.Agent.Subject ||
		l[1].ReceivingAgent != reviewer.Agent.Subject || l[1].DelegatingAgent != f.main.Agent.Subject {
		t.Fatalf("delegation links %+v, want specialist from reviewer, then reviewer from main %s", l, f.main.Agent.Subject)
	}
	c := trail.Creation
	want := []string{specialist.Agent.Subject, reviewer.Agent.Subject, f.main.Agent.Subject}
	if c.End != lineage.EndRoot || strings.Join(agents(c), ",") != strings.Join(want, ",") {
		t.Fatalf("creation ancestry = %v (%s), want %v ending at the root", agents(c), c.End, want)
	}
	for _, chain := range []*lineage.Chain{d, c} {
		for _, l := range chain.Links {
			if l.Provenance != identitybroker.ProvenanceReportedByMecak8s || l.StandIn {
				t.Fatalf("link %+v, want reported by mecak8s and no stand-in", l)
			}
		}
	}
	s := trail.Session
	// The fixture's access token names its user by sub_id alone, so the
	// open records the verified owner and no user ID.
	if s.Owner == nil || s.Owner.ID != testOwner.Subject || s.Owner.Issuer != testOwner.Issuer || s.Owner.Provenance != identitybroker.ProvenanceVerified ||
		s.UserRecord != s.Record || s.User != nil || s.SessionID != f.s.ID || s.HostSessionID != "hostS-specialist" {
		t.Fatalf("session = %+v, owner %+v; want %s, owned by %s, verified", s, s.Owner, f.s.ID, testOwner.Subject)
	}
}

// TestAuditWalkReconstructsThreeLevelsAcrossARestart: main delegates to a
// reviewer, which delegates to a specialist that calls a tool. From the
// call's decision, by record, gateway token, or operation, the walk finds
// both chains up to main and the session's user. A new broker writing to
// the same destination after a restart builds another such chain; calls
// from before and after each reconstruct, after their sessions closed.
func TestAuditWalkReconstructsThreeLevelsAcrossARestart(t *testing.T) {
	audit := &auditLines{}
	before := newLineage(t, audit)
	reviewer, specialist := before.threeLevels(t, "op-before")
	after := newLineage(t, audit)
	reviewer2, specialist2 := after.threeLevels(t, "op-after")
	for _, f := range []lineageFixture{before, after} {
		identitybroker.WaitRecords(f.b)
		if err := f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{SessionID: f.s.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		identitybroker.WaitRecords(f.b)
	}
	lines := audit.bytes()

	trail := walk(t, lines, lineage.Start{OperationID: "op-before"})
	before.wantThreeLevels(t, trail, reviewer, specialist)
	for _, start := range []lineage.Start{{Record: trail.Decision}, {GatewayTokenJTI: decisionToken(t, lines, trail.Decision)}} {
		again := walk(t, lines, start)
		before.wantThreeLevels(t, again, reviewer, specialist)
		if again.Decision != trail.Decision && again.StartRecord != trail.Decision {
			t.Fatalf("walk from %+v reached decision %q, want %q", start, again.Decision, trail.Decision)
		}
	}
	after.wantThreeLevels(t, walk(t, lines, lineage.Start{OperationID: "op-after"}), reviewer2, specialist2)
	// The restarted broker minted new identities; nothing links them yet
	// (#2563).
	if specialist.Agent == specialist2.Agent || before.main.Agent == after.main.Agent {
		t.Fatal("the restarted broker reused an agent identity")
	}
}

// decisionToken returns the gateway token jti decision id names.
func decisionToken(t *testing.T, lines []byte, id string) string {
	t.Helper()
	for line := range bytes.Lines(lines) {
		var ev struct {
			AuditID string `json:"audit_id"`
			Data    struct {
				GatewayToken struct {
					ID string `json:"jti"`
				} `json:"gateway_token"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.AuditID == id && ev.Data.GatewayToken.ID != "" {
			return ev.Data.GatewayToken.ID
		}
	}
	t.Fatalf("no decision %s with a gateway token", id)
	return ""
}

// TestAuditWalkKeepsTwoInstancesOfOneDefinitionApart: two specialists from
// one definition, one created by the reviewer and one by main, each call;
// each walk finds its own instance and parent.
func TestAuditWalkKeepsTwoInstancesOfOneDefinitionApart(t *testing.T) {
	f := newLineage(t, &auditLines{})
	reviewer, specialist := f.threeLevels(t, "op-deep")
	sibling := f.register(t, "hostS-sibling", "inc_tbcdefghijklmnopqrstuvwxya", f.main.Agent, f.s.HostSessionID)
	f.delegate(t, "D44", "R42", f.main.Agent, "R45", sibling.Agent)
	f.call(t, "op-shallow", sibling, "R45", "D44")
	identitybroker.WaitRecords(f.b)
	lines := f.audit.bytes()

	f.wantThreeLevels(t, walk(t, lines, lineage.Start{OperationID: "op-deep"}), reviewer, specialist)
	trail := walk(t, lines, lineage.Start{OperationID: "op-shallow"})
	if got, want := agents(trail.Creation), []string{sibling.Agent.Subject, f.main.Agent.Subject}; !trail.Complete || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("sibling's creation ancestry = %v (complete %t), want %v", got, trail.Complete, want)
	}
	if got := delegations(trail.Delegation); strings.Join(got, ",") != "D44" || trail.Delegation.RootRun != "R42" {
		t.Fatalf("sibling's delegation chain = %v from root %q, want D44 from R42", got, trail.Delegation.RootRun)
	}
	deep := walk(t, lines, lineage.Start{OperationID: "op-deep"})
	if a, b := deep.Creation.Links[0], trail.Creation.Links[0]; a.Definition == "" || a.Definition != b.Definition || a.Agent == b.Agent || a.Record == b.Record {
		t.Fatalf("specialist %+v and sibling %+v, want one definition and two instances", a, b)
	}
}

// TestAuditWalkReportsAMissingOrMalformedLineageRecord: with the reviewer's
// delegation record removed, or its registration record torn, the walk
// reports the chain as incomplete where it stopped, not as a shorter
// complete chain.
func TestAuditWalkReportsAMissingOrMalformedLineageRecord(t *testing.T) {
	f := newLineage(t, &auditLines{})
	f.threeLevels(t, "op-1")
	identitybroker.WaitRecords(f.b)
	lines := f.audit.bytes()
	full := walk(t, lines, lineage.Start{OperationID: "op-1"})
	d42 := full.Delegation.Links[1].Record
	reviewerReg := full.Creation.Links[1].Record

	for _, tc := range []struct {
		name   string
		edit   func(line []byte) []byte
		chain  func(lineage.Trail) *lineage.Chain
		record string
		reason lineage.Reason
	}{
		{"missing delegation", func(line []byte) []byte {
			if bytes.Contains(line, []byte(`"audit_id":"`+d42+`"`)) {
				return nil
			}
			return line
		}, func(tr lineage.Trail) *lineage.Chain { return tr.Delegation }, d42, lineage.ReasonUnresolved},
		{"torn registration", func(line []byte) []byte {
			if bytes.Contains(line, []byte(`"audit_id":"`+reviewerReg+`"`)) {
				return line[:len(line)/2]
			}
			return line
		}, func(tr lineage.Trail) *lineage.Chain { return tr.Creation }, reviewerReg, lineage.ReasonMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var edited []byte
			for line := range bytes.Lines(lines) {
				edited = append(edited, tc.edit(line)...)
				if !bytes.HasSuffix(edited, []byte("\n")) && len(edited) != 0 {
					edited = append(edited, '\n')
				}
			}
			trail := walk(t, edited, lineage.Start{OperationID: "op-1"})
			c := tc.chain(trail)
			if trail.Complete || c.End != lineage.EndIncomplete || c.Stop == nil || c.Stop.Record != tc.record || c.Stop.Reason != tc.reason {
				t.Fatalf("chain = %+v (complete %t), want incomplete at %s, %s", c, trail.Complete, tc.record, tc.reason)
			}
			if len(c.Links) != 1 {
				t.Fatalf("chain links = %+v, want only the specialist's before the stop", c.Links)
			}
		})
	}
}

// sessionOpens returns the AuditIDs of session id's successful opens, in
// the order the broker wrote them.
func sessionOpens(t *testing.T, lines []byte, id string) []string {
	t.Helper()
	var out []string
	for line := range bytes.Lines(lines) {
		var ev struct {
			AuditID string `json:"audit_id"`
			Type    string `json:"type"`
			Outcome string `json:"outcome"`
			Data    struct {
				SessionID string `json:"session_id"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == identitybroker.TypeSessionOpen && ev.Outcome == "success" && ev.Data.SessionID == id {
			out = append(out, ev.AuditID)
		}
	}
	return out
}

// TestAuditWalkFindsTheUserOfALaterSignIn: a session opened without a token
// has its user verified by a later sign-in, then by a new grant. Each call
// leads to the user of the open that verified them when it was made, and
// the registration made before the sign-in to no user, through the open
// that created the session.
func TestAuditWalkFindsTheUserOfALaterSignIn(t *testing.T) {
	f := newLineage(t, &auditLines{})
	open := func(token identitybroker.Token) identitybroker.Session {
		t.Helper()
		s, err := f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
			HostSessionID: "hostT", Incarnation: "inc_ubcdefghijklmnopqrstuvwxya", Owner: testOwner, AccessToken: token,
		})
		if err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		return s
	}
	s := open(identitybroker.Token{})
	main, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	call := func(op string) {
		t.Helper()
		req := callRequest(s.ID, main.Credential)
		req.OperationID, req.RunID = op, "R50"
		if _, err := f.authorize(req); err != nil {
			t.Fatalf("AuthorizeCall %s: %v", op, err)
		}
	}
	open(userToken(t, testOwner))
	call("op-signed-in")
	open(userToken(t, testOwner))
	call("op-regranted")
	identitybroker.WaitRecords(f.b)
	lines := f.audit.bytes()
	opens := sessionOpens(t, lines, s.ID)
	if len(opens) != 3 {
		t.Fatalf("opens of %s = %v, want the tokenless open, the sign-in, and the new grant", s.ID, opens)
	}

	for op, userOpen := range map[string]string{"op-signed-in": opens[1], "op-regranted": opens[2]} {
		trail := walk(t, lines, lineage.Start{OperationID: op})
		got := trail.Session
		if !trail.Complete || got.Record != opens[0] || got.UserRecord != userOpen ||
			got.Owner == nil || got.Owner.ID != testOwner.Subject || got.Owner.Issuer != testOwner.Issuer || got.Owner.Provenance != identitybroker.ProvenanceVerified ||
			got.User == nil || got.User.ID != as1Subject || got.User.Issuer != userTokenIssuer || got.User.Provenance != identitybroker.ProvenanceVerified {
			t.Fatalf("session of %s = %+v (owner %+v, user %+v), want the open %s and user %s verified by %s", op, got, got.Owner, got.User, opens[0], as1Subject, userOpen)
		}
	}
	trail := walk(t, lines, lineage.Start{Agent: main.Agent.Subject})
	if trail.Creation.End != lineage.EndRoot || len(trail.Creation.Links) != 1 {
		t.Fatalf("main's creation ancestry = %+v, want main alone", trail.Creation)
	}
	reg := walk(t, lines, lineage.Start{Record: trail.Creation.Links[0].Record})
	if got := reg.Session; !reg.Complete || got.UserRecord != "" || got.User != nil || got.Owner.Provenance != identitybroker.ProvenanceReportedByMecak8s {
		t.Fatalf("session of the registration before the sign-in = %+v (owner %+v), want the reported owner and no user", got, got.Owner)
	}
}

// TestAuditWalkFromACallReport: the dispatch and observed outcome mecak8s
// reports for an attempt are joined to its decision and name its subjects
// by it; a walk from either reaches the decision's lineage and user, and a
// failed outcome is not a refusal.
func TestAuditWalkFromACallReport(t *testing.T) {
	f := newLineage(t, &auditLines{})
	req := callRequest(f.s.ID, f.main.Credential)
	req.OperationID = "op-report"
	auth, err := f.authorize(req)
	if err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	if err := f.b.ReportCall(context.Background(), testWorkload, callReport(f.s.ID, "op-report", auth.AttemptID, success, failure)); err != nil {
		t.Fatalf("ReportCall: %v", err)
	}
	identitybroker.WaitRecords(f.b)
	lines := f.audit.bytes()
	decision := walk(t, lines, lineage.Start{OperationID: "op-report"})
	var reports []string
	for line := range bytes.Lines(lines) {
		var ev struct {
			AuditID string `json:"audit_id"`
			Type    string `json:"type"`
		}
		if json.Unmarshal(line, &ev) == nil && (ev.Type == identitybroker.TypeToolDispatch || ev.Type == identitybroker.TypeToolOutcome) {
			reports = append(reports, ev.AuditID)
		}
	}
	if len(reports) != 2 {
		t.Fatalf("call reports = %v, want a dispatch and an outcome", reports)
	}
	for _, id := range reports {
		trail := walk(t, lines, lineage.Start{Record: id})
		s := trail.Session
		if !trail.Complete || trail.StartOutcome != "" || s.UserRecord != decision.Session.UserRecord || s.UserRecord == "" ||
			s.Owner == nil || s.Owner.ID != testOwner.Subject || s.Owner.Issuer != testOwner.Issuer || s.Owner.Provenance != identitybroker.ProvenanceVerified ||
			strings.Join(agents(trail.Creation), ",") != f.main.Agent.Subject || trail.Delegation.RootRun != "R42" {
			t.Fatalf("trail from report %s = %+v, session %+v (owner %+v); want the decision's complete trail", id, trail, s, s.Owner)
		}
	}
}
