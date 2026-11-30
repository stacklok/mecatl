package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
	"github.com/stacklok/mecatl/internal/testutil/oauthbrowser"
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
// its gateway's host a loopback TLS server the test serves the MCP broker's
// handlers on for the browser. The company IdP gives AS-2's registration
// subs of its own, as Entra ID does (serveGatewayIdentityBrokerAt), so only
// the identifying claim names a user the same at AS-1 and AS-2. Its calendar route points at a loopback
// provider and backend (calendarAuthorityLoader); its other stand-ins are
// listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
type connectGateway struct {
	*gatewayServe
	diag     *gatewayCallDiagnostics
	provider *mcpbrokertest.TokenProvider
	// host is the gateway's host; browserRoots verify it and the company
	// IdP.
	host         *httptest.Server
	browserRoots *x509.CertPool
	// tokenRequests counts the requests to AS-2's token endpoint the
	// gateway's host served.
	tokenRequests atomic.Int32

	mu      sync.Mutex
	bearers []string
}

// serveConnectGateway starts a connectGateway whose mock model follows
// script.
func serveConnectGateway(t *testing.T, script string) *connectGateway {
	t.Helper()
	g := &connectGateway{diag: &gatewayCallDiagnostics{}, provider: mcpbrokertest.NewTokenProvider(t, time.Hour)}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "calendar", Version: "v1"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "echo"}, func(_ context.Context, req *mcpsdk.CallToolRequest, _ map[string]any) (*mcpsdk.CallToolResult, any, error) {
		g.mu.Lock()
		g.bearers = append(g.bearers, req.Extra.Header.Get("Authorization"))
		g.mu.Unlock()
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echoed"}}}, nil, nil
	})
	backend := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	t.Cleanup(func() { backend.CloseClientConnections(); backend.Close() })

	// The gateway's host serves the MCP broker's handlers once mecak8s is
	// built.
	var handlers atomic.Pointer[http.ServeMux]
	g.host = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mcp/broker/oauth/token" {
			g.tokenRequests.Add(1)
		}
		if mux := handlers.Load(); mux != nil {
			mux.ServeHTTP(w, r)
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
	g.gatewayServe = serveGatewayIdentityBrokerAt(t, &gatewayHost{origin: g.host.URL}, "", []string{"--mock-script", scriptFile},
		func(cfg *app.Config) { cfg.Diagnostics = g.diag }, &connectedCalendar{url: backend.URL, provider: g.provider})
	mux := http.NewServeMux()
	if err := g.built.MountMCPBrokerHandlers(mux); err != nil {
		t.Fatalf("MountMCPBrokerHandlers: %v", err)
	}
	handlers.Store(mux)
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

// wantConnectLink fails unless call callID in user's session id ended with
// connection_required, worded for signing in at the gateway and for being
// asked again, and carrying the connect link on the gateway's host, the same
// for every user, which it returns.
func (g *connectGateway) wantConnectLink(t *testing.T, user, id string, callID session.ToolCallID) string {
	t.Helper()
	got := connectToolResult(t, g.gatewayServe, user, id, callID)
	link := g.host.URL + "/v1/mcp/broker/connect"
	want := "MCP gateway call not run: sign in at the gateway to connect your accounts; if you're asked again, you signed in with a different company account: sign out of it and open the new link, then retry: " +
		link + " (code connection_required)."
	if got == nil || !got.IsError || got.Content != want {
		t.Fatalf("the call's result = %+v, want connection_required with the connect link", got)
	}
	return link
}

// open opens link in a new browser where user signs in at the company IdP,
// approving ToolHive's consent page, and returns the final status and page,
// and the consent pages the browser was shown.
func (g *connectGateway) open(t *testing.T, link, user string) (int, string, *consentPageWatch) {
	t.Helper()
	consent := &consentPageWatch{base: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: g.browserRoots, MinVersion: tls.VersionTLS12}}}
	browser := &http.Client{Timeout: 30 * time.Second, Transport: consent}
	g.h.IdP.SignInNextAs(user)
	// The link redirects to AS-2's authorization endpoint, next to which
	// Approve posts the consent.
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
	if request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, redirect.Header.Get("Location"), nil); err != nil {
		t.Fatal(err)
	}
	response, err := oauthbrowser.Approve(browser, request)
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

// calls are the bearers the calendar backend ran calls with.
func (g *connectGateway) calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.bearers)
}

// TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn runs the
// connect link end to end through mecak8s's startup, with the real AS-1 and
// the real embedded AS-2: Alice has never signed in at the gateway, so her
// session's gateway call ends with connection_required, worded for signing
// in and carrying the connect link. She opens the link in a browser,
// approves ToolHive's consent page, signs in through the company IdP and the
// calendar's provider, and the callback's page asks her to retry; nothing
// redeems the sign-in's code. Her retry runs with the provider token she
// connected: AS-2 finds her under oid, though the company IdP gave AS-2 a sub
// for her that is not her session owner's.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn(t *testing.T) {
	g := serveConnectGateway(t, connectCallScript)
	id := g.createSession(t, g.alice)

	// Before Alice signed in at the gateway: connection_required with the
	// connect link, and the call is not sent.
	if asks := promptApprovingAsks(t, g.api, g.alice, id, "call the calendar", nil); asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	link := g.wantConnectLink(t, identityharness.Alice, id, "call-before")
	ops := g.diag.operations(id)
	if len(ops) != 1 {
		t.Fatalf("gateway call diagnostics name operations %v, want the one call's", ops)
	}
	if got := g.diag.call(ops[0]); got["code"] != "connection_required" || got["broker_reason"] != string(identitybroker.ReasonSubjectUnknown) || got["attempts"] != "" {
		t.Fatalf("gateway call %s diagnostics %v; want connection_required for subject_unknown with no attempt", ops[0], got)
	}

	// Alice opens the link: ToolHive's consent page, then the company IdP
	// and the calendar's provider sign her in, and the page asks her to
	// retry.
	status, page, consent := g.open(t, link, identityharness.Alice)
	wantRetryPage(t, status, page)
	if n := consent.pages.Load(); n != 1 {
		t.Fatalf("AS-2 showed ToolHive's consent page %d times during the connect sign-in, want once", n)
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
	if ran := g.calls(); !slices.Equal(ran, []string{"Bearer " + connected}) {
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
	if asks := promptApprovingAsks(t, g.api, g.alice, alices, "call the calendar", nil); asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	link := g.wantConnectLink(t, identityharness.Alice, alices, "call-alice")

	status, page, _ := g.open(t, link, identityharness.Bob)
	wantRetryPage(t, status, page)
	bobs := g.provider.LastIssued()
	if bobs == "" {
		t.Fatal("Bob's sign-in did not reach the calendar's provider")
	}

	if asks := promptApprovingAsks(t, g.api, g.alice, alices, "try again", nil); asks != 0 {
		t.Fatalf("Alice's retry asked %d times, want none", asks)
	}
	g.wantConnectLink(t, identityharness.Alice, alices, "call-alice-retry")
	if ran := g.calls(); len(ran) != 0 {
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
	if ran := g.calls(); !slices.Equal(ran, []string{"Bearer " + bobs}) {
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
