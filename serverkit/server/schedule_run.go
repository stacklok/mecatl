package server

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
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
	// tools is the schedule's tool list, from the broker session opened from
	// its grant; nil until then, and for a run without a grant.
	tools *identitybroker.ToolList
	// missing names the recorded tools the run's listing lacked
	// (MissingTools).
	missing []string
	// lapse is the lapse a gateway call found during the run, which ended it
	// as needing owner action (Lapse, Ending); nil while none has.
	lapse error
	// brokerSession is the run's broker session, which its reports to the
	// broker name (report); empty until admit took one.
	brokerSession string
}

// BeginScheduledRun starts tracking the run of sched that a fire is about to
// create under session id, so every open of the session's broker session
// opens it from sched's grant. sched is the schedule as the fire claimed it,
// under its physical store name, and the run must run what it says: the
// digest covers it. manual reports a run started by hand rather than by the
// schedule's timer. Where schedule grants cannot be issued, without an
// identity broker or with schedule setup off, it tracks nothing, and the
// run's session opens as any session does. The
// caller ends the run with End once the fire returns, after
// EndScheduledRun. On an error it returns a run that is not tracked and
// reports the fire's authority: a schedule set up under a digest version
// this server does not compute fails with ErrScheduleNeedsOwnerAction.
func (s *Service) BeginScheduledRun(id session.SessionID, sched port.Schedule, manual bool) (*ScheduledRun, error) {
	run := &ScheduledRun{svc: s, id: id}
	if !s.scheduleGrantsOn() {
		return run, nil
	}
	// The digest is under the version setup recorded, so a schedule set up
	// under an older version is compared under that version; one never set
	// up is under the current version.
	scheduleID, digest, err := ScheduleGrantRef(sched, sched.Spec.Setup.DigestVersion)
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
// or was refused, and without an identity broker. It does not change once
// the run starts; Ending reports a run that started and ended early.
func (r *ScheduledRun) Authority() port.FireAuthority {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.authority
}

// Ending reports why the run, once started, ended early, for its fire
// record: port.FireEndingNeedsOwnerAction after a gateway call found a lapse
// its schedule's owner must fix, and empty otherwise.
func (r *ScheduledRun) Ending() port.FireEnding {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lapse != nil {
		return port.FireEndingNeedsOwnerAction
	}
	return ""
}

// scheduleGrantsOn reports that this deployment can issue schedule grants,
// so each scheduled run opens from its schedule. Elsewhere scheduled runs
// open as they did before schedule grants, as any session does.
func (s *Service) scheduleGrantsOn() bool {
	return s.cfg.IdentityBroker != nil && s.cfg.ScheduleSetup.Enabled
}

// scheduledRunFor returns the run tracked for sess, nil for a session that
// is not scheduled or where schedule grants are off (scheduleGrantsOn). A
// scheduled session runs only as a fire's run, which the
// fire tracks before it creates the session, so one with no run tracked
// fails closed (ErrFailedPrecondition): opening its broker session without
// the schedule would act without the schedule's checks. It is a backstop: no
// path is known to resume a scheduled session after its fire ends, since a
// fire never leaves its session awaiting an ask.
func (s *Service) scheduledRunFor(sess *session.Session) (*ScheduledRun, error) {
	if sess.Kind != session.SessionKindScheduled || !s.scheduleGrantsOn() {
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
	r.brokerSession = opened.ID
	r.authority = port.FireAuthorityNoGrant
	if granted {
		r.authority = port.FireAuthorityScheduleGrant
		r.tools = opened.Tools
	}
	return nil
}

// openFailure maps the broker's refusal of the run's open as the design's
// failures and error reasons say. A schedule that needs setup again
// (setup_required), or whose owner's sign-in ended or was revoked, which
// revokes its grant too, ends the run with "needs owner action"
// (ErrScheduleNeedsOwnerAction): either way the owner sets it up again. A
// deleted one ends with ErrScheduleEnded. Anything else maps as
// identityBrokerFailure maps an open, which logs every refusal.
func (r *ScheduledRun) openFailure(ctx context.Context, err error) error {
	mapped := r.svc.identityBrokerFailure(ctx, callOpen, string(r.id), "", err)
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
		return fmt.Errorf("%w: the schedule's owner's sign-in ended or was revoked; its owner must sign in and set it up again", ErrScheduleNeedsOwnerAction)
	case reason == identitybroker.ReasonRecordNotAccepted:
		// Only the operator can fix the broker's audit sink: the fire record
		// and this diagnostic name the reason, and the owner has nothing to
		// do. The diagnostic is error level on purpose, beside the generic
		// warning every failed broker call logs (identityBrokerFailure): it
		// is the line an operator alerts on, because no scheduled run starts
		// until the sink accepts records again.
		r.authority = port.FireAuthorityOpenNotRecorded
		r.svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelError, "scheduled run did not start: the identity broker's audit sink did not accept the record of its session open",
			"session", string(r.id), "schedule", r.scheduleID)
		return fmt.Errorf("%w: the identity broker's audit sink did not accept the record of the run's session open", ErrIdentityBrokerUnavailable)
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
