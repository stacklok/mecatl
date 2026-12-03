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
	// ScheduleSetupStale is a precondition refusal other than the above, such as
	// a schedule that changed since its owner reviewed it. The server refuses it
	// before spending the access token, so the client reads the schedule again
	// and shows its owner the new version instead of retrying.
	ScheduleSetupStale
)

// ClassifyScheduleSetupError trusts only the server's ErrorInfo, never status
// text.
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

// ScheduleSetupErrorText is the server's reason for a failed setup, without
// the transport framing.
func ScheduleSetupErrorText(err error) string {
	return ModeErrorText(err)
}
