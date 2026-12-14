package identitybroker

import "time"

// The broker runs no timer, so a schedule grant reaching its horizon is
// recorded by a sweep at the start of the calls that most often follow it:
// every session open, of a user's session or a run's, and every call on a
// schedule. A schedule whose runs no longer fire is still recorded at the next
// such call of any workload, so the record's time is when the broker found
// the end, and its Horizon when the end was. A caller that wants the record
// at the horizon itself calls FindSchedule then.

// recordExpired queues the record of each stored schedule grant that reached
// its horizon since the last sweep (recordExpiredLocked).
func (b *Broker) recordExpired() {
	t := b.sessions
	t.mu.Lock()
	defer t.mu.Unlock()
	b.recordExpiredLocked()
}

// recordExpiredLocked queues a ScheduleExpiredRecord for each stored schedule
// grant whose horizon, counted one clock skew early as a run's open counts it
// (pastHorizon), has passed and was not recorded yet. A run's open past the
// horizon sweeps first, so the grant's end is queued before the refusal it
// causes. A grant is marked recorded only once its record is queued: a
// record the queue drops, full or closed, is reported as a delivery failure
// and queued again, with a new AuditID, at the next sweep. The caller holds
// t.mu, which is taken before the schedule store's.
func (b *Broker) recordExpiredLocked() {
	t := b.sessions
	expired := b.schedules.expire(t.now().Add(t.skew))
	for _, e := range expired {
		// Queued one by one: the records do not depend on each other, so a
		// full queue drops only those that do not fit.
		if t.queueRecordLocked(t.expiredRecord(e)) {
			b.schedules.markExpired(e.key, e.record)
		}
	}
}

// expiredRecord returns the record of e reaching its horizon.
func (t *sessionTable) expiredRecord(e expiredGrant) *ScheduleExpiredRecord {
	return &ScheduleExpiredRecord{
		RecordHeader: RecordHeader{AuditID: newAuditID(), Type: TypeScheduleExpired, At: t.now(), Outcome: OutcomeSuccess},
		Workload:     e.key.workload, ScheduleID: e.key.id, Owner: e.owner,
		GrantRecord: e.record, User: e.user, SourceJTI: e.sourceJTI, Horizon: e.horizon,
	}
}

// replacedExpiry returns the expiry of s's stored grant, which a renewal is
// about to replace, when its horizon passed by at and no sweep recorded it:
// the sweep at the renewal's start ran before the horizon, and the grant
// will not be current at the next. nil otherwise.
func replacedExpiry(key scheduleKey, s *scheduleState, at time.Time) *expiredGrant {
	g := s.grant
	if g == nil || g.horizon.After(at) || s.horizonRecorded == g.record {
		return nil
	}
	return &expiredGrant{key: key, owner: s.owner, record: g.record, user: g.user, sourceJTI: g.sourceJTI, horizon: g.horizon}
}
