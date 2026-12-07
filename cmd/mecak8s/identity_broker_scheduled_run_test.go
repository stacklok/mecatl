package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/golang-jwt/jwt/v5"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// scheduleFire is a fire record as the API returns it.
type scheduleFire struct {
	ID           string   `json:"id"`
	SessionID    string   `json:"session_id"`
	Stop         string   `json:"stop"`
	Err          string   `json:"err"`
	Authority    string   `json:"authority"`
	Ending       string   `json:"ending"`
	MissingTools []string `json:"missing_tools"`
}

// TestIdentityBrokerScheduledRunsOpenFromTheirGrant runs a schedule's runs
// end to end through mecak8s's startup, with the real AS-1, AS-2, and vMCP,
// and the Redis schedule store; each run is a manual fire, which takes the
// same path as a timer's.
//
//   - Before setup, a run opens without a grant: the model is offered no
//     gateway tool, its call of one is an unknown tool, and its fire record
//     says it ran without one.
//   - Alice connects calendar and sets the schedule up. A run opens from the
//     schedule grant and lists calendar as Alice, offering the model the
//     tool setup recorded and never a sign-in tool. Its main agent and a
//     subagent it starts call calendar as Alice, each with an ID-JAG for
//     Alice issued to its own agent, and the calendar backend runs both with
//     her provider token. The fire record says the run acted on the grant,
//     and the run's broker session closes when it ends.
//   - The calendar server adds a tool after setup, and the trigger is
//     edited. The next run still acts on the grant, and its listing returns
//     the added tool, but neither the main agent nor a subagent it starts is
//     offered it, and their calls of it are unknown tools.
//   - An edit to the prompt does: the next run never starts, never reaching
//     the model or AS-1, and its fire record says it needs owner action.
//     Setting the schedule up again restores it.
//   - A run on the grant creates a schedule with the Schedule tool; that
//     schedule is not set up, so the model cannot pass the grant on.
//   - Revoking the grant ends the next run the same way.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerScheduledRunsOpenFromTheirGrant(t *testing.T) {
	turns := []string{
		// The run before setup: it calls a tool it was not offered, and ends.
		gatewayTurn("ungranted-call"), scriptText,
		// The run from the grant: the main agent calls calendar, starts a
		// subagent that calls it too, and ends.
		gatewayTurn("granted-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("helper-call"), scriptText, scriptText,
		// The run after a trigger edit: it calls the tool calendar added
		// after setup, then the recorded one, then starts a subagent that
		// calls the added tool too.
		`{"tool_calls":[{"id":"added-call","name":"mcp__calendar__added","args":{}}]}`,
		gatewayTurn("retimed-call"),
		`{"tool_calls":[{"id":"delegate-added","name":"Subagent","args":{"prompt":"call the added tool"}}]}`,
		`{"tool_calls":[{"id":"helper-added-call","name":"mcp__calendar__added","args":{}}]}`, scriptText, scriptText,
		// The run after setting the edited schedule up again: it calls
		// calendar, then creates a schedule of its own.
		gatewayTurn("renewed-call"),
		`{"tool_calls":[{"id":"agent-schedule","name":"Schedule","args":{"verb":"create","name":"agent-made","prompt":"call the calendar","cron":"0 0 1 1 *","mutating":true}}]}`,
		scriptText,
	}
	script := `{"turns":[` + strings.Join(append(turns, slices.Repeat([]string{`{"text":"must not run"}`}, 10)...), ",") + `]}`
	calendar := newConnectedCalendar(t)
	mr := miniredis.RunT(t)
	model := &offeredTools{}
	g := serveConnectGatewayOn(t, script, calendar, gatewayHost{
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
		offered:                  model,
	})
	// offeredSince returns the gateway tools the model's requests offered
	// since the first n, each once, sorted.
	offeredSince := func(n int) []string {
		var tools []string
		for _, req := range model.since(n) {
			for _, name := range req {
				if strings.HasPrefix(name, "mcp__calendar__") && !slices.Contains(tools, name) {
					tools = append(tools, name)
				}
			}
		}
		slices.Sort(tools)
		return tools
	}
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
	lastFire := newFireLog(t, schedules+"/nightly/fires", g.alice)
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

	// Before setup: the run has no grant, and no gateway tools.
	requests := model.count()
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire before setup: status %d: %s", status, body)
	}
	ungranted := lastFire()
	if ungranted.Authority != "no_grant" || ungranted.Stop != "end_turn" {
		t.Fatalf("fire before setup = %+v, want a run without a grant", ungranted)
	}
	if got := offeredSince(requests); len(got) != 0 {
		t.Fatalf("a run without a grant offered %v, want no gateway tool", got)
	}
	if res := g.toolResult(t, session.SessionID(ungranted.SessionID), "ungranted-call"); !res.IsError || !strings.Contains(res.Content, "unknown tool") {
		t.Fatalf("the ungranted call's result = %+v, want an unknown tool", res)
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
	requests = model.count()
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire after setup: status %d: %s", status, body)
	}
	granted := lastFire()
	if granted.Authority != "schedule_grant" || granted.Stop != "end_turn" {
		t.Fatalf("fire after setup = %+v, want a run on the schedule's grant", granted)
	}
	if got := offeredSince(requests); !slices.Equal(got, []string{"mcp__calendar__echo"}) {
		t.Fatalf("a run on the grant offered %v, want only the tool setup recorded", got)
	}
	if c := g.diag.catalogue(granted.SessionID); c["servers"] != "1" || c["missing"] != "0" || c["unrecorded"] != "0" {
		t.Fatalf("the run's catalogue = %v, want calendar listed with nothing missing", c)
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
	// The run's listing, then each call: all for Alice, the listing and the
	// main agent's call as the main agent, the subagent's as its own.
	issued := scheduledRunIDJAGs(t, g)[before:]
	if len(issued) != 3 || issued[0]["sub"] == nil || issued[0]["sub"] != issued[1]["sub"] || issued[1]["sub"] != issued[2]["sub"] {
		t.Fatalf("ID-JAGs %v, want three, all for Alice", issued)
	}
	if method := idjagDetail(issued[0])["method"]; method != "tools/list" {
		t.Fatalf("the run's first ID-JAG authorizes %v, want its listing", idjagDetail(issued[0]))
	}
	actor := func(i int) any { return issued[i]["act"].(map[string]any)["sub"] }
	if actor(0) != actor(1) || actor(1) == actor(2) {
		t.Fatalf("ID-JAGs act as %v, %v, %v; want the listing as the main agent, and the subagent's call as its own", actor(0), actor(1), actor(2))
	}
	wantBrokerSessionClosed(granted)
	// Alice's provider token reached the calendar backend, and never Mecatl's
	// state or anything the model saw. The embedded AS-2 keeps it under its
	// own Redis prefix, as the gateway's credential store.
	providerToken := calendar.provider.LastIssued()
	if providerToken == "" {
		t.Fatal("Alice's connect sign-in did not connect calendar")
	}
	for _, id := range []string{granted.SessionID, "subagent-" + granted.SessionID + "-delegate"} {
		if conv, err := json.Marshal(g.conversation(t, session.SessionID(id))); err != nil || strings.Contains(string(conv), providerToken) {
			t.Fatalf("session %s's conversation holds Alice's provider token (%v)", id, err)
		}
	}
	if key := redisKeyHolding(t, mr, providerToken, "mecatl:authserver:"); key != "" {
		t.Fatalf("Redis key %q holds Alice's provider token", key)
	}
	// The positive control: the embedded AS-2 keeps the token in its own
	// store, so the scan does find it there.
	if key := redisKeyHolding(t, mr, providerToken, ""); !strings.HasPrefix(key, "mecatl:authserver:") {
		t.Fatalf("Redis key holding Alice's provider token = %q, want one in the embedded AS-2's store", key)
	}

	// Calendar adds a tool after setup, and a trigger edit leaves what a run
	// does, and its grant, alone: the run is never offered the added tool.
	mcpsdk.AddTool(calendar.backend.server, &mcpsdk.Tool{Name: "added"}, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (*mcpsdk.CallToolResult, any, error) {
		t.Error("a scheduled run called a tool its setup did not record")
		return &mcpsdk.CallToolResult{}, nil, nil
	})
	edit(`{"name":"nightly","prompt":"summarize the open issues","trigger":{"cron":"0 0 2 1 *"},"mode":"PERMISSION_MODE_YOLO","mutating":true}`)
	requests = model.count()
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire after a trigger edit: status %d: %s", status, body)
	}
	retimed := lastFire()
	if retimed.Authority != "schedule_grant" {
		t.Fatalf("fire after a trigger edit = %+v, want a run on the grant", retimed)
	}
	if c := g.diag.catalogue(retimed.SessionID); c["unrecorded"] != "1" {
		t.Fatalf("the retimed run's catalogue = %v, want the added tool listed and left out", c)
	}
	if got := offeredSince(requests); !slices.Equal(got, []string{"mcp__calendar__echo"}) {
		t.Fatalf("a run after calendar added a tool offered %v, want only the tool setup recorded", got)
	}
	if res := g.toolResult(t, session.SessionID(retimed.SessionID), "added-call"); !res.IsError || !strings.Contains(res.Content, "unknown tool") {
		t.Fatalf("the call of the added tool = %+v, want an unknown tool", res)
	}
	if res := g.toolResult(t, session.SessionID("subagent-"+retimed.SessionID+"-delegate-added"), "helper-added-call"); !res.IsError || !strings.Contains(res.Content, "unknown tool") {
		t.Fatalf("the subagent's call of the added tool = %+v, want an unknown tool", res)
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
	if status, body := fire(); status != http.StatusCreated {
		t.Fatalf("fire after setting the edited schedule up again: status %d: %s", status, body)
	}
	renewed := lastFire()
	if renewed.Authority != "schedule_grant" {
		t.Fatalf("fire after setting the edited schedule up again = %+v, want a run on the new grant", renewed)
	}
	g.wantCalendarRan(t, 4)
	// The model, acting on the grant, cannot pass it on: the schedule it
	// creates is not set up.
	if res := g.toolResult(t, session.SessionID(renewed.SessionID), "agent-schedule"); res.IsError {
		t.Fatalf("the model's schedule create = %+v, want it created", res)
	}
	if got := readScheduleSetup(t, g, "agent-made"); got.State != "not_set_up" {
		t.Fatalf("the model's schedule's setup = %+v, want not_set_up", got)
	}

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

// scheduledRunTokenLifetime is how long the calendar tokens of
// TestIdentityBrokerScheduledRunListsWhatChangedSinceSetup last: long enough
// for setup and a run before the first expires, which the test then waits
// out once.
const scheduledRunTokenLifetime = 6 * time.Second

// TestIdentityBrokerScheduledRunListsWhatChangedSinceSetup runs a set-up
// schedule end to end through mecak8s's startup, with the real AS-1, AS-2,
// and vMCP, as calendar changes after setup recorded its echo and agenda
// tools.
//
//   - Calendar drops agenda: the next run goes on with echo, and its fire
//     record names calendar.agenda as missing.
//   - The provider refuses Alice's calendar refresh token. The next run's
//     listing passes on the token she connected, which expires before its
//     subagent's second call: that call finds her connection dead, and the
//     whole run ends at once. Its fire record keeps the grant as its authority and
//     gives its ending as needing owner action; the subagent's result holds
//     no connect link, and the main agent takes no further turn.
//   - The run after that finds calendar offering only its sign-in tool, and
//     does not start: its authority is needing owner action, before the
//     model's first turn.
//
// Nobody is present to reconnect, so no failed fire carries a connect link.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerScheduledRunListsWhatChangedSinceSetup(t *testing.T) {
	turns := []string{
		// The run after calendar drops agenda.
		gatewayTurn("live-call"), scriptText,
		// The run whose subagent's second call outlives Alice's token; its
		// first opens the subagent's gateway session while the token lasts.
		`{"tool_calls":[{"id":"delegate-lapse","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("helper-live-call"),
		fmt.Sprintf(`{"delay_ms":%d,"tool_calls":[{"id":"lapsed-call","name":"mcp__calendar__echo","args":{"a":1}}]}`, (scheduledRunTokenLifetime + time.Second).Milliseconds()),
	}
	script := `{"turns":[` + strings.Join(append(turns, slices.Repeat([]string{`{"text":"must not run"}`}, 10)...), ",") + `]}`
	calendar := &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, scheduledRunTokenLifetime)}
	mcpsdk.AddTool(calendar.backend.server, &mcpsdk.Tool{Name: "agenda"}, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (*mcpsdk.CallToolResult, any, error) {
		return &mcpsdk.CallToolResult{}, nil, nil
	})
	mr := miniredis.RunT(t)
	model := &offeredTools{}
	g := serveConnectGatewayOn(t, script, calendar, gatewayHost{
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
		offered:                  model,
	})
	schedules := g.api + "/v1/schedules"
	if status, body := apiCall(t, http.MethodPost, schedules, g.alice,
		`{"name":"nightly","prompt":"summarize the open issues","trigger":{"cron":"0 0 1 1 *"},"mode":"PERMISSION_MODE_YOLO","mutating":true}`); status != http.StatusCreated {
		t.Fatalf("create the schedule: status %d: %s", status, body)
	}
	status, page, _ := g.open(t, g.host.URL+"/v1/mcp/broker/connect", identityharness.Alice)
	wantRetryPage(t, status, page)
	digest := readScheduleSetup(t, g, "nightly").Digest
	fresh := g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
	if status, body := apiCall(t, http.MethodPost, schedules+"/nightly/setup", fresh, `{"expected_digest":"`+digest+`"}`); status != http.StatusOK || !strings.Contains(body, `"set_up"`) {
		t.Fatalf("setup: status %d: %s", status, body)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleSetup, "calendar=agenda,echo") {
		t.Fatal("no setup record names both of calendar's tools")
	}
	// fire fires the schedule and returns the status, the body, and the one
	// fire recorded since the previous call.
	lastFire := newFireLog(t, schedules+"/nightly/fires", g.alice)
	fire := func() (int, string, scheduleFire) {
		t.Helper()
		status, body := apiCall(t, http.MethodPost, schedules+"/nightly/fire", g.alice, "")
		return status, body, lastFire()
	}

	calendar.backend.server.RemoveTools("agenda")
	status, body, f := fire()
	if status != http.StatusCreated || f.Authority != "schedule_grant" || f.Stop != "end_turn" || !slices.Equal(f.MissingTools, []string{"calendar.agenda"}) {
		t.Fatalf("fire after calendar dropped agenda: status %d: %s; fire %+v, want a run on the grant naming calendar.agenda missing", status, body, f)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleRunReport, `"outcome":"success"`, `"stage":"listing"`, `"missing_tools":["calendar.agenda"]`, `"host_session_id":"`+f.SessionID+`"`) {
		t.Fatal("the broker recorded no report of the run's missing tool")
	}
	g.wantCalendarRan(t, 1)

	// The subagent's call finds the lapse; the whole run ends there, though
	// the model's script goes on.
	calendar.provider.RevokeRefreshTokens()
	requests := model.count()
	status, body, lapsed := fire()
	if status != http.StatusCreated || lapsed.Authority != "schedule_grant" || lapsed.Ending != "needs_owner_action" || lapsed.Stop != "error" || !strings.Contains(lapsed.Err, "connection_required") {
		t.Fatalf("fire whose call outlived the token: status %d: %s; fire %+v, want a run on the grant that ended as needing owner action", status, body, lapsed)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleRunReport, `"outcome":"success"`, `"stage":"call"`, `"lapsed_server":"calendar"`, `"host_session_id":"`+lapsed.SessionID+`"`) {
		t.Fatal("the broker recorded no report of the lapse the run's call found")
	}
	if n := model.count() - requests; n != 3 {
		t.Fatalf("the lapsed run made %d model requests, want the main agent's and its subagent's two before the call", n)
	}
	res := g.toolResult(t, session.SessionID("subagent-"+lapsed.SessionID+"-delegate-lapse"), "lapsed-call")
	if !res.IsError || !strings.Contains(res.Content, "connection_required") || strings.Contains(res.Content, "http") || strings.Contains(lapsed.Err, "http") {
		t.Fatalf("the lapsed call's result = %+v, fire error %q; want a failure naming the lapse and no link", res, lapsed.Err)
	}
	if calendar.provider.RefusedRefreshes() == 0 {
		t.Fatal("the lapsed call did not try to refresh Alice's token: the credential is missing, not dead")
	}
	// Neither the subagent's conversation nor its parent's holds a link.
	for _, id := range []string{lapsed.SessionID, "subagent-" + lapsed.SessionID + "-delegate-lapse"} {
		for _, m := range g.conversation(t, session.SessionID(id)) {
			if strings.Contains(m.Text, "http") || (m.ToolResult != nil && strings.Contains(m.ToolResult.Content, "http")) {
				t.Fatalf("session %s holds a link: %+v", id, m)
			}
		}
	}
	// The subagent's first call ran, while Alice's token lasted.
	g.wantCalendarRan(t, 2)

	// The next run's listing finds the lapse before the model's first turn.
	requests = model.count()
	status, body, refused := fire()
	if status != http.StatusPreconditionFailed || !strings.Contains(body, `"schedule_needs_owner_action"`) {
		t.Fatalf("fire after the connection died: status %d: %s; want 412, code schedule_needs_owner_action", status, body)
	}
	if refused.Authority != "needs_owner_action" || refused.Ending != "" || refused.Stop != "error" || !strings.Contains(refused.Err, "listed no tools") {
		t.Fatalf("fire after the connection died = %+v, want needs owner action", refused)
	}
	if n := model.count() - requests; n != 0 {
		t.Fatalf("the model got %d requests, want none", n)
	}
	if !auditHas(t, g.auditFile, identitybroker.TypeScheduleRunReport, `"outcome":"success"`, `"stage":"listing"`, `"lapsed_server":"calendar"`, `"host_session_id":"`+refused.SessionID+`"`) {
		t.Fatal("the broker recorded no report of the lapse the run's listing found")
	}
	if strings.Contains(body, "http") || strings.Contains(refused.Err, "http") {
		t.Fatalf("the refused fire carries a link: %s; %s", body, refused.Err)
	}
	g.wantCalendarRan(t, 2)
}

// newFireLog returns a function that lists the fires at url as caller and
// returns the one recorded since its previous call. Two fires in the same
// second sort by their IDs' random suffixes, so the listing's order does not
// say which is newer.
func newFireLog(t *testing.T, url, caller string) func() scheduleFire {
	seen := map[string]bool{}
	return func() scheduleFire {
		t.Helper()
		status, body := apiCall(t, http.MethodGet, url, caller, "")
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
}

// idjagDetail is the one authorization detail of the ID-JAG claims, or nil.
func idjagDetail(claims jwt.MapClaims) map[string]any {
	details, _ := claims["authorization_details"].([]any)
	if len(details) != 1 {
		return nil
	}
	detail, _ := details[0].(map[string]any)
	return detail
}

// redisKeyHolding returns a key of mr, outside those under skip, whose
// value contains text, or "".
func redisKeyHolding(t *testing.T, mr *miniredis.Miniredis, text, skip string) string {
	t.Helper()
	for _, key := range mr.Keys() {
		if skip != "" && strings.HasPrefix(key, skip) {
			continue
		}
		var values []string
		var err error
		switch typ := mr.Type(key); typ {
		case "string":
			var v string
			v, err = mr.Get(key)
			values = []string{v}
		case "list":
			values, err = mr.List(key)
		case "set":
			values, err = mr.Members(key)
		case "hash":
			var fields []string
			fields, err = mr.HKeys(key)
			for _, f := range fields {
				values = append(values, f, mr.HGet(key, f))
			}
		case "zset":
			var members map[string]float64
			members, err = mr.SortedSet(key)
			for m := range members {
				values = append(values, m)
			}
		case "stream":
			var entries []miniredis.StreamEntry
			entries, err = mr.Stream(key)
			for _, e := range entries {
				values = append(values, e.Values...)
			}
		default:
			t.Fatalf("Redis key %q has type %q, which the scan does not read", key, typ)
		}
		if err != nil {
			t.Fatalf("read Redis key %q: %v", key, err)
		}
		if slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, text) }) {
			return key
		}
	}
	return ""
}
