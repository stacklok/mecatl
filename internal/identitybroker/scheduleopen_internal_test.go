package identitybroker

import (
	"errors"
	"testing"
)

// TestScheduleExchangeErrorMapsRevocation: AS-1's revocation of a schedule
// grant reports the reason the broker recorded when the schedule ended,
// schedule_ended for a deletion, and owner_action_required when it recorded
// none; not_issuable stays a broker bug.
func TestScheduleExchangeErrorMapsRevocation(t *testing.T) {
	for _, tc := range []struct {
		reason string
		ended  Reason
		code   Code
		want   Reason
	}{
		{"revoked", ReasonScheduleEnded, CodeFailedPrecondition, ReasonScheduleEnded},
		{"parent_revoked", ReasonScheduleEnded, CodeFailedPrecondition, ReasonScheduleEnded},
		{"revoked", "", CodeFailedPrecondition, ReasonOwnerActionRequired},
		{"grant_invalid", "", CodeFailedPrecondition, ReasonOwnerActionRequired},
		{"not_issuable", ReasonScheduleEnded, CodeInternal, ""},
	} {
		err := scheduleExchangeError(&ServerRefusal{Status: 400, Code: "invalid_request", Reason: tc.reason}, tc.ended)
		var e *Error
		if !errors.As(err, &e) || e.Code != tc.code || e.Reason != tc.want {
			t.Errorf("%s with %q ended: %v, want %s %q", tc.reason, tc.ended, err, tc.code, tc.want)
		}
	}
}

// TestSetupHostIsARegistrableHost: a setup session's allocated host session
// and incarnation pass the checks a root registration's do.
func TestSetupHostIsARegistrableHost(t *testing.T) {
	for range 64 {
		host, incarnation := setupHost()
		if !isIncarnation(incarnation) || requireIDs("host session", host) != nil {
			t.Fatalf("setupHost = %q, %q", host, incarnation)
		}
	}
}
