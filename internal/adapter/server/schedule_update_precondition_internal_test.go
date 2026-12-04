package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// TestUpdateScheduleOverGRPCHonoursExpectedVersion: every read reports the
// same version for an unchanged spec; an update naming it is saved and moves
// the version on, one naming an older version is refused with
// schedule_changed and writes nothing, and one naming a deleted schedule is
// NOT_FOUND without bringing it back. Setting a schedule up does not change
// its version, and an update without a version behaves as before.
func TestUpdateScheduleOverGRPCHonoursExpectedVersion(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)

	read := getSchedule(ctx, t, client, "nightly")
	v1 := read.GetVersion()
	if v1 == "" {
		t.Fatal("GetSchedule reported no version")
	}
	list, err := client.ListSchedules(ctx, &mecatlv1.ListSchedulesRequest{})
	if err != nil || len(list.GetSchedules()) != 1 || list.GetSchedules()[0].GetVersion() != v1 {
		t.Fatalf("ListSchedules version = %v, %v; want %q", list.GetSchedules(), err, v1)
	}

	edit := func(prompt, expected string) (*mecatlv1.Schedule, error) {
		spec := read.GetSpec()
		spec.Prompt = prompt
		resp, err := client.UpdateSchedule(ctx, &mecatlv1.UpdateScheduleRequest{Spec: spec, ExpectedVersion: expected})
		return resp.GetSchedule(), err
	}
	updated, err := edit("first edit", v1)
	if err != nil {
		t.Fatalf("UpdateSchedule at the read version: %v", err)
	}
	v2 := updated.GetVersion()
	if v2 == "" || v2 == v1 || getSchedule(ctx, t, client, "nightly").GetVersion() != v2 {
		t.Fatalf("version after the update = %q (read back %q), want a new one", v2, getSchedule(ctx, t, client, "nightly").GetVersion())
	}

	_, err = edit("stale edit", v1)
	wantCode(t, err, codes.FailedPrecondition, "schedule_changed")
	if got := getSchedule(ctx, t, client, "nightly").GetSpec().GetPrompt(); got != "first edit" {
		t.Fatalf("a refused update wrote the prompt %q", got)
	}

	if _, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: f.digest(t, "nightly")}); err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}
	if got := getSchedule(ctx, t, client, "nightly").GetVersion(); got != v2 {
		t.Fatalf("setting the schedule up changed its version from %q to %q", v2, got)
	}

	if _, err := edit("no precondition", ""); err != nil {
		t.Fatalf("UpdateSchedule without a version: %v", err)
	}

	if _, err := client.DeleteSchedule(ctx, &mecatlv1.DeleteScheduleRequest{Name: "nightly"}); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	_, err = edit("after delete", v2)
	wantCode(t, err, codes.NotFound, "schedule_not_found")
	if _, err := client.GetSchedule(ctx, &mecatlv1.GetScheduleRequest{Name: "nightly"}); err == nil {
		t.Fatal("an update of a deleted schedule brought it back")
	}
}

// TestUpdateScheduleExpectedVersionRace: of concurrent updates naming the
// same version, exactly one is saved; the check and the save share the
// schedule's lock. Run with -race.
func TestUpdateScheduleExpectedVersionRace(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	ctx := as(t, setupAlice, "")
	read, err := f.svc.GetSchedule(ctx, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	version := scheduleVersion(read.Spec)

	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			spec := read.Spec
			spec.Prompt = "writer " + string(rune('a'+i))
			_, errs[i] = f.svc.UpdateScheduleExpecting(ctx, spec, version)
		})
	}
	wg.Wait()

	var won []int
	for i, err := range errs {
		switch {
		case err == nil:
			won = append(won, i)
		case !errors.Is(err, ErrScheduleChanged):
			t.Fatalf("writer %d: %v, want ErrScheduleChanged", i, err)
		}
	}
	if len(won) != 1 {
		t.Fatalf("%d updates were saved, want exactly one", len(won))
	}
	stored, err := f.svc.GetSchedule(ctx, "nightly")
	if err != nil || stored.Spec.Prompt != "writer "+string(rune('a'+won[0])) {
		t.Fatalf("stored prompt = %q, %v; want the winner's", stored.Spec.Prompt, err)
	}
}

// TestUpdateScheduleOverHTTPHonoursExpectedVersion: PUT
// /v1/schedules/{name} takes the version as its expected_version query
// parameter: a stale one is a 412 carrying schedule_changed, the current one
// is saved, and a deleted schedule is a 404 that is not recreated.
func TestUpdateScheduleOverHTTPHonoursExpectedVersion(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	handler := NewHTTPHandler(f.svc)
	ctx := as(t, setupAlice, "")
	serve := func(method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(ctx))
		return rec
	}
	type httpSchedule struct {
		Spec struct {
			Prompt string `json:"prompt"`
		} `json:"spec"`
		Version string `json:"version"`
	}
	read := func() httpSchedule {
		rec := serve(http.MethodGet, "/v1/schedules/nightly", "")
		var resp struct {
			Schedule httpSchedule `json:"schedule"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
			t.Fatalf("GET: %d %s", rec.Code, rec.Body)
		}
		return resp.Schedule
	}
	put := func(version, prompt string) *httptest.ResponseRecorder {
		body := `{"prompt": "` + prompt + `", "trigger": {"cron": "0 3 * * *"}, "mode": "PERMISSION_MODE_PLAN"}`
		return serve(http.MethodPut, "/v1/schedules/nightly?expected_version="+version, body)
	}

	v1 := read().Version
	if v1 == "" {
		t.Fatal("GET reported no version")
	}
	if rec := put(v1, "first edit"); rec.Code != http.StatusOK {
		t.Fatalf("PUT at the read version: %d %s", rec.Code, rec.Body)
	}
	rec := put(v1, "stale edit")
	if rec.Code != http.StatusPreconditionFailed || !strings.Contains(rec.Body.String(), "schedule_changed") {
		t.Fatalf("PUT at a stale version: %d %s, want 412 schedule_changed", rec.Code, rec.Body)
	}
	if got := read().Spec.Prompt; got != "first edit" {
		t.Fatalf("a refused PUT wrote the prompt %q", got)
	}
	v2 := read().Version
	if rec := serve(http.MethodDelete, "/v1/schedules/nightly", ""); rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", rec.Code, rec.Body)
	}
	if rec := put(v2, "after delete"); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT of a deleted schedule: %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := serve(http.MethodGet, "/v1/schedules/nightly", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a PUT brought the deleted schedule back: %d", rec.Code)
	}
}

// TestScheduleSetupStatusReportsTheCeiling: every setup status, and a
// setup's result, report the ceiling of the definition schedules run, with
// the tools a definition that names some limits each server to. A list's
// sign-in tool is the route to connect, not a tool, so it is not reported.
func TestScheduleSetupStatusReportsTheCeiling(t *testing.T) {
	f := newSetupFixture(t)
	f.svc.cfg.ScheduleSetup.Ceiling = identitybroker.DefinitionTools{
		Servers:         []string{"github", "calendar", "jira"},
		Tools:           []string{"Read", "mcp__github__list_issues", "mcp__github__create_issue", "mcp__calendar__list_events"},
		DisallowedTools: []string{"mcp__github__create_issue"},
		SignInTool:      "sign_in",
	}.Ceiling().Servers()
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)

	want := []*mecatlv1.ScheduleCeilingServer{
		{Server: "calendar", Tools: []string{"list_events"}},
		{Server: "github", Tools: []string{"list_issues"}},
	}
	check := func(what string, got []*mecatlv1.ScheduleCeilingServer) {
		t.Helper()
		if !slices.EqualFunc(got, want, func(a, b *mecatlv1.ScheduleCeilingServer) bool {
			return a.GetServer() == b.GetServer() && slices.Equal(a.GetTools(), b.GetTools()) && slices.Equal(a.GetExceptTools(), b.GetExceptTools())
		}) {
			t.Fatalf("%s ceiling = %v, want %v", what, got, want)
		}
	}
	check("not set up", getSchedule(ctx, t, client, "nightly").GetSetup().GetCeiling())
	done, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: f.digest(t, "nightly")})
	if err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}
	check("setup result", done.GetSetup().GetCeiling())
	check("set up", getSchedule(ctx, t, client, "nightly").GetSetup().GetCeiling())

	whole := scheduleSetupStatusToProto(ScheduleSetupStatus{Ceiling: identitybroker.DefinitionTools{
		Servers: []string{"jira"}, DisallowedTools: []string{"mcp__jira__delete_project"},
	}.Ceiling().Servers()})
	if got := whole.GetCeiling(); len(got) != 1 || got[0].GetServer() != "jira" || len(got[0].GetTools()) != 0 || !slices.Equal(got[0].GetExceptTools(), []string{"delete_project"}) {
		t.Fatalf("whole-server ceiling = %v", got)
	}
}

// TestScheduleFeaturesFollowTheirScope: the ceiling is advertised with
// schedule setup, and the update precondition by every build.
func TestScheduleFeaturesFollowTheirScope(t *testing.T) {
	off, on := serverFeatures(FeatureScope{}), serverFeatures(FeatureScope{ScheduleSetup: true})
	if slices.Contains(off, FeatureScheduleSetupCeiling) || !slices.Contains(on, FeatureScheduleSetupCeiling) {
		t.Fatalf("schedule_setup_ceiling: off=%v on=%v", off, on)
	}
	if !slices.Contains(off, FeatureScheduleUpdatePrecondition) || !slices.Contains(on, FeatureScheduleUpdatePrecondition) {
		t.Fatalf("schedule_update_precondition: off=%v on=%v", off, on)
	}
}
