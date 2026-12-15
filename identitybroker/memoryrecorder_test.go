package identitybroker

import (
	"context"
	"slices"
	"sync"
)

// maxMemoryRecords bounds each kind of MemoryRecorder's records.
const maxMemoryRecords = 10000

// MemoryRecorder is the tests' Recorder: it holds the most recent records in
// memory, up to maxMemoryRecords of each kind, dropping the oldest, and
// accepts every record. Production records through the audit sink
// (adapter/auditsink). Its methods are safe for concurrent use.
type MemoryRecorder struct {
	mu            sync.Mutex
	opens         []SessionOpenRecord
	closes        []SessionCloseRecord
	registrations []RegistrationRecord
	delegations   []DelegationRecord
	idjags        []IDJAGRecord
	decisions     []DecisionRecord
	dispatches    []DispatchRecord
	outcomes      []OutcomeRecord
	rejected      []ReportRejectedRecord
	setups        []ScheduleSetupRecord
	revocations   []ScheduleRevokedRecord
	expirations   []ScheduleExpiredRecord
	runReports    []ScheduleRunReportRecord
}

// NewMemoryRecorder returns an empty MemoryRecorder.
func NewMemoryRecorder() *MemoryRecorder { return &MemoryRecorder{} }

// Record implements Recorder. It keeps a copy of rec.
func (r *MemoryRecorder) Record(_ context.Context, rec Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch rec := rec.(type) {
	case *SessionOpenRecord:
		r.opens = appendBounded(r.opens, rec.clone())
	case *SessionCloseRecord:
		r.closes = appendBounded(r.closes, *rec)
	case *RegistrationRecord:
		r.registrations = appendBounded(r.registrations, *rec)
	case *DelegationRecord:
		r.delegations = appendBounded(r.delegations, *rec)
	case *IDJAGRecord:
		r.idjags = appendBounded(r.idjags, *rec)
	case *DecisionRecord:
		r.decisions = appendBounded(r.decisions, *rec)
	case *DispatchRecord:
		r.dispatches = appendBounded(r.dispatches, rec.clone())
	case *OutcomeRecord:
		r.outcomes = appendBounded(r.outcomes, rec.clone())
	case *ReportRejectedRecord:
		r.rejected = appendBounded(r.rejected, rec.clone())
	case *ScheduleSetupRecord:
		c := *rec
		if c.User != nil {
			u := *c.User
			c.User = &u
		}
		c.LeftOut = slices.Clone(c.LeftOut)
		r.setups = appendBounded(r.setups, c)
	case *ScheduleRevokedRecord:
		r.revocations = appendBounded(r.revocations, *rec)
	case *ScheduleExpiredRecord:
		r.expirations = appendBounded(r.expirations, *rec)
	case *ScheduleRunReportRecord:
		c := *rec
		c.MissingTools = slices.Clone(c.MissingTools)
		r.runReports = appendBounded(r.runReports, c)
	}
	return nil
}

// Opens returns a copy of the session open records, oldest first.
func (r *MemoryRecorder) Opens() []SessionOpenRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SessionOpenRecord, len(r.opens))
	for i := range r.opens {
		out[i] = r.opens[i].clone()
	}
	return out
}

// clone returns a copy of r that shares no memory with it.
func (r *SessionOpenRecord) clone() SessionOpenRecord {
	c := *r
	if c.User != nil {
		u := *c.User
		c.User = &u
	}
	if c.Replaced != nil {
		g := *c.Replaced
		c.Replaced = &g
	}
	if c.Schedule != nil {
		s := *c.Schedule
		c.Schedule = &s
	}
	return c
}

// Closes returns a copy of the session close records, oldest first.
func (r *MemoryRecorder) Closes() []SessionCloseRecord { return cloneLocked(&r.mu, &r.closes) }

// Registrations returns a copy of the registration records, oldest first.
func (r *MemoryRecorder) Registrations() []RegistrationRecord {
	return cloneLocked(&r.mu, &r.registrations)
}

// Delegations returns a copy of the delegation records, oldest first.
func (r *MemoryRecorder) Delegations() []DelegationRecord { return cloneLocked(&r.mu, &r.delegations) }

// IDJAGs returns a copy of the ID-JAG records, oldest first.
func (r *MemoryRecorder) IDJAGs() []IDJAGRecord { return cloneLocked(&r.mu, &r.idjags) }

// Decisions returns a copy of the decision records, oldest first.
func (r *MemoryRecorder) Decisions() []DecisionRecord { return cloneLocked(&r.mu, &r.decisions) }

// Dispatches returns a copy of the reported dispatch records, oldest first.
func (r *MemoryRecorder) Dispatches() []DispatchRecord { return cloneLocked(&r.mu, &r.dispatches) }

// Outcomes returns a copy of the reported observed-outcome records, oldest
// first.
func (r *MemoryRecorder) Outcomes() []OutcomeRecord { return cloneLocked(&r.mu, &r.outcomes) }

// ReportRejections returns a copy of the rejected call report records,
// oldest first.
func (r *MemoryRecorder) ReportRejections() []ReportRejectedRecord {
	return cloneLocked(&r.mu, &r.rejected)
}

// ScheduleSetups returns a copy of the schedule setup and renewal records,
// oldest first. A record's User and LeftOut are shared with the recorder,
// which never changes them.
func (r *MemoryRecorder) ScheduleSetups() []ScheduleSetupRecord {
	return cloneLocked(&r.mu, &r.setups)
}

// ScheduleRevocations returns a copy of the schedule revocation records,
// oldest first.
func (r *MemoryRecorder) ScheduleRevocations() []ScheduleRevokedRecord {
	return cloneLocked(&r.mu, &r.revocations)
}

// ScheduleExpirations returns a copy of the records of schedule grants
// reaching their horizon, oldest first.
func (r *MemoryRecorder) ScheduleExpirations() []ScheduleExpiredRecord {
	return cloneLocked(&r.mu, &r.expirations)
}

// ScheduleRunReports returns a copy of the scheduled-run report records,
// oldest first. A record's MissingTools are shared with the recorder, which
// never changes them.
func (r *MemoryRecorder) ScheduleRunReports() []ScheduleRunReportRecord {
	return cloneLocked(&r.mu, &r.runReports)
}

// cloneLocked returns a copy of *list, read under mu. It takes a pointer so
// that the slice header too is read with mu held.
func cloneLocked[T any](mu *sync.Mutex, list *[]T) []T {
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(*list)
}

// appendBounded appends rec to list, dropping the oldest records past
// maxMemoryRecords.
func appendBounded[T any](list []T, rec T) []T {
	list = append(list, rec)
	if len(list) > maxMemoryRecords {
		list = list[len(list)-maxMemoryRecords:]
	}
	return list
}
