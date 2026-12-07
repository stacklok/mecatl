package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// connectCallScript is a mock model that calls the gateway route's echo
// tool on each of two prompts.
const connectCallScript = `{"turns":[
  {"tool_calls":[{"id":"call-before","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-after","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// connectGateway is mecak8s with the real AS-1 and the real embedded AS-2,
// its gateway's host a loopback TLS server in front of mecak8s's HTTP
// listener, as an ingress terminating TLS is, so the browser reaches the MCP
// broker's routes through the mux mecak8s serves. The company IdP gives
// AS-2's registration subs of its own, as Entra ID does
// (serveGatewayIdentityBrokerAt), so only the identifying claim names a user
// the same at AS-1 and AS-2. Its calendar route points at a loopback
// provider and backend (calendarAuthorityLoader); its other stand-ins are
// listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
type connectGateway struct {
	*gatewayServe
	diag     *gatewayCallDiagnostics
	provider *as2signin.TokenProvider
	// host is the gateway's host, forwarding to mecak8s's HTTP listener;
	// browserRoots verify it and the company IdP.
	host         *httptest.Server
	browserRoots *x509.CertPool
	// tokenRequests counts the requests to AS-2's token endpoint the
	// gateway's host served.
	tokenRequests atomic.Int32
}

// serveConnectGateway starts a connectGateway whose mock model follows
// script.
func serveConnectGateway(t *testing.T, script string) *connectGateway {
	t.Helper()
	return serveConnectGatewayWith(t, script, newConnectedCalendar(t), nil)
}

// serveConnectGatewayWith is serveConnectGateway with the calendar route
// served by calendar, and the protected routes in routes beside it
// (gatewayHost.routes).
func serveConnectGatewayWith(t *testing.T, script string, calendar *connectedCalendar, routes map[string]*connectedCalendar) *connectGateway {
	t.Helper()
	return serveConnectGatewayOn(t, script, calendar, gatewayHost{routes: routes})
}

// serveConnectGatewayOn is serveConnectGatewayWith with host's routes,
// AS-1 settings, and flags; the test serves host's origin.
func serveConnectGatewayOn(t *testing.T, script string, calendar *connectedCalendar, host gatewayHost) *connectGateway {
	t.Helper()
	g := &connectGateway{diag: &gatewayCallDiagnostics{}, provider: calendar.provider}

	// The gateway's host forwards to mecak8s's HTTP listener once mecak8s
	// serves, keeping the request's Host as an ingress does.
	var forward atomic.Pointer[httputil.ReverseProxy]
	g.host = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mcp/broker/oauth/token" {
			g.tokenRequests.Add(1)
		}
		if proxy := forward.Load(); proxy != nil {
			proxy.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	g.host.StartTLS()
	t.Cleanup(g.host.Close)
	roots := x509.NewCertPool()
	roots.AddCert(g.host.Certificate())

	scriptFile := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(scriptFile, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	host.origin = g.host.URL
	g.gatewayServe = serveGatewayIdentityBrokerAt(t, &host, "", []string{"--mock-script", scriptFile},
		func(cfg *app.Config) {
			cfg.Diagnostics = g.diag
			if host.offered != nil {
				host.offered.inner, cfg.MockProvider = cfg.MockProvider, host.offered
			}
		}, calendar)
	listener, err := url.Parse(g.api)
	if err != nil {
		t.Fatal(err)
	}
	forward.Store(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(listener)
			r.Out.Host = r.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// A browser that gave up on the request is not a forwarding
			// failure.
			if r.Context().Err() == nil {
				t.Errorf("the gateway's host could not forward %s %s to mecak8s: %v", r.Method, r.URL.Path, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	})
	g.browserRoots = roots.Clone()
	if !g.browserRoots.AppendCertsFromPEM(readFileBytes(t, g.h.WriteCACert(t, t.TempDir()))) {
		t.Fatal("the harness CA certificate does not parse")
	}
	return g
}

// createSession creates a session for the user token signs in.
func (g *connectGateway) createSession(t *testing.T, token string) string {
	t.Helper()
	status, body := apiCall(t, http.MethodPost, g.api+"/v1/sessions", token, "{}")
	var created struct {
		ID string `json:"session_id"`
	}
	if status != http.StatusCreated && status != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil || created.ID == "" {
		t.Fatalf("create a session: status %d: %s", status, body)
	}
	return created.ID
}

// connectLink is the connect link on the gateway's host, the same for every
// user, and the result of a call that needs its user to open it:
// connection_required, worded for signing in at the gateway and for being
// asked again.
func (g *connectGateway) connectLink() (link, result string) {
	link = g.host.URL + "/v1/mcp/broker/connect"
	return link, "MCP gateway call not run: sign in at the gateway to connect your accounts; if you're asked again, you signed in with a different company account: sign out of it and open the new link, then retry: " +
		link + " (code connection_required)."
}

// wantConnectLink fails unless call callID in user's session id ended with
// the connect link in the session's history (connectLink), which it returns.
func (g *connectGateway) wantConnectLink(t *testing.T, user, id string, callID session.ToolCallID) string {
	t.Helper()
	got := connectToolResult(t, g.gatewayServe, user, id, callID)
	link, want := g.connectLink()
	if got == nil || !got.IsError || got.Content != want {
		t.Fatalf("the call's result = %+v, want connection_required with the connect link", got)
	}
	return link
}

// promptForConnectLink prompts user's session id with text, as token, and
// fails unless the run asked nothing and call callID ended with the connect
// link in the result the prompt's stream sent, as a client sees it first,
// and in the session's history. It returns the link.
func (g *connectGateway) promptForConnectLink(t *testing.T, token, user, id, text string, callID session.ToolCallID) string {
	t.Helper()
	asks, streamed := promptStreamingResults(t, g.api, token, id, text, nil)
	if asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	_, want := g.connectLink()
	if got, ok := streamed[callID]; !ok || !got.IsError || got.Content != want {
		t.Fatalf("the streamed result of call %s = %+v (streamed: %t), want connection_required with the connect link", callID, got, ok)
	}
	return g.wantConnectLink(t, user, id, callID)
}

// open opens link in a new browser where user signs in at the company IdP,
// following every redirect, and returns the final status and page, and the
// consent pages the browser was shown.
func (g *connectGateway) open(t *testing.T, link, user string) (int, string, *consentPageWatch) {
	t.Helper()
	consent := &consentPageWatch{base: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: g.browserRoots, MinVersion: tls.VersionTLS12}}}
	// ToolHive binds the sign-in to the browser with a cookie.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: consent}
	g.h.IdP.SignInNextAs(user)
	defer g.h.IdP.ClearSignInNextAs()
	// The link redirects to AS-2's authorization endpoint; checking it keeps
	// a count of no consent pages from passing because the link led elsewhere.
	start := *browser
	start.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	redirect, err := start.Do(request)
	if err != nil {
		t.Fatalf("open the connect link: %v", err)
	}
	_ = redirect.Body.Close()
	if redirect.StatusCode != http.StatusFound {
		t.Fatalf("the connect link answered %d, want a redirect to AS-2", redirect.StatusCode)
	}
	location, err := url.Parse(redirect.Header.Get("Location"))
	if err != nil || !strings.HasSuffix(location.Path, "/oauth/authorize") {
		t.Fatalf("the connect link redirected to %q (%v), want AS-2's authorization endpoint", redirect.Header.Get("Location"), err)
	}
	if request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, location.String(), nil); err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("sign in through the connect link: %v", err)
	}
	page, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(page), consent
}

// TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn runs the
// connect link end to end through mecak8s's startup, with the real AS-1 and
// the real embedded AS-2: Alice has never signed in at the gateway, so her
// session's gateway call ends with connection_required, worded for signing
// in and carrying the connect link. She opens the link in a browser,
// signs in through the company IdP and the calendar's provider (AS-2 shows
// no consent page to the connect client), and the callback's page asks her
// to retry; nothing redeems the sign-in's code. Her retry runs with the
// provider token she connected: AS-2 finds her under oid, though the company
// IdP gave AS-2 a sub for her that is not her session owner's.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn(t *testing.T) {
	g := serveConnectGateway(t, connectCallScript)
	id := g.createSession(t, g.alice)

	// Before Alice signed in at the gateway: connection_required with the
	// connect link, streamed and stored, and the call is not sent.
	link := g.promptForConnectLink(t, g.alice, identityharness.Alice, id, "call the calendar", "call-before")
	ops := g.diag.operations(id)
	if len(ops) != 1 {
		t.Fatalf("gateway call diagnostics name operations %v, want the one call's", ops)
	}
	if got := g.diag.call(ops[0]); got["code"] != "connection_required" || got["broker_reason"] != string(identitybroker.ReasonSubjectUnknown) || got["attempts"] != "" {
		t.Fatalf("gateway call %s diagnostics %v; want connection_required for subject_unknown with no attempt", ops[0], got)
	}

	// Alice opens the link: the company IdP and the calendar's provider sign
	// her in, without a consent page, and the page asks her to retry.
	status, page, consent := g.open(t, link, identityharness.Alice)
	wantRetryPage(t, status, page)
	if n := consent.pages.Load(); n != 0 {
		t.Fatalf("AS-2 showed ToolHive's consent page %d times during the connect sign-in, want none: the connect client is exempt", n)
	}
	if n := g.tokenRequests.Load(); n != 0 {
		t.Fatalf("AS-2's token endpoint got %d requests during the connect sign-in, want none", n)
	}
	connected := g.provider.LastIssued()
	if connected == "" {
		t.Fatal("the sign-in did not connect the calendar's provider")
	}

	// The retry runs with Alice's own provider credential.
	if asks := promptApprovingAsks(t, g.api, g.alice, id, "try again", nil); asks != 0 {
		t.Fatalf("the retry asked %d times, want none", asks)
	}
	if got := connectToolResult(t, g.gatewayServe, identityharness.Alice, id, "call-after"); got == nil || got.IsError || got.Content != "echoed" {
		t.Fatalf("the call's result after Alice connected = %+v, want the backend's", got)
	}
	if ran := g.calendar.backend.calls(); !slices.Equal(ran, []string{"Bearer " + connected}) {
		t.Fatalf("the calendar backend ran %d calls; want one, with the provider token Alice connected", len(ran))
	}
}

// connectOtherUserScript is a mock model that calls the gateway route's
// echo tool on each of three prompts: Alice's two and then Bob's.
const connectOtherUserScript = `{"turns":[
  {"tool_calls":[{"id":"call-alice","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-alice-retry","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-bob","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// TestIdentityBrokerConnectLinkOpenedByAnotherUser: the connect link from
// Alice's call, opened in a browser where Bob signs in at the company IdP,
// connects only Bob's providers, under his own user, and ends on the same
// retry page: the link is unbound (the shortcut stacklok/toolhive#7411
// removes). Alice is still unknown at the gateway, so her retry gets
// connection_required with the link again and never runs with Bob's token.
// Bob's own session's call runs with the provider he connected.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerConnectLinkOpenedByAnotherUser(t *testing.T) {
	g := serveConnectGateway(t, connectOtherUserScript)
	alices := g.createSession(t, g.alice)
	link := g.promptForConnectLink(t, g.alice, identityharness.Alice, alices, "call the calendar", "call-alice")

	status, page, _ := g.open(t, link, identityharness.Bob)
	wantRetryPage(t, status, page)
	bobs := g.provider.LastIssued()
	if bobs == "" {
		t.Fatal("Bob's sign-in did not reach the calendar's provider")
	}

	g.promptForConnectLink(t, g.alice, identityharness.Alice, alices, "try again", "call-alice-retry")
	if ran := g.calendar.backend.calls(); len(ran) != 0 {
		t.Fatalf("the calendar backend ran %d calls before anyone's call could, want none", len(ran))
	}

	bob := g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Bob}).Value()
	bobsSession := g.createSession(t, bob)
	if asks := promptApprovingAsks(t, g.api, bob, bobsSession, "call the calendar", nil); asks != 0 {
		t.Fatalf("Bob's run asked %d times, want none", asks)
	}
	if got := connectToolResult(t, g.gatewayServe, identityharness.Bob, bobsSession, "call-bob"); got == nil || got.IsError || got.Content != "echoed" {
		t.Fatalf("Bob's call = %+v, want the backend's: Bob is known at the gateway from opening the link", got)
	}
	if ran := g.calendar.backend.calls(); !slices.Equal(ran, []string{"Bearer " + bobs}) {
		t.Fatalf("the calendar backend ran %d calls; want one, with the provider token Bob connected", len(ran))
	}
}

// wantRetryPage fails unless the connect callback answered with the page
// asking the user to retry, and telling them what being asked again means.
func wantRetryPage(t *testing.T, status int, page string) {
	t.Helper()
	if status != http.StatusOK || !strings.Contains(page, "If you finished signing in, go back and retry the call.") ||
		!strings.Contains(page, "If you're asked to connect again, you signed in with a different company account: sign out of it in this browser and open the new link.") {
		t.Fatalf("the connect callback: status %d, page %s; want the retry page", status, page)
	}
}

// consentPageWatch is a browser transport that counts ToolHive consent pages:
// ToolHive renders the page in answer to the GET of AS-2's authorization
// endpoint, as a form that posts the decision to its consent endpoint.
type consentPageWatch struct {
	base  http.RoundTripper
	pages atomic.Int32
}

func (w *consentPageWatch) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := w.base.RoundTrip(r)
	if err != nil || r.URL.Path != "/v1/mcp/broker/oauth/authorize" || response.StatusCode != http.StatusOK {
		return response, err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	page := string(body)
	if strings.Contains(page, `name="handle"`) && strings.Contains(page, `name="decision" value="approve"`) && strings.Contains(page, "/oauth/consent") {
		w.pages.Add(1)
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

// connectToolResult is the result of call callID in user's session id.
func connectToolResult(t *testing.T, gw *gatewayServe, user, id string, callID session.ToolCallID) *session.ToolResult {
	t.Helper()
	owner := session.WithPrincipal(t.Context(), &session.Principal{Issuer: gw.h.IdP.Issuer(), Subject: user, GrantType: session.GrantTypeUser})
	sess, err := gw.built.Service.GetSession(owner, session.SessionID(id))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	var result *session.ToolResult
	for _, m := range sess.Conversation.Messages {
		if m.ToolResult != nil && m.ToolResult.CallID == callID {
			result = m.ToolResult
		}
	}
	return result
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
