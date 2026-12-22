package identitybroker

import (
	"context"
	"time"
)

// ClockSkew is the clock skew the package's test brokers configure.
const ClockSkew = 30 * time.Second

// MaxRunsPerSession is how many run records, and how many delegation
// records, a session keeps before forgetting the oldest.
const MaxRunsPerSession = maxRunsPerSession

// HostClosedLifetime is how long a close by host session refuses its opens.
const HostClosedLifetime = hostClosedLifetime

// MaxQueuedRecords bounds the record queue, and CloseReserve is how much of
// it only closes and the records queued with one may fill.
const (
	MaxQueuedRecords = maxQueuedRecords
	CloseReserve     = closeReserve
)

// QueueRecords queues recs on b's record queue as one group, as the broker
// queues closes and refusals.
func QueueRecords(b *Broker, recs ...Record) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.queueRecordLocked(recs...)
}

// SetClock replaces b's clock. Call it before b is used.
func SetClock(b *Broker, now func() time.Time) { WithClock(now)(b) }

// AS2Bound reports whether b's gateway AS-2 is bound, so a test can tell an
// unbind has started.
func AS2Bound(b *Broker) bool { return b.as2.Load() != nil }

// HostLockRefs returns how many opens hold or wait for host's open lock, and
// whether the lock has an entry at all.
func HostLockRefs(b *Broker, host string) (int, bool) {
	k := &b.sessions.opening
	k.mu.Lock()
	defer k.mu.Unlock()
	l, ok := k.locks[host]
	if !ok {
		return 0, false
	}
	return l.refs, true
}

// HoldReportLock takes the lock delegation reports of session id hold while
// they are checked and recorded, and returns its release.
func HoldReportLock(b *Broker, id string) func() {
	unlock, err := b.sessions.reporting.lock(context.Background(), id, "held by a test")
	if err != nil {
		panic(err)
	}
	return unlock
}

// HeldGrant is what a broker session keeps about its refresh token.
type HeldGrant struct {
	RefreshToken  Token
	ExpiresAt     time.Time
	SourceJTI     string
	VerifiedOwner Owner
}

// SessionGrant returns the grant session id holds, and whether it holds one.
func SessionGrant(b *Broker, id string) (HeldGrant, bool) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.byID[id]
	if !ok || s.grant == nil {
		return HeldGrant{}, false
	}
	g := HeldGrant{RefreshToken: s.grant.refreshToken, ExpiresAt: s.grant.expiresAt, SourceJTI: s.grant.sourceJTI}
	if s.verifiedOwner != nil {
		g.VerifiedOwner = *s.verifiedOwner
	}
	return g, true
}

// VerifiedOwner returns session id's verified owner, and whether it has one.
func VerifiedOwner(b *Broker, id string) (Owner, bool) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.byID[id]
	if !ok || s.verifiedOwner == nil {
		return Owner{}, false
	}
	return *s.verifiedOwner, true
}

// SetVerifiedOwner forces session id's verified owner, for a state the
// public calls cannot reach.
func SetVerifiedOwner(b *Broker, id string, owner Owner) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byID[id].verifiedOwner = &owner
}

// CloseSessionWithReason closes session id with reason, which CloseSession
// does not accept from Mecatl.
func CloseSessionWithReason(b *Broker, id string, reason Reason) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeLocked(t.byID[id], reason, CloseRequested)
}

// ConvertedTokens returns how many converted access tokens b remembers,
// after forgetting expired ones.
func ConvertedTokens(b *Broker) int {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneConvertedLocked()
	return len(t.converted)
}

// PreviousReports returns how many delegations' accepted reports b keeps
// for root host session host, across its incarnations.
func PreviousReports(b *Broker, host string) int {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for key, p := range t.runs.previous {
		if key.host == host {
			n += len(p.byID)
		}
	}
	return n
}

// WaitRecords returns once b has sent every queued close and refusal record.
func WaitRecords(b *Broker) { _ = b.sessions.queue.wait(context.Background()) }

// SetRecorder replaces b's record sink. Call it while no call is running.
func SetRecorder(b *Broker, r Recorder) { b.recorder = r }

// MaxAttemptsPerSession bounds a session's issued and reported attempts.
const MaxAttemptsPerSession = maxAttemptsPerSession

// IssueReportedAttempt has b remember attemptID, issued in session id for
// operation op by a decision recorded as decision, as AuthorizeCall does for
// an allowed tools/call.
func IssueReportedAttempt(b *Broker, id, attemptID, op, decision string) {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reports.issueLocked(id, &DecisionRecord{RecordHeader: RecordHeader{AuditID: decision}, OperationID: op, AttemptID: attemptID})
}

// ScheduleGrant is what the broker keeps about a schedule grant.
type ScheduleGrant struct {
	RefreshToken Token
	Horizon      time.Time
	SourceJTI    string
	User         User
}

// ScheduleGrants returns the stored and pending grants workload's schedule
// id holds; a zero ScheduleGrant for none.
func ScheduleGrants(b *Broker, workload Workload, id string) (stored, pending ScheduleGrant) {
	s := b.schedules.load(scheduleKey{workload: workload, id: id}, b.sessions.now())
	view := func(g *scheduleGrant) ScheduleGrant {
		if g == nil {
			return ScheduleGrant{}
		}
		return ScheduleGrant{RefreshToken: g.refreshToken, Horizon: g.horizon, SourceJTI: g.sourceJTI, User: g.user}
	}
	stored = view(s.grant)
	if s.pending != nil {
		pending = view(&s.pending.grant)
	}
	return stored, pending
}

// ScheduleEndedLifetime is how long a deleted schedule's ended marker is
// kept, and PendingSetupLifetime how long a begun setup waits to complete.
const (
	ScheduleEndedLifetime = scheduleEndedLifetime
	PendingSetupLifetime  = pendingSetupLifetime
)

// SetScheduleRevision sets the definition revision workload's schedule id
// recorded at setup, as when the loader has loaded another revision since.
func SetScheduleRevision(b *Broker, workload Workload, id, revision string) {
	_ = b.schedules.update(scheduleKey{workload: workload, id: id}, b.sessions.now(), func(s *scheduleState) error {
		g := *s.grant
		g.definition.Revision = revision
		s.grant = &g
		return nil
	})
}

// SetScheduleCeiling sets the ceiling workload's schedule id stored at setup,
// as when the revision the loader has loaded since dropped a server the
// schedule's ceiling holds.
func SetScheduleCeiling(b *Broker, workload Workload, id string, ceiling Ceiling) {
	_ = b.schedules.update(scheduleKey{workload: workload, id: id}, b.sessions.now(), func(s *scheduleState) error {
		g := *s.grant
		g.ceiling = ceiling
		s.grant = &g
		return nil
	})
}

// DropPendingSetup drops workload's schedule id's pending setup without
// closing its listing session, as when the broker loses it.
func DropPendingSetup(b *Broker, workload Workload, id string) {
	_ = b.schedules.update(scheduleKey{workload: workload, id: id}, b.sessions.now(), func(s *scheduleState) error {
		s.pending = nil
		return nil
	})
}

// UseCopyingSchedules has b keep its schedules in a store that hands out
// copies of what it holds, as a store outside memory does, so a test shows
// the broker does not rely on the identity of what the store returns. Call
// it before b is used.
func UseCopyingSchedules(b *Broker) { b.schedules = copyingSchedules{newMemorySchedules()} }

type copyingSchedules struct{ m *memorySchedules }

func copySchedule(s scheduleState) scheduleState {
	if s.grant != nil {
		g := *s.grant
		s.grant = &g
	}
	if s.pending != nil {
		p := *s.pending
		s.pending = &p
	}
	if s.revokedGrant != nil {
		r := *s.revokedGrant
		s.revokedGrant = &r
	}
	return s
}

func (c copyingSchedules) expire(at time.Time) []expiredGrant { return c.m.expire(at) }

func (c copyingSchedules) markExpired(key scheduleKey, record string) { c.m.markExpired(key, record) }

func (c copyingSchedules) load(key scheduleKey, now time.Time) scheduleState {
	return copySchedule(c.m.load(key, now))
}

func (c copyingSchedules) update(key scheduleKey, now time.Time, fn func(*scheduleState) error) error {
	return c.m.update(key, now, func(s *scheduleState) error {
		*s = copySchedule(*s)
		return fn(s)
	})
}

// AgentCeiling returns the effective ceiling of agent, a registered agent.
func AgentCeiling(b *Broker, agent AgentRef) Ceiling {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.agents[agent.Subject].ceiling
}
