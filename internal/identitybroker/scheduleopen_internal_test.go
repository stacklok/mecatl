package identitybroker

import (
	"errors"
	"testing"
)

// TestScheduleExchangeErrorMapsRevocation: AS-1's revocation of a schedule
// grant reports the reason the broker recorded when the schedule ended,
// schedule_ended for a deletion, and setup_required when it recorded none;
// grant_invalid needs setup again only once the horizon has passed, and is a
// broker or AS-1 bug before; not_issuable stays a broker bug. Neither is
// owner_action_required, which asks the owner to sign in again.
func TestScheduleExchangeErrorMapsRevocation(t *testing.T) {
	for _, tc := range []struct {
		reason      string
		ended       Reason
		pastHorizon bool
		code        Code
		want        Reason
	}{
		{"revoked", ReasonScheduleEnded, false, CodeFailedPrecondition, ReasonScheduleEnded},
		{"parent_revoked", ReasonScheduleEnded, false, CodeFailedPrecondition, ReasonScheduleEnded},
		{"revoked", "", false, CodeFailedPrecondition, ReasonSetupRequired},
		{"grant_invalid", "", true, CodeFailedPrecondition, ReasonSetupRequired},
		{"grant_invalid", "", false, CodeInternal, ""},
		{"not_issuable", ReasonScheduleEnded, true, CodeInternal, ""},
	} {
		err := scheduleExchangeError(&ServerRefusal{Status: 400, Code: "invalid_request", Reason: tc.reason}, tc.ended, tc.pastHorizon)
		var e *Error
		if !errors.As(err, &e) || e.Code != tc.code || e.Reason != tc.want {
			t.Errorf("%s with %q ended, past horizon %v: %v, want %s %q", tc.reason, tc.ended, tc.pastHorizon, err, tc.code, tc.want)
		}
	}
}

// TestSetupHostIsARegistrableHost: a setup session's host session and
// incarnation pass the checks a root registration's do, are the same for
// every open of one setup, and differ between setups.
func TestSetupHostIsARegistrableHost(t *testing.T) {
	seen := map[string]bool{}
	for range 64 {
		id := newSetupID()
		host, incarnation := setupHost(id)
		if !isIncarnation(incarnation) || requireIDs("host session", host) != nil {
			t.Fatalf("setupHost(%q) = %q, %q", id, host, incarnation)
		}
		if againHost, againIncarnation := setupHost(id); againHost != host || againIncarnation != incarnation {
			t.Fatalf("setupHost(%q) changed between calls", id)
		}
		if seen[host] || seen[incarnation] {
			t.Fatalf("setupHost(%q) = %q, %q, as another setup's", id, host, incarnation)
		}
		seen[host], seen[incarnation] = true, true
	}
}
