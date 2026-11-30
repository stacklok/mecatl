package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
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

// TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn runs the
// connect link end to end through mecak8s's startup, with the real AS-1 and
// the real embedded AS-2: Alice has never signed in at the gateway, so her
// session's gateway call ends with connection_required, worded for signing
// in and carrying the connect link. She opens the link in a browser, signs in
// through the company IdP and the calendar's provider, and the landing page
// names her account. Her next call runs with the provider token she
// connected. The gateway's host is a loopback TLS server the test serves
// the MCP broker's handlers on, so the MCP broker can finish the sign-in
// there (mcpbrokertest.ConnectSeam); the calendar route points at a loopback
// provider and backend (calendarAuthorityLoader); its other stand-ins are
// listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerGatewayCallConnectsAUserWhoNeverSignedIn(t *testing.T) {
	var mu sync.Mutex
	var bearers []string
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "calendar", Version: "v1"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "echo"}, func(_ context.Context, req *mcpsdk.CallToolRequest, _ map[string]any) (*mcpsdk.CallToolResult, any, error) {
		mu.Lock()
		bearers = append(bearers, req.Extra.Header.Get("Authorization"))
		mu.Unlock()
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echoed"}}}, nil, nil
	})
	backend := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	t.Cleanup(func() { backend.CloseClientConnections(); backend.Close() })
	provider := mcpbrokertest.NewTokenProvider(t, time.Hour)

	// The gateway's host serves the MCP broker's handlers once mecak8s is
	// built.
	var handlers atomic.Pointer[http.ServeMux]
	host := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mux := handlers.Load(); mux != nil {
			mux.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	host.StartTLS()
	t.Cleanup(host.Close)
	roots := x509.NewCertPool()
	roots.AddCert(host.Certificate())

	script := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(script, []byte(connectCallScript), 0o600); err != nil {
		t.Fatal(err)
	}
	diag := &gatewayCallDiagnostics{}
	gw := serveGatewayIdentityBrokerAt(t, &gatewayHost{origin: host.URL, roots: roots}, "", []string{"--mock-script", script},
		func(cfg *app.Config) { cfg.Diagnostics = diag }, &connectedCalendar{url: backend.URL, provider: provider})
	mux := http.NewServeMux()
	if err := gw.built.MountMCPBrokerHandlers(mux); err != nil {
		t.Fatalf("MountMCPBrokerHandlers: %v", err)
	}
	handlers.Store(mux)

	status, body := apiCall(t, http.MethodPost, gw.api+"/v1/sessions", gw.alice, "{}")
	var created struct {
		ID string `json:"session_id"`
	}
	if status != http.StatusCreated && status != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil || created.ID == "" {
		t.Fatalf("Alice creates a session: status %d: %s", status, body)
	}

	// Before Alice signed in at the gateway: connection_required with the
	// connect link, and the call is not sent.
	if asks := promptApprovingAsks(t, gw.api, gw.alice, created.ID, "call the calendar", nil); asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	link := host.URL + "/v1/mcp/broker/connect"
	want := "MCP gateway call not run: sign in at the gateway to connect your accounts, then retry: " + link + " (code connection_required)."
	if got := connectToolResult(t, gw, created.ID, "call-before"); got == nil || !got.IsError || got.Content != want {
		t.Fatalf("the call's result before Alice signed in = %+v, want %q", got, want)
	}
	ops := diag.operations(created.ID)
	if len(ops) != 1 {
		t.Fatalf("gateway call diagnostics name operations %v, want the one call's", ops)
	}
	if got := diag.call(ops[0]); got["code"] != "connection_required" || got["broker_reason"] != string(identitybroker.ReasonSubjectUnknown) || got["attempts"] != "" {
		t.Fatalf("gateway call %s diagnostics %v; want connection_required for subject_unknown with no attempt", ops[0], got)
	}

	// Alice opens the link: the company IdP and the calendar's provider sign
	// her in, with no ToolHive consent page, and the landing page names her.
	browserRoots := roots.Clone()
	if !browserRoots.AppendCertsFromPEM(readFileBytes(t, gw.h.WriteCACert(t, t.TempDir()))) {
		t.Fatal("the harness CA certificate does not parse")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	consent := &consentPageWatch{base: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: browserRoots, MinVersion: tls.VersionTLS12}}}
	browser := &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: consent}
	gw.h.IdP.SignInNextAs(identityharness.Alice)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("open the connect link: %v", err)
	}
	page, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(page), "Connected as "+identityharness.Alice+"@example.com.") {
		t.Fatalf("landing page: status %d, body %s; want one naming Alice's account", response.StatusCode, page)
	}
	if n := consent.pages.Load(); n != 0 {
		t.Fatalf("AS-2 showed ToolHive's consent page %d times during the connect sign-in, want none", n)
	}
	connected := provider.LastIssued()
	if connected == "" {
		t.Fatal("the sign-in did not connect the calendar's provider")
	}

	// The retry runs with Alice's own provider credential.
	if asks := promptApprovingAsks(t, gw.api, gw.alice, created.ID, "try again", nil); asks != 0 {
		t.Fatalf("the retry asked %d times, want none", asks)
	}
	if got := connectToolResult(t, gw, created.ID, "call-after"); got == nil || got.IsError || got.Content != "echoed" {
		t.Fatalf("the call's result after Alice connected = %+v, want the backend's", got)
	}
	mu.Lock()
	ran := slices.Clone(bearers)
	mu.Unlock()
	if !slices.Equal(ran, []string{"Bearer " + connected}) {
		t.Fatalf("the calendar backend ran %d calls; want one, with the provider token Alice connected", len(ran))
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

// connectToolResult is the result of call callID in Alice's session id.
func connectToolResult(t *testing.T, gw *gatewayServe, id string, callID session.ToolCallID) *session.ToolResult {
	t.Helper()
	owner := session.WithPrincipal(t.Context(), &session.Principal{Issuer: gw.h.IdP.Issuer(), Subject: identityharness.Alice, GrantType: session.GrantTypeUser})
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
