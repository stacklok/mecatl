package identitybroker

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"strings"
)

// sessionSchedule is what a broker session opened from a schedule keeps of
// the schedule: the facts its open recorded, which an open repeating it
// records again.
type sessionSchedule struct {
	consent ScheduleConsent
	// ceiling is the schedule's ceiling, as consent.Ceiling renders it.
	ceiling Ceiling
}

// openSchedule runs an open naming a schedule (credentials-and-lifecycle.md,
// "Scheduled-run session open"), for one of its runs or for its setup's own
// listing, after checkOpenLocked returned s, the host session's open
// session, which currentSessionLocked returns only when the same schedule
// opened it. Such a session is returned as it is. Otherwise the broker's
// checks run in the design's order, none calling AS-1 (scheduleGrant), a new
// session is paired, and the schedule's grant is exchanged at AS-1 for the
// session's refresh token, a child grant that issues only ID-JAGs and ends
// no later than the schedule's horizon. A run of a schedule that holds no
// stored grant opens with none, as a tokenless open does.
//
// It fills rec as open does and returns the session, with the refresh token
// to store once rec is accepted. The grant's owner is the schedule's
// recorded owner, and its user is verified by the schedule's grant record,
// not by this open. The caller holds t.mu, which the exchange releases.
//
// Shortcut: a child grant the broker discards, from a mismatched echo, a refused open, or an open whose record is not accepted, is not revoked at AS-1; removed by #2568 (refresh-token revocation).
func (b *Broker) openSchedule(ctx context.Context, workload Workload, s *brokerSession, req OpenSessionRequest, rec *SessionOpenRecord) (*brokerSession, *heldGrant, error) {
	t := b.sessions
	rec.Schedule = &ScheduleConsent{ScheduleID: req.ScheduleID, SetupID: req.SetupID}
	if s != nil {
		rec.Kind, *rec.Schedule = OpenScheduleAlreadyOpen, s.schedule.consent
		rec.setSessionUser(s)
		return s, nil, nil
	}
	key := scheduleKey{workload: workload, id: req.ScheduleID}
	st := b.schedules.load(key, t.now())
	g, err := t.scheduleGrant(st, req)
	if err != nil {
		return nil, nil, err
	}
	// A broker without AS-1 sets no schedule up, so it holds no grant and
	// its runs open without one, as its other opens do.
	if g != nil && b.as1 == nil {
		return nil, nil, NewError(CodeInternal, "", "the broker has no authorization server to exchange schedule grants at")
	}
	rec.Schedule.Owner = st.owner
	if g != nil {
		rec.Schedule.Definition, rec.Schedule.Horizon, rec.Schedule.GrantRecord = g.definition, g.horizon, g.record
		if req.SetupID == "" {
			rec.Schedule.Ceiling = g.ceiling.String()
		}
	}
	s = t.pairNewLocked(workload, req, rec)
	s.schedule = &sessionSchedule{consent: *rec.Schedule}
	if g == nil {
		rec.Kind = OpenScheduleNoGrant
		return s, nil, nil
	}
	s.schedule.ceiling = g.ceiling

	sent := ExchangeGrant{Type: ExchangeGrantType, IssuableTokenTypes: []string{TokenTypeIDJAG}}
	res, _, err := b.exchangeUnlocked(ctx, TokenExchange{SubjectToken: g.refreshToken, SubjectTokenType: TokenTypeRefreshToken, Grant: sent})
	// The schedule may have been deleted while AS-1 answered.
	ended := b.schedules.load(key, t.now()).ended
	switch {
	case errors.Is(err, ErrMalformedResponse):
		// AS-1 may have issued a child the broker cannot read: treat it as a
		// mismatched answer, as convert does.
		t.holdCloseLocked(s, ReasonSessionClosed, CloseMismatchedAnswer)
		return s, nil, NewError(CodeInternal, "", "the authorization server's answer could not be decoded")
	case err != nil:
		return s, nil, scheduleExchangeError(err, ended)
	case s.closed != "":
		return s, nil, ReasonError(s.closed, "the broker session closed during the open")
	case !echoMatches(res, sent, t.now()) || res.Grants[0].ExpiresAt.After(g.horizon):
		t.holdCloseLocked(s, ReasonSessionClosed, CloseMismatchedAnswer)
		return s, nil, NewError(CodeInternal, "", "the authorization server's answer does not match the requested grant")
	case ended != "":
		return s, nil, ReasonError(ended, "the schedule ended during the open")
	}
	rec.Kind, rec.HardExpiry = OpenSchedule, res.Grants[0].ExpiresAt
	user := g.user
	rec.User, rec.UserRecord = &user, g.record
	return s, &heldGrant{
		refreshToken: res.RefreshToken, expiresAt: res.Grants[0].ExpiresAt, sourceJTI: g.sourceJTI,
		owner: st.owner, user: verifiedUser{User: g.user, record: g.record},
	}, nil
}

// scheduleGrant runs the broker's checks on an open naming the schedule in
// st, in the design's order, and returns the grant to exchange: the owner
// mecak8s reports is the schedule's recorded owner (ReasonOwnerMismatch);
// the schedule has not ended (its reason, ReasonScheduleEnded after a
// deletion); for a run, the stored grant, nil when the schedule holds none,
// or, for a setup's session, the pending setup req.SetupID; and its horizon,
// counted one clock skew early as a session's hard expiry is, has not passed
// (ReasonOwnerActionRequired: the owner renews it). A pending setup is never
// used for a run.
func (t *sessionTable) scheduleGrant(st scheduleState, req OpenSessionRequest) (*scheduleGrant, error) {
	if st.owner != (Owner{}) && st.owner != req.Owner {
		return nil, ReasonError(ReasonOwnerMismatch, "the reported owner is not the schedule's owner")
	}
	if st.ended != "" {
		return nil, ReasonError(st.ended, "the schedule ended")
	}
	var g *scheduleGrant
	switch {
	case req.SetupID == "" && st.grant == nil:
		return nil, nil
	case req.SetupID == "":
		g = st.grant
	case st.pending == nil || st.pending.id != req.SetupID:
		return nil, NewError(CodeFailedPrecondition, "", "the schedule has no pending setup with this ID")
	default:
		g = &st.pending.grant
	}
	if !t.now().Add(t.skew).Before(g.horizon) {
		return nil, ReasonError(ReasonOwnerActionRequired, "the schedule's grant has reached its horizon; its owner must renew it")
	}
	return g, nil
}

// scheduleExchangeError maps a failed exchange of a schedule's grant as the
// design's failures table for a scheduled run's open says: a revoked grant
// fails with ended, the reason the broker recorded when the schedule ended,
// or, as the broker recorded none, ReasonOwnerActionRequired, since only
// setting the schedule up again gives it a grant; a grant AS-1 no longer
// accepts, as past its horizon, with ReasonOwnerActionRequired; anything
// else as exchangeError maps it, not_issuable as CodeInternal.
func scheduleExchangeError(err error, ended Reason) error {
	var r *ServerRefusal
	switch {
	case revoked(err) && ended != "":
		return ReasonError(ended, "the schedule ended")
	case revoked(err):
		return ReasonError(ReasonOwnerActionRequired, "the authorization server revoked the schedule's grant; its owner must set the schedule up again")
	case errors.As(err, &r) && !r.transient() && r.Reason == "grant_invalid":
		return ReasonError(ReasonOwnerActionRequired, "the authorization server no longer accepts the schedule's grant; its owner must renew it")
	}
	return exchangeError(err, "schedule's session open")
}

// setupHost returns a new host session ID and incarnation for a setup's
// listing session, which belongs to no host session: unguessable, so no
// other open names them, and in the forms registration checks.
func setupHost() (host, incarnation string) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	// 128 bits make 26 base32 characters whose last two bits are zero, the
	// form isIncarnation accepts.
	incarnation = "inc_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
	return "setup_" + strings.ToLower(rand.Text()), incarnation
}
