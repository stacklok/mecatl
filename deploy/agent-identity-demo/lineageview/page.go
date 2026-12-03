package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

const typeDecision = ib.TypeToolDecision

// errNoOperation is the error of a page for an operation no record names.
var errNoOperation = errors.New("no record names this operation")

// trailPage is the lineage page of one call.
type trailPage struct {
	header
	Op            string
	Title         string
	Outcome       string
	OutcomeLabel  string
	Facts         []string
	LineageURL    string
	Banner        banner
	User          userNode
	Session       sessionNode
	Agents        []agentNode
	Creation      chainEnd
	Delegation    chainEnd
	Disagreements []lineage.Disagreement
	SessionLabel  string
	Ops           []opItem
	Others        []otherSession
	Calls         []callCard
	Raw           []rawRecord
}

type banner struct {
	Class, Text string
	Problems    []string
}

type userNode struct {
	UserID, UserIss, UserProv    string
	OwnerID, OwnerIss, OwnerProv string
	Unavailable                  string
}

type sessionNode struct {
	SessionID, HostSessionID, Record, UserRecord string
	Unavailable                                  string
}

type agentNode struct {
	Name, ActorID, SPIFFE, Provenance string
	StandIn                           bool
	Record                            string
	Previous                          []string
	FirstLoggedAt                     string
	Run, Role, Edge                   string
}

type chainEnd struct{ Class, Text string }

type opItem struct {
	Op, Tool, Outcome, Who, At string
	Selected                   bool
}

type otherSession struct{ SessionID, Who, At, Op string }

type callCard struct {
	Op, Tool, Outcome string
	Selected          bool
	Steps             []step
	Note              string
}

type step struct{ Type, Outcome, Text, Record string }

type rawRecord struct {
	At, Type, Outcome, Summary, AuditID, Bucket, JSON string
	Focus                                             bool
}

// trailPage builds the page of the call start names. For an operation whose
// latest decision was refused, the walk starts from that decision: the walk
// by operation follows successful decisions only, and the refused one still
// names the lineage the call claimed. The caller holds s.mu.
func (s *store) trailPage(start lineage.Start) (*trailPage, error) {
	v := s.current()
	walk := start
	if op := start.OperationID; op != "" {
		if len(v.byOp[op]) == 0 {
			return nil, fmt.Errorf("%w: %q", errNoOperation, op)
		}
		if dec := v.latestDecision(op); dec != nil && dec.Outcome != string(ib.OutcomeSuccess) {
			walk = lineage.Start{Record: dec.AuditID}
		}
	}
	t, err := s.index.Trace(walk)
	if err != nil {
		return nil, err
	}
	dec, op := v.focus(t, start)

	p := &trailPage{Op: op, LineageURL: "/api/lineage?" + walkQuery(walk).Encode()}
	p.headline(dec, op, start)
	p.Banner = bannerOf(t)
	p.User, p.Session = peopleOf(t.Session)
	p.Agents, p.Creation, p.Delegation = chainsOf(t)
	p.Disagreements = t.Disagreements

	sid := ""
	if t.Session != nil && t.Session.Stop == nil {
		sid = t.Session.SessionID
	}
	if sid == "" && dec != nil {
		sid = dec.SessionID
	}
	p.SessionLabel = "Session " + cmp.Or(sid, "unknown")
	if sid != "" {
		p.Ops = opsOf(v, sid, op)
	}
	p.Others = othersOf(v, sid)

	agent := ""
	if t.Creation != nil && len(t.Creation.Links) > 0 {
		agent = t.Creation.Links[0].Agent
	} else if dec != nil {
		agent = dec.AgentSPIFFEID
	}
	p.Calls = callsOf(agent, op, p.Ops, v.byOp)
	p.Raw = rawOf(v, t, op, dec)
	return p, nil
}

// latestDecision returns operation op's latest decision, or nil.
func (v *view) latestDecision(op string) *row {
	for _, r := range slices.Backward(v.byOp[op]) {
		if r.Type == typeDecision {
			return r
		}
	}
	return nil
}

// focus returns the decision a page from start is about, and its
// operation: the decision the walk reached or started from, or else the
// operation's latest one.
func (v *view) focus(t lineage.Trail, start lineage.Start) (*row, string) {
	dec := v.byID[cmp.Or(t.Decision, t.StartRecord)]
	op := start.OperationID
	if op == "" && dec != nil {
		op = dec.OperationID
	}
	if dec == nil || dec.Type != typeDecision {
		dec = v.latestDecision(op)
	}
	return dec, op
}

// othersOf lists up to ten sessions other than sid, each with its latest
// call.
func othersOf(v *view, sid string) []otherSession {
	var out []otherSession
	for _, sr := range v.sessions {
		if sr.SessionID == sid || len(out) == 10 {
			continue
		}
		o := otherSession{SessionID: sr.SessionID, Who: cmp.Or(sr.UserID, sr.OwnerID), At: sr.OpenedAt}
		for _, rw := range v.rows {
			if rw.Type == typeDecision && rw.SessionID == sr.SessionID && rw.OperationID != "" {
				o.Op = rw.OperationID
				break
			}
		}
		out = append(out, o)
	}
	return out
}

// walkQuery is the /api/lineage query of start.
func walkQuery(s lineage.Start) url.Values {
	q := url.Values{}
	for k, v := range map[string]string{"record": s.Record, "operation-id": s.OperationID, "gateway-token-jti": s.GatewayTokenJTI, "agent": s.Agent} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

// headline sets the page's title, outcome, and facts from its decision.
func (p *trailPage) headline(dec *row, op string, start lineage.Start) {
	if dec == nil {
		p.Title = cmp.Or(op, start.Record, start.GatewayTokenJTI, start.Agent)
		p.OutcomeLabel = "no decision record"
		if op != "" {
			p.Facts = append(p.Facts, "operation "+op)
		}
		return
	}
	r := dec.rec
	p.Title = cmp.Or(dec.Tool, dec.Server, "operation "+op)
	p.Outcome = dec.Outcome
	switch dec.Outcome {
	case string(ib.OutcomeSuccess):
		p.OutcomeLabel = "ALLOWED by broker"
	case string(ib.OutcomeDenied):
		p.OutcomeLabel = "DENIED by broker"
	default:
		p.OutcomeLabel = strings.ToUpper(dec.Outcome) + " in broker"
	}
	p.Facts = append(p.Facts, "operation "+op)
	if a := r.extra(ib.ExtraAttemptID); a != "" {
		p.Facts = append(p.Facts, "attempt "+a)
	}
	p.Facts = append(p.Facts, "decision "+dec.AuditID)
	if why := cmp.Or(r.d.Reason, r.d.Code); why != "" {
		p.Facts = append(p.Facts, "reason: "+why)
	}
	if r.d.GatewayToken != nil && r.d.GatewayToken.ID != "" {
		p.Facts = append(p.Facts, "gateway token "+r.d.GatewayToken.ID)
	} else {
		p.Facts = append(p.Facts, "no gateway token referenced")
	}
}

func stopText(what string, st *lineage.Stop) string {
	if st == nil {
		return what + " is incomplete"
	}
	at := ""
	if st.Record != "" {
		at = " at record " + st.Record
	}
	return fmt.Sprintf("%s stopped%s: %s — %s", what, at, st.Reason, st.Detail)
}

func bannerOf(t lineage.Trail) banner {
	if t.Complete {
		return banner{Class: "good", Text: "✔ Chain complete. The walk reached the session's owner and the end of each chain, and the start record was neither rolled back nor refused."}
	}
	var probs []string
	if t.RolledBackBy != "" {
		probs = append(probs, "record "+t.StartRecord+" was rolled back by "+t.RolledBackBy)
	}
	if t.StartOutcome != "" {
		probs = append(probs, fmt.Sprintf("the broker refused this call (outcome %q): the lineage it names was never accepted", t.StartOutcome))
	}
	if t.Delegation != nil && t.Delegation.End == lineage.EndIncomplete {
		probs = append(probs, stopText("the delegation chain", t.Delegation.Stop))
	}
	if t.Creation == nil || t.Creation.End == lineage.EndIncomplete {
		var st *lineage.Stop
		if t.Creation != nil {
			st = t.Creation.Stop
		}
		probs = append(probs, stopText("the creation ancestry", st))
	}
	if t.Session != nil && t.Session.Stop != nil {
		probs = append(probs, stopText("the session", t.Session.Stop))
	}
	b := banner{Class: "bad", Text: "✖ Chain incomplete. What the walk could not establish:", Problems: probs}
	if len(probs) == 1 && t.StartOutcome != "" {
		b.Class, b.Text = "warn", "⚠ Call refused. The lineage below is what the refused decision names; it is not reported complete:"
	}
	return b
}

func peopleOf(s *lineage.Session) (userNode, sessionNode) {
	var u userNode
	var sn sessionNode
	if s == nil {
		return userNode{Unavailable: "unavailable"}, sessionNode{Unavailable: "unavailable"}
	}
	sn = sessionNode{SessionID: s.SessionID, HostSessionID: s.HostSessionID, Record: s.Record, UserRecord: s.UserRecord}
	if s.Stop != nil {
		sn.Unavailable = stopText("the walk to the session", s.Stop)
	}
	if s.User != nil {
		u.UserID, u.UserIss, u.UserProv = s.User.ID, s.User.Issuer, string(s.User.Provenance)
	}
	if s.Owner != nil {
		u.OwnerID, u.OwnerIss, u.OwnerProv = s.Owner.ID, s.Owner.Issuer, string(s.Owner.Provenance)
	}
	switch {
	case s.Stop != nil:
		u.Unavailable = "unavailable: the walk did not reach a readable session open"
	case s.User == nil:
		u.Unavailable = "no verified user: the session open the walk reached names none"
	}
	return u, sn
}

// chainsOf lays the creation ancestry out root first, with the run and
// incoming delegation of each agent the delegation chain names.
func chainsOf(t lineage.Trail) ([]agentNode, chainEnd, chainEnd) {
	c := t.Creation
	if c == nil {
		return nil, chainEnd{"den", "Creation ancestry unavailable."}, delegationEnd(t.Delegation)
	}
	nodes := make([]agentNode, 0, len(c.Links))
	for i, l := range c.Links {
		n := agentNode{
			Name: cmp.Or(l.Definition, l.AgentID, "agent"), ActorID: l.AgentID, SPIFFE: l.Agent,
			Provenance: string(l.Provenance), StandIn: l.StandIn, Record: l.Record, Previous: l.Previous,
			FirstLoggedAt: timeText(l.FirstLoggedAt),
		}
		n.Run, n.Edge = runOf(t.Delegation, l.Agent, i == 0)
		var roles []string
		if i == 0 {
			roles = append(roles, "acting agent")
		}
		if i == len(c.Links)-1 && c.End == lineage.EndRoot {
			roles = append(roles, "root agent")
		}
		if i == len(c.Links)-1 && c.End == lineage.EndStandIn {
			roles = append(roles, "stand-in parent")
		}
		n.Role = strings.Join(roles, " · ")
		nodes = append(nodes, n)
	}
	slices.Reverse(nodes)
	creation := chainEnd{"den", stopText("Creation ancestry", c.Stop)}
	switch c.End {
	case lineage.EndRoot:
		creation = chainEnd{"ok", "Creation ancestry ends at the root agent."}
	case lineage.EndStandIn:
		creation = chainEnd{"ok", "Creation ancestry ends at a stand-in mark: the parent stands in for the API request that created the agent."}
	}
	return nodes, creation, delegationEnd(t.Delegation)
}

// runOf returns the run of agent the delegation chain d names, and the
// delegation it received that run by; acting is whether agent is the acting
// agent, whose run d names even without delegations.
func runOf(d *lineage.Chain, agent string, acting bool) (run, edge string) {
	if d == nil {
		return "", ""
	}
	for _, l := range d.Links {
		if l.ReceivingAgent == agent {
			edge = fmt.Sprintf("↓ delegation %s · run %s → run %s · %s", l.Delegation, l.DelegatingRun, l.ReceivingRun, l.Provenance)
			if l.StandIn {
				edge += " · stand-in delegating run"
			}
			return l.ReceivingRun, edge
		}
	}
	if n := len(d.Links); n > 0 && d.Links[n-1].DelegatingAgent == agent {
		return d.Links[n-1].DelegatingRun, ""
	}
	if acting {
		return d.Run, ""
	}
	return "", ""
}

func delegationEnd(d *lineage.Chain) chainEnd {
	switch {
	case d == nil:
		return chainEnd{"grey", "No delegation chain: the walk started from a registration, which names no run."}
	case d.End == lineage.EndRoot:
		return chainEnd{"ok", fmt.Sprintf("Delegation chain from run %s ends at root run %s (%d delegations).", d.Run, d.RootRun, len(d.Links))}
	case d.End == lineage.EndStandIn:
		owner := "unknown"
		if d.RunOwner != nil {
			owner = d.RunOwner.ID + " (" + string(d.RunOwner.Provenance) + ")"
		}
		return chainEnd{"ok", fmt.Sprintf("Delegation chain from run %s ends at a stand-in run, for run owner %s.", d.Run, owner)}
	}
	return chainEnd{"den", stopText("Delegation chain", d.Stop)}
}

// opsOf lists the session's calls, oldest first, by their latest decision.
func opsOf(v *view, sid, selected string) []opItem {
	var out []opItem
	seen := map[string]bool{}
	for i := len(v.rows) - 1; i >= 0; i-- {
		rw := &v.rows[i]
		if rw.Type != typeDecision || rw.SessionID != sid || rw.OperationID == "" || seen[rw.OperationID] {
			continue
		}
		seen[rw.OperationID] = true
		last := v.latestDecision(rw.OperationID)
		out = append(out, opItem{
			Op: rw.OperationID, Tool: cmp.Or(last.Tool, last.Server, rw.OperationID), Outcome: last.Outcome,
			Who: who(last), At: clock(last), Selected: rw.OperationID == selected,
		})
	}
	if len(out) > 50 {
		out = out[len(out)-50:]
	}
	return out
}

func clock(r *row) string { return r.rec.LoggedAt.UTC().Format("15:04:05") }

// callsOf returns the acting agent's calls in the session, each with the
// records of its operation, at most eight, the selected one included.
func callsOf(agent, selected string, ops []opItem, byOp map[string][]*row) []callCard {
	var out []callCard
	for _, o := range slices.Backward(ops) {
		recs := byOp[o.Op]
		mine := false
		for _, r := range recs {
			if r.Type == typeDecision && r.AgentSPIFFEID == agent {
				mine = true
			}
		}
		if !mine || (len(out) >= 7 && o.Op != selected) {
			continue
		}
		c := callCard{Op: o.Op, Tool: o.Tool, Outcome: o.Outcome, Selected: o.Op == selected}
		other := false
		for _, r := range recs {
			c.Steps = append(c.Steps, step{Type: r.Type, Outcome: r.Outcome, Text: r.Summary, Record: r.AuditID})
			other = other || r.Type != typeDecision
		}
		if !other {
			c.Note = "No ID-JAG, dispatch, outcome, or gateway record names this operation."
		}
		out = append(out, c)
	}
	slices.Reverse(out)
	return out
}

// rawOf returns the records of the operation and of its lineage, oldest
// first.
func rawOf(v *view, t lineage.Trail, op string, dec *row) []rawRecord {
	ids := map[string]bool{}
	add := func(id string) {
		if id != "" {
			ids[id] = true
		}
	}
	for _, r := range v.byOp[op] {
		add(r.AuditID)
	}
	add(t.StartRecord)
	add(t.Decision)
	add(t.RolledBackBy)
	for _, c := range []*lineage.Chain{t.Delegation, t.Creation} {
		if c == nil {
			continue
		}
		for _, l := range c.Links {
			add(l.Record)
			for _, p := range l.Previous {
				add(p)
			}
		}
		if c.Stop != nil {
			add(c.Stop.Record)
		}
	}
	if s := t.Session; s != nil {
		add(s.Record)
		add(s.UserRecord)
		if s.Stop != nil {
			add(s.Stop.Record)
		}
	}
	var rows []*row
	for id := range ids {
		if r := v.byID[id]; r != nil {
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b *row) int {
		return cmp.Or(a.rec.LoggedAt.Compare(b.rec.LoggedAt), strings.Compare(a.AuditID, b.AuditID))
	})
	out := make([]rawRecord, 0, len(rows))
	for _, r := range rows {
		var pretty bytes.Buffer
		if json.Indent(&pretty, r.rec.raw, "", "  ") != nil {
			pretty.Reset()
			pretty.Write(r.rec.raw)
		}
		out = append(out, rawRecord{
			At: clock(r), Type: r.Type, Outcome: r.Outcome, Summary: r.Summary, AuditID: r.AuditID, Bucket: r.Bucket,
			JSON: pretty.String(), Focus: dec != nil && r.AuditID == dec.AuditID,
		})
	}
	return out
}
