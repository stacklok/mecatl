package identitybroker

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"
	"time"
)

// sessionSchedule is what a broker session opened from a schedule keeps of
// the schedule, besides Session.ScheduleID and SetupID: the facts its open
// recorded, which an open repeating it records again (consent), and which
// its registrations are held to.
type sessionSchedule struct {
	// owner is the schedule's recorded owner when the session opened; zero
	// when the broker held nothing for the schedule.
	owner Owner
	// granted reports that the session was opened from a grant: the
	// schedule's stored one for a run, or the pending setup's. The facts
	// below are that grant's, zero for a run opened without one.
	granted bool
	// definition is the definition the schedule runs, as setup named it.
	definition DefinitionRef
	// digest is the schedule's digest the run opened with; zero for a
	// setup's session.
	digest ScheduleDigest
	// ceiling is the schedule's ceiling, and tools its tool list; zero for a
	// setup's session, whose schedule has neither yet.
	ceiling Ceiling
	tools   ToolList
	// horizon is when the schedule's grant ends.
	horizon time.Time
	// grantRecord is the AuditID of the schedule's setup or renewal record
	// that stored the grant; empty for a setup's session.
	grantRecord string
	// sourceJTI is the jti of the access token the grant was converted from.
	sourceJTI string
}

// runCeiling returns the ceiling that bounds every instance in s, the
// schedule's, and reports whether s is a run's session opened from a
// schedule's stored grant, the only kind it bounds.
func (s *brokerSession) runCeiling() (Ceiling, bool) {
	sc := s.schedule
	if sc == nil || s.SetupID != "" || !sc.granted {
		return Ceiling{}, false
	}
	return sc.ceiling, true
}

// boundByRun returns c, an instance's effective ceiling, narrowed to the
// schedule's ceiling when s is a run's session (runCeiling).
func (s *brokerSession) boundByRun(c Ceiling) Ceiling {
	if schedule, ok := s.runCeiling(); ok {
		return c.Intersect(schedule)
	}
	return c
}

// checkRunTool refuses a tools/call of tool, by its name on server, in s, a
// run's session opened from a schedule's stored grant, when the schedule's
// tool list does not list it (ReasonDenied), whichever instance calls it.
// Listings, and calls in any other session, pass.
func (s *brokerSession) checkRunTool(method, server, tool string) error {
	if _, ok := s.runCeiling(); !ok || method != MethodToolsCall || s.schedule.tools.Allows(server, tool) {
		return nil
	}
	return deniedError("the schedule's tool list does not include the tool")
}

// scheduleConsent returns what s's open records of the schedule s was opened
// from.
func (s *brokerSession) scheduleConsent() *ScheduleConsent {
	sc := s.schedule
	c := &ScheduleConsent{
		ScheduleID: s.ScheduleID, SetupID: s.SetupID, Owner: sc.owner,
		Definition: sc.definition, Horizon: sc.horizon, GrantRecord: sc.grantRecord, SourceJTI: sc.sourceJTI,
	}
	if ceiling, ok := s.runCeiling(); ok {
		c.Ceiling, c.Tools = ceiling.String(), sc.tools.String()
	}
	return c
}

// openSchedule runs an open naming a schedule (credentials-and-lifecycle.md,
// "Scheduled-run session open"), for one of its runs or for its setup's own
// listing, after checkOpenLocked returned s, the host session's open
// session, which currentSessionLocked returns only when the same schedule
// opened it. Such a session is returned as it is, unless it is a run's opened
// from a grant and req carries another digest than it opened with
// (ReasonSetupRequired). Otherwise the broker's
// checks run in the design's order, none calling AS-1 (scheduleGrant), a new
// session is paired, and the schedule's grant is exchanged at AS-1 for the
// session's refresh token, a child grant that issues only ID-JAGs and ends
// no later than the schedule's horizon and, for a setup's session, than the
// setup would lapse; a schedule deleted, a run's schedule revoked, or a setup
// ended during the exchange refuses the open, discarding the child.
// A run of a schedule that holds no stored grant opens with none, as a
// tokenless open does. A setup's opens all name the same host session
// (setupHost), so a repeated one returns its session.
//
// It fills rec as open does and returns the session, with the refresh token
// to store once rec is accepted. The grant's owner is the schedule's
// recorded owner, and its user is verified by the schedule's grant record,
// not by this open. The caller holds t.mu, which the exchange releases.
//
// Shortcut: a child grant the broker discards, from a mismatched echo, a refused open, or an open whose record is not accepted, is not revoked at AS-1; removed by #2568 (refresh-token revocation).
func (b *Broker) openSchedule(ctx context.Context, workload Workload, s *brokerSession, req OpenSessionRequest, rec *SessionOpenRecord) (*brokerSession, *heldGrant, error) {
	t := b.sessions
	// Every outcome records what started the run.
	defer func() {
		if rec.Schedule != nil {
			rec.Schedule.Trigger = req.Trigger
		}
	}()
	rec.Schedule = &ScheduleConsent{ScheduleID: req.ScheduleID, SetupID: req.SetupID}
	if s != nil {
		// A run repeating its open after the schedule changed would run the
		// changed schedule on the grant set up for the old one.
		if sc := s.schedule; sc.granted && s.SetupID == "" && sc.digest != req.Digest {
			rec.Schedule.Owner, rec.Schedule.GrantRecord = sc.owner, sc.grantRecord
			return s, nil, scheduleEndError(ReasonSetupRequired, ScheduleEndChanged, "the schedule changed since the run's session opened; its owner must set it up again")
		}
		rec.Kind, rec.Schedule = OpenScheduleAlreadyOpen, s.scheduleConsent()
		rec.setSessionUser(s)
		return s, nil, nil
	}
	key := scheduleKey{workload: workload, id: req.ScheduleID}
	st := b.schedules.load(key, t.now())
	g, err := t.scheduleGrant(st, req)
	if err != nil {
		// A horizon this check finds past is recorded before the refusal it
		// causes, even when it passed since open swept.
		b.recordExpiredLocked()
		// The owner's stored grant refused, as its horizon passed or the
		// schedule changed since setup.
		if req.SetupID == "" && st.grant != nil && st.owner == req.Owner {
			rec.Schedule.Owner, rec.Schedule.GrantRecord = st.owner, st.grant.record
		}
		return nil, nil, err
	}
	// A broker without AS-1 sets no schedule up, so it holds no grant and
	// its runs open without one, as its other opens do.
	if g != nil && b.as1 == nil {
		return nil, nil, NewError(CodeInternal, "", "the broker has no authorization server to exchange schedule grants at")
	}
	s = t.pairNewLocked(workload, req, rec)
	s.schedule = &sessionSchedule{owner: st.owner}
	if g == nil {
		rec.Kind, rec.Schedule = OpenScheduleNoGrant, s.scheduleConsent()
		return s, nil, nil
	}
	*s.schedule = sessionSchedule{
		owner: st.owner, granted: true, definition: g.definition, horizon: g.horizon, grantRecord: g.record, sourceJTI: g.sourceJTI,
	}
	// Shortcut: a run longer than AS-1's ID-JAG grant maximum loses gateway access partway through; removed by #2568.
	sent := ExchangeGrant{Type: ExchangeGrantType, IssuableTokenTypes: []string{TokenTypeIDJAG}}
	if req.SetupID == "" {
		s.schedule.ceiling, s.schedule.tools, s.schedule.digest = g.ceiling, g.tools, g.digest
		tools := g.tools
		s.Tools = &tools
	} else {
		// A setup's session ends no later than the setup would lapse.
		sent.ExpiresAt = st.pending.expiresAt
	}
	rec.Schedule = s.scheduleConsent()

	res, _, err := b.exchangeUnlocked(ctx, TokenExchange{SubjectToken: g.refreshToken, SubjectTokenType: TokenTypeRefreshToken, Grant: sent})
	// The schedule may have been deleted or revoked, or the setup ended,
	// while AS-1 answered.
	after := b.schedules.load(key, t.now())
	switch {
	case errors.Is(err, ErrMalformedResponse):
		// AS-1 may have issued a child the broker cannot read: treat it as a
		// mismatched answer, as convert does.
		t.holdCloseLocked(s, ReasonSessionClosed, CloseMismatchedAnswer)
		return s, nil, NewError(CodeInternal, "", "the authorization server's answer could not be decoded")
	case err != nil:
		b.recordExpiredLocked()
		return s, nil, scheduleExchangeError(err, after, req, t.pastHorizon(g))
	case s.closed != "":
		return s, nil, ReasonError(s.closed, "the broker session closed during the open")
	case !echoMatches(res, sent, t.now()) || res.Grants[0].ExpiresAt.After(g.horizon):
		t.holdCloseLocked(s, ReasonSessionClosed, CloseMismatchedAnswer)
		return s, nil, NewError(CodeInternal, "", "the authorization server's answer does not match the requested grant")
	}
	if err := changedDuringOpen(after, req); err != nil {
		return s, nil, err
	}
	rec.Kind, rec.HardExpiry = OpenSchedule, res.Grants[0].ExpiresAt
	user := g.user
	rec.User, rec.UserRecord = &user, g.record
	return s, &heldGrant{
		refreshToken: res.RefreshToken, expiresAt: res.Grants[0].ExpiresAt, sourceJTI: g.sourceJTI,
		owner: st.owner, user: verifiedUser{User: g.user, record: g.record},
	}, nil
}

// changedDuringOpen refuses an open naming the schedule in after, its state
// once AS-1 answered, when the schedule ended, a run's schedule was revoked,
// or the setup the open names is no longer pending.
func changedDuringOpen(after scheduleState, req OpenSessionRequest) error {
	switch {
	case after.ended != "":
		return scheduleEndError(after.ended, endedCause(after.ended), "the schedule ended during the open")
	case req.SetupID == "" && after.revoked:
		return scheduleRevokedError()
	case req.SetupID != "" && (after.pending == nil || after.pending.id != req.SetupID):
		return NewError(CodeFailedPrecondition, "", "the setup was completed, cancelled, replaced, or lapsed during the open")
	}
	return nil
}

// scheduleGrant runs the broker's checks on an open naming the schedule in
// st, in the design's order, and returns the grant to exchange: the owner
// mecak8s reports is the schedule's recorded owner (ReasonOwnerMismatch for
// a run; ReasonSessionOwned for a setup's session, as for a setup of a
// schedule recorded for another owner); the schedule has not ended (its
// reason, ReasonScheduleEnded after a deletion); for a run, the schedule was
// not revoked (ReasonSetupRequired: its owner sets it up again), and the
// stored grant, nil when the schedule holds none, or, for a setup's session, the
// pending setup req.SetupID; for a run, req.Digest is the digest stored with
// the grant (ReasonSetupRequired: the schedule changed since setup); and the
// grant's horizon has not passed (pastHorizon; ReasonSetupRequired: the owner
// renews it). A pending setup is never used for a run.
func (t *sessionTable) scheduleGrant(st scheduleState, req OpenSessionRequest) (*scheduleGrant, error) {
	switch {
	case st.owner == (Owner{}) || st.owner == req.Owner:
	case req.SetupID != "":
		return nil, ReasonError(ReasonSessionOwned, "the schedule belongs to another owner")
	default:
		return nil, ReasonError(ReasonOwnerMismatch, "the reported owner is not the schedule's owner")
	}
	if st.ended != "" {
		return nil, scheduleEndError(st.ended, endedCause(st.ended), "the schedule ended")
	}
	var g *scheduleGrant
	switch {
	case req.SetupID == "" && st.revoked:
		return nil, scheduleRevokedError()
	case req.SetupID == "" && st.grant == nil:
		return nil, nil
	case req.SetupID == "" && st.grant.digest != req.Digest:
		return nil, scheduleEndError(ReasonSetupRequired, ScheduleEndChanged, "the schedule changed since setup; its owner must set it up again")
	case req.SetupID == "":
		g = st.grant
	case st.pending == nil || st.pending.id != req.SetupID:
		return nil, NewError(CodeFailedPrecondition, "", "the schedule has no pending setup with this ID")
	default:
		g = &st.pending.grant
	}
	if t.pastHorizon(g) {
		return nil, scheduleEndError(ReasonSetupRequired, ScheduleEndHorizonReached, "the schedule's grant has reached its horizon; its owner must renew it")
	}
	return g, nil
}

// scheduleRevokedError refuses a run of a schedule revoked without a
// deletion and not set up again since.
func scheduleRevokedError() error {
	return scheduleEndError(ReasonSetupRequired, ScheduleEndOwnerRevoked, "the schedule's grants were revoked; its owner must set it up again")
}

// pastHorizon reports whether g's horizon has passed, counted one clock skew
// early as a session's hard expiry is.
func (t *sessionTable) pastHorizon(g *scheduleGrant) bool {
	return !t.now().Add(t.skew).Before(g.horizon)
}

// scheduleExchangeError maps a failed exchange of a schedule's grant as the
// design's failures table for a scheduled run's open says, with after the
// schedule's state once AS-1 answered: a revoked grant fails with the reason
// the broker recorded when the schedule ended, or, for a run's schedule the
// broker revoked meanwhile, as the owner's revocation, or else, as the
// broker recorded no reason, as AS-1's, each ReasonSetupRequired, since
// only setting the schedule up again gives it a grant; a grant AS-1 no longer accepts once
// its horizon has passed (pastHorizon) with ReasonSetupRequired; anything
// else as exchangeError maps it, grant_invalid before the horizon and
// not_issuable as CodeInternal.
func scheduleExchangeError(err error, after scheduleState, req OpenSessionRequest, pastHorizon bool) error {
	var r *ServerRefusal
	switch {
	case revoked(err) && after.ended != "":
		return scheduleEndError(after.ended, endedCause(after.ended), "the schedule ended")
	case revoked(err) && req.SetupID == "" && after.revoked:
		return scheduleRevokedError()
	case revoked(err):
		return scheduleEndError(ReasonSetupRequired, ScheduleEndAS1Revoked, "the authorization server revoked the schedule's grant; its owner must set the schedule up again")
	case pastHorizon && errors.As(err, &r) && !r.transient() && r.Reason == "grant_invalid":
		return scheduleEndError(ReasonSetupRequired, ScheduleEndHorizonReached, "the authorization server no longer accepts the schedule's grant; its owner must renew it")
	}
	return exchangeError(err, "schedule's session open")
}

// setupHost returns the host session ID and incarnation of setup setupID's
// listing session, which belongs to no host session. They are derived from
// the setup ID, so every open of the setup finds its one session, and a
// change ending the setup closes it (closeSetupSession); as unguessable as
// the setup ID, so no other open names them; and in the forms registration
// checks.
func setupHost(setupID string) (host, incarnation string) {
	sum := sha256.Sum256([]byte(setupID))
	// 128 bits make 26 base32 characters whose last two bits are zero, the
	// form the contract accepts as an incarnation.
	enc := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]))
	return "setup_" + enc, "inc_" + enc
}

// scheduleEndError returns ReasonError(reason, detail) marked with cause, the
// end of a schedule's authority that refused a run.
func scheduleEndError(reason Reason, cause ScheduleEndCause, detail string) *Error {
	e := ReasonError(reason, detail)
	e.ScheduleEnd = cause
	return e
}
