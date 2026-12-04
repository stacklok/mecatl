package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/golang-jwt/jwt/v5"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// scheduleFire is a fire record as the API returns it.
type scheduleFire struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Stop      string `json:"stop"`
	Err       string `json:"err"`
	Authority string `json:"authority"`
}

// TestIdentityBrokerScheduledRunsOpenFromTheirGrant runs a schedule's runs
// end to end through mecak8s's startup, with the real AS-1, AS-2, and vMCP,
// and the Redis schedule store; each run is a manual fire, which takes the
// same path as a timer's.
//
//   - Before setup, a run opens without a grant: its gateway call fails with
//     no_grant, and its fire record says it ran without one.
//   - Alice connects calendar and sets the schedule up. A run opens from the
//     schedule grant: its main agent and a subagent it starts call calendar
//     as Alice, each with an ID-JAG for Alice issued to its own agent, and
//     the calendar backend runs both with her provider token. The fire record
//     says the run acted on the grant, and the run's broker session closes
//     when it ends.
//   - An edit to the trigger does not change what a run does, so the next
//     run still acts on the grant.
//   - An edit to the prompt does: the next run never starts, never reaching
//     the model or AS-1, and its fire record says it needs owner action.
//     Setting the schedule up again restores it.
//   - Revoking the grant ends the next run the same way.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerScheduledRunsOpenFromTheirGrant(t *testing.T) {
	turns := []string{
		// The run before setup: its call fails, and it ends.
		gatewayTurn("ungranted-call"), scriptText,
		// The run from the grant: the main agent calls calendar, starts a
		// subagent that calls it too, and ends.
		gatewayTurn("granted-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("helper-call"), scriptText, scriptText,
		// The run after a trigger edit.
		gatewayTurn("retimed-call"), scriptText,
		// The run after setting the edited schedule up again.
		gatewayTurn("renewed-call"), scriptText,
	}
	script := `{"turns":[` + strings.Join(append(turns, slices.Repeat([]string{`{"text":"must not run"}`}, 10)...), ",") + `]}`
	calendar := newConnectedCalendar(t)
	mr := miniredis.RunT(t)
	g := serveConnectGatewayOn(t, script, calendar, gatewayHost{
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
	})
	fresh := func() string { return g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value() }
	schedules := g.api + "/v1/schedules"
	if status, body := apiCall(t, http.MethodPost, schedules, g.alice,
		`{"name":"nightly","prompt":"summarize the open issues","trigger":{"cron":"0 0 1 1 *"},"mode":"PERMISSION_MODE_YOLO","mutating":true}`); status != http.StatusCreated {
		t.Fatalf("create the schedule: status %d: %s", status, body)
	}
	fire := func() (int, string) {
		t.Helper()
		return apiCall(t, http.MethodPost, schedules+"/nightly/fire", g.alice, "")
	}
	// lastFire returns the one fire recorded since the previous call: two
	// fires in the same second sort by their IDs' random suffixes, so the
	// listing's order does not say which is newer.
	seen := map[string]bool{}
	lastFire := func() scheduleFire {
		t.Helper()
		status, body := apiCall(t, http.MethodGet, schedules+"/nightly/fires", g.alice, "")
		var got struct {
			Fires []scheduleFire `json:"fires"`
		}
		if status != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("list fires: status %d: %s", status, body)
		}
		var fresh []scheduleFire
		for _, f := range got.Fires {
			if !seen[f.ID] {
				seen[f.ID] = true
				fresh = append(fresh, f)
			}
		}
		if len(fresh) != 1 {
			t.Fatalf("fires since the last = %+v, want one", fresh)
		}
		return fresh[0]
	}
	setUp := func() {
		t.Helper()
		// Setup names the version Alice reviewed, as a client does.
		digest := readScheduleSetup(t, g, "nightly").Digest
		if status, body := apiCall(t, http.MethodPost, schedules+"/nightly/setup", fresh(), `{"expected_digest":"`+digest+`"}`); status != http.StatusOK || !strings.Contains(body, `"set_up"`) {
			t.Fatalf("setup: status %d: %s", status, body)
		}
	}
	edit := func(body string) {
		t.Helper()
		if status, resp := apiCall(t, http.MethodPut, schedules+"/nightly", g.alice, body); status != http.StatusOK {
			t.Fatalf("update the schedule: status %d: %s", status, resp)
		}
	}
	wantBrokerSessionClosed := func(f scheduleFire) {
		t.Helper()
		if _, open, err := g.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: f.SessionID}); err != nil || open {
			t.Fatalf("after fire %s, its broker session is open: %v, %v", f.ID, open, err)
		}
	}

	// Before setup: the run has no grant.
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire before setup: status %d: %s", status, body)
	}
	ungranted := lastFire()
	if ungranted.Authority != "no_grant" || ungranted.Stop != "end_turn" {
		t.Fatalf("fire before setup = %+v, want a run without a grant", ungranted)
	}
	if res := g.toolResult(t, session.SessionID(ungranted.SessionID), "ungranted-call"); !res.IsError || !strings.Contains(res.Content, "no_grant") {
		t.Fatalf("the ungranted call's result = %+v, want a failure for no_grant", res)
	}
	if n := len(scheduledRunIDJAGs(t, g)); n != 0 || len(calendar.backend.calls()) != 0 {
		t.Fatalf("a run without a grant got %d ID-JAGs and ran %d calendar calls, want none", n, len(calendar.backend.calls()))
	}

	// Alice connects calendar through the connect link and sets the
	// schedule up.
	status, page, _ := g.open(t, g.host.URL+"/v1/mcp/broker/connect", identityharness.Alice)
	wantRetryPage(t, status, page)
	setUp()
	if got := readScheduleSetup(t, g, "nightly"); got.State != "set_up" || len(got.LeftOut) != 0 {
		t.Fatalf("setup = %+v, want set_up with calendar in", got)
	}

	// From the grant: the main agent and its subagent call calendar as
	// Alice. Setup's listing issued ID-JAGs of its own.
	before := len(scheduledRunIDJAGs(t, g))
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire after setup: status %d: %s", status, body)
	}
	granted := lastFire()
	if granted.Authority != "schedule_grant" || granted.Stop != "end_turn" {
		t.Fatalf("fire after setup = %+v, want a run on the schedule's grant", granted)
	}
	ops := g.diag.operations(granted.SessionID)
	if len(ops) != 2 {
		t.Fatalf("the run made %d gateway calls, want the main agent's and the subagent's", len(ops))
	}
	for _, op := range ops {
		g.wantCompletedCall(t, op, g.diag.call(op))
	}
	g.wantCalendarRan(t, 2)
	g.wantCalendarResult(t, session.SessionID(granted.SessionID), "granted-call")
	g.wantCalendarResult(t, session.SessionID("subagent-"+granted.SessionID+"-delegate"), "helper-call")
	issued := scheduledRunIDJAGs(t, g)[before:]
	if len(issued) != 2 || issued[0]["sub"] != issued[1]["sub"] || issued[0]["sub"] == nil {
		t.Fatalf("ID-JAGs %v, want two, both for Alice", issued)
	}
	if actor := func(i int) any { return issued[i]["act"].(map[string]any)["sub"] }; actor(0) == actor(1) {
		t.Fatalf("both ID-JAGs act as %v, want the subagent's its own", actor(0))
	}
	wantBrokerSessionClosed(granted)

	// A trigger edit leaves what a run does, and its grant, alone.
	edit(`{"name":"nightly","prompt":"summarize the open issues","trigger":{"cron":"0 0 2 1 *"},"mode":"PERMISSION_MODE_YOLO","mutating":true}`)
	if status, body := fire(); status != http.StatusCreated || lastFire().Authority != "schedule_grant" {
		t.Fatalf("fire after a trigger edit: status %d: %s; want a run on the grant", status, body)
	}
	g.wantCalendarRan(t, 3)

	// A prompt edit needs setup again: the run never starts, and never
	// reaches AS-1 for anything.
	as1Requests := len(g.as1.Requests())
	edit(`{"name":"nightly","prompt":"close the stale issues","trigger":{"cron":"0 0 2 1 *"},"mode":"PERMISSION_MODE_YOLO","mutating":true}`)
	if status, body := fire(); status != http.StatusPreconditionFailed || !strings.Contains(body, `"schedule_needs_owner_action"`) {
		t.Fatalf("fire after a prompt edit: status %d: %s; want 412, code schedule_needs_owner_action", status, body)
	}
	if f := lastFire(); f.Authority != "needs_owner_action" || f.Stop != "error" || f.Err == "" {
		t.Fatalf("fire after a prompt edit = %+v, want needs owner action", f)
	}
	if len(g.as1.Requests()) != as1Requests || len(calendar.backend.calls()) != 3 {
		t.Fatal("a run of an edited schedule reached AS-1 or the gateway")
	}
	setUp()
	if status, body := fire(); status != http.StatusCreated || lastFire().Authority != "schedule_grant" {
		t.Fatalf("fire after setting the edited schedule up again: status %d: %s; want a run on the new grant", status, body)
	}
	g.wantCalendarRan(t, 4)

	// Revoking the grant ends the next run.
	if status, body := apiCall(t, http.MethodPost, schedules+"/nightly/revoke", g.alice, ""); status != http.StatusNoContent {
		t.Fatalf("revoke: status %d: %s", status, body)
	}
	as1Requests = len(g.as1.Requests())
	if status, body := fire(); status != http.StatusPreconditionFailed || !strings.Contains(body, `"schedule_needs_owner_action"`) || lastFire().Authority != "needs_owner_action" {
		t.Fatalf("fire after revoking: status %d: %s; want 412, code schedule_needs_owner_action, and needs owner action", status, body)
	}
	if len(g.as1.Requests()) != as1Requests {
		t.Fatal("a run of a revoked schedule reached AS-1")
	}
	g.wantCalendarRan(t, 4)

	// Each run's open record, refused ones too, says a manual fire started
	// it; a setup's says nothing. Close sends the records still queued.
	g.built.Close()
	runs := 0
	for _, ev := range readAuditFile(t, g.auditFile) {
		sc := ev.Data.Schedule
		if ev.Type != identitybroker.TypeSessionOpen || sc == nil {
			continue
		}
		if want := map[bool]string{true: "", false: "manual"}[sc.Setup]; sc.Trigger != want {
			t.Errorf("open record %s (setup %v) trigger %q, want %q", ev.AuditID, sc.Setup, sc.Trigger, want)
		}
		if !sc.Setup {
			runs++
		}
	}
	if runs != 6 {
		t.Errorf("%d run open records, want one for each of the 6 fires", runs)
	}
}

// scheduledRunIDJAGs returns the claims of each ID-JAG AS-1 issued, oldest
// first, failing t unless each acts as an ag_ agent of the broker's trust
// domain. Their audience is the gateway host the test serves, so unlike
// idjags it does not pin one.
func scheduledRunIDJAGs(t *testing.T, g *connectGateway) []jwt.MapClaims {
	t.Helper()
	actIssuer := identitybroker.ActorIssuer(brokerTrustDomain)
	var out []jwt.MapClaims
	for _, r := range g.as1.Requests() {
		if r.Kind != identityharness.KindIDJAG || r.IssuedToken == "" {
			continue
		}
		claims := jwtClaims(t, r.IssuedToken)
		act, _ := claims["act"].(map[string]any)
		if sub, _ := act["sub"].(string); act["iss"] != actIssuer || !strings.HasPrefix(sub, actIssuer+"/agent/ag_") {
			t.Fatalf("ID-JAG act %v; want an ag_ agent of %s", act, actIssuer)
		}
		out = append(out, claims)
	}
	return out
}
