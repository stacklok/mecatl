package identitybroker

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

// pendingSetupLifetime is how long a begun setup's grant waits for the setup
// to complete before the broker drops it. Setup lists the schedule's gateway
// servers in a broker session of its own between the two steps: a handful of
// listings, each bounded by the AS-2 request timeout, and the client's own
// requests. Ten minutes covers that many times over while a setup Alice
// abandons, whose grant is never used for runs, is not held for long.
const pendingSetupLifetime = 10 * time.Minute

// scheduleEndedLifetime is how long a schedule's ended marker is kept after
// the schedule is deleted, so a run open or setup already under way then
// fails with ReasonScheduleEnded rather than finding no grant. mecak8s fires
// no deleted schedule and its client sets up none, so only requests that
// started before the deletion reach the broker afterwards; each is bounded by
// a few AS-1 and AS-2 requests and the pending setup's lifetime. An hour
// covers them and costs one entry per deletion; past it the schedule reads as
// one the broker holds nothing for.
const scheduleEndedLifetime = time.Hour

// scheduleKey is a schedule of one workload. A schedule, like a broker
// session, belongs to the whole Workload that set it up, so another workload
// cannot see or change it.
type scheduleKey struct {
	workload Workload
	id       string
}

// scheduleGrant is a schedule grant and what the broker keeps about it
// (implementation.md, "Broker grant record"). It never changes once made.
// The grant is the schedule's owner's (credentials-and-lifecycle.md,
// "Scheduled runs"): a refresh token AS-1 issued that can be exchanged only
// for refresh tokens, each run's, until the schedule's horizon. The broker
// keeps it under the schedule, with the owner and the consent facts runs rely
// on, and never lets it leave the broker.
type scheduleGrant struct {
	// refreshToken is the schedule grant itself; it never leaves the broker.
	refreshToken Token
	// horizon is the expires_at AS-1 echoed: the grant's hard expiry.
	horizon time.Time
	// sourceJTI is the converted access token's jti, read unverified, which
	// joins the grant to AS-1's conversion record.
	sourceJTI string
	// user is the user AS-1 accepted the converted token for; user.Owner is
	// the schedule's owner, which a run's owner must equal.
	user User
	// definition is the definition the schedule runs, as setup named it.
	definition DefinitionRef
	// digest is the schedule's digest as setup began, which a run's open
	// must carry.
	digest ScheduleDigest
	// ceiling is the schedule's ceiling: the definition's ceiling narrowed
	// to the servers that listed real tools at setup; tools is the
	// schedule's tool list, those tools. Set when setup completes; zero for
	// a pending setup's grant.
	ceiling Ceiling
	tools   ToolList
	// record is the AuditID of the setup or renewal record that stored the
	// grant, which a run's records refer to; empty for a pending setup's.
	record string
}

// pendingSetup is a setup or renewal begun and not yet completed: its grant
// is never used for runs, and is dropped at expiresAt.
type pendingSetup struct {
	id        string
	grant     scheduleGrant
	expiresAt time.Time
}

// scheduleState is what the broker holds for a schedule. The zero value
// holds nothing.
type scheduleState struct {
	// owner is the schedule's recorded owner, the verified owner of its
	// grants; zero while it has none and no ended or revoked marker.
	owner Owner
	// grant is the stored grant runs use; nil when none.
	grant *scheduleGrant
	// pending is the setup in progress; nil when none. A renewal's pending
	// setup is held beside the stored grant, which runs keep using until the
	// renewal completes.
	pending *pendingSetup
	// ended is the reason the schedule ended, such as ReasonScheduleEnded for
	// a deleted schedule, with when; empty while it has not. An ended
	// schedule holds no grant.
	ended   Reason
	endedAt time.Time
	// revoked marks a schedule revoked without a deletion and not set up
	// since, so its runs fail with ReasonSetupRequired rather than opening
	// without a grant. Unlike ended, it is not pruned: it lasts until a setup
	// completes or the schedule is deleted, so it costs one entry per such
	// schedule mecak8s still holds.
	revoked bool
	// revokedGrant is the grant the revocation that set revoked dropped,
	// with that revocation's record, so a deletion that follows, as the
	// server's revokes a schedule before deleting it, names the grant whose
	// authority it ends; nil when revoked is unset or that revocation
	// dropped none.
	revokedGrant *revokedGrant
	// horizonRecorded is the record of the stored grant whose horizon the
	// broker recorded (markExpired), so each grant's is recorded once; a
	// new grant has another record.
	horizonRecorded string
}

// empty reports whether s holds nothing, so its entry can be forgotten.
func (s scheduleState) empty() bool {
	return s.grant == nil && s.pending == nil && s.ended == "" && !s.revoked
}

// scheduleStore holds the broker's schedules. Its methods are safe for
// concurrent use, and each takes the time it applies, from the broker's
// clock, which must not run back.
type scheduleStore interface {
	// load returns key's state at now: a pending setup past its expiry and an
	// ended marker past scheduleEndedLifetime are dropped first.
	load(key scheduleKey, now time.Time) scheduleState
	// update applies fn to key's state at now, as load returns it, as one
	// step, and keeps the result; an error from fn keeps the state as it
	// was and is returned.
	update(key scheduleKey, now time.Time, fn func(*scheduleState) error) error
	// expire returns, earliest horizon first, each stored grant whose
	// horizon is not after at and that markExpired has not marked. Only a
	// schedule's current grant is returned, so one a renewal replaced or a
	// revocation or deletion dropped never is. The broker calls it at the
	// start of every session open and every schedule call, holding the
	// session table's lock.
	expire(at time.Time) []expiredGrant
	// markExpired marks key's grant with record as having its horizon
	// recorded, so expire no longer returns it; a grant with another record,
	// such as a renewal's, stays unmarked. The broker calls it, holding the
	// session table's lock, once the grant's record is queued, so a record
	// the queue drops is queued again at the next sweep.
	markExpired(key scheduleKey, record string)
}

// revokedGrant is what a revocation recorded of the stored grant it
// dropped: its own record, and the grant's record, user, and source jti.
type revokedGrant struct {
	revokeRecord string
	grantRecord  string
	user         User
	sourceJTI    string
}

// expiredGrant is what records a stored grant reaching its horizon: its
// schedule, the schedule's recorded owner then, and the grant's record, user,
// source jti, and horizon, but never its refresh token.
type expiredGrant struct {
	key       scheduleKey
	owner     Owner
	record    string
	user      User
	sourceJTI string
	horizon   time.Time
}

// memorySchedules is the in-memory scheduleStore. Expired pending setups and
// ended markers are pruned on every call, oldest first, so a schedule no one
// touches again is still forgotten.
//
// Shortcut: schedule grants are held in memory, so a restart drops every grant and each schedule needs setup again; removed by #2563.
type memorySchedules struct {
	mu     sync.Mutex
	states map[scheduleKey]scheduleState
	// pendingOrder and endedOrder list when each pending setup and ended
	// marker was made, in the order made: as the clock does not run back,
	// that is also the order they expire in.
	pendingOrder, endedOrder []scheduleExpiry
}

// scheduleExpiry is a pending setup's or ended marker's expiry. A later one
// of the same schedule supersedes it; prune then leaves the later one alone.
type scheduleExpiry struct {
	key scheduleKey
	at  time.Time
}

var _ scheduleStore = (*memorySchedules)(nil)

func newMemorySchedules() *memorySchedules {
	return &memorySchedules{states: map[scheduleKey]scheduleState{}}
}

func (m *memorySchedules) load(key scheduleKey, now time.Time) scheduleState {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	return m.states[key]
}

func (m *memorySchedules) update(key scheduleKey, now time.Time, fn func(*scheduleState) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	before := m.states[key]
	after := before
	if err := fn(&after); err != nil {
		return err
	}
	if after.pending != nil && (before.pending == nil || after.pending.id != before.pending.id) {
		m.pendingOrder = append(m.pendingOrder, scheduleExpiry{key: key, at: after.pending.expiresAt})
	}
	if after.ended != "" && !after.endedAt.Equal(before.endedAt) {
		m.endedOrder = append(m.endedOrder, scheduleExpiry{key: key, at: after.endedAt.Add(scheduleEndedLifetime)})
	}
	m.storeLocked(key, after)
	return nil
}

func (m *memorySchedules) expire(at time.Time) []expiredGrant {
	m.mu.Lock()
	defer m.mu.Unlock()
	var expired []expiredGrant
	for key, s := range m.states {
		g := s.grant
		if g == nil || g.horizon.After(at) || s.horizonRecorded == g.record {
			continue
		}
		expired = append(expired, expiredGrant{key: key, owner: s.owner, record: g.record, user: g.user, sourceJTI: g.sourceJTI, horizon: g.horizon})
	}
	slices.SortFunc(expired, func(a, b expiredGrant) int {
		return cmp.Or(a.horizon.Compare(b.horizon), cmp.Compare(a.key.id, b.key.id))
	})
	return expired
}

func (m *memorySchedules) markExpired(key scheduleKey, record string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A schedule forgotten since expire is not stored again.
	if s, ok := m.states[key]; ok {
		s.horizonRecorded = record
		m.states[key] = s
	}
}

// pruneLocked drops the pending setups and ended markers expired at now. The
// caller holds m.mu.
func (m *memorySchedules) pruneLocked(now time.Time) {
	for len(m.pendingOrder) > 0 && !now.Before(m.pendingOrder[0].at) {
		e := m.pendingOrder[0]
		m.pendingOrder = m.pendingOrder[1:]
		if s := m.states[e.key]; s.pending != nil && s.pending.expiresAt.Equal(e.at) {
			s.pending = nil
			m.storeLocked(e.key, s)
		}
	}
	for len(m.endedOrder) > 0 && !now.Before(m.endedOrder[0].at) {
		e := m.endedOrder[0]
		m.endedOrder = m.endedOrder[1:]
		if s := m.states[e.key]; s.ended != "" && s.endedAt.Add(scheduleEndedLifetime).Equal(e.at) {
			s.ended, s.endedAt = "", time.Time{}
			m.storeLocked(e.key, s)
		}
	}
}

// storeLocked keeps s under key, forgetting the schedule, owner included,
// once it holds nothing. The caller holds m.mu.
func (m *memorySchedules) storeLocked(key scheduleKey, s scheduleState) {
	if s.empty() {
		delete(m.states, key)
		return
	}
	m.states[key] = s
}
