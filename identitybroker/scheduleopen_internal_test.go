package identitybroker

import (
	"errors"
	"testing"
)

// TestScheduleExchangeErrorMapsRevocation: AS-1's revocation of a schedule
// grant reports the reason the broker recorded when the schedule ended,
// schedule_ended for a deletion, and setup_required when it recorded none,
// each with the end of the schedule's authority it was: the deletion, the
// owner's revocation at the broker when it landed during the exchange, or
// else AS-1's own; grant_invalid needs setup again only once the horizon has
// passed, and is a broker or AS-1 bug before; not_issuable stays a broker
// bug. Neither is owner_action_required, which asks the owner to sign in
// again.
func TestScheduleExchangeErrorMapsRevocation(t *testing.T) {
	for _, tc := range []struct {
		reason      string
		after       scheduleState
		setupID     string
		pastHorizon bool
		code        Code
		want        Reason
		end         ScheduleEndCause
	}{
		{"revoked", scheduleState{ended: ReasonScheduleEnded}, "", false, CodeFailedPrecondition, ReasonScheduleEnded, ScheduleEndDeleted},
		{"parent_revoked", scheduleState{ended: ReasonScheduleEnded}, "", false, CodeFailedPrecondition, ReasonScheduleEnded, ScheduleEndDeleted},
		{"revoked", scheduleState{revoked: true}, "", false, CodeFailedPrecondition, ReasonSetupRequired, ScheduleEndOwnerRevoked},
		// A setup's session is not held to the revoked marker.
		{"revoked", scheduleState{revoked: true}, "su_1", false, CodeFailedPrecondition, ReasonSetupRequired, ScheduleEndAS1Revoked},
		{"revoked", scheduleState{}, "", false, CodeFailedPrecondition, ReasonSetupRequired, ScheduleEndAS1Revoked},
		{"grant_invalid", scheduleState{}, "", true, CodeFailedPrecondition, ReasonSetupRequired, ScheduleEndHorizonReached},
		{"grant_invalid", scheduleState{}, "", false, CodeInternal, "", ""},
		{"not_issuable", scheduleState{ended: ReasonScheduleEnded}, "", true, CodeInternal, "", ""},
	} {
		req := OpenSessionRequest{ScheduleID: "sch-1", SetupID: tc.setupID}
		err := scheduleExchangeError(&ServerRefusal{Status: 400, Code: "invalid_request", Reason: tc.reason}, tc.after, req, tc.pastHorizon)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: %v is not an *Error", tc.reason, err)
		}
		if e.Code != tc.code || e.Reason != tc.want || e.ScheduleEnd != tc.end {
			t.Errorf("%s after %+v (setup %q), past horizon %v: %v (end %q), want %s %q (end %q)",
				tc.reason, tc.after, tc.setupID, tc.pastHorizon, err, e.ScheduleEnd, tc.code, tc.want, tc.end)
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
		open := OpenSessionRequest{HostSessionID: host, Incarnation: incarnation, Owner: Owner{Issuer: "https://login.example.com", Subject: "alice-204"}}
		if err := open.Validate(); err != nil {
			t.Fatalf("setupHost(%q) = %q, %q: %v", id, host, incarnation, err)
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
