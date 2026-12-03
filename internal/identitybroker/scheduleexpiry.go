package identitybroker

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
// horizon sweeps first, so the grant's end is recorded before the refusal it
// causes. The caller holds t.mu, which is taken before the schedule store's.
func (b *Broker) recordExpiredLocked() {
	t := b.sessions
	expired := b.schedules.expire(t.now().Add(t.skew))
	if len(expired) == 0 {
		return
	}
	recs := make([]Record, 0, len(expired))
	for _, e := range expired {
		g := e.grant
		recs = append(recs, &ScheduleExpiredRecord{
			RecordHeader: RecordHeader{AuditID: newAuditID(), Type: TypeScheduleExpired, At: t.now(), Outcome: OutcomeSuccess},
			Workload:     e.key.workload, ScheduleID: e.key.id, Owner: e.owner,
			GrantRecord: g.record, User: g.user, SourceJTI: g.sourceJTI, Horizon: g.horizon,
		})
	}
	t.queueRecordLocked(recs...)
}
