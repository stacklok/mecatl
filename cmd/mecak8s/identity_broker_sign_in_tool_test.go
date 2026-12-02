package main

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// signInToolScript is a mock model that calls calendar's sign-in tool, then
// calendar's echo, on two prompts.
const signInToolScript = `{"turns":[
  {"tool_calls":[{"id":"call-sign-in","name":"mcp__calendar__sign_in","args":{}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-calendar","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// TestIdentityBrokerSignInToolConnectsASkippedProvider runs #2973 end to end
// through mecak8s's startup, with the real AS-1, AS-2, and vMCP. Alice signs
// in at the gateway through Mecatl's connect link and cancels the calendar
// provider's consent, so only tasks is connected. Her workspace enrollment
// then completes at once: tasks' tools beside calendar's sign-in tool, not
// calendar's tools. The model calls the sign-in tool, which returns AS-2's
// connect link for the calendar provider alone. Alice opens it, signs in at
// the company IdP with no consent page, and connects calendar. Refreshing the
// session's MCP tools enrolls again, replacing the sign-in tool with
// calendar's echo, and the model's calendar call runs with the token she
// just connected.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerSignInToolConnectsASkippedProvider(t *testing.T) {
	g := serveSkippedProviderGateway(t, signInToolScript, time.Hour)
	id := g.createSession(t, g.alice)

	pending := enroll(t, g.connectGateway, id, "connect")
	if pending.Status != "pending" {
		t.Fatalf("connect before Alice signed in at the gateway = %+v, want pending", pending)
	}
	g.calendar.provider.Deny()
	status, page, _ := g.open(t, pending.PresentationURL, identityharness.Alice)
	wantRetryPage(t, status, page)
	if g.calendar.provider.LastIssued() != "" || g.tasks.provider.LastIssued() == "" {
		t.Fatal("Alice's sign-in did not skip calendar and connect tasks")
	}

	// The unconnected calendar server does not hold up the enrollment.
	if connected := enroll(t, g.connectGateway, id, pending.ID+"/retry"); connected.Status != "connected" {
		t.Fatalf("connect after Alice skipped calendar = %+v, want connected", connected)
	}
	g.wantTools(t, id, []string{"mcp__calendar__sign_in", "mcp__tasks__echo"}, []string{"mcp__calendar__echo"})

	// The sign-in tool returns the calendar provider's connect link.
	promptApprovingAsks(t, g.api, g.alice, id, "use the calendar", nil)
	link := g.host.URL + "/v1/mcp/broker/oauth/connect?provider=" + calendarProvider
	want := "MCP gateway call not run: the user must connect their calendar account at the gateway: " + link +
		". Once connected, they refresh the session's MCP tools to use the calendar tools (code connection_required)."
	if res := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, "call-sign-in"); res == nil || !res.IsError || res.Content != want {
		t.Fatalf("the sign-in call's result = %+v, want connection_required with the calendar provider's link", res)
	}

	// Alice opens it: the company IdP, then the calendar provider.
	g.calendar.provider.Allow()
	status, page = g.connectProvider(t, link, identityharness.Alice)
	if status != http.StatusOK || !strings.Contains(page, "Connected.") {
		t.Fatalf("the calendar connect link ended with status %d, page %q; want AS-2's connected page", status, page)
	}
	connected := g.calendar.provider.LastIssued()
	if connected == "" {
		t.Fatal("the connect link did not connect the calendar provider")
	}

	// /mcp-refresh: enrolling again replaces the sign-in tool with
	// calendar's tools, whole.
	if again := enroll(t, g.connectGateway, id, "connect"); again.Status != "connected" || again.ID == pending.ID {
		t.Fatalf("refreshing the session's MCP tools = %+v, want a new connected enrollment", again)
	}
	g.wantTools(t, id, []string{"mcp__calendar__echo", "mcp__tasks__echo"}, []string{"mcp__calendar__sign_in"})

	promptApprovingAsks(t, g.api, g.alice, id, "use the calendar again", nil)
	if res := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, "call-calendar"); res == nil || res.IsError || res.Content != calendarResult {
		t.Fatalf("the calendar call after the refresh = %+v, want the backend's", res)
	}
	if ran := g.calendar.backend.calls(); !slices.Equal(ran, []string{"Bearer " + connected}) {
		t.Fatalf("the calendar backend ran calls with %v; want one, with the token Alice connected through the link", ran)
	}
}

// wantTools fails t unless Alice's session id's authority holds every tool in
// want and none in absent.
func (g *connectGateway) wantTools(t *testing.T, id string, want, absent []string) {
	t.Helper()
	owner := session.WithPrincipal(t.Context(), &session.Principal{Issuer: g.h.IdP.Issuer(), Subject: identityharness.Alice, GrantType: session.GrantTypeUser})
	sess, err := g.built.Service.GetSession(owner, session.SessionID(id))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	authority, bound := sess.BoundAuthority()
	tools := authority.CapabilitySet.Tools
	for _, name := range want {
		if !bound || !slices.Contains(tools, name) {
			t.Fatalf("the session's tools = %v (bound %t), want %s", tools, bound, name)
		}
	}
	for _, name := range absent {
		if slices.Contains(tools, name) {
			t.Fatalf("the session's tools = %v, want no %s", tools, name)
		}
	}
}

// connectProvider opens link, AS-2's connect link for one provider, in a new
// browser where user signs in at the company IdP, following every redirect,
// and returns the final status and page.
func (g *connectGateway) connectProvider(t *testing.T, link, user string) (int, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: g.browserRoots, MinVersion: tls.VersionTLS12}}}
	g.h.IdP.SignInNextAs(user)
	defer g.h.IdP.ClearSignInNextAs()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("open the provider's connect link: %v", err)
	}
	page, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(page)
}
