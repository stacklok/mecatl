package identitybroker

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"
)

// BeginScheduleSetup implements Core. It runs session open's broker check 1
// against req.Owner, refuses a schedule recorded for another owner and an
// ended one, and refuses a definition the broker did not load, all without
// calling AS-1, so the token is not spent; it then converts the token at AS-1
// as session open does, for a grant that issues only refresh tokens and
// expires at req.Horizon or AS-1's cap, and checks the echo the same way.
// Its result is held as the schedule's pending setup, which replaces an
// earlier one, closing that one's listing session, and leaves a stored grant
// in use; a schedule revoked while AS-1 converted the token, as when it
// changed, is refused with CodeFailedPrecondition.
//
// A refusal is recorded, not waited for; a begun setup is recorded when it
// completes.
//
// Shortcut: a schedule grant the broker discards, from a mismatched echo, a setup that is replaced or cancelled, or one that lapses, is not revoked at AS-1; removed by #2568 (refresh-token revocation).
func (b *Broker) BeginScheduleSetup(ctx context.Context, workload Workload, req BeginScheduleSetupRequest) (ScheduleSetup, error) {
	if err := checkCall(workload, req); err != nil {
		return ScheduleSetup{}, b.refuseInvalid(&ScheduleSetupRecord{RecordHeader: b.newHeader(TypeScheduleSetup), Workload: workload}, err)
	}
	setup, err := b.beginScheduleSetup(ctx, workload, req)
	if err != nil {
		rec := &ScheduleSetupRecord{
			RecordHeader: b.newHeader(TypeScheduleSetup), Workload: workload,
			ScheduleID: req.ScheduleID, ReportedOwner: req.Owner, Definition: req.Definition,
		}
		if claims, ok := readAccessToken(req.AccessToken); ok {
			rec.SourceJTI = claims.jti
		}
		b.refuseSetup(rec, err)
	}
	return setup, err
}

// refuseSetup records rec as a setup's refusal with err, not waiting for it.
func (b *Broker) refuseSetup(rec *ScheduleSetupRecord, err error) {
	rec.refused(err)
	b.recordAnyway(rec)
}

// beginScheduleSetup is BeginScheduleSetup of a checked request.
func (b *Broker) beginScheduleSetup(ctx context.Context, workload Workload, req BeginScheduleSetupRequest) (ScheduleSetup, error) {
	if b.as1 == nil {
		return ScheduleSetup{}, NewError(CodeInternal, "", "the broker has no authorization server to set schedules up at")
	}
	t := b.sessions
	key := scheduleKey{workload: workload, id: req.ScheduleID}
	if !t.now().Before(req.Horizon) {
		return ScheduleSetup{}, invalid("the horizon must be in the future")
	}
	// Session open's check 1: the token's company identity is the owner
	// the caller reports.
	claims, ok := readAccessToken(req.AccessToken)
	if !ok {
		return ScheduleSetup{}, ReasonError(ReasonSubjectInvalid, "the access token has no iss_sub sub_id")
	}
	if claims.owner != req.Owner {
		return ScheduleSetup{}, ReasonError(ReasonOwnerMismatch, "the access token's sub_id is not the reported owner")
	}
	loaded := b.schedules.load(key, t.now())
	if err := checkScheduleOwner(loaded, req.Owner); err != nil {
		return ScheduleSetup{}, err
	}
	if _, ok := b.definitions[req.Definition]; !ok {
		return ScheduleSetup{}, NewError(CodePermissionDenied, "", "the definition is not one the broker loaded")
	}
	// A token AS-1 may already have converted, for any session or schedule,
	// is never presented again (see convert).
	t.mu.Lock()
	used := t.wasConvertedLocked(claims.jti)
	t.mu.Unlock()
	if used {
		return ScheduleSetup{}, ReasonError(ReasonTokenUsed, "the access token was already converted; refresh it and set the schedule up again")
	}

	sent := ExchangeGrant{Type: ExchangeGrantType, IssuableTokenTypes: []string{TokenTypeRefreshToken}, ExpiresAt: req.Horizon}
	res, resent, err := b.exchange(ctx, TokenExchange{SubjectToken: req.AccessToken, Grant: sent})
	if mayHaveConverted(err, resent) {
		t.mu.Lock()
		t.recordConvertedLocked(claims)
		t.mu.Unlock()
	}
	switch {
	case errors.Is(err, ErrMalformedResponse):
		return ScheduleSetup{}, NewError(CodeInternal, "", "the authorization server's answer could not be decoded")
	case err != nil:
		return ScheduleSetup{}, exchangeError(err, "schedule setup")
	case !echoMatches(res, sent, t.now()):
		return ScheduleSetup{}, NewError(CodeInternal, "", "the authorization server's answer does not match the requested grant")
	}

	now := t.now()
	pending := &pendingSetup{
		id: newSetupID(),
		grant: scheduleGrant{
			refreshToken: res.RefreshToken, horizon: res.Grants[0].ExpiresAt, sourceJTI: claims.jti,
			user:       User{Owner: claims.owner, Issuer: claims.iss, Subject: claims.sub, ClientID: claims.clientID},
			definition: req.Definition,
		},
		expiresAt: now.Add(pendingSetupLifetime),
	}
	var renewal bool
	var replaced string
	err = b.schedules.update(key, now, func(s *scheduleState) error {
		// The schedule may have been deleted, or set up for another owner,
		// while AS-1 converted the token.
		if err := checkScheduleOwner(*s, req.Owner); err != nil {
			return err
		}
		// Or changed: the owner set it up for what it was before.
		if s.revocations != loaded.revocations {
			return NewError(CodeFailedPrecondition, "", "the schedule changed during the setup; set it up again")
		}
		if s.pending != nil {
			replaced = s.pending.id
		}
		s.owner, s.pending, renewal = req.Owner, pending, s.grant != nil
		return nil
	})
	if err != nil {
		return ScheduleSetup{}, err
	}
	if replaced != "" {
		b.closeSetupSession(workload, replaced)
	}
	return pendingView(req.ScheduleID, pending, renewal), nil
}

// checkScheduleOwner refuses a setup by owner of the schedule in s: one
// recorded for another owner with ReasonSessionOwned, and an ended one with
// its reason.
func checkScheduleOwner(s scheduleState, owner Owner) error {
	if s.owner != (Owner{}) && s.owner != owner {
		return ReasonError(ReasonSessionOwned, "the schedule belongs to another owner")
	}
	if s.ended != "" {
		return ReasonError(s.ended, "the schedule ended")
	}
	return nil
}

// CompleteScheduleSetup implements Core. It refuses, without changing the
// schedule, an owner other than the schedule's recorded one
// (ReasonSessionOwned), an ended schedule (its reason), and a setup that is
// not pending; then it narrows the definition's ceiling to the servers that
// listed real tools and records the setup, or a renewal when the schedule
// holds a stored grant, waiting for the record to be accepted before storing
// anything (audit.md, "Delivery protection and reconciliation").
//
// A record not accepted drops the pending setup, whose grant converted the
// owner's access token, and leaves a stored grant in use; it fails with
// CodeUnauthenticated and ReasonRecordNotAccepted, as a session open that
// converted its token does, so the client refreshes the token before setting
// up again. A setup replaced, cancelled, or ended while its record was sent
// is refused too, superseding the record. Otherwise the pending grant becomes
// the schedule's stored grant, replacing any earlier one: runs already open
// keep their own refresh tokens, and new runs use the new grant. The grant
// a renewal replaces is not revoked, as that would stop the runs it started
// (credentials-and-lifecycle.md, "Scheduled-run session open"); it runs out
// at its horizon. Once the record is sent, the setup's listing session is
// closed, whether or not the grant is stored.
//
// Shortcut: a schedule grant the broker discards because its setup record was not accepted is not revoked at AS-1; removed by #2568 (refresh-token revocation).
func (b *Broker) CompleteScheduleSetup(ctx context.Context, workload Workload, req CompleteScheduleSetupRequest) (CompletedScheduleSetup, error) {
	if err := checkCall(workload, req); err != nil {
		return CompletedScheduleSetup{}, b.refuseInvalid(&ScheduleSetupRecord{RecordHeader: b.newHeader(TypeScheduleSetup), Workload: workload}, err)
	}
	key := scheduleKey{workload: workload, id: req.ScheduleID}
	rec := &ScheduleSetupRecord{
		RecordHeader: b.newHeader(TypeScheduleSetup), Workload: workload,
		ScheduleID: req.ScheduleID, SetupID: req.SetupID, ReportedOwner: req.Owner,
	}
	refuse := func(err error) (CompletedScheduleSetup, error) {
		rec.User, rec.Renewal, rec.ReplacedRecord, rec.Ceiling, rec.LeftOut, rec.Horizon = nil, false, "", "", nil, time.Time{}
		b.refuseSetup(rec, err)
		return CompletedScheduleSetup{}, err
	}
	st := b.schedules.load(key, b.sessions.now())
	if err := checkScheduleOwner(st, req.Owner); err != nil {
		return refuse(err)
	}
	p := st.pending
	if p == nil || p.id != req.SetupID {
		return refuse(NewError(CodeFailedPrecondition, "", "the schedule has no pending setup with this ID"))
	}
	g := p.grant
	rec.Definition, rec.SourceJTI = g.definition, g.sourceJTI
	def, ok := b.definitions[g.definition]
	if !ok {
		return refuse(NewError(CodePermissionDenied, "", "the definition is not one the broker loaded"))
	}
	listed := make([]CeilingServer, len(req.ListedServers))
	for i, server := range req.ListedServers {
		listed[i] = CeilingServer{Server: server}
	}
	g.ceiling = def.Ceiling.intersect(NewCeiling(listed...))
	g.record = rec.AuditID
	var leftOut []string
	for _, s := range def.Ceiling.Servers() {
		if !g.ceiling.allowsServer(s.Server) {
			leftOut = append(leftOut, s.Server)
		}
	}
	user := g.user
	rec.User, rec.Ceiling, rec.LeftOut, rec.Horizon = &user, g.ceiling.String(), leftOut, g.horizon
	if st.grant != nil {
		rec.Renewal, rec.ReplacedRecord = true, st.grant.record
	}
	rec.Outcome = OutcomeSuccess

	// Whatever the outcome, the setup ends here, and so does its listing
	// session.
	defer b.closeSetupSession(workload, req.SetupID)
	if err := b.record(ctx, rec); err != nil {
		// Nothing is stored, and the pending grant, which spent the owner's
		// token, is dropped; a stored grant stays in use. The sink may have
		// kept the record without confirming it, so the refusal names it.
		_ = b.schedules.update(key, b.sessions.now(), func(s *scheduleState) error {
			if s.pending != nil && s.pending.id == p.id {
				s.pending = nil
			}
			return nil
		})
		rec.RecordHeader = rec.supersede()
		return refuse(NewError(CodeUnauthenticated, ReasonRecordNotAccepted, "the schedule setup could not be recorded; refresh the access token and set the schedule up again"))
	}
	err := b.schedules.update(key, b.sessions.now(), func(s *scheduleState) error {
		// The setup may have been replaced, cancelled, or ended while its
		// record was sent.
		if s.ended != "" {
			return ReasonError(s.ended, "the schedule ended during the setup")
		}
		if s.pending == nil || s.pending.id != p.id {
			return NewError(CodeFailedPrecondition, "", "the setup was replaced, cancelled, or lapsed during its completion")
		}
		s.grant, s.pending = &g, nil
		return nil
	})
	if err != nil {
		rec.RecordHeader = rec.supersede()
		return refuse(err)
	}
	return CompletedScheduleSetup{
		ScheduleID:        req.ScheduleID,
		ScheduleGrantView: ScheduleGrantView{Definition: g.definition, Ceiling: g.ceiling, Horizon: g.horizon, Record: g.record},
		LeftOut:           leftOut, Renewal: rec.Renewal,
	}, nil
}

// CancelScheduleSetup implements Core: it drops the schedule's pending setup
// when it is req.SetupID, closing its listing session, and leaves the
// schedule as it is otherwise, its
// stored grant included. Cancelling a setup that is not pending succeeds.
func (b *Broker) CancelScheduleSetup(_ context.Context, workload Workload, req CancelScheduleSetupRequest) error {
	if err := checkCall(workload, req); err != nil {
		return err
	}
	var cancelled bool
	err := b.schedules.update(scheduleKey{workload: workload, id: req.ScheduleID}, b.sessions.now(), func(s *scheduleState) error {
		if s.pending != nil && s.pending.id == req.SetupID {
			s.pending, cancelled = nil, true
		}
		return nil
	})
	if cancelled {
		b.closeSetupSession(workload, req.SetupID)
	}
	return err
}

// RevokeSchedule implements Core: it drops the schedule's stored grant and
// pending setup, closing the pending setup's listing session, and, for a
// deleted schedule, marks it ended. A setup begun before the revocation is
// refused when it would store its grant. Runs already open keep the refresh
// tokens they hold. Revoking a schedule the broker holds nothing for
// succeeds, and a deletion marks it ended all the same.
// The revocation is recorded and, as a close, takes effect whether or not
// its record is accepted.
//
// Shortcut: deleting or revoking a schedule drops its grants at the broker but does not revoke them at AS-1, and signing out everywhere does not end them; removed by #2568.
func (b *Broker) RevokeSchedule(_ context.Context, workload Workload, req RevokeScheduleRequest) error {
	if err := checkCall(workload, req); err != nil {
		return err
	}
	now := b.sessions.now()
	rec := &ScheduleRevokedRecord{
		RecordHeader: RecordHeader{AuditID: newAuditID(), Type: TypeScheduleRevoked, At: now, Outcome: OutcomeSuccess},
		Workload:     workload, ScheduleID: req.ScheduleID, Deleted: req.Deleted,
	}
	err := b.schedules.update(scheduleKey{workload: workload, id: req.ScheduleID}, now, func(s *scheduleState) error {
		rec.Owner = s.owner
		if g := s.grant; g != nil {
			rec.GrantRecord, rec.User = g.record, g.user
		}
		if s.pending != nil {
			rec.PendingSetup = s.pending.id
		}
		s.grant, s.pending = nil, nil
		s.revocations, s.revokedAt = s.revocations+1, now
		if req.Deleted && s.ended == "" {
			s.ended, s.endedAt = ReasonScheduleEnded, now
		}
		if s.ended == "" {
			// A schedule holding no grant has no recorded owner.
			s.owner = Owner{}
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.recordAnyway(rec)
	if rec.PendingSetup != "" {
		b.closeSetupSession(workload, rec.PendingSetup)
	}
	return nil
}

// closeSetupSession closes the listing session of workload's setup setupID,
// and the one an open of it is creating, as a close of its host session
// does: its refresh token, a child of the setup's grant, is dropped once the
// setup is completed, cancelled, replaced, or revoked. Opens of it are then
// refused. A setup that lapses closes its session at its next call
// (checkSetupCallLocked).
func (b *Broker) closeSetupSession(workload Workload, setupID string) {
	host, incarnation := setupHost(setupID)
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeHostLocked(hostIncarnation{workload: workload, host: host, incarnation: incarnation}, ReasonSessionClosed)
}

// FindSchedule implements Core.
func (b *Broker) FindSchedule(_ context.Context, workload Workload, req FindScheduleRequest) (ScheduleStatus, error) {
	if err := checkCall(workload, req); err != nil {
		return ScheduleStatus{}, err
	}
	s := b.schedules.load(scheduleKey{workload: workload, id: req.ScheduleID}, b.sessions.now())
	status := ScheduleStatus{ScheduleID: req.ScheduleID, Owner: s.owner, Ended: s.ended}
	if g := s.grant; g != nil {
		status.Grant = &ScheduleGrantView{Definition: g.definition, Ceiling: g.ceiling, Horizon: g.horizon, Record: g.record}
	}
	if s.pending != nil {
		view := pendingView(req.ScheduleID, s.pending, s.grant != nil)
		status.Pending = &view
	}
	return status, nil
}

// pendingView returns p, a pending setup of schedule id, as callers see it.
func pendingView(id string, p *pendingSetup, renewal bool) ScheduleSetup {
	return ScheduleSetup{
		ScheduleID: id, SetupID: p.id, Definition: p.grant.definition,
		Horizon: p.grant.horizon, ExpiresAt: p.expiresAt, Renewal: renewal,
	}
}

// newSetupID returns a random setup ID in the form of the broker's other
// identifiers.
func newSetupID() string {
	return "su_" + strings.ToLower(rand.Text())
}
