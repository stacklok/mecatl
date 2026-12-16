package identitybroker

import (
	"context"
	"crypto/sha256"
	"time"
)

// agentRecord is a registered agent instance. Records are kept apart from
// broker sessions: registering an instance into a new session moves its
// record there, and the record outlives the session it was registered to.
//
// Each instance has its own ag_ identifier, given when its incarnation first
// registers and never reassigned, and its SPIFFE ID is
// spiffe://<trust domain>/agent/<ag_ identifier>: it carries no definition
// name, incarnation, or ancestry, which the record keeps. Registering an
// instance again must keep its owner, host session, definition, parent, and
// stand-in parent mark.
type agentRecord struct {
	agentID       string
	sessionID     string
	hostSessionID string
	owner         Owner
	incarnation   string
	definition    DefinitionRef
	parent        AgentRef
	// standInParent marks parent as standing in for the API request that
	// created the instance (RegisterAgentRequest.StandInParent).
	standInParent bool
	// ceiling is the instance's effective ceiling: its definition's, narrowed
	// by its parent's effective ceiling, computed when the instance first
	// registers and never recomputed or widened.
	ceiling Ceiling
	// credentials holds the credentials issued since the instance last moved
	// to another broker session, by SHA-256 of the token, with their expiry;
	// at most maxIssuedCredentials. Only these verify, so reopening a session
	// does not revive credentials issued before it closed, however close
	// together the two were issued. Expired entries are dropped when the
	// instance registers again.
	credentials map[[sha256.Size]byte]time.Time
	// registrationRecord is the AuditID of the instance's latest accepted
	// registration, which later records refer to.
	registrationRecord string
}

// agentIdentity is an instance's ag_ identifier and the SPIFFE ID built from
// it. The zero value is no identity.
type agentIdentity struct {
	id      string
	subject string
}

// maxIssuedCredentials bounds agentRecord.credentials, so repeated
// registrations cannot grow an agent's record, or the work done under the
// session lock, without limit. Mecatl registers again only when a credential
// nears expiry or the session changes, so a few cover a lost response or a
// retry racing another registration.
const maxIssuedCredentials = 4

// earliestToExpire returns the credential in credentials that expires first.
func earliestToExpire(credentials map[[sha256.Size]byte]time.Time) [sha256.Size]byte {
	var first [sha256.Size]byte
	var firstExp time.Time
	for h, exp := range credentials {
		if firstExp.IsZero() || exp.Before(firstExp) {
			first, firstExp = h, exp
		}
	}
	return first
}

// credentialHash identifies a credential in agentRecord.credentials.
func credentialHash(credential Token) [sha256.Size]byte {
	return sha256.Sum256([]byte(credential.Value()))
}

// registerAttempts bounds RegisterAgent's attempts. An attempt fails only when
// another registration gave the same incarnation its identity while this one
// was signing, and identities are never reassigned, so the second attempt
// signs for the identity the first recorded.
const registerAttempts = 2

// RegisterAgent implements Core. It checks the session, the owner, the root
// host session or the parent and its host session, and the definition or an
// earlier registration of the instance, issues the credential, records the
// registration, and only then admits the instance to the session, so a
// failure changes nothing. A new instance's definition must be one the broker
// loaded; an instance registered before keeps the definition it registered
// with, whatever the broker loaded since.
//
// The credential is signed outside any lock. Then, with registrations of the
// incarnation serialized, the checks run again, the registration is
// recorded, and the instance is admitted, so the record and the admission act
// on the same instance. A registration whose record is not accepted fails
// with ReasonRecordNotAccepted and admits nothing; mecak8s does not retry
// it, so the helper does not run. A refused registration is recorded and
// returned whether or not its record is accepted. A registration undone
// after its success record was sent, because the record was not accepted or
// the session closed meanwhile, is recorded again as refused, superseding
// that record, so the records show the instance was not admitted.
//
// Shortcut: a definition the broker did not load is refused, not accepted as reported by mecak8s, and there is no root eligibility or nesting check; removed by #2551.
func (b *Broker) RegisterAgent(ctx context.Context, workload Workload, req RegisterAgentRequest) (Registration, error) {
	if err := checkCall(workload, req); err != nil {
		// The stand-in mark is a boolean, safe to record from any request,
		// so the refusal records the mark the request carried.
		rec := &RegistrationRecord{RecordHeader: b.newHeader(TypeInstanceRegistered), Workload: workload, StandInParent: req.StandInParent}
		rec.SessionID, rec.ScheduleMark = b.sessionMark(workload, req.SessionID)
		return Registration{}, b.refuseInvalid(rec, err)
	}
	t := b.sessions
	rec := RegistrationRecord{
		RecordHeader: RecordHeader{AuditID: newAuditID(), Type: TypeInstanceRegistered, At: t.now()},
		Workload:     workload, SessionID: req.SessionID, HostSessionID: req.HostSessionID, Owner: req.Owner,
		Incarnation: req.Incarnation, Definition: req.Definition, Parent: req.Parent,
		ParentHostSessionID: req.ParentHostSessionID, StandInParent: req.StandInParent,
		LineageProvenance: ProvenanceReportedByMecak8s,
	}
	for range registerAttempts {
		identity, err := b.registrationIdentity(workload, req, &rec)
		if err != nil {
			return Registration{}, b.refuseRegistration(rec, err)
		}

		// Sign outside the lock: a remote signer may be slow.
		credential, expiresAt, err := b.issuer.issue(identity.subject, t.now())
		if err != nil {
			// The signer's error is not passed on: from a key service it can
			// name keys or endpoints, and the broker has no log of its own.
			return Registration{}, b.refuseRegistration(rec, NewError(CodeInternal, "", "the agent credential could not be issued"))
		}

		reg, retry, err := b.admitRegistration(ctx, workload, req, identity, credential, expiresAt, &rec)
		if err != nil {
			return Registration{}, err
		}
		if !retry {
			return reg, nil
		}
	}
	return Registration{}, b.refuseRegistration(rec, NewError(CodeAborted, "", "the agent registration raced another registration of the same agent"))
}

// admitRegistration records the registration of identity and admits the
// instance, with registrations of req's incarnation serialized. It reports
// retry, recording nothing, when identity is no longer the one to admit:
// another registration gave the incarnation an identity first, or a new
// identity is already taken. It records a refusal it returns.
func (b *Broker) admitRegistration(ctx context.Context, workload Workload, req RegisterAgentRequest, identity agentIdentity, credential Token, expiresAt time.Time, rec *RegistrationRecord) (reg Registration, retry bool, err error) {
	t := b.sessions
	unlock, err := t.registering.lock(ctx, req.Incarnation, "the agent registration was cancelled")
	if err != nil {
		return Registration{}, false, b.refuseRegistration(*rec, err)
	}
	defer unlock()
	t.mu.Lock()
	retry, err = b.checkIdentityLocked(workload, req, identity, rec)
	t.mu.Unlock()
	if err != nil {
		return Registration{}, false, b.refuseRegistration(*rec, err)
	}
	if retry {
		return Registration{}, true, nil
	}
	accepted := *rec
	accepted.Outcome, accepted.CredentialExpiresAt = OutcomeSuccess, expiresAt
	if err := b.record(ctx, &accepted); err != nil {
		// The sink may have kept the record without confirming it, so the
		// refusal names it.
		refused := accepted
		refused.RecordHeader = accepted.supersede()
		return Registration{}, false, b.refuseRegistration(refused, errNotRecorded("agent registration"))
	}
	t.mu.Lock()
	// The session may have closed while the record was sent; nothing else
	// the checks read can change while registrations of the incarnation
	// wait.
	s, _, err := b.checkRegistrationLocked(workload, req)
	if err != nil {
		t.mu.Unlock()
		refused := accepted
		refused.RecordHeader = accepted.supersede()
		return Registration{}, false, b.refuseRegistration(refused, err)
	}
	defer t.mu.Unlock()
	// A new instance's effective ceiling is computed once, here; one
	// registered before keeps its own. In a run's session every call is
	// also checked against the schedule's ceiling (AuthorizeCall), so an
	// instance registered first elsewhere, or under a wider grant of the
	// schedule, never brings a wider ceiling into the run, and its own
	// outlives the run unchanged.
	var ceiling Ceiling
	if _, registered := t.agents[identity.subject]; !registered {
		ceiling = b.effectiveCeilingLocked(t.byID[s.ID], req)
	}
	t.recordLocked(identity, s.ID, req, ceiling, credential, expiresAt)
	t.agents[identity.subject].registrationRecord = accepted.AuditID
	return Registration{Agent: AgentRef{Subject: identity.subject}, Credential: credential, ExpiresAt: expiresAt}, false, nil
}

// refuseRegistration records err as the refusal of rec's registration and
// returns err.
func (b *Broker) refuseRegistration(rec RegistrationRecord, err error) error {
	rec.refused(err)
	rec.CredentialExpiresAt = time.Time{}
	b.recordAnyway(&rec)
	return err
}

// registrationIdentity checks req under t.mu and returns the identity to sign
// for: the instance's own if it registered before, otherwise a new one. It
// fills rec with what the broker knows of the session and the parent.
func (b *Broker) registrationIdentity(workload Workload, req RegisterAgentRequest, rec *RegistrationRecord) (agentIdentity, error) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.byID[req.SessionID]; ok && s.workload == workload {
		rec.SessionRecord, rec.ScheduleMark = s.openRecord, s.scheduleMark()
		rec.UserRecord, rec.User = sessionUser(s)
	}
	if parent, ok := t.agents[req.Parent.Subject]; ok && !req.Parent.IsZero() {
		rec.ParentRecord = parent.registrationRecord
	}
	_, identity, err := b.checkRegistrationLocked(workload, req)
	if err != nil || identity != (agentIdentity{}) {
		rec.describeInstanceLocked(t, req, identity, false)
		return identity, err
	}
	id := newAgentID()
	return agentIdentity{id: id, subject: b.issuer.subject(id)}, nil
}

// checkIdentityLocked checks req again, since the session or the instance may
// have changed while signing, and reports retry when identity is no longer
// the one to admit. It fills rec with the instance's identity and history.
// The caller holds t.mu.
func (b *Broker) checkIdentityLocked(workload Workload, req RegisterAgentRequest, identity agentIdentity, rec *RegistrationRecord) (retry bool, err error) {
	t := b.sessions
	_, recorded, err := b.checkRegistrationLocked(workload, req)
	if err != nil {
		rec.describeInstanceLocked(t, req, recorded, false)
		return false, err
	}
	if recorded != identity {
		if recorded != (agentIdentity{}) {
			return true, nil
		}
		if _, taken := t.agents[identity.subject]; taken {
			return true, nil
		}
	}
	rec.describeInstanceLocked(t, req, identity, recorded == (agentIdentity{}))
	return false, nil
}

// describeInstanceLocked fills rec with identity, the instance's, and, for one
// registered before, its previous registration and whether it moves session.
// isNew reports an identity no registration recorded yet. The caller holds
// t.mu.
func (rec *RegistrationRecord) describeInstanceLocked(t *sessionTable, req RegisterAgentRequest, identity agentIdentity, isNew bool) {
	if identity == (agentIdentity{}) {
		// A refusal names the instance its incarnation registered as, if any.
		if subject, ok := t.incarnations[req.Incarnation]; ok {
			identity = agentIdentity{id: t.agents[subject].agentID, subject: subject}
		}
	}
	rec.Agent, rec.AgentID, rec.New = AgentRef{Subject: identity.subject}, identity.id, isNew
	rec.PreviousRecord, rec.Moved = "", false
	if prev, ok := t.agents[identity.subject]; ok && !isNew {
		rec.PreviousRecord, rec.Moved = prev.registrationRecord, prev.sessionID != req.SessionID
	}
}

// effectiveCeilingLocked returns the effective ceiling of a new instance
// registering with req in s: its definition's ceiling, intersected with its
// parent's effective ceiling when it has a parent, or, for the root of a
// scheduled run's session, with the schedule's ceiling, so a run never gains
// a server or tool after setup (credentials-and-lifecycle.md, "Scheduled-run
// session open"). The root of a setup's session has the definition's own
// ceiling, as nothing is recorded yet, and so does the root of a run that
// opened without a grant, whose calls all fail. The caller holds t.mu and
// has checked req, so the definition is loaded and the parent registered.
//
// Shortcut: broker state is in memory, so after a restart each instance registers again and its ceiling is computed afresh against the definitions and gateway servers loaded then; a longer server list can widen it under the same definition revision; removed by #2563 (durable broker state keeps each effective ceiling and its resolution inputs).
func (b *Broker) effectiveCeilingLocked(s *brokerSession, req RegisterAgentRequest) Ceiling {
	ceiling := b.definitions[req.Definition].Ceiling
	if req.Parent.IsZero() {
		if schedule, ok := s.runCeiling(); ok {
			return ceiling.Intersect(schedule)
		}
		return ceiling
	}
	return ceiling.Intersect(b.sessions.agents[req.Parent.Subject].ceiling)
}

// recordLocked records a registration of identity in session sessionID, with
// the credential just issued, which always verifies afterwards. A new
// instance gets ceiling as its effective ceiling; one registered before
// keeps its own. The caller holds t.mu.
func (t *sessionTable) recordLocked(identity agentIdentity, sessionID string, req RegisterAgentRequest, ceiling Ceiling, credential Token, expiresAt time.Time) {
	rec, ok := t.agents[identity.subject]
	switch {
	case !ok:
		rec = &agentRecord{
			agentID:       identity.id,
			hostSessionID: req.HostSessionID,
			owner:         req.Owner,
			incarnation:   req.Incarnation,
			definition:    req.Definition,
			parent:        req.Parent,
			standInParent: req.StandInParent,
			ceiling:       ceiling,
		}
		t.agents[identity.subject] = rec
		t.incarnations[req.Incarnation] = identity.subject
	case rec.sessionID == sessionID:
		// Registering again in the same session keeps the credentials issued
		// there, dropping expired ones and, past maxIssuedCredentials, the
		// earliest to expire.
		rec.pruneCredentials(t.now(), t.skew)
	}
	if !ok || rec.sessionID != sessionID {
		// A new instance, or one moving to another session: only the
		// credential issued now verifies.
		rec.sessionID = sessionID
		rec.credentials = map[[sha256.Size]byte]time.Time{}
	}
	rec.credentials[credentialHash(credential)] = expiresAt
}

// pruneCredentials drops credentials expired, allowing skew, then the
// earliest to expire until there is room for one more within
// maxIssuedCredentials.
func (r *agentRecord) pruneCredentials(now time.Time, skew time.Duration) {
	for h, exp := range r.credentials {
		if !now.Before(exp.Add(skew)) {
			delete(r.credentials, h)
		}
	}
	for len(r.credentials) >= maxIssuedCredentials {
		delete(r.credentials, earliestToExpire(r.credentials))
	}
}

// checkRegistrationLocked returns the usable session for req after the
// owner, root host session or parent and its host session, and definition
// or re-registration checks, and the identity of the instance if its incarnation registered
// before. A stand-in parent must be the session's root instance, and the
// root of a session opened from a schedule runs the schedule's definition
// (checkScheduleRoot). An instance
// registered before, in any session, must keep its owner, host session,
// definition, parent, and stand-in parent mark, and is not checked against
// the definitions loaded now (design check 7 replaces check 3); only its
// broker session may change. A new instance's definition must be one the broker
// loaded (check 3). The caller holds t.mu.
func (b *Broker) checkRegistrationLocked(workload Workload, req RegisterAgentRequest) (Session, agentIdentity, error) {
	t := b.sessions
	s, err := t.usableLocked(workload, req.SessionID)
	if err != nil {
		return Session{}, agentIdentity{}, err
	}
	if req.Owner != s.Owner {
		return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "the registration's owner is not the broker session's owner")
	}
	if req.Parent.IsZero() {
		if err := checkScheduleRoot(t.byID[s.ID], req.Definition); err != nil {
			return Session{}, agentIdentity{}, err
		}
		if req.HostSessionID != s.HostSessionID {
			return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "an agent with no parent must run in the broker session's root host session")
		}
		// The main agent's incarnation is its host session's, so a stale one
		// (from an earlier session under the same host session ID) cannot
		// move that session's agent and identity into this one.
		if req.Incarnation != s.Incarnation {
			return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "an agent with no parent must have the root host session's incarnation")
		}
	} else if parent, ok := t.agents[req.Parent.Subject]; !ok || parent.sessionID != s.ID {
		return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "the parent agent is not registered to the broker session")
	} else if req.ParentHostSessionID != parent.hostSessionID {
		// Each child is tied to its parent's host session, and the parent to
		// its own, so the chain ends at the root host session checked above.
		return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "the reported parent host session is not the parent agent's host session")
	} else if req.StandInParent && !parent.parent.IsZero() {
		// Only the root instance stands in for the API request; the chain
		// above already tied it to the root host session.
		return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "a stand-in parent must be the broker session's root agent")
	}
	if subject, ok := t.incarnations[req.Incarnation]; ok {
		rec := t.agents[subject]
		if rec.owner != req.Owner || rec.hostSessionID != req.HostSessionID || rec.definition != req.Definition ||
			rec.parent != req.Parent || rec.standInParent != req.StandInParent {
			return Session{}, agentIdentity{}, NewError(CodeAlreadyExists, "", "the agent is registered with a different owner, host session, definition, parent, or stand-in parent mark")
		}
		return s, agentIdentity{id: rec.agentID, subject: subject}, nil
	}
	if _, ok := b.definitions[req.Definition]; !ok {
		return Session{}, agentIdentity{}, NewError(CodePermissionDenied, "", "the definition is not one the broker loaded")
	}
	return s, agentIdentity{}, nil
}

// checkScheduleRoot refuses a root instance of s, a session opened from a
// schedule, that does not run the schedule's definition: the source and name
// setup recorded, at whatever revision the broker loaded. A session opened
// without a grant has no recorded definition and refuses none.
func checkScheduleRoot(s *brokerSession, def DefinitionRef) error {
	if s.schedule == nil || !s.schedule.granted {
		return nil
	}
	if want := s.schedule.definition; def.Source != want.Source || def.Name != want.Name {
		return NewError(CodePermissionDenied, "", "the root of a schedule's session must run the schedule's definition")
	}
	return nil
}

var _ CredentialVerifier = (*Broker)(nil)

// VerifyCredential implements CredentialVerifier. After the credential's own checks (see
// credentialIssuer.verify), its subject must be a registered instance, and
// that instance must be registered to the request's session, and that session
// must be open, so closing a session ends its credentials' use at once rather
// than at their expiry. Only a credential issued since the instance moved to
// this session verifies, so reopening a session does not revive credentials
// issued before it closed. Per-instance subjects are what bind a credential to
// one session, with no session claim. It does not check which workload opened
// the session; the broker's per-operation checks do.
func (b *Broker) VerifyCredential(_ context.Context, req VerifyCredentialRequest) (VerifiedAgent, error) {
	if err := req.Validate(); err != nil {
		return VerifiedAgent{}, err
	}
	t := b.sessions
	cred, err := b.issuer.verify(req.Credential, t.now())
	if err != nil {
		return VerifiedAgent{}, err
	}
	t.mu.Lock()
	rec, registered := t.agents[cred.subject]
	bound := registered && rec.sessionID == req.SessionID
	var current bool
	var agentID string
	if bound {
		_, current = rec.credentials[credentialHash(req.Credential)]
		agentID = rec.agentID
	}
	// A missing session record counts as closed, with no closing reason.
	var closed Reason
	s, ok := t.byID[req.SessionID]
	if ok {
		t.expireLocked(s)
		closed = s.closed
	}
	open := current && ok && closed == ""
	t.mu.Unlock()
	switch {
	case !registered:
		return VerifiedAgent{}, deniedError("the credential's subject is not a registered agent")
	case !bound:
		return VerifiedAgent{}, deniedError("the agent is not registered to the broker session")
	case !current:
		return VerifiedAgent{}, deniedError("the credential was not issued since the agent moved to the broker session")
	case !open && closed != "":
		// The design reports a closed session by its closing reason, so the
		// caller opens a new session on the user's next request.
		return VerifiedAgent{}, ReasonError(closed, "the broker session is closed")
	case !open:
		return VerifiedAgent{}, deniedError("the broker session is closed")
	}
	return verifiedAgent(cred, agentID), nil
}

// verifiedAgent is the agent cred, a verified credential, identifies:
// the registered instance with ag_ identifier agentID, whose SPIFFE ID is
// cred's subject and becomes act.sub.
func verifiedAgent(cred verifiedCredential, agentID string) VerifiedAgent {
	return VerifiedAgent{
		Agent:     AgentRef{Subject: cred.subject},
		AgentID:   agentID,
		ActorID:   cred.subject,
		ExpiresAt: cred.expiresAt,
	}
}

// ActorIssuer is the act.iss naming the agents of trustDomain; changing it
// renames every agent.
func ActorIssuer(trustDomain string) string { return "spiffe://" + trustDomain }

// VerifyCredentialForOwner implements CredentialVerifier. After the
// credential's own checks, its subject must be a registered instance whose
// present session is open and owned by req.Owner, and the credential must
// have been issued since the instance moved to that session, so a credential
// from before a session closed does not verify once the instance registers
// into the session that replaces it. The owner compared is the session's
// Owner, which its registrations are checked against, not its verified
// owner: the broker's per-operation checks put the agent in the session whose
// refresh token AS-1 exchanges, and that session's verified owner equals its
// Owner. Every refusal after the credential's own checks has the same detail,
// so an error passed on whole tells AS-1 nothing about the session's state.
func (b *Broker) VerifyCredentialForOwner(_ context.Context, req VerifyCredentialForOwnerRequest) (VerifiedAgent, error) {
	if req.Credential.IsZero() || req.Owner.Validate() != nil {
		return VerifiedAgent{}, deniedError("the request has no credential or no valid owner")
	}
	t := b.sessions
	cred, err := b.issuer.verify(req.Credential, t.now())
	if err != nil {
		return VerifiedAgent{}, err
	}
	t.mu.Lock()
	rec, registered := t.agents[cred.subject]
	var current, open, owned bool
	var agentID string
	if registered {
		agentID = rec.agentID
		_, current = rec.credentials[credentialHash(req.Credential)]
		if s, ok := t.byID[rec.sessionID]; ok {
			t.expireLocked(s)
			open = s.closed == ""
			owned = s.Owner == req.Owner
		}
	}
	t.mu.Unlock()
	if !registered || !owned || !current || !open {
		return VerifiedAgent{}, deniedError("the credential is not current for an open broker session of the owner")
	}
	return verifiedAgent(cred, agentID), nil
}
