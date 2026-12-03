package identitybroker

import (
	"container/heap"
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
	// expire returns the stored grants whose horizon is not after at, each
	// once, with the schedule that stores it: a grant is returned only while
	// it is still its schedule's stored grant, so one a renewal replaced, a
	// revocation dropped, or a deletion ended first is never returned. A
	// grant returned is not returned again, though its record is queued
	// later and may be lost; a durable store keeps that claim with its
	// records, or claims in two steps. The broker calls it on every session
	// open, holding the session table's lock.
	expire(at time.Time) []expiredGrant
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
	// horizons holds each grant stored since the last expire past its
	// horizon, earliest horizon first; a grant replaced or dropped stays
	// until its horizon, when expire skips it, so it costs one entry per
	// setup or renewal for at most AS-1's horizon cap.
	horizons horizonHeap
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
	if g := after.grant; g != nil && (before.grant == nil || before.grant.record != g.record) {
		heap.Push(&m.horizons, horizonEntry{key: key, record: g.record, horizon: g.horizon})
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
	for len(m.horizons) > 0 && !m.horizons[0].horizon.After(at) {
		e := heap.Pop(&m.horizons).(horizonEntry)
		// A grant is known by the record that stored it, which no other
		// grant shares; a store may hand out copies of the grant itself.
		if s := m.states[e.key]; s.grant != nil && s.grant.record == e.record {
			g := s.grant
			expired = append(expired, expiredGrant{key: e.key, owner: s.owner, record: g.record, user: g.user, sourceJTI: g.sourceJTI, horizon: g.horizon})
		}
	}
	return expired
}

// horizonEntry is a stored grant, by the record that stored it, and its
// horizon.
type horizonEntry struct {
	key     scheduleKey
	record  string
	horizon time.Time
}

// horizonHeap orders horizonEntry values earliest horizon first, as
// container/heap uses it.
type horizonHeap []horizonEntry

func (h horizonHeap) Len() int           { return len(h) }
func (h horizonHeap) Less(i, j int) bool { return h[i].horizon.Before(h[j].horizon) }
func (h horizonHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *horizonHeap) Push(x any)        { *h = append(*h, x.(horizonEntry)) }
func (h *horizonHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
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
