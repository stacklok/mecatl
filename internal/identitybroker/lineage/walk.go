package lineage

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// Start is where a walk starts: exactly one field is set.
type Start struct {
	// Record is an AuditID: a gateway event, or a broker ID-JAG, decision,
	// dispatch, outcome, registration, delegation, or scheduled-run report
	// record. A scheduled-run report names its session but no instance or
	// run, so a walk from it reaches the session, its schedule, the grant
	// record, and the owner, and follows no chain.
	Record string
	// GatewayTokenJTI is a gateway token's jti, which names one decision.
	GatewayTokenJTI string
	// OperationID is a call's operation ID, which its decisions share.
	OperationID string
	// Agent is an agent's SPIFFE ID, such as a gateway event's act.sub. It
	// leads to the agent's creation ancestry only: it matches every
	// registration of the instance, not one session or run.
	Agent string
}

// ErrStart is the error of a walk that cannot start: Start does not name
// exactly one start, or names a record that is missing, unreadable, or of a
// type a walk does not start from.
var ErrStart = errors.New("cannot start the walk")

// Validate reports an error wrapping ErrStart unless s names exactly one
// start.
func (s Start) Validate() error {
	set := 0
	for _, v := range []string{s.Record, s.GatewayTokenJTI, s.OperationID, s.Agent} {
		if v != "" {
			set++
		}
	}
	if set != 1 {
		return fmt.Errorf("%w: name exactly one record, gateway token, operation, or agent; got %d", ErrStart, set)
	}
	return nil
}

// Trace walks from s. It returns an error only when the walk cannot start;
// a reference it cannot follow ends that chain as incomplete.
func (x *Index) Trace(s Start) (Trail, error) {
	if err := s.Validate(); err != nil {
		return Trail{}, err
	}
	var t Trail
	// anchor is the record the walk takes the session's user from.
	var anchor *event
	switch {
	case s.Record != "":
		var err error
		if anchor, err = x.fromRecord(&t, s.Record); err != nil {
			return Trail{}, err
		}
	case s.GatewayTokenJTI != "":
		anchor = x.fromGateway(&t, s.GatewayTokenJTI, "", "")
	case s.OperationID != "":
		anchor = x.fromGateway(&t, "", s.OperationID, "")
	default:
		x.fromAgent(&t, s.Agent)
	}
	if t.Session == nil {
		// The walk reached no registration, which names the session.
		stop := &Stop{Reason: ReasonUnresolved, Detail: "the walk reached no registration"}
		if t.Creation != nil && t.Creation.Stop != nil {
			stop = t.Creation.Stop
		}
		t.Session = &Session{Stop: stop}
	}
	if anchor != nil && t.Session.Stop == nil {
		x.sessionUser(t.Session, anchor)
	}
	// A rolled-back or refused record took no effect, so its trail is never
	// complete.
	t.Complete = t.RolledBackBy == "" && t.StartOutcome == "" && t.Session.Stop == nil && (t.sessionStart || complete(t.Creation)) &&
		(t.Delegation == nil || t.Delegation.End != EndIncomplete)
	return t, nil
}

func complete(c *Chain) bool { return c != nil && c.End != EndIncomplete }

// refusable are the record types whose outcome is the broker's own: any
// outcome but success is a refusal. A dispatch or observed outcome reports
// what happened to an accepted call, so its failure is not one.
var refusable = []string{ib.TypeIDJAG, ib.TypeToolDecision, ib.TypeInstanceRegistered, ib.TypeDelegation, ib.TypeScheduleRunReport}

// agentOnly is why a walk from an agent alone reaches no session or run.
const agentOnly = "an agent's SPIFFE ID matches every registration of the instance, not one session or run"

// fromRecord walks from record id, and returns the record that names the
// session's user: the start record, or the decision a gateway record joins.
func (x *Index) fromRecord(t *Trail, id string) (*event, error) {
	t.StartRecord = id
	e, ok := x.records[id]
	switch {
	case !ok:
		return nil, fmt.Errorf("%w: no record has AuditID %q", ErrStart, id)
	case e.torn:
		return nil, fmt.Errorf("%w: record %q is not valid JSON", ErrStart, id)
	case e.conflict:
		return nil, fmt.Errorf("%w: two different records have AuditID %q", ErrStart, id)
	case e.err != nil:
		return nil, fmt.Errorf("%w: record %q: %s", ErrStart, id, notAnEvent(e.err))
	}
	t.RolledBackBy = x.rolledBack(id)
	ev := e.ev
	if !ev.broker() {
		var act string
		if ev.Delegation != nil && len(ev.Delegation.Chain) != 0 {
			act = ev.Delegation.Chain[0].Subject
		}
		jti, op := ev.Subjects[ib.SubjectGatewayTokenJTI], ev.Subjects[ib.SubjectOperationID]
		if jti == "" && op == "" && act == "" {
			return nil, fmt.Errorf("%w: %q record %q from %q names no gateway token, operation, or acting agent", ErrStart, ev.Type, id, ev.Component)
		}
		return x.fromGateway(t, jti, op, act), nil
	}
	if ev.Outcome != string(ib.OutcomeSuccess) && slices.Contains(refusable, ev.Type) {
		t.StartOutcome = ev.Outcome
	}
	switch {
	case slices.Contains(callTypes, ev.Type):
		x.fromCall(t, ev)
	case ev.Type == ib.TypeInstanceRegistered:
		t.Creation, t.Session = x.creation(id, "", "")
	case ev.Type == ib.TypeDelegation:
		var receiving string
		t.Delegation, receiving = x.delegationChain(id, "", "", "")
		x.disagreements(t)
		if len(t.Delegation.Links) == 0 {
			// The start record itself could not be read.
			t.Creation = incomplete("", t.Delegation.Stop)
			break
		}
		x.fromRegistration(t, receiving, t.Delegation.Links[0].ReceivingAgent, "delegation "+id)
	case ev.Type == ib.TypeScheduleRunReport:
		x.fromRunReport(t, ev)
	default:
		return nil, fmt.Errorf("%w: a walk does not start from a %q record", ErrStart, ev.Type)
	}
	return ev, nil
}

// fromRunReport walks from ev, a scheduled run's report, to the open of the
// session it names. The run's owner and user, and the schedule's grant
// record, follow from the report's own subjects (sessionUser), as for any
// record of a scheduled run.
func (x *Index) fromRunReport(t *Trail, ev *event) {
	t.sessionStart = true
	var d scheduleRunReportData
	switch err := decode(ev, &d); {
	case err != nil:
		t.Session = &Session{Stop: &Stop{Record: ev.AuditID, Reason: ReasonMalformed, Detail: err.Error()}}
		return
	case d.SessionRecord == "":
		t.Session = &Session{HostSessionID: d.HostSessionID, Stop: &Stop{Record: ev.AuditID, Reason: ReasonUnresolved, Detail: "the report names no session record"}}
		return
	}
	t.Session = x.session(d.SessionRecord, d.HostSessionID, ev, d.SessionID)
	if t.Session.Stop == nil && t.Session.Schedule == nil {
		t.Session.Stop = &Stop{Record: d.SessionRecord, Reason: ReasonMalformed,
			Detail: fmt.Sprintf("scheduled-run report %s names session record %s, which was not opened from a schedule", ev.AuditID, d.SessionRecord)}
	}
}

// fromGateway walks from the decision a gateway token's jti names or, when
// the gateway record names no jti, from the decision of its operation ID,
// and returns that decision. act and op, when set with a jti, are the
// gateway record's acting agent and operation, which the decision must
// name. When no decision is found, the delegation chain is unresolved, and
// act still leads to the agent's creation ancestry.
func (x *Index) fromGateway(t *Trail, jti, op, act string) *event {
	dec, stop := x.decisionFor(jti, op)
	if stop == nil {
		t.Decision = dec.AuditID
		agent, decOp := dec.Subjects[ib.SubjectAgentSPIFFEID], dec.extra(ib.ExtraOperationID)
		switch {
		case act != "" && agent != act:
			stop = &Stop{Record: dec.AuditID, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the gateway record's acting agent is %q, but the decision names %q", act, agent)}
		case op != "" && decOp != op:
			stop = &Stop{Record: dec.AuditID, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the gateway record's operation is %q, but the decision names %q", op, decOp)}
		}
		if stop != nil {
			t.Delegation, t.Creation = incomplete("", stop), incomplete("", stop)
			return nil
		}
		x.fromCall(t, dec)
		return dec
	}
	t.Delegation = incomplete("", stop)
	if act != "" {
		x.fromAgent(t, act)
		return nil
	}
	t.Creation = incomplete("", stop)
	return nil
}

// decisionFor returns the decision gateway token jti names. Without a jti,
// as for a token the decision could not reference, it returns the latest
// decision of operation op: its attempts are one agent's call in one run,
// so each decision of the operation must name the same run and delegation,
// and the same registration or a later one of it. A jti no decision names
// is never joined by its operation instead: both come from one signed
// token, so a decision of that operation is another attempt's, and the
// token's own decision is missing or rolled back. An unreadable record
// that may be the decision the walk looks for makes the join malformed.
func (x *Index) decisionFor(jti, op string) (*event, *Stop) {
	c := x.decisions()
	key, what := jti, "gateway token"
	if jti == "" {
		key, what = op, "operation"
	}
	if key != "" {
		if u := x.unreadable(ib.TypeToolDecision, key); len(u) != 0 {
			stop := x.unreadableStop(u[0], ib.TypeToolDecision)
			stop.Detail += fmt.Sprintf("; it may be a decision of %s %q", what, key)
			return nil, stop
		}
	}
	switch {
	case jti != "":
		switch evs := c.byToken[jti]; len(evs) {
		case 1:
			return evs[0], nil
		case 0:
			return nil, &Stop{Reason: ReasonUnresolved,
				Detail: fmt.Sprintf("no successful decision that was not rolled back names gateway token %q", jti)}
		default:
			return nil, &Stop{Reason: ReasonMalformed, Detail: fmt.Sprintf("%d decisions name gateway token %q", len(evs), jti)}
		}
	case op != "":
		evs := c.byOperation[op]
		if len(evs) == 0 {
			return nil, &Stop{Reason: ReasonUnresolved,
				Detail: fmt.Sprintf("no successful decision that was not rolled back names operation %q", op)}
		}
		var prev callLineage
		for i, ev := range evs {
			var d callData
			_ = decode(ev, &d) // the index holds only decisions that decode
			l := d.Lineage
			if i > 0 && (l.Run != prev.Run || l.Delegation != prev.Delegation || l.DelegationRecord != prev.DelegationRecord ||
				!x.sameRegistration(l.RegistrationRecord, prev.RegistrationRecord)) {
				return nil, &Stop{Record: ev.AuditID, Reason: ReasonMalformed,
					Detail: fmt.Sprintf("decisions %s and %s of operation %q name different lineage", evs[i-1].AuditID, ev.AuditID, op)}
			}
			prev = l
		}
		return evs[len(evs)-1], nil
	}
	return nil, &Stop{Reason: ReasonUnresolved, Detail: "the gateway record names no gateway token or operation"}
}

// sameRegistration reports whether registration records a and b are one
// registration: the same record, or one that names the other through its
// earlier records, as a credential renewal between attempts writes.
func (x *Index) sameRegistration(a, b string) bool {
	return a == b || x.precedes(b, a) || x.precedes(a, b)
}

// precedes reports whether registration record earlier is one of the
// earlier records of registration record later. Only the later record
// asserts the link, so each record on the way must also register the same
// agent, in the same session, under the same parent.
func (x *Index) precedes(earlier, later string) bool {
	lev, ld, stop := x.registration(later)
	if stop != nil {
		return false
	}
	seen := map[string]bool{later: true}
	for id := ld.Lineage.PreviousRecord; id != "" && !seen[id]; {
		seen[id] = true
		ev, d, stop := x.registration(id)
		if stop != nil || ev.Subjects[ib.SubjectAgentSPIFFEID] != lev.Subjects[ib.SubjectAgentSPIFFEID] || d.SessionID != ld.SessionID ||
			d.Lineage.SessionRecord != ld.Lineage.SessionRecord || d.Lineage.Parent != ld.Lineage.Parent {
			return false
		}
		if id == earlier {
			return true
		}
		id = d.Lineage.PreviousRecord
	}
	return false
}

// fromCall walks from a per-call record's Data.lineage: the run's
// delegation chain, and the acting instance's registration.
func (x *Index) fromCall(t *Trail, ev *event) {
	var d callData
	if err := decode(ev, &d); err != nil {
		stop := &Stop{Record: ev.AuditID, Reason: ReasonMalformed, Detail: err.Error()}
		t.Delegation, t.Creation = incomplete("", stop), incomplete("", stop)
		return
	}
	l := d.Lineage
	switch {
	case l.DelegationRecord != "":
		t.Delegation, _ = x.delegationChain(l.DelegationRecord, l.Delegation, l.Run, ev.Subjects[ib.SubjectAgentSPIFFEID])
		x.disagreements(t)
	case l.Delegation != "":
		t.Delegation = incomplete(l.Run, &Stop{Record: ev.AuditID, Reason: ReasonUnresolved,
			Detail: fmt.Sprintf("the record names delegation %q but no delegation record", l.Delegation)})
	case l.Run != "":
		t.Delegation = &Chain{Run: l.Run, Links: []Link{}, End: EndRoot, RootRun: l.Run}
	default:
		t.Delegation = incomplete("", &Stop{Record: ev.AuditID, Reason: ReasonUnresolved, Detail: "the record names no run"})
	}
	x.fromRegistration(t, l.RegistrationRecord, ev.Subjects[ib.SubjectAgentSPIFFEID], "record "+ev.AuditID)
}

// fromRegistration walks the creation ancestry from registration record
// id, which by names as the registration of agent; an empty id is
// unresolved.
func (x *Index) fromRegistration(t *Trail, id, agent, by string) {
	if id == "" {
		t.Creation = incomplete("", &Stop{Reason: ReasonUnresolved, Detail: by + " names no registration"})
		return
	}
	t.Creation, t.Session = x.creation(id, agent, by)
}

func incomplete(run string, stop *Stop) *Chain {
	return &Chain{Run: run, Links: []Link{}, End: EndIncomplete, Stop: stop}
}

// fromAgent walks the creation ancestry of the agent with SPIFFE ID
// spiffeID, from its latest registration. It reaches no session or run:
// every registration of the instance names its own session. A refused or
// rolled-back registration registered nothing and is passed over. An
// unreadable record that may be a registration of the agent stops the
// walk, as it may be the latest; a record torn before it names the agent
// cannot be told apart from any other.
func (x *Index) fromAgent(t *Trail, spiffeID string) {
	if t.Delegation == nil {
		t.Delegation = incomplete("", &Stop{Reason: ReasonUnresolved, Detail: agentOnly})
	}
	t.Session = &Session{Stop: &Stop{Reason: ReasonUnresolved, Detail: agentOnly}}
	if u := x.unreadable(ib.TypeInstanceRegistered, spiffeID); len(u) != 0 {
		stop := x.unreadableStop(u[0], ib.TypeInstanceRegistered)
		stop.Detail += "; it may be the agent's latest registration"
		t.Creation = incomplete("", stop)
		return
	}
	var regs []*event
	named := map[string]bool{}
	for id, e := range x.records {
		switch {
		case e.ev == nil || e.conflict || x.rolledBack(id) != "":
		case e.ev.Type != ib.TypeInstanceRegistered || e.ev.Subjects[ib.SubjectAgentSPIFFEID] != spiffeID || !e.ev.broker():
		case e.ev.Outcome != string(ib.OutcomeSuccess):
		default:
			regs = append(regs, e.ev)
			var d registrationData
			if decode(e.ev, &d) == nil && d.Lineage.PreviousRecord != "" {
				named[d.Lineage.PreviousRecord] = true
			}
		}
	}
	regs = slices.DeleteFunc(regs, func(ev *event) bool { return named[ev.AuditID] })
	if len(regs) == 0 {
		t.Creation = incomplete("", &Stop{Reason: ReasonUnresolved, Detail: fmt.Sprintf("no successful registration names agent %q", spiffeID)})
		return
	}
	slices.SortFunc(regs, byTime)
	t.Creation, _ = x.creation(regs[len(regs)-1].AuditID, "", "")
}

// creation walks the creation ancestry from registration record id up to
// the root's main agent or a stand-in mark, and returns the session the
// first registration names. The first record must register agent, when
// set, which by names; each parent record must register the parent its
// child names.
func (x *Index) creation(id, agent, by string) (*Chain, *Session) {
	c := &Chain{Links: []Link{}}
	seen := map[string]bool{}
	var session *Session
	for {
		if len(c.Links) > MaxLevels {
			c.End, c.Stop = EndIncomplete, truncatedDepth(id)
			return c, session
		}
		link, ev, d, stop := x.registrationLink(id, seen)
		if stop == nil && agent != "" && link.Agent != agent {
			stop = &Stop{Record: id, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the record registers agent %q, but %s names agent %q", link.Agent, by, agent)}
		}
		if stop != nil {
			c.End, c.Stop = EndIncomplete, stop
			return c, session
		}
		c.Links = append(c.Links, link)
		if session == nil {
			session = x.session(d.Lineage.SessionRecord, d.Lineage.HostSessionID, ev, d.SessionID)
		}
		switch {
		case *d.Lineage.StandInParent:
			c.End = EndStandIn
			return c, session
		case d.Lineage.ParentRecord != "":
			id, agent, by = d.Lineage.ParentRecord, d.Lineage.Parent, "its child, record "+ev.AuditID+","
		case d.Lineage.Parent != "":
			c.End, c.Stop = EndIncomplete, &Stop{Record: ev.AuditID, Reason: ReasonUnresolved,
				Detail: fmt.Sprintf("the record names parent %q but no parent record", d.Lineage.Parent)}
			return c, session
		default:
			c.End = EndRoot
			return c, session
		}
	}
}

func truncatedDepth(next string) *Stop {
	return &Stop{Record: next, Reason: ReasonTruncated, Detail: fmt.Sprintf("the chain goes past %d levels below the root", MaxLevels)}
}

func truncatedCycle(id string) *Stop {
	return &Stop{Record: id, Reason: ReasonTruncated, Detail: "the references form a cycle"}
}

// registrationLink reads registration record id and the earlier records of
// the same registration it leads to, each naming the one before.
func (x *Index) registrationLink(id string, seen map[string]bool) (Link, *event, *registrationData, *Stop) {
	if seen[id] {
		return Link{}, nil, nil, truncatedCycle(id)
	}
	seen[id] = true
	ev, d, stop := x.registration(id)
	if stop != nil {
		return Link{}, nil, nil, stop
	}
	agent := ev.Subjects[ib.SubjectAgentSPIFFEID]
	link := Link{
		Type: ev.Type, Record: id, FirstLoggedAt: ev.LoggedAt, Provenance: ib.SubjectProvenance(d.Lineage.Provenance), StandIn: *d.Lineage.StandInParent,
		Agent: agent, AgentID: ev.Subjects[ib.SubjectAgentActorID],
	}
	if def := d.Lineage.Definition; def != nil {
		link.Definition = def.Name
	}
	for prev := d.Lineage.PreviousRecord; prev != ""; {
		if seen[prev] {
			return Link{}, nil, nil, truncatedCycle(prev)
		}
		seen[prev] = true
		pev, pd, stop := x.registration(prev)
		if stop != nil {
			return Link{}, nil, nil, stop
		}
		if got := pev.Subjects[ib.SubjectAgentSPIFFEID]; got != agent {
			return Link{}, nil, nil, &Stop{Record: prev, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("record %s names it as its previous registration, but it registers agent %q, not %q", id, got, agent)}
		}
		link.Previous = append(link.Previous, prev)
		link.FirstLoggedAt = pev.LoggedAt
		prev = pd.Lineage.PreviousRecord
	}
	return link, ev, d, nil
}

// delegationChain walks the delegation chain from delegation record id up
// to a root run or a stand-in mark. delegation, run, and agent, when set,
// are the delegation a call names, the run that acts under it, and that
// run's agent, which must be its ID and its receiving run and agent; each
// parent delegation must likewise receive the run, and the agent, that
// delegated. Each delegation's receiving registration, when it names one
// the walk can read, must register its receiving agent. It returns the
// receiving instance's registration record of the first delegation.
func (x *Index) delegationChain(id, delegation, run, agent string) (*Chain, string) {
	c := &Chain{Run: run, Links: []Link{}}
	seen := map[string]bool{}
	var receiving string
	for {
		if len(c.Links) >= MaxLevels {
			c.End, c.Stop = EndIncomplete, truncatedDepth(id)
			return c, receiving
		}
		link, ev, d, stop := x.delegationLink(id, seen)
		switch {
		case stop != nil:
		case run != "" && link.ReceivingRun != run:
			stop = &Stop{Record: id, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the delegation's receiving run is %q, not %q, the run that acts under it", link.ReceivingRun, run)}
		case agent != "" && link.ReceivingAgent != agent:
			stop = &Stop{Record: id, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the delegation's receiving agent is %q, not %q, the agent of the run that acts under it", link.ReceivingAgent, agent)}
		case delegation != "" && link.Delegation != delegation:
			stop = &Stop{Record: id, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the record reports delegation %q, but the call names delegation %q", link.Delegation, delegation)}
		default:
			if reg := d.Lineage.Receiving.Registration; reg != "" {
				if rev, _, rstop := x.registration(reg); rstop == nil && rev.Subjects[ib.SubjectAgentSPIFFEID] != link.ReceivingAgent {
					stop = &Stop{Record: id, Reason: ReasonMalformed,
						Detail: fmt.Sprintf("its receiving registration %s registers agent %q, not its receiving agent %q",
							reg, rev.Subjects[ib.SubjectAgentSPIFFEID], link.ReceivingAgent)}
				}
			}
		}
		if stop != nil {
			c.End, c.Stop = EndIncomplete, stop
			return c, receiving
		}
		c.Links = append(c.Links, link)
		if len(c.Links) == 1 {
			receiving = d.Lineage.Receiving.Registration
			if c.Run == "" {
				c.Run = d.Lineage.Receiving.Run
			}
		}
		switch {
		case *d.Lineage.StandInDelegatingRun:
			owner := ev.Subjects[ib.SubjectRunOwnerID]
			if owner == "" {
				c.End, c.Stop = EndIncomplete, &Stop{Record: id, Reason: ReasonMalformed, Detail: "the stand-in delegation names no run owner"}
				return c, receiving
			}
			c.End = EndStandIn
			c.RunOwner = &Identity{Issuer: ev.Subjects[ib.SubjectRunOwnerIssuer], ID: owner, Provenance: provenanceOf(ev, ib.SubjectRunOwnerID)}
			return c, receiving
		case d.Lineage.ParentDelegationRecord != "":
			id, delegation, run, agent = d.Lineage.ParentDelegationRecord, "", d.Lineage.Delegating.Run, d.Lineage.Delegating.SPIFFEID
		default:
			c.End, c.RootRun = EndRoot, d.Lineage.Delegating.Run
			return c, receiving
		}
	}
}

// delegationLink reads delegation record id and the earlier records of the
// same delegation it leads to, each naming the one before.
func (x *Index) delegationLink(id string, seen map[string]bool) (Link, *event, *delegationData, *Stop) {
	if seen[id] {
		return Link{}, nil, nil, truncatedCycle(id)
	}
	seen[id] = true
	ev, d, stop := x.delegation(id)
	if stop != nil {
		return Link{}, nil, nil, stop
	}
	l := d.Lineage
	link := Link{
		Type: ev.Type, Record: id, FirstLoggedAt: ev.LoggedAt, Provenance: ib.SubjectProvenance(l.Provenance), StandIn: *l.StandInDelegatingRun,
		Delegation: l.Delegation, DelegatingRun: l.Delegating.Run, DelegatingAgent: l.Delegating.SPIFFEID,
		ReceivingRun: l.Receiving.Run, ReceivingAgent: l.Receiving.SPIFFEID,
	}
	for prev := l.PreviousRecord; prev != ""; {
		if seen[prev] {
			return Link{}, nil, nil, truncatedCycle(prev)
		}
		seen[prev] = true
		pev, pd, stop := x.delegation(prev)
		if stop != nil {
			return Link{}, nil, nil, stop
		}
		if pd.Lineage.Delegation != l.Delegation {
			return Link{}, nil, nil, &Stop{Record: prev, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("record %s names it as its previous report, but it reports delegation %q, not %q", id, pd.Lineage.Delegation, l.Delegation)}
		}
		link.Previous = append(link.Previous, prev)
		link.FirstLoggedAt = pev.LoggedAt
		prev = pd.Lineage.PreviousRecord
	}
	return link, ev, d, nil
}

// disagreements records each delegation in t's delegation chain whose
// stand-in mark differs from its receiving instance's registration's. A
// registration the walk cannot read is left out: it is not on the chain.
func (x *Index) disagreements(t *Trail) {
	for _, link := range t.Delegation.Links {
		_, d, stop := x.delegation(link.Record)
		if stop != nil {
			continue
		}
		reg := d.Lineage.Receiving.Registration
		if reg == "" {
			continue
		}
		_, rd, stop := x.registration(reg)
		if stop != nil {
			continue
		}
		if *rd.Lineage.StandInParent != link.StandIn {
			t.Disagreements = append(t.Disagreements, Disagreement{
				Delegation: link.Record, DelegationStandIn: link.StandIn,
				Registration: reg, RegistrationStandIn: *rd.Lineage.StandInParent,
			})
		}
	}
}

// session reads the session open record id, which registration reg names
// as the open of broker session sessionID. The open must be of that
// session and, when reg names an owner, of that owner.
func (x *Index) session(id, hostSessionID string, reg *event, sessionID string) *Session {
	s := &Session{Record: id, HostSessionID: hostSessionID}
	if id == "" {
		s.Stop = &Stop{Record: reg.AuditID, Reason: ReasonUnresolved, Detail: "the registration names no session record"}
		return s
	}
	ev, stop := x.lookup(id, ib.TypeSessionOpen)
	if stop != nil {
		s.Stop = stop
		return s
	}
	var d sessionOpenData
	if err := decode(ev, &d); err != nil {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed, Detail: err.Error()}
		return s
	}
	s.SessionID = d.SessionID
	if sessionID != "" && d.SessionID != sessionID {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed,
			Detail: fmt.Sprintf("the open is of session %q, but registration %s is of session %q", d.SessionID, reg.AuditID, sessionID)}
		return s
	}
	owner := ev.Subjects[ib.SubjectOwnerID]
	if owner == "" {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed, Detail: "the open names no owner"}
		return s
	}
	if want := reg.Subjects[ib.SubjectOwnerID]; want != "" && owner != want {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed,
			Detail: fmt.Sprintf("the open's owner is %q, but registration %s names owner %q", owner, reg.AuditID, want)}
		return s
	}
	s.Owner = &Identity{Issuer: ev.Subjects[ib.SubjectOwnerIssuer], ID: owner, Provenance: provenanceOf(ev, ib.SubjectOwnerID)}
	if sc := d.Schedule; sc != nil {
		s.Schedule = &Schedule{ID: sc.ScheduleID, Setup: sc.Setup, GrantRecord: sc.GrantRecord}
	}
	return s
}

// userKeys are the subjects that name a session's owner and user.
var userKeys = []string{ib.SubjectOwnerIssuer, ib.SubjectOwnerID, ib.SubjectUserIssuer, ib.SubjectUserID}

// sessionUser takes s's owner and user from the open that verified them,
// which rec names by its owner's provenance, record:<AuditID>. The session
// may have verified no user when rec was made, or another one since, as
// after a sign-in that follows a tokenless open or a new grant. That open
// must be a successful open of s's session that verified the owner and
// user rec names, and the owner must be the one the session was opened
// for. Without such a reference s keeps the owner of the open that created
// it, and no user. A dispatch or observed outcome joined to its decision
// takes its subjects from the decision, which it names instead; the walk
// follows it to the decision first. A record of a session opened from a
// schedule names the schedule's grant record instead of an open
// (scheduleUser).
func (x *Index) sessionUser(s *Session, rec *event) {
	id, ok := strings.CutPrefix(string(provenanceOf(rec, ib.SubjectOwnerID)), "record:")
	if !ok {
		return
	}
	malformed := func(format string, args ...any) {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed, Detail: fmt.Sprintf(format, args...)}
	}
	if rec.Type == ib.TypeToolDispatch || rec.Type == ib.TypeToolOutcome {
		dec, stop := x.lookup(id, ib.TypeToolDecision)
		if stop != nil {
			s.Stop = stop
			return
		}
		for _, key := range userKeys {
			if got, want := dec.Subjects[key], rec.Subjects[key]; got != want {
				malformed("record %s names %s %q, but the decision it takes it from names %q", rec.AuditID, key, want, got)
				return
			}
		}
		rec = dec
		if id, ok = strings.CutPrefix(string(provenanceOf(rec, ib.SubjectOwnerID)), "record:"); !ok {
			return
		}
	}
	s.UserRecord = id
	if s.Schedule != nil {
		x.scheduleUser(s, rec, id)
		return
	}
	ev, stop := x.lookup(id, ib.TypeSessionOpen)
	if stop != nil {
		s.Stop = stop
		return
	}
	var d sessionOpenData
	if err := decode(ev, &d); err != nil {
		malformed("%s", err)
		return
	}
	if d.SessionID != s.SessionID {
		malformed("record %s names the open of session %q, but this open is of session %q", rec.AuditID, s.SessionID, d.SessionID)
		return
	}
	for _, key := range userKeys {
		if got, want := ev.Subjects[key], rec.Subjects[key]; got != want {
			malformed("record %s names %s %q, but the open names %q", rec.AuditID, key, want, got)
			return
		}
	}
	if p := provenanceOf(ev, ib.SubjectOwnerID); p != ib.ProvenanceVerified {
		malformed("the open did not verify the owner: its provenance is %q", p)
		return
	}
	if iss, sub := ev.Subjects[ib.SubjectOwnerIssuer], ev.Subjects[ib.SubjectOwnerID]; s.Owner == nil || iss != s.Owner.Issuer || sub != s.Owner.ID {
		malformed("the open verified owner %q of %q, but session record %s was opened for another owner", sub, iss, s.Record)
		return
	}
	s.Owner = &Identity{Issuer: ev.Subjects[ib.SubjectOwnerIssuer], ID: ev.Subjects[ib.SubjectOwnerID], Provenance: ib.ProvenanceVerified}
	if v := ev.Subjects[ib.SubjectUserID]; v != "" {
		s.User = &Identity{Issuer: ev.Subjects[ib.SubjectUserIssuer], ID: v, Provenance: provenanceOf(ev, ib.SubjectUserID)}
	}
}

// scheduleUser takes the owner and user of s, a session opened from a
// schedule, from the schedule's grant record id that rec names: the setup or
// renewal record that verified them. It must be a grant record of the
// session's schedule, of the same workload, and the one the session was
// opened from, and must name the owner and user rec names, verified, and
// the owner the session was opened for.
func (x *Index) scheduleUser(s *Session, rec *event, id string) {
	malformed := func(format string, args ...any) {
		s.Stop = &Stop{Record: id, Reason: ReasonMalformed, Detail: fmt.Sprintf(format, args...)}
	}
	ev, stop := x.lookup(id, ib.TypeScheduleSetup)
	if stop != nil {
		s.Stop = stop
		return
	}
	var d scheduleSetupData
	if err := decode(ev, &d); err != nil {
		malformed("%s", err)
		return
	}
	switch {
	case d.ScheduleID != s.Schedule.ID:
		malformed("the grant record is of schedule %q, but session record %s was opened from schedule %q", d.ScheduleID, s.Record, s.Schedule.ID)
		return
	case s.Schedule.GrantRecord != id:
		malformed("record %s names grant record %s, but session record %s was opened from grant record %q", rec.AuditID, id, s.Record, s.Schedule.GrantRecord)
		return
	}
	for _, key := range append([]string{ib.SubjectWorkloadIssuer, ib.SubjectWorkloadSubject}, userKeys...) {
		if got, want := ev.Subjects[key], rec.Subjects[key]; got != want {
			malformed("record %s names %s %q, but the grant record names %q", rec.AuditID, key, want, got)
			return
		}
	}
	if p := provenanceOf(ev, ib.SubjectOwnerID); p != ib.ProvenanceVerified {
		malformed("the grant record did not verify the owner: its provenance is %q", p)
		return
	}
	if iss, sub := ev.Subjects[ib.SubjectOwnerIssuer], ev.Subjects[ib.SubjectOwnerID]; s.Owner == nil || iss != s.Owner.Issuer || sub != s.Owner.ID {
		malformed("the grant record verified owner %q of %q, but session record %s was opened for another owner", sub, iss, s.Record)
		return
	}
	// rec's own mark names the schedule and grant record of its session; a
	// record written before marks has none.
	var marked struct {
		Schedule *struct {
			ScheduleID  string `json:"schedule_id"`
			GrantRecord string `json:"grant_record"`
		} `json:"schedule"`
	}
	if err := decode(rec, &marked); err != nil {
		s.Stop = &Stop{Record: rec.AuditID, Reason: ReasonMalformed, Detail: err.Error()}
		return
	}
	if m := marked.Schedule; m != nil && (m.ScheduleID != s.Schedule.ID || m.GrantRecord != s.Schedule.GrantRecord) {
		s.Stop = &Stop{Record: rec.AuditID, Reason: ReasonMalformed, Detail: fmt.Sprintf(
			"the record is marked with schedule %q and grant record %q, but session record %s was opened from schedule %q and grant record %q",
			m.ScheduleID, m.GrantRecord, s.Record, s.Schedule.ID, s.Schedule.GrantRecord)}
		return
	}
	s.Schedule.Renewal, s.Schedule.Replaced = d.Renewal, d.ReplacedRecord
	s.Owner = &Identity{Issuer: ev.Subjects[ib.SubjectOwnerIssuer], ID: ev.Subjects[ib.SubjectOwnerID], Provenance: ib.ProvenanceVerified}
	if v := ev.Subjects[ib.SubjectUserID]; v != "" {
		s.User = &Identity{Issuer: ev.Subjects[ib.SubjectUserIssuer], ID: v, Provenance: provenanceOf(ev, ib.SubjectUserID)}
	}
}

// provenanceOf returns how ev knows subject key, from its mecatl.provenance.
func provenanceOf(ev *event, key string) ib.SubjectProvenance {
	m, _ := ev.Metadata.Extra[ib.ExtraProvenance].(map[string]any)
	s, _ := m[key].(string)
	return ib.SubjectProvenance(s)
}
