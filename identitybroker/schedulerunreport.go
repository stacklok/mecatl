package identitybroker

import (
	"context"
	"slices"
)

// ReportScheduleRun implements Core (Service.ReportScheduleRun). A scheduled
// run's lapse and the tools its listing lacked are found by mecak8s, which
// sends the run's listings and calls; the broker records them in the run's
// trail, checked against the schedule's tool list, so an investigator reads
// them beside the run's other records rather than in diagnostics or the
// fire record alone. The report changes nothing the broker holds, so its
// record is queued, as a close's is, and never fails the report.
func (b *Broker) ReportScheduleRun(_ context.Context, workload Workload, req ReportScheduleRunRequest) error {
	if err := checkCall(workload, req); err != nil {
		rec := &ScheduleRunReportRecord{RecordHeader: b.newHeader(TypeScheduleRunReport), Workload: workload}
		rec.SessionID, rec.ScheduleMark = b.sessionMark(workload, req.SessionID)
		return b.refuseInvalid(rec, err)
	}
	t := b.sessions
	rec := &ScheduleRunReportRecord{
		RecordHeader: b.newHeader(TypeScheduleRunReport), Workload: workload,
		Stage: req.Stage, LapsedServer: req.LapsedServer, MissingTools: slices.Sorted(slices.Values(req.MissingTools)),
		ReportProvenance: ProvenanceReportedByMecak8s,
	}
	t.mu.Lock()
	err := t.checkScheduleRunReportLocked(workload, req, rec)
	t.mu.Unlock()
	if err != nil {
		rec.refused(err)
	} else {
		rec.Outcome = OutcomeSuccess
	}
	b.recordAnyway(rec)
	return err
}

// checkScheduleRunReportLocked runs the report's checks and fills rec with
// what the broker knows of the session. The caller holds t.mu.
func (t *sessionTable) checkScheduleRunReportLocked(workload Workload, req ReportScheduleRunRequest, rec *ScheduleRunReportRecord) error {
	// A closed session still takes reports: a lapse found as the run ends
	// is still the run's.
	s, ok := t.byID[req.SessionID]
	if !ok || s.workload != workload {
		return unknownSession()
	}
	rec.SessionID, rec.HostSessionID, rec.SessionRecord = s.ID, s.HostSessionID, s.openRecord
	rec.ScheduleMark, rec.Owner = s.scheduleMark(), s.Owner
	rec.UserRecord, rec.User = sessionUser(s)
	// Only a run opened from its schedule's stored grant lists or calls the
	// gateway with the tools setup recorded.
	if s.ScheduleID == "" || s.SetupID != "" || s.schedule == nil || !s.schedule.granted {
		return deniedError("the broker session is not a scheduled run's opened from its schedule's grant")
	}
	tools := s.schedule.tools
	if req.LapsedServer != "" && !slices.ContainsFunc(tools.Servers(), func(l ToolListServer) bool { return l.Server == req.LapsedServer }) {
		return deniedError("the lapsed server is not on the schedule's tool list")
	}
	if len(req.MissingTools) > 0 {
		recorded := map[string]struct{}{}
		for _, l := range tools.Servers() {
			for _, tool := range l.Tools {
				recorded[l.Server+"."+tool] = struct{}{}
			}
		}
		for _, tool := range req.MissingTools {
			if _, ok := recorded[tool]; !ok {
				return deniedError("a missing tool is not on the schedule's tool list")
			}
		}
	}
	return nil
}
