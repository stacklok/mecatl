package client

import "google.golang.org/grpc/codes"

// ScheduleSetupErrorKind classifies a SetUpSchedule failure for the /schedule
// overlay.
type ScheduleSetupErrorKind uint8

const (
	// ScheduleSetupFailed is any other failure; setup can be retried.
	ScheduleSetupFailed ScheduleSetupErrorKind = iota
	// ScheduleSetupUnavailable is schedule_setup_unavailable: this deployment
	// cannot set schedules up, and retrying does not help until an operator
	// changes it.
	ScheduleSetupUnavailable
	// ScheduleSetupStale is a precondition refusal other than the above. The
	// server uses one reason for several: a schedule that changed since its
	// owner reviewed it, which it refuses before spending the access token, and
	// others such as a pending deletion or a setup that lapsed after the token
	// was spent. The client reads the schedule again and compares digests to
	// tell a changed schedule from the rest; it never retries on its own.
	ScheduleSetupStale
)

// ClassifyScheduleSetupError classifies a SetUpSchedule failure; for
// RevokeScheduleGrant only ScheduleSetupUnavailable applies. It trusts only
// the server's ErrorInfo, never status text.
func ClassifyScheduleSetupError(err error) ScheduleSetupErrorKind {
	switch {
	case hasServerReason(err, codes.FailedPrecondition, "schedule_setup_unavailable"):
		return ScheduleSetupUnavailable
	case hasServerReason(err, codes.FailedPrecondition, "failed_precondition"):
		return ScheduleSetupStale
	default:
		return ScheduleSetupFailed
	}
}
