package auditlineage

import (
	"errors"
	"fmt"
	"slices"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// Start is where a walk starts: exactly one field is set.
type Start struct {
	// Record is an AuditID: a gateway event, or a broker ID-JAG, decision,
	// dispatch, outcome, registration, or delegation record.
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
	switch {
	case s.Record != "":
		if err := x.fromRecord(&t, s.Record); err != nil {
			return Trail{}, err
		}
	case s.GatewayTokenJTI != "":
		x.fromGateway(&t, s.GatewayTokenJTI, "", "")
	case s.OperationID != "":
		x.fromGateway(&t, "", s.OperationID, "")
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
	// A rolled-back record took no effect, so its trail is never complete.
	t.Complete = t.RolledBackBy == "" && t.Session.Stop == nil && complete(t.Creation) &&
		(t.Delegation == nil || t.Delegation.End != EndIncomplete)
	return t, nil
}

func complete(c *Chain) bool { return c != nil && c.End != EndIncomplete }

// agentOnly is why a walk from an agent alone reaches no session or run.
const agentOnly = "an agent's SPIFFE ID matches every registration of the instance, not one session or run"

// fromRecord walks from record id.
func (x *Index) fromRecord(t *Trail, id string) error {
	t.StartRecord = id
	e, ok := x.records[id]
	switch {
	case !ok:
		return fmt.Errorf("%w: no record has AuditID %q", ErrStart, id)
	case e.torn:
		return fmt.Errorf("%w: record %q is not valid JSON", ErrStart, id)
	case e.conflict:
		return fmt.Errorf("%w: two different records have AuditID %q", ErrStart, id)
	case e.err != nil:
		return fmt.Errorf("%w: record %q: %s", ErrStart, id, notAnEvent(e.err))
	}
	t.RolledBackBy = x.rolledBack(id)
	ev := e.ev
	if !ev.broker() {
		var act string
		if ev.Delegation != nil && len(ev.Delegation.Chain) != 0 {
			act = ev.Delegation.Chain[0].Subject
		}
		jti, op := ev.Subjects[subjectGatewayTokenJTI], ev.Subjects[subjectOperationID]
		if jti == "" && op == "" && act == "" {
			return fmt.Errorf("%w: %q record %q from %q names no gateway token, operation, or acting agent", ErrStart, ev.Type, id, ev.Component)
		}
		x.fromGateway(t, jti, op, act)
		return nil
	}
	switch {
	case slices.Contains(callTypes, ev.Type):
		x.fromCall(t, ev)
	case ev.Type == ib.TypeInstanceRegistered:
		t.Creation, t.Session = x.creation(id, "", "")
	case ev.Type == ib.TypeDelegation:
		var receiving string
		t.Delegation, receiving = x.delegationChain(id, "", "")
		x.disagreements(t)
		if len(t.Delegation.Links) == 0 {
			// The start record itself could not be read.
			t.Creation = incomplete("", t.Delegation.Stop)
			break
		}
		x.fromRegistration(t, receiving, t.Delegation.Links[0].ReceivingAgent, "delegation "+id)
	default:
		return fmt.Errorf("%w: a walk does not start from a %q record", ErrStart, ev.Type)
	}
	return nil
}

// fromGateway walks from the decision a gateway token's jti names or, when
// the gateway record names no jti, from the decision of its operation ID.
// act, when set, is the gateway record's acting agent, which the decision
// must name. When no decision is found, the delegation chain is unresolved,
// and act still leads to the agent's creation ancestry.
func (x *Index) fromGateway(t *Trail, jti, op, act string) {
	dec, stop := x.decisionFor(jti, op)
	if stop == nil {
		t.Decision = dec.AuditID
		if agent := dec.Subjects[ib.SubjectAgentSPIFFEID]; act != "" && agent != act {
			stop = &Stop{Record: dec.AuditID, Reason: ReasonMalformed,
				Detail: fmt.Sprintf("the gateway record's acting agent is %q, but the decision names %q", act, agent)}
			t.Delegation, t.Creation = incomplete("", stop), incomplete("", stop)
			return
		}
		x.fromCall(t, dec)
		return
	}
	t.Delegation = incomplete("", stop)
	if act != "" {
		x.fromAgent(t, act)
		return
	}
	t.Creation = incomplete("", stop)
}

// decisionFor returns the decision gateway token jti names. Without a jti,
// as for a token the decision could not reference, it returns the latest
// decision of operation op: every decision of one operation must name the
// same lineage, as its attempts are one agent's call in one run. A jti no
// decision names is never joined by its operation instead: both come from
// one signed token, so a decision of that operation is another attempt's,
// and the token's own decision is missing or rolled back.
func (x *Index) decisionFor(jti, op string) (*event, *Stop) {
	c := x.decisions()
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
		var first callData
		for i, ev := range evs {
			var d callData
			_ = decode(ev, &d) // the index holds only decisions that decode
			if i == 0 {
				first = d
			} else if d.Lineage != first.Lineage {
				return nil, &Stop{Record: ev.AuditID, Reason: ReasonMalformed,
					Detail: fmt.Sprintf("decisions %s and %s of operation %q name different lineage", evs[0].AuditID, ev.AuditID, op)}
			}
		}
		return evs[len(evs)-1], nil
	}
	return nil, &Stop{Reason: ReasonUnresolved, Detail: "the gateway record names no gateway token or operation"}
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
		t.Delegation, _ = x.delegationChain(l.DelegationRecord, l.Run, ev.Subjects[ib.SubjectAgentSPIFFEID])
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
	var regs []*event
	var unreadable []string
	named := map[string]bool{}
	for id, e := range x.records {
		switch {
		case x.rolledBack(id) != "":
		case e.ev == nil:
			if e.mayRegister(spiffeID) {
				unreadable = append(unreadable, id)
			}
		case e.ev.Type != ib.TypeInstanceRegistered || e.ev.Subjects[ib.SubjectAgentSPIFFEID] != spiffeID || !e.ev.broker():
		case e.ev.Outcome != string(ib.OutcomeSuccess):
		default:
			// A conflicting record stays a candidate: the walk stops at it
			// if it is the latest.
			regs = append(regs, e.ev)
			var d registrationData
			if !e.conflict && decode(e.ev, &d) == nil && d.Lineage.PreviousRecord != "" {
				named[d.Lineage.PreviousRecord] = true
			}
		}
	}
	if len(unreadable) != 0 {
		slices.Sort(unreadable)
		_, stop := x.lookup(unreadable[0], ib.TypeInstanceRegistered)
		stop.Detail += "; it may be the agent's latest registration"
		t.Creation = incomplete("", stop)
		return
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
// to a root run or a stand-in mark. run and agent, when set, are the run
// that acts under it and that run's agent, which must be its receiving run
// and agent; each parent delegation must likewise receive the run, and the
// agent, that delegated. It returns the receiving instance's registration
// record of the first delegation.
func (x *Index) delegationChain(id, run, agent string) (*Chain, string) {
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
			id, run, agent = d.Lineage.ParentDelegationRecord, d.Lineage.Delegating.Run, d.Lineage.Delegating.SPIFFEID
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
	if v := ev.Subjects[ib.SubjectUserID]; v != "" {
		s.User = &Identity{Issuer: ev.Subjects[ib.SubjectUserIssuer], ID: v, Provenance: provenanceOf(ev, ib.SubjectUserID)}
	}
	return s
}

// provenanceOf returns how ev knows subject key, from its mecatl.provenance.
func provenanceOf(ev *event, key string) ib.SubjectProvenance {
	m, _ := ev.Metadata.Extra[ib.ExtraProvenance].(map[string]any)
	s, _ := m[key].(string)
	return ib.SubjectProvenance(s)
}
