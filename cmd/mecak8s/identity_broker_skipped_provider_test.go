package main

import (
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
)

// skippedProviderGateway is a connectGateway with a tasks route beside
// calendar, each behind its own provider and backend. AS-2's sign-in chain
// is the company IdP, then calendar's provider, then tasks'.
type skippedProviderGateway struct {
	*connectGateway
	tasks *connectedCalendar
}

// serveSkippedProviderGateway starts a skippedProviderGateway whose mock
// model follows script, with calendar's provider tokens from a sign-in
// lasting calendarLifetime.
func serveSkippedProviderGateway(t *testing.T, script string, calendarLifetime time.Duration) *skippedProviderGateway {
	t.Helper()
	calendar := &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, calendarLifetime)}
	tasks := newConnectedCalendar(t)
	g := serveConnectGatewayWith(t, script, calendar, map[string]*connectedCalendar{"tasks": tasks})
	return &skippedProviderGateway{connectGateway: g, tasks: tasks}
}

// call prompts Alice's session id once, the model making one gateway call,
// and returns that call's diagnostics.
func (g *skippedProviderGateway) call(t *testing.T, id, prompt string) map[string]string {
	t.Helper()
	before := len(g.diag.operations(id))
	if asks := promptApprovingAsks(t, g.api, g.alice, id, prompt, nil); asks != 0 {
		t.Fatalf("the run for %q asked %d times, want none", prompt, asks)
	}
	ops := g.diag.operations(id)
	if len(ops) != before+1 {
		t.Fatalf("gateway call diagnostics name operations %v after %q, want one more", ops, prompt)
	}
	return g.diag.call(ops[len(ops)-1])
}

// wantRan fails t unless the call whose diagnostics are got, call in
// Alice's session id, completed with route's backend's result, and route's
// backend ran n calls, each with the provider token Alice connected for it.
func (g *skippedProviderGateway) wantRan(t *testing.T, route *connectedCalendar, id string, call session.ToolCallID, got map[string]string, n int) {
	t.Helper()
	g.wantCompletedCall(t, got["operation"], got)
	if res := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, call); res == nil || res.IsError || res.Content != calendarResult {
		t.Fatalf("the result of %s = %+v, want the backend's", call, res)
	}
	want := slices.Repeat([]string{"Bearer " + route.provider.LastIssued()}, n)
	if ran := route.backend.calls(); !slices.Equal(ran, want) {
		t.Fatalf("the backend of %s ran %d calls; want %d, each with the provider token Alice connected", call, len(ran), n)
	}
}

// wantCalendarNotConnected fails t unless the calendar call whose
// diagnostics are got, call in Alice's session id, failed the way a call
// fails for a provider Alice has not connected: the vMCP keeps the backend
// pending in the call's session, with no tools, so it refuses the call as a
// tool it does not route (403, tool_not_found) before reaching the backend,
// which has still run only ran calls, and never answers 401 for the gateway
// token.
func (g *skippedProviderGateway) wantCalendarNotConnected(t *testing.T, id string, call session.ToolCallID, got map[string]string, ran int) {
	t.Helper()
	if got["code"] != "tool_not_found" || got["outcome"] != "refused" || got["http_status"] != "403" {
		t.Fatalf("calendar call %s diagnostics %v; want one attempt the vMCP refused with 403", call, got)
	}
	if reasons := g.refusals.reasons(got["operation"]); !slices.Equal(reasons, []string{"tool_not_found"}) {
		t.Fatalf("the vMCP refused calendar call %s for %v; want only tool_not_found", call, reasons)
	}
	const refused = "MCP gateway call not run: the gateway does not offer this tool to the user now, for example because they have not connected the account its server needs; refreshing the session's MCP tools shows what it offers; it is not retried (code tool_not_found)."
	if res := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, call); res == nil || !res.IsError || res.Content != refused {
		t.Fatalf("the result of %s = %+v, want the gateway's refusal", call, res)
	}
	if n := len(g.calendar.backend.calls()); n != ran {
		t.Fatalf("the calendar backend ran %d calls, want %d", n, ran)
	}
}

// skippedAtFirstSignInScript is a mock model that calls tasks' echo, then
// tasks' echo again, then calendar's, on three prompts.
const skippedAtFirstSignInScript = `{"turns":[
  {"tool_calls":[{"id":"call-before","name":"mcp__tasks__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-tasks","name":"mcp__tasks__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-calendar","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// TestIdentityBrokerConnectSkipsACancelledProvider runs a first sign-in at
// the embedded gateway through the connect link in which Alice cancels the
// calendar provider's consent: AS-2 skips that leg, connects tasks after
// it, and completes the sign-in, so the callback asks her to retry. Her
// tasks call then runs with the tasks token she connected, and her calendar
// call fails without reaching the calendar backend, as for a provider she
// never connected (wantCalendarNotConnected).
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerConnectSkipsACancelledProvider(t *testing.T) {
	g := serveSkippedProviderGateway(t, skippedAtFirstSignInScript, time.Hour)
	id := g.createSession(t, g.alice)
	g.call(t, id, "call tasks")
	link := g.wantConnectLink(t, identityharness.Alice, id, "call-before")

	g.calendar.provider.Deny()
	status, page, _ := g.open(t, link, identityharness.Alice)
	wantRetryPage(t, status, page)
	if n := g.calendar.provider.Authorizations(); n != 1 || g.calendar.provider.LastIssued() != "" {
		t.Fatalf("the sign-in asked the calendar provider %d times and got token %q; want one cancelled authorization", n, g.calendar.provider.LastIssued())
	}
	if g.tasks.provider.LastIssued() == "" {
		t.Fatal("the sign-in did not go on to connect tasks after the cancelled calendar provider")
	}

	g.wantRan(t, g.tasks, id, "call-tasks", g.call(t, id, "call tasks again"), 1)
	g.wantCalendarNotConnected(t, id, "call-calendar", g.call(t, id, "call the calendar"), 0)
}

// skippedWithDeadCredentialScript is a mock model that calls tasks' echo,
// then calendar's three times with tasks' between the last two, on five
// prompts.
const skippedWithDeadCredentialScript = `{"turns":[
  {"tool_calls":[{"id":"call-before","name":"mcp__tasks__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-calendar-live","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-calendar-dead","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-tasks","name":"mcp__tasks__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-calendar-skipped","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// calendarLifetime is how long the calendar tokens of the dead-credential
// test last: long enough for its first sign-in and calendar call, short
// enough to wait out.
const calendarLifetime = 3 * time.Second

// calendarProvider is AS-2's name for the calendar route's provider.
const calendarProvider = "calendar"

// wantCalendarConnectionRequired fails t unless the calendar call whose
// diagnostics are got, call in Alice's session id, failed the way a call
// fails for a dead provider credential of a backend the vMCP already listed
// in the session: the vMCP admits the gateway token, cannot refresh the
// credential, and answers the call with a URL elicitation carrying AS-2's
// connect link for the calendar provider alone, before reaching the backend,
// which has still run only ran calls. The gateway token is never answered
// with 401.
func (g *skippedProviderGateway) wantCalendarConnectionRequired(t *testing.T, id string, call session.ToolCallID, got map[string]string, ran int) {
	t.Helper()
	if got["code"] != "connection_required" || got["outcome"] != "refused" || got["http_status"] != "200" {
		t.Fatalf("calendar call %s diagnostics %v; want one attempt the vMCP answered with a URL elicitation", call, got)
	}
	if reasons := g.refusals.reasons(got["operation"]); len(reasons) != 0 {
		t.Fatalf("the vMCP refused calendar call %s for %v; want it admitted", call, reasons)
	}
	link := g.host.URL + "/v1/mcp/broker/oauth/connect?provider=" + calendarProvider
	want := "MCP gateway call not run: connect your calendar account at the gateway, then retry: " + link + " (code connection_required)."
	if res := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, call); res == nil || !res.IsError || res.Content != want {
		t.Fatalf("the result of %s = %+v, want connection_required with the calendar provider's connect link", call, res)
	}
	if n := len(g.calendar.backend.calls()); n != ran {
		t.Fatalf("the calendar backend ran %d calls, want %d", n, ran)
	}
}

// TestIdentityBrokerConnectSkipsAProviderWithADeadCredential: Alice
// connected calendar and tasks at her first sign-in, and her calendar call
// runs. Her calendar token then expires and its refresh is refused, so her
// next calendar call fails with the calendar provider's connect link
// (wantCalendarConnectionRequired). She signs in
// again through the connect link, where AS-2 asks the calendar provider
// again for the dead credential, and she cancels it: AS-2 skips the leg and
// keeps the dead credential. Her tasks call still runs, and her calendar
// call fails exactly as it did before she signed in again: AS-2's gateway
// tokens are delegated, so the vMCP's token validator loads no provider
// credential for them and never answers 401 for the dead one, and only
// calendar's calls read it.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerConnectSkipsAProviderWithADeadCredential(t *testing.T) {
	g := serveSkippedProviderGateway(t, skippedWithDeadCredentialScript, calendarLifetime)
	id := g.createSession(t, g.alice)
	g.call(t, id, "call tasks")
	link := g.wantConnectLink(t, identityharness.Alice, id, "call-before")
	status, page, _ := g.open(t, link, identityharness.Alice)
	signedIn := time.Now()
	wantRetryPage(t, status, page)
	if g.calendar.provider.LastIssued() == "" || g.tasks.provider.LastIssued() == "" {
		t.Fatal("Alice's first sign-in did not connect both providers")
	}
	tasksToken := g.tasks.provider.LastIssued()
	g.wantRan(t, g.calendar, id, "call-calendar-live", g.call(t, id, "call the calendar"), 1)
	// A run slower than the calendar token's lifetime would have refreshed
	// it for an hour, and the credential would not die below.
	if refreshed := g.calendar.provider.Refreshed(); len(refreshed) != 0 {
		t.Fatalf("the calendar token was refreshed %d times before it was revoked, want none: the run outlived its %s lifetime", len(refreshed), calendarLifetime)
	}

	// The calendar credential dies: its token expires, and its refresh token
	// is refused.
	g.calendar.provider.RevokeRefreshTokens()
	time.Sleep(time.Until(signedIn.Add(calendarLifetime + 200*time.Millisecond)))
	g.wantCalendarConnectionRequired(t, id, "call-calendar-dead", g.call(t, id, "call the calendar again"), 1)
	if g.calendar.provider.RefusedRefreshes() == 0 {
		t.Fatal("the calendar call after the token expired did not try to refresh it: the credential is missing, not dead")
	}

	g.calendar.provider.Deny()
	status, page, _ = g.open(t, link, identityharness.Alice)
	wantRetryPage(t, status, page)
	if n := g.calendar.provider.Authorizations(); n != 2 {
		t.Fatalf("the calendar provider was asked for %d authorizations, want 2: the second sign-in asks again for the dead credential", n)
	}
	if g.tasks.provider.Authorizations() != 1 || g.tasks.provider.LastIssued() != tasksToken {
		t.Fatal("the second sign-in asked the tasks provider again, though its credential is live")
	}

	g.wantRan(t, g.tasks, id, "call-tasks", g.call(t, id, "call tasks"), 1)
	g.wantCalendarConnectionRequired(t, id, "call-calendar-skipped", g.call(t, id, "call the calendar a third time"), 1)
}
