package conformance

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

// scheduleID is the schedule the cases name, setupID a setup of it, and
// runHost the host session of its run.
const (
	scheduleID = "sch-nightly-7"
	setupID    = "su_1"
	runHost    = "hostRun57"
)

// runRequest opens a run of schedule on runHost for owner.
func runRequest(schedule string, owner identitybroker.Owner) identitybroker.OpenSessionRequest {
	req := openRequest(runHost, owner)
	req.ScheduleID = schedule
	return req
}

// runSchedules covers the schedule contract that holds whatever the
// implementation's authorization server: setting a schedule up needs the
// owner's access token converted there, so a set-up schedule's cases are the
// implementation's own.
func runSchedules(t *testing.T, factory serviceFactory) {
	ctx := context.Background()

	find := func(t *testing.T, svc identitybroker.Service) identitybroker.ScheduleStatus {
		t.Helper()
		status, err := svc.FindSchedule(ctx, identitybroker.FindScheduleRequest{ScheduleID: scheduleID})
		if err != nil {
			t.Fatalf("FindSchedule: %v", err)
		}
		return status
	}

	t.Run("a run of a schedule never set up opens without a grant", func(t *testing.T) {
		unsetScheduleRun(t, factory(t))
	})

	t.Run("a deleted schedule ends", func(t *testing.T) {
		svc := factory(t)
		if err := svc.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: scheduleID, Deleted: true}); err != nil {
			t.Fatalf("RevokeSchedule: %v", err)
		}
		if s := find(t, svc); s.Ended != identitybroker.ReasonScheduleEnded || s.Grant != nil || s.Pending != nil {
			t.Fatalf("schedule = %+v, want it ended", s)
		}
		_, err := svc.OpenSession(ctx, runRequest(scheduleID, alice))
		wantError(t, "OpenSession of a deleted schedule's run", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonScheduleEnded)
		_, err = svc.CompleteScheduleSetup(ctx, identitybroker.CompleteScheduleSetupRequest{ScheduleID: scheduleID, SetupID: setupID, Owner: alice})
		wantError(t, "CompleteScheduleSetup of a deleted schedule", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonScheduleEnded)
	})

	t.Run("a revocation without a deletion refuses runs until setup", func(t *testing.T) {
		svc := factory(t)
		if err := svc.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: scheduleID}); err != nil {
			t.Fatalf("RevokeSchedule: %v", err)
		}
		if s := find(t, svc); s.Ended != "" || !s.Revoked || s.Grant != nil || s.Pending != nil {
			t.Fatalf("schedule = %+v, want it revoked, holding nothing", s)
		}
		_, err := svc.OpenSession(ctx, runRequest(scheduleID, alice))
		wantError(t, "OpenSession of a revoked schedule's run", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
	})

	t.Run("a setup that is not pending does not complete", func(t *testing.T) {
		svc := factory(t)
		_, err := svc.CompleteScheduleSetup(ctx, identitybroker.CompleteScheduleSetupRequest{
			ScheduleID: scheduleID, SetupID: setupID, Owner: alice, ListedTools: listedTools(),
		})
		wantError(t, "CompleteScheduleSetup", err, identitybroker.CodeFailedPrecondition, "")
		if s := find(t, svc); s.Grant != nil {
			t.Fatalf("schedule = %+v, want no grant", s)
		}
	})

	t.Run("invalid schedule requests", func(t *testing.T) { invalidScheduleRequests(t, factory(t)) })
}

// listedTools returns the tools a setup's listing found, as the cases
// complete a setup with.
func listedTools() map[string][]string {
	return map[string][]string{"github": {"list_issues"}}
}

// invalidScheduleRequests checks that svc refuses malformed schedule
// requests.
func invalidScheduleRequests(t *testing.T, svc identitybroker.Service) {
	ctx := context.Background()
	valid := identitybroker.CompleteScheduleSetupRequest{ScheduleID: scheduleID, SetupID: setupID, Owner: alice}
	for name, mutate := range map[string]func(*identitybroker.CompleteScheduleSetupRequest){
		"no schedule":    func(r *identitybroker.CompleteScheduleSetupRequest) { r.ScheduleID = "" },
		"no setup":       func(r *identitybroker.CompleteScheduleSetupRequest) { r.SetupID = "" },
		"an empty owner": func(r *identitybroker.CompleteScheduleSetupRequest) { r.Owner = identitybroker.Owner{} },
		"a blank server": func(r *identitybroker.CompleteScheduleSetupRequest) { r.ListedTools[""] = []string{"list_issues"} },
		"a spaced server name": func(r *identitybroker.CompleteScheduleSetupRequest) {
			r.ListedTools["git hub"] = []string{"list_issues"}
		},
		"a blank tool": func(r *identitybroker.CompleteScheduleSetupRequest) { r.ListedTools["calendar"] = []string{""} },
		"a spaced tool name": func(r *identitybroker.CompleteScheduleSetupRequest) {
			r.ListedTools["calendar"] = []string{"list events"}
		},
	} {
		req := valid
		req.ListedTools = listedTools()
		mutate(&req)
		_, err := svc.CompleteScheduleSetup(ctx, req)
		wantError(t, "CompleteScheduleSetup with "+name, err, identitybroker.CodeInvalidArgument, "")
	}
	_, err := svc.FindSchedule(ctx, identitybroker.FindScheduleRequest{})
	wantError(t, "FindSchedule with no schedule", err, identitybroker.CodeInvalidArgument, "")
	err = svc.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: "sch 7"})
	wantError(t, "RevokeSchedule with a spaced schedule", err, identitybroker.CodeInvalidArgument, "")
	_, err = svc.OpenSession(ctx, identitybroker.OpenSessionRequest{Owner: alice, ScheduleID: scheduleID, SetupID: setupID, HostSessionID: runHost})
	wantError(t, "OpenSession of a setup naming a host session", err, identitybroker.CodeInvalidArgument, "")
	digest := identitybroker.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"}
	_, err = svc.OpenSession(ctx, identitybroker.OpenSessionRequest{Owner: alice, ScheduleID: scheduleID, SetupID: setupID, Digest: digest})
	wantError(t, "OpenSession of a setup with a digest", err, identitybroker.CodeInvalidArgument, "")
	run := runRequest(scheduleID, alice)
	run.Digest = identitybroker.ScheduleDigest{Value: digest.Value}
	_, err = svc.OpenSession(ctx, run)
	wantError(t, "OpenSession of a run with a digest without a version", err, identitybroker.CodeInvalidArgument, "")
	_, err = svc.BeginScheduleSetup(ctx, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: scheduleID, Owner: alice, AccessToken: identitybroker.NewToken("token"),
		Horizon: time.Now().Add(time.Hour), Definition: MainDefinition,
	})
	wantError(t, "BeginScheduleSetup without a digest", err, identitybroker.CodeInvalidArgument, "")
}

// unsetScheduleRun checks that a run of a schedule svc never set up opens
// without a grant, as an ordinary session.
func unsetScheduleRun(t *testing.T, svc identitybroker.Service) {
	ctx := context.Background()
	status, err := svc.FindSchedule(ctx, identitybroker.FindScheduleRequest{ScheduleID: scheduleID})
	if err != nil {
		t.Fatalf("FindSchedule: %v", err)
	}
	if status.Owner != (identitybroker.Owner{}) || status.Grant != nil || status.Pending != nil || status.Ended != "" {
		t.Fatalf("schedule = %+v, want nothing held", status)
	}
	s := mustOpen(t, svc, runRequest(scheduleID, alice))
	if s.HoldsRefreshToken || s.ScheduleID != scheduleID || s.SetupID != "" || s.Owner != alice {
		t.Fatalf("session = %+v, want Alice's run holding no grant", s)
	}
	// The run is an ordinary session: its root registers, and its calls
	// fail for want of a grant.
	reg, err := svc.RegisterAgent(ctx, registerRequest(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	call := authorizeRequest(s.ID)
	call.Credential = reg.Credential
	_, err = svc.AuthorizeCall(ctx, call)
	wantError(t, "AuthorizeCall", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonNoGrant)
	if again := mustOpen(t, svc, runRequest(scheduleID, alice)); !SameSession(again, s) {
		t.Fatalf("repeated open = %+v, want %+v", again, s)
	}
	// A user's session and another schedule's run are not the run's.
	_, err = svc.OpenSession(ctx, openRequest(runHost, alice))
	wantError(t, "OpenSession for a user", err, identitybroker.CodeAlreadyExists, "")
	_, err = svc.OpenSession(ctx, runRequest("sch-other", alice))
	wantError(t, "OpenSession of another schedule", err, identitybroker.CodeAlreadyExists, "")
	mustClose(t, svc, s.ID)
}
