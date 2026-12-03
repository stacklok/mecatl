package server

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// Scheduled-run session open (credentials-and-lifecycle.md, "Scheduled-run
// session open"): each run of a schedule, timer or manual, opens its broker
// session from the schedule's grant, naming the schedule and its digest as
// the run fires it, and closes it when the run ends (EndScheduledRun). The
// broker checks that the run's owner, the schedule's captured owner, is the
// owner recorded with the grant, checks the digest, and exchanges the grant;
// a schedule it holds no grant for opens without one, and its run's gateway
// calls fail with no_grant. A schedule the store records as set up whose
// grant the broker no longer holds, as after a restart, does not run: mecak8s
// refuses it as needing owner action, the design's setup_required, rather
// than run it without its gateway tools.

// ScheduledRun is a scheduled fire's run on the Service, from
// BeginScheduledRun until End, which stops tracking it; EndScheduledRun,
// which the fire calls before End, closes its broker session. Its methods
// are safe for concurrent use.
type ScheduledRun struct {
	svc *Service
	id  session.SessionID
	// tracked reports that the run is in the Service's registry: the
	// Service has an identity broker.
	tracked bool
	// scheduleID is the schedule's broker ID, digest its digest as the run
	// fires it, under the version its setup recorded, and trigger what
	// started the run.
	scheduleID string
	digest     identitybroker.ScheduleDigest
	trigger    identitybroker.ScheduleTrigger
	// setUp reports that the schedule store records the schedule as set up,
	// or its grant revoked, so a broker that holds no grant for it lost it.
	setUp bool

	mu sync.Mutex
	// authority is what the fire record reports (Authority).
	authority port.FireAuthority
}

// BeginScheduledRun starts tracking the run of sched that a fire is about to
// create under session id, so every open of the session's broker session
// opens it from sched's grant. sched is the schedule as the fire claimed it,
// under its physical store name, and the run must run what it says: the
// digest covers it. manual reports a run started by hand rather than by the
// schedule's timer. Without an identity broker it tracks nothing. The
// caller ends the run with End once the fire returns, after
// EndScheduledRun. On an error it returns a run that is not tracked and
// reports the fire's authority: a schedule set up under a digest version
// this server does not compute fails with ErrScheduleNeedsOwnerAction.
func (s *Service) BeginScheduledRun(id session.SessionID, sched port.Schedule, manual bool) (*ScheduledRun, error) {
	run := &ScheduledRun{svc: s, id: id}
	if s.cfg.IdentityBroker == nil {
		return run, nil
	}
	scheduleID, digest, err := scheduleBrokerKey(sched)
	if err != nil {
		// A digest this build cannot compute, as under a version it does not
		// know, can no longer be compared with the one set up: the schedule
		// needs setup again under a version this build computes.
		run.authority = port.FireAuthorityNeedsOwnerAction
		return run, fmt.Errorf("%w: the schedule was set up under digest version %q, which this server does not compute; its owner must set it up again", ErrScheduleNeedsOwnerAction, sched.Spec.Setup.DigestVersion)
	}
	run.tracked, run.scheduleID, run.digest = true, scheduleID, digest
	run.trigger = identitybroker.ScheduleTriggerTimer
	if manual {
		run.trigger = identitybroker.ScheduleTriggerManual
	}
	run.setUp = sched.Spec.Setup.Digest != "" || sched.Spec.Setup.Revoked
	if !s.scheduledRuns.add(id, run) {
		run.tracked = false
		return run, fmt.Errorf("%w: a scheduled run of session %q is already in flight", ErrInternal, id)
	}
	return run, nil
}

// End stops tracking the run; EndScheduledRun closes its broker session. It
// is safe to call more than once.
func (r *ScheduledRun) End() {
	if r.tracked {
		r.svc.scheduledRuns.remove(r.id, r)
	}
}

// Authority reports what the run acted on at the identity broker, or why it
// did not start, for its fire record: empty until its broker session opened
// or was refused, and without an identity broker.
func (r *ScheduledRun) Authority() port.FireAuthority {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.authority
}

// scheduleBrokerKey returns the broker's ID of sched, a stored schedule
// under its physical store name, and its digest as it stands, under the
// digest version its setup recorded, or the current one for a schedule
// never set up.
//
// To collapse into #3118's scheduleBrokerKey (its review finding 9), which
// setup, revocation, deletion, and status share.
func scheduleBrokerKey(sched port.Schedule) (string, identitybroker.ScheduleDigest, error) {
	version := sched.Spec.Setup.DigestVersion
	if version == "" {
		version = ScheduleDigestVersion
	}
	digest, err := scheduleDigest(sched.Spec, version)
	return scheduleGrantID(sched.Spec.Name, sched.Spec.CreatedAt), digest, err
}

// scheduledRunFor returns the run tracked for sess, nil for a session that
// is not scheduled. A scheduled session runs only as a fire's run, which the
// fire tracks before it creates the session, so one with no run tracked
// fails closed (ErrFailedPrecondition): opening its broker session without
// the schedule would act without the schedule's checks. That is the case of
// a scheduled run resumed after its fire ended, as after a restart.
func (s *Service) scheduledRunFor(sess *session.Session) (*ScheduledRun, error) {
	if sess.Kind != session.SessionKindScheduled {
		return nil, nil
	}
	if run := s.scheduledRuns.get(sess.ID); run != nil {
		return run, nil
	}
	return nil, fmt.Errorf("%w: scheduled session %q runs only within its schedule's fire, which ended; fire the schedule again", ErrFailedPrecondition, sess.ID)
}

// request names run's schedule, digest, and trigger in req. A nil run, a
// session that is not scheduled, names none.
func (r *ScheduledRun) request(req *identitybroker.OpenSessionRequest) {
	if r == nil {
		return
	}
	req.ScheduleID, req.Digest, req.Trigger = r.scheduleID, r.digest, r.trigger
}

// owns reports whether open, a broker session of the run's host session, is
// the run's own: one opened from its schedule. Any is a nil run's.
func (r *ScheduledRun) owns(open identitybroker.Session) bool {
	return r == nil || open.ScheduleID == r.scheduleID
}

// admit takes opened, the run's broker session opened for owner, the
// schedule's captured owner, for the run. A session opened under another
// owner is refused as a pairing bug (ErrIdentityBrokerSessionRefused), so
// the run's owner, its session's, is always the one the broker checked
// against the grant's. A session opened from the schedule's grant lists the
// grant's tools; one opened without a grant does not. A schedule the store
// records as set up, or revoked, whose grant the broker no longer holds lost
// it, as when the broker restarted: its run does not start
// (ErrScheduleNeedsOwnerAction), rather than run without its gateway tools.
//
// A nil run, a session that is not scheduled, admits any.
func (r *ScheduledRun) admit(ctx context.Context, opened identitybroker.Session, owner identitybroker.Owner) error {
	if r == nil {
		return nil
	}
	if opened.Owner != owner {
		r.svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelError, "scheduled run refused: the identity broker opened its session for another owner",
			"session", string(r.id), "broker_session", opened.ID, "schedule", r.scheduleID)
		return fmt.Errorf("%w: the identity broker opened the scheduled run's session for another owner", ErrIdentityBrokerSessionRefused)
	}
	granted := opened.Tools != nil
	r.mu.Lock()
	defer r.mu.Unlock()
	if !granted && r.setUp {
		r.authority = port.FireAuthorityNeedsOwnerAction
		r.svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run refused: the identity broker no longer holds the grant of a schedule recorded as set up",
			"session", string(r.id), "broker_session", opened.ID, "schedule", r.scheduleID)
		return fmt.Errorf("%w: the identity broker no longer holds the schedule's grant; its owner must set it up again", ErrScheduleNeedsOwnerAction)
	}
	r.authority = port.FireAuthorityNoGrant
	if granted {
		r.authority = port.FireAuthorityScheduleGrant
	}
	return nil
}

// openFailure maps the broker's refusal of the run's open as the design's
// failures and error reasons say. A schedule that needs setup again
// (setup_required), or whose owner's sign-in was revoked, ends the run with
// "needs owner action" (ErrScheduleNeedsOwnerAction); a deleted one with
// ErrScheduleEnded. Anything else maps as identityBrokerFailure maps an
// open, which logs every refusal.
func (r *ScheduledRun) openFailure(ctx context.Context, err error) error {
	mapped := r.svc.identityBrokerFailure(ctx, "open", string(r.id), "", err)
	var brokerErr *identitybroker.Error
	if !errors.As(err, &brokerErr) || ctx.Err() != nil {
		return mapped
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch reason := brokerErr.Reason; {
	case reason == identitybroker.ReasonScheduleEnded:
		r.authority = port.FireAuthorityScheduleEnded
		return ErrScheduleEnded
	case reason == identitybroker.ReasonSetupRequired:
		r.authority = port.FireAuthorityNeedsOwnerAction
		return fmt.Errorf("%w: the schedule changed since setup, reached its horizon, or had its grant revoked; its owner must set it up again", ErrScheduleNeedsOwnerAction)
	case reason.RequiresSignIn():
		r.authority = port.FireAuthorityNeedsOwnerAction
		return fmt.Errorf("%w: the schedule's owner must sign in again", ErrScheduleNeedsOwnerAction)
	}
	return mapped
}

// sessionOpenFailure maps the broker's refusal to open host's broker
// session: as run's (ScheduledRun.openFailure) for a scheduled run, and as
// any session's (Service.openFailure) otherwise.
func (s *Service) sessionOpenFailure(ctx context.Context, run *ScheduledRun, host string, owner identitybroker.Owner, err error) error {
	if run != nil {
		return run.openFailure(ctx, err)
	}
	return s.openFailure(ctx, host, owner, err)
}

// scheduledRunRegistry holds the scheduled runs in flight, by session. The
// zero value is ready to use.
type scheduledRunRegistry struct {
	mu   sync.Mutex
	runs map[session.SessionID]*ScheduledRun
}

// add tracks run under id, and reports false when a run is already tracked
// there.
func (g *scheduledRunRegistry) add(id session.SessionID, run *ScheduledRun) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.runs[id]; ok {
		return false
	}
	if g.runs == nil {
		g.runs = map[session.SessionID]*ScheduledRun{}
	}
	g.runs[id] = run
	return true
}

func (g *scheduledRunRegistry) get(id session.SessionID) *ScheduledRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runs[id]
}

// remove stops tracking run under id, if it is still the run tracked there.
func (g *scheduledRunRegistry) remove(id session.SessionID, run *ScheduledRun) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs[id] == run {
		delete(g.runs, id)
	}
}
