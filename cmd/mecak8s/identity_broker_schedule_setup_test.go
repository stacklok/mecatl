package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	mecatuiclient "github.com/stacklok/mecatl/cmd/mecatui/client"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// scheduleGrantLifetime is the most AS-1 grants a schedule in these tests.
const scheduleGrantLifetime = 3 * time.Hour

// scheduleSetupStatus is the API's schedule setup status.
type scheduleSetupStatus struct {
	State   string `json:"state"`
	Horizon struct {
		Seconds int64 `json:"seconds"`
	} `json:"horizon"`
	LeftOut []string `json:"left_out"`
	Digest  string   `json:"digest"`
}

// TestIdentityBrokerScheduleSetupThroughTheAPI runs schedule setup end to
// end through mecak8s's startup, with the real AS-1, AS-2, and vMCP, and the
// Redis schedule store. Alice creates a schedule, which needs setup. She
// sets it up before she ever signed in at the gateway, so AS-2 knows no user
// for her and both servers are left out. She connects tasks through the
// connect link, skipping calendar's provider, and renews: tasks lists its
// tools and comes in, calendar lists only its sign-in tool and stays out.
// Each setup spends the fresh token it carries: one presented again is
// refused as a spent token. Setup asks for the configured maximum as the
// horizon, and AS-1 grants it; capping a farther horizon is tested at the
// identity broker. She revokes the grant, and deleting the schedule ends it at the broker.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerScheduleSetupThroughTheAPI(t *testing.T) {
	calendar := &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, time.Hour)}
	mr := miniredis.RunT(t)
	g := serveConnectGatewayOn(t, `{"turns":[{"text":"done"}]}`, calendar, gatewayHost{
		routes:                   map[string]*connectedCalendar{"tasks": newConnectedCalendar(t)},
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
	})
	fresh := func() string { return g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value() }
	schedules := g.api + "/v1/schedules"

	status, body := apiCall(t, http.MethodPost, schedules, g.alice,
		`{"name":"nightly","prompt":"summarize the open issues","trigger":{"cron":"0 0 1 1 *"},"mode":"PERMISSION_MODE_PLAN"}`)
	if status != http.StatusCreated {
		t.Fatalf("create the schedule: status %d: %s", status, body)
	}
	if got := readScheduleSetup(t, g, "nightly"); got.State != "not_set_up" {
		t.Fatalf("a new schedule's setup = %+v, want not_set_up", got)
	}

	setUp := func(token string) (int, scheduleSetupStatus, bool, string) {
		t.Helper()
		digest := readScheduleSetup(t, g, "nightly").Digest
		if digest == "" {
			t.Fatal("the schedule's setup carries no digest")
		}
		status, body := apiCall(t, http.MethodPost, schedules+"/nightly/setup", token, `{"expected_digest":"`+digest+`"}`)
		var res struct {
			Setup   scheduleSetupStatus `json:"setup"`
			Renewal bool                `json:"renewal"`
		}
		if status == http.StatusOK {
			if err := json.Unmarshal([]byte(body), &res); err != nil {
				t.Fatalf("decode the setup: %v: %s", err, body)
			}
		}
		return status, res.Setup, res.Renewal, body
	}

	// Alice has never signed in at the gateway: both servers are left out.
	before := time.Now()
	status, setup, renewal, body := setUp(fresh())
	if status != http.StatusOK || setup.State != "set_up" || renewal || !slices.Equal(setup.LeftOut, []string{"calendar", "tasks"}) {
		t.Fatalf("setup before signing in at the gateway: status %d: %s; want set_up leaving both servers out", status, body)
	}
	if horizon := time.Unix(setup.Horizon.Seconds, 0); horizon.Before(before.Add(scheduleGrantLifetime-time.Minute)) || horizon.After(time.Now().Add(scheduleGrantLifetime)) {
		t.Fatalf("horizon %v, want the configured %v maximum", horizon, scheduleGrantLifetime)
	}

	// She signs in through the connect link, connecting tasks and skipping
	// calendar.
	calendar.provider.Deny()
	linkStatus, page, _ := g.open(t, g.host.URL+"/v1/mcp/broker/connect", identityharness.Alice)
	wantRetryPage(t, linkStatus, page)

	// Renewing takes tasks in; calendar lists only its sign-in tool.
	token := fresh()
	status, setup, renewal, body = setUp(token)
	if status != http.StatusOK || setup.State != "set_up" || !renewal || !slices.Equal(setup.LeftOut, []string{"calendar"}) {
		t.Fatalf("renewal after connecting tasks: status %d: %s; want a set_up renewal leaving calendar out", status, body)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleSetup, "tasks=echo") {
		t.Fatal("no setup record names the tool tasks listed")
	}
	if got := readScheduleSetup(t, g, "nightly"); got.State != "set_up" || !slices.Equal(got.LeftOut, []string{"calendar"}) || got.Horizon.Seconds == 0 {
		t.Fatalf("the schedule's setup = %+v, want set_up until its horizon with calendar left out", got)
	}

	// The token that renewal converted is spent.
	if status, _, _, body := setUp(token); status != http.StatusUnauthorized {
		t.Fatalf("setup with a spent token: status %d: %s; want 401 so the client refreshes it", status, body)
	}

	if status, body := apiCall(t, http.MethodPost, schedules+"/nightly/revoke", g.alice, ""); status != http.StatusNoContent {
		t.Fatalf("revoke: status %d: %s", status, body)
	}
	if got := readScheduleSetup(t, g, "nightly"); got.State != "revoked" {
		t.Fatalf("the schedule's setup after revoking = %+v, want revoked", got)
	}
	// Set up again so the schedule holds a live grant, then delete it. The
	// deletion must end that grant at the broker: the earlier revoke wrote a
	// record that is not marked deleted, so only a revoke the deletion makes
	// can satisfy the check.
	status, setup, _, body = setUp(fresh())
	if status != http.StatusOK || setup.State != "set_up" {
		t.Fatalf("setup after revoking: status %d: %s; want set_up", status, body)
	}
	scheduleID := auditScheduleID(t, g.auditFile)
	deletedID := `"schedule_id":"` + scheduleID + `"`
	if auditHasWithin(t, g.auditFile, identitybroker.TypeScheduleRevoked, 0, deletedID, `"deleted":true`) {
		t.Fatal("a revocation record marks the schedule deleted before it was deleted")
	}
	if status, body := apiCall(t, http.MethodDelete, schedules+"/nightly", g.alice, ""); status != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", status, body)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleRevoked, deletedID, `"deleted":true`) {
		t.Fatalf("no revocation record marks schedule %s deleted", scheduleID)
	}
	// The deletion revokes the schedule first, then marks it deleted: the
	// first record is the owner's revocation dropping the live grant, and
	// the deletion names that grant and that revocation, so the grant's
	// end reads as the deletion.
	var grant string
	var revs []auditLine
	for _, ev := range readAuditFile(t, g.auditFile) {
		switch {
		case ev.Type == identitybroker.TypeScheduleSetup && ev.Outcome == string(identitybroker.OutcomeSuccess):
			grant = ev.AuditID
		case ev.Type == identitybroker.TypeScheduleRevoked:
			revs = append(revs, ev)
		}
	}
	if len(revs) < 2 {
		t.Fatalf("%d revocation records, want the deletion's two", len(revs))
	}
	revoke, deleted := revs[len(revs)-2], revs[len(revs)-1]
	if revoke.Data.Cause != string(identitybroker.ScheduleRevokeOwnerRevoked) || revoke.Data.GrantRecord != grant {
		t.Fatalf("the deletion's revocation %+v, want owner_revoked dropping %s", revoke.Data, grant)
	}
	if deleted.Data.Cause != string(identitybroker.ScheduleRevokeDeleted) || deleted.Data.GrantRecord != grant || deleted.Data.RevokeRecord != revoke.AuditID {
		t.Fatalf("the deletion's record %+v, want deleted naming %s and revocation %s", deleted.Data, grant, revoke.AuditID)
	}
}

// scheduleIDField matches a record's schedule ID, closing quote included so
// an ID is never matched as the prefix of another.
var scheduleIDField = regexp.MustCompile(`"schedule_id":"([^"]+)"`)

// auditScheduleID returns the broker's ID of the schedule the audit file's
// first setup record names, waiting for queued records.
func auditScheduleID(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.Contains(line, `"`+identitybroker.TypeScheduleSetup+`"`) {
				continue
			}
			if m := scheduleIDField.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no setup record names the schedule in %s", raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readScheduleSetup returns the setup status of Alice's schedule name.
func readScheduleSetup(t *testing.T, g *connectGateway, name string) scheduleSetupStatus {
	t.Helper()
	status, body := apiCall(t, http.MethodGet, g.api+"/v1/schedules/"+name, g.alice, "")
	var got struct {
		Schedule struct {
			Setup *scheduleSetupStatus `json:"setup"`
		} `json:"schedule"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Schedule.Setup == nil {
		t.Fatalf("get schedule %s: status %d: %s; want its setup status", name, status, body)
	}
	return *got.Schedule.Setup
}

// auditHas reports whether one record of type in the audit file at path
// contains every one of texts, waiting for queued records.
func auditHas(t *testing.T, path, typ string, texts ...string) bool {
	t.Helper()
	return auditHasWithin(t, path, typ, 10*time.Second, texts...)
}

// auditHasWithin is auditHas waiting at most wait; a zero wait reads the
// file once.
func auditHasWithin(t *testing.T, path, typ string, wait time.Duration, texts ...string) bool {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, `"`+typ+`"`) && !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(line, text) }) {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// aliceSignIns is a TUI token source that signs Alice in again at AS-1 on
// every refresh, as the TUI's refresh source would refresh her token.
type aliceSignIns struct {
	mu    sync.Mutex
	token string
	fresh func() string
}

func (s *aliceSignIns) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}

func (s *aliceSignIns) Refresh(context.Context) (string, error) {
	token := s.fresh()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	return token, nil
}

// TestTUIClientSetsSchedulesUp drives schedule setup through the TUI's own
// client against mecak8s with the identity broker: the server advertises
// schedule_setup, a new schedule needs setup, a setup naming a version the
// server no longer holds is refused as stale so the TUI reads the schedule
// again, setup and renewal report the horizon and the servers left out,
// editing what runs do needs setup again, and revoking leaves it revoked.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestTUIClientSetsSchedulesUp(t *testing.T) {
	calendar := &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, time.Hour)}
	mr := miniredis.RunT(t)
	g := serveConnectGatewayOn(t, `{"turns":[{"text":"done"}]}`, calendar, gatewayHost{
		routes:                   map[string]*connectedCalendar{"tasks": newConnectedCalendar(t)},
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
	})
	source := &aliceSignIns{token: g.alice, fresh: func() string {
		return g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
	}}
	tui, err := mecatuiclient.NewClient(mecatuiclient.DialConfig{Server: g.grpc, TokenSource: source, IdentityBrokerSignIn: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = tui.Close() })
	ctx := t.Context()

	_, caps, _, err := tui.CreateSession(ctx, mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED, mecatuiclient.ModelSelection{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !caps.ScheduleSetup || !caps.ScheduleSetupCeiling || !caps.ScheduleUpdatePrecondition {
		t.Fatalf("the server advertises setup=%v ceiling=%v update precondition=%v to the TUI, want all",
			caps.ScheduleSetup, caps.ScheduleSetupCeiling, caps.ScheduleUpdatePrecondition)
	}

	created, err := tui.CreateSchedule(ctx, mecatuiclient.ScheduleSpec{Name: "nightly", Prompt: "summarize the open issues", Trigger: mecatuiclient.ScheduleTrigger{Cron: "0 0 1 1 *"}, Mode: "plan", Singleton: true})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if created.Setup == nil || created.Setup.State != mecatuiclient.ScheduleSetupNotSetUp || created.Setup.Digest == "" {
		t.Fatalf("a new schedule's setup = %+v, want not_set_up with a digest", created.Setup)
	}
	// The built-in main, which schedules run, allows every tool of each
	// gateway server.
	if got := created.Setup.Ceiling; len(got) != 2 || got[0].Server != "calendar" || got[1].Server != "tasks" || len(got[0].Tools)+len(got[1].Tools) != 0 {
		t.Fatalf("a new schedule's ceiling = %+v, want calendar and tasks whole", got)
	}

	// The schedule changes after its owner reviewed it: setup is refused as
	// stale, and reading it again gives the version to show.
	edited := created.Spec
	edited.Prompt = "summarize the open issues and the open pull requests"
	if _, err := tui.UpdateSchedule(ctx, edited); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	_, _, err = tui.SetUpSchedule(ctx, "nightly", created.Setup.Digest)
	if kind := mecatuiclient.ClassifyScheduleSetupError(err); err == nil || kind != mecatuiclient.ScheduleSetupStale {
		t.Fatalf("setup of a version the server no longer holds = %v (kind %v), want a stale refusal", err, kind)
	}
	current, err := tui.GetSchedule(ctx, "nightly")
	if err != nil || current.Spec.Prompt != edited.Prompt || current.Setup == nil || current.Setup.Digest == created.Setup.Digest {
		t.Fatalf("reread schedule = %+v, %v; want the edited version with a new digest", current, err)
	}

	before := time.Now()
	setup, renewal, err := tui.SetUpSchedule(ctx, "nightly", current.Setup.Digest)
	if err != nil || !setup.IsSetUp() || renewal || !slices.Equal(setup.LeftOut, []string{"calendar", "tasks"}) {
		t.Fatalf("setup = %+v, renewal %v, %v; want set_up leaving both servers out", setup, renewal, err)
	}
	if setup.Horizon.Before(before.Add(scheduleGrantLifetime-time.Minute)) || setup.Horizon.After(time.Now().Add(scheduleGrantLifetime)) {
		t.Fatalf("horizon %v, want AS-1's %v cap", setup.Horizon, scheduleGrantLifetime)
	}
	if setup, renewal, err = tui.SetUpSchedule(ctx, "nightly", setup.Digest); err != nil || !setup.IsSetUp() || !renewal {
		t.Fatalf("renewal = %+v, renewal %v, %v; want a set_up renewal", setup, renewal, err)
	}

	// Editing what runs do needs setup again; editing only when keeps it.
	retimed := current.Spec
	retimed.Trigger = mecatuiclient.ScheduleTrigger{Cron: "0 0 2 1 *"}
	saved, err := tui.UpdateSchedule(ctx, retimed)
	if err != nil || saved.Setup == nil || !saved.Setup.IsSetUp() {
		t.Fatalf("schedule after changing its trigger = %+v, %v; want still set up", saved.Setup, err)
	}
	// An edit of the version read before that change is refused, and the
	// stored schedule keeps the change.
	stale := current.Spec
	stale.Prompt = "an edit of an older version"
	if _, err := tui.UpdateSchedule(ctx, stale); !errors.Is(err, mecatuiclient.ErrScheduleChanged) {
		t.Fatalf("update of a stale version = %v, want ErrScheduleChanged", err)
	}
	if got, err := tui.GetSchedule(ctx, "nightly"); err != nil || got.Spec.Prompt != current.Spec.Prompt || got.Spec.Trigger.Cron != "0 0 2 1 *" {
		t.Fatalf("schedule after a refused update = %+v, %v; want the retimed version", got.Spec, err)
	}
	reprompted := saved.Spec
	reprompted.Prompt = "list the stale branches"
	if got, err := tui.UpdateSchedule(ctx, reprompted); err != nil || got.Setup == nil || got.Setup.State != mecatuiclient.ScheduleSetupChangedSinceSetup || !got.Setup.HeldGrant() {
		t.Fatalf("schedule after changing its prompt = %+v, %v; want changed_since_setup", got.Setup, err)
	}

	if err := tui.RevokeScheduleGrant(ctx, "nightly"); err != nil {
		t.Fatalf("RevokeScheduleGrant: %v", err)
	}
	if got, err := tui.GetSchedule(ctx, "nightly"); err != nil || got.Setup == nil || got.Setup.State != mecatuiclient.ScheduleSetupRevoked {
		t.Fatalf("schedule after revoking = %+v, %v; want revoked", got.Setup, err)
	}
}
