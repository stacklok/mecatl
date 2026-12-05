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

// Badge classes, as the console's Badge variants name them.
const (
	clsSuccess     = "success"
	clsWarning     = "warning"
	clsDestructive = "destructive"
	clsInfo        = "info"
	clsSecondary   = "secondary"
	clsMuted       = "muted"
)

// errNoOperation is the error of a page for an operation no record names.
var errNoOperation = errors.New("no record names this operation")

// trailPage is the page of one call: who made it, the checks on it, and its
// records. The calls list shows its head, chain, and checks in a sheet.
type trailPage struct {
	header
	Op, Title, Subtitle         string
	Decision, DecisionClass     string
	Result, ResultClass         string
	LineageURL, TrailURL        string
	SessionName, SessionURL     string
	EarlierURL, LaterURL        string
	Banner                      banner
	Chain                       []chainStep
	Checks                      []check
	IDs                         []ident
	Raw                         []rawRecord
	RecordsForCall, RecordsMore int
}

type banner struct {
	Class, Text string
	Problems    []string
}

// chainStep is one step of "who made this call", user first.
type chainStep struct {
	Icon, Title, Badge, BadgeClass, Detail string
	Focus                                  bool
}

// check is one row of the checks card; Class is its badge's, or "" for
// plain text.
type check struct{ Label, Value, Class string }

type ident struct{ Label, Value string }

type rawRecord struct {
	At, Type, Outcome, Summary, AuditID, Bucket, JSON, Group string
	Focus                                                    bool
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

	p := &trailPage{Op: op, LineageURL: "/api/lineage?" + walkQuery(walk).Encode(), TrailURL: trailURL(op)}
	p.headline(v, dec, op, start)
	p.Banner = bannerOf(t)

	sid := ""
	if t.Session != nil && t.Session.Stop == nil {
		sid = t.Session.SessionID
	}
	if sid == "" && dec != nil {
		sid = dec.SessionID
	}
	si := v.sessionByID[sid]
	if sid != "" {
		p.SessionName, p.SessionURL = sid, filters{Session: sid}.url()
		if si != nil {
			p.SessionName = si.Name
		}
	}
	p.Chain = chainOf(t, si, dec)
	p.Checks = checksOf(v, t, si, dec, op, p.Banner)
	p.IDs = idsOf(t, dec, op)
	p.Raw = rawOf(v, t, op, dec)
	for _, r := range p.Raw {
		if r.Group == groupCall {
			p.RecordsForCall++
		} else {
			p.RecordsMore++
		}
	}
	if op != "" {
		rows, _ := v.callRows(filters{})
		for i, r := range rows {
			if r.Op != op {
				continue
			}
			if i+1 < len(rows) {
				p.EarlierURL = trailURL(rows[i+1].Op)
			}
			if i > 0 {
				p.LaterURL = trailURL(rows[i-1].Op)
			}
		}
	}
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

// headline sets the page's title, badges, and subtitle from its decision.
func (p *trailPage) headline(v *view, dec *row, op string, start lineage.Start) {
	p.Result, p.ResultClass = outcomeLabel(v.resultOf(op))
	if dec == nil {
		p.Title = cmp.Or(op, start.Record, start.GatewayTokenJTI, start.Agent)
		p.Decision, p.DecisionClass = "No decision record", clsMuted
		return
	}
	p.Title = toolLabel(dec)
	p.Decision, p.DecisionClass = decisionLabel(dec.Outcome)
	p.Subtitle = dec.rec.LoggedAt.UTC().Format("2 Jan 2006, 15:04:05") + " UTC"
	if dec.Server != "" {
		p.Subtitle = dec.Server + " · " + p.Subtitle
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
		return banner{Class: clsSuccess, Text: "Complete"}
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
	if len(probs) == 1 && t.StartOutcome != "" {
		return banner{Class: clsWarning, Text: "Refused call, not reported complete", Problems: probs}
	}
	return banner{Class: clsDestructive, Text: "Incomplete", Problems: probs}
}

// provBadge is the badge of a provenance mark: whether a credential proved
// the fact, or mecak8s only reported it.
func provBadge(p ib.SubjectProvenance) (string, string) {
	switch {
	case p == ib.ProvenanceVerified || p == ib.ProvenanceCredentialVerified:
		return "Verified", clsSuccess
	case strings.HasPrefix(string(p), "reported:"):
		return "Reported by " + strings.TrimPrefix(string(p), "reported:"), clsWarning
	case p == "":
		return "", ""
	}
	return titleCase(string(p)), clsMuted
}

// chainOf lays out who made the call: the user, the session, and the
// creation ancestry root first, ending at the acting agent.
func chainOf(t lineage.Trail, si *sessionInfo, dec *row) []chainStep {
	out := []chainStep{userStep(t.Session, si), sessionStep(t.Session, si)}
	return append(out, agentSteps(t.Creation, dec)...)
}

// userStep is the user the call acted for.
func userStep(s *lineage.Session, si *sessionInfo) chainStep {
	user := chainStep{Icon: "user", Title: "Unknown user", Badge: "Unavailable", BadgeClass: clsDestructive}
	switch {
	case s == nil || s.Stop != nil:
		user.Detail = "The walk did not reach a readable session open"
	case s.User != nil:
		user.Title, user.Badge, user.BadgeClass = s.User.ID, "", ""
		user.Detail = "Signed in through " + issuerName(cmp.Or(s.Owner, s.User).Issuer)
		if si != nil && si.Kind != kindInteractive {
			user.Detail = "Set the schedule up"
		}
		if s.Owner != nil {
			user.Detail += " · owner " + s.Owner.ID
		}
	case s.Owner != nil:
		user.Title, user.Badge, user.BadgeClass = s.Owner.ID, "No verified user", clsWarning
		user.Detail = "Owner from " + issuerName(s.Owner.Issuer)
	default:
		user.Detail = "The session open names no user"
	}
	return user
}

// sessionStep is the session the call was made in.
func sessionStep(s *lineage.Session, si *sessionInfo) chainStep {
	sess := chainStep{Icon: "term", Title: "Unknown session", Badge: "Unavailable", BadgeClass: clsDestructive}
	switch {
	case s == nil:
		sess.Detail = "No session open record"
	case s.Stop != nil:
		sess.Detail = stopText("The walk to the session", s.Stop)
	default:
		sess.Title, sess.Badge, sess.BadgeClass = s.SessionID, "", ""
		sess.Detail = "Broker session " + s.SessionID
		if si != nil {
			sess.Title, sess.Badge, sess.BadgeClass = si.Name, si.Kind, clsSecondary
		}
		switch {
		case si != nil && si.NoGrant:
			sess.Icon, sess.Detail = "clock", "Ran without a stored grant · no one present"
		case si != nil && si.Kind != kindInteractive:
			sess.Icon, sess.Detail = "clock", "Ran on its schedule · no one present"
		}
	}
	return sess
}

// agentSteps is the creation ancestry, root first, ending at the agent that
// made the call.
func agentSteps(c *lineage.Chain, dec *row) []chainStep {
	var out []chainStep
	if c == nil || c.End == lineage.EndIncomplete {
		var st *lineage.Stop
		if c != nil {
			st = c.Stop
		}
		out = append(out, chainStep{Icon: "warn", Title: "Unknown parent", Badge: "Incomplete", BadgeClass: clsDestructive, Detail: stopText("The creation ancestry", st)})
	}
	if c == nil || len(c.Links) == 0 {
		if dec != nil {
			out = append(out, chainStep{Icon: "bot", Title: who(dec), Detail: "Made this call", Focus: true})
		}
		return out
	}
	for i := len(c.Links) - 1; i >= 0; i-- {
		l := c.Links[i]
		st := chainStep{Icon: "bot", Title: cmp.Or(l.Definition, l.AgentID, "agent")}
		st.Badge, st.BadgeClass = provBadge(l.Provenance)
		if i == 0 {
			st.Detail, st.Focus = "Made this call", true
		} else {
			st.Detail = "Started " + cmp.Or(c.Links[i-1].Definition, c.Links[i-1].AgentID, "an agent")
		}
		if l.StandIn {
			st.Detail += " · stands in for the API request that created the agent"
		}
		out = append(out, st)
	}
	return out
}

// checksOf lists what the records establish about the call.
func checksOf(v *view, t lineage.Trail, si *sessionInfo, dec *row, op string, b banner) []check {
	out := []check{{"Lineage", b.Text, b.Class}}
	if dec == nil {
		return append(out, check{"Broker decision", "No decision record", clsMuted})
	}
	d, dc := decisionLabel(dec.Outcome)
	out = append(out, check{"Broker decision", d, dc})
	if why := cmp.Or(dec.rec.d.Reason, dec.rec.d.Code); why != "" && dec.Outcome != string(ib.OutcomeSuccess) {
		out = append(out, check{"Why refused", why, ""})
	}
	switch {
	case si == nil:
	case si.NoGrant:
		out = append(out, check{"Authorized by", "No stored grant", clsWarning})
	case si.Kind == kindScheduled:
		out = append(out, check{"Authorized by", "The schedule's grant", clsSuccess})
	case si.Kind == kindInteractive:
		out = append(out, check{"Authorized by", "The user's sign-in", clsSuccess})
	}
	token := check{"Token for this call", "Not issued", clsMuted}
	if g := dec.rec.d.GatewayToken; g != nil && g.ID != "" {
		token.Value, token.Class = "Issued", clsInfo
		for _, r := range v.byOp[op] {
			if r.Type == typeGatewayToolCall {
				token.Value, token.Class = "Issued · the gateway served the call", clsSuccess
			}
		}
	}
	out = append(out, token)
	if t.Delegation != nil && len(t.Delegation.Links) > 0 {
		l := t.Delegation.Links[0]
		val, class := provBadge(l.Provenance)
		out = append(out, check{"Delegation to " + cmp.Or(v.defByAgent[l.ReceivingAgent], "the acting agent"), cmp.Or(val, "Unknown"), cmp.Or(class, clsMuted)})
	}
	if len(t.Disagreements) > 0 {
		out = append(out, check{"Stand-in marks", "Disagree", clsWarning})
	}
	return out
}

// idsOf lists the call's identifiers, for a lookup elsewhere.
func idsOf(t lineage.Trail, dec *row, op string) []ident {
	var out []ident
	add := func(label, value string) {
		if value != "" {
			out = append(out, ident{label, value})
		}
	}
	add("Operation", op)
	if dec != nil {
		add("Decision record", dec.AuditID)
		if g := dec.rec.d.GatewayToken; g != nil {
			add("Gateway token", g.ID)
		}
	}
	if c := t.Creation; c != nil && len(c.Links) > 0 {
		add("Acting agent", c.Links[0].Agent)
		if len(c.Links) > 1 {
			add("Parent agent", c.Links[1].Agent)
		}
	} else if dec != nil {
		add("Acting agent", dec.AgentSPIFFEID)
	}
	if d := t.Delegation; d != nil {
		add("Run", d.Run)
		for _, l := range d.Links {
			add("Delegation", fmt.Sprintf("%s · run %s → run %s", l.Delegation, l.DelegatingRun, l.ReceivingRun))
		}
	}
	if s := t.Session; s != nil {
		add("Broker session", s.SessionID)
		add("Host session", s.HostSessionID)
		if s.Schedule != nil {
			add("Schedule", s.Schedule.ID)
		}
		if s.Owner != nil {
			add("Owner", strings.TrimSpace(s.Owner.ID+" · "+s.Owner.Issuer))
		}
	}
	return out
}

func clock(r *row) string { return r.rec.LoggedAt.UTC().Format("15:04:05") }

// Record groups on the trail page.
const (
	groupCall    = "This call"
	groupLineage = "Lineage"
)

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
		group := groupLineage
		if op != "" && r.OperationID == op {
			group = groupCall
		}
		out = append(out, rawRecord{
			At: clock(r), Type: r.Type, Outcome: r.Outcome, Summary: r.Summary, AuditID: r.AuditID, Bucket: r.Bucket,
			JSON: pretty.String(), Group: group, Focus: dec != nil && r.AuditID == dec.AuditID,
		})
	}
	return out
}
