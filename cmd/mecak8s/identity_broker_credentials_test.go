package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// connectedCalendar is a protected route served for real, calendar unless a
// test names another: its MCP server backend, behind provider.
type connectedCalendar struct {
	backend  *calendarBackend
	provider *as2signin.TokenProvider
}

// newConnectedCalendar starts a calendar backend and a provider in front of
// it, both on loopback.
func newConnectedCalendar(t *testing.T) *connectedCalendar {
	t.Helper()
	return &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, time.Hour)}
}

// calendarResult is the result of every call a calendarBackend runs.
const calendarResult = "echoed"

// calendarBackend is the calendar route's MCP server on loopback: its echo
// tool, when it has one, answers calendarResult and records the bearer of
// each call it runs.
type calendarBackend struct {
	url     string
	server  *mcpsdk.Server
	mu      sync.Mutex
	bearers []string
}

func startCalendarBackend(t *testing.T, echo bool) *calendarBackend {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "calendar", Version: "v1"}, nil)
	b := &calendarBackend{server: server}
	if echo {
		addCalendarEcho(server, b)
	}
	backend := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	t.Cleanup(func() { backend.CloseClientConnections(); backend.Close() })
	b.url = backend.URL
	return b
}

func addCalendarEcho(server *mcpsdk.Server, b *calendarBackend) {
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "echo"}, func(_ context.Context, req *mcpsdk.CallToolRequest, _ map[string]any) (*mcpsdk.CallToolResult, any, error) {
		b.mu.Lock()
		b.bearers = append(b.bearers, req.Extra.Header.Get("Authorization"))
		b.mu.Unlock()
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: calendarResult}}}, nil, nil
	})
}

// calls are the bearers the backend ran calls with, oldest first.
func (b *calendarBackend) calls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.bearers)
}

// serveConnectedGatewayIdentityBroker is serveGatewayIdentityBroker with
// the calendar route served by a loopback backend whose provider Alice
// connects when she signs in at AS-2, so gateway calls run end to end.
func serveConnectedGatewayIdentityBroker(t *testing.T, extraSettings string, extraArgs []string, edit func(*app.Config)) *gatewayServe {
	t.Helper()
	gw := serveGatewayIdentityBrokerWith(t, extraSettings, extraArgs, edit, newConnectedCalendar(t))
	if gw.calendar.provider.LastIssued() == "" {
		t.Fatal("Alice's sign-in at AS-2 did not connect the calendar's provider")
	}
	return gw
}

// wantCompletedCall fails t unless the gateway call op, whose diagnostic is
// got, completed in one attempt the vMCP did not refuse.
func (gw *gatewayServe) wantCompletedCall(t *testing.T, op string, got map[string]string) {
	t.Helper()
	if got["outcome"] != "completed" || got["attempts"] == "" || strings.Contains(got["attempts"], ",") {
		t.Errorf("gateway call %s diagnostics %v; want one completed attempt", op, got)
	}
	if reasons := gw.refusals.reasons(op); len(reasons) != 0 {
		t.Errorf("the vMCP refused gateway call %s for %v; want it run", op, reasons)
	}
}

// wantCalendarRan fails t unless the calendar backend ran n calls, each
// with the provider token Alice connected.
func (gw *gatewayServe) wantCalendarRan(t *testing.T, n int) {
	t.Helper()
	want := slices.Repeat([]string{"Bearer " + gw.calendar.provider.LastIssued()}, n)
	if ran := gw.calendar.backend.calls(); !slices.Equal(ran, want) {
		t.Errorf("the calendar backend ran %d calls; want %d, each with the provider token Alice connected", len(ran), n)
	}
}

// wantCalendarResult fails t unless call in Alice's session id has the
// calendar backend's result.
func (gw *gatewayServe) wantCalendarResult(t *testing.T, id session.SessionID, call session.ToolCallID) {
	t.Helper()
	if res := gw.toolResult(t, id, call); res.IsError || res.Content != calendarResult {
		t.Errorf("the result of %s in session %s = %+v, want the calendar backend's", call, id, res)
	}
}

// calendarAuthorityLoader loads the operator's MCP authority with inner and
// points each route in routes, by name, at its provider and backend.
// settings.yaml takes only https provider endpoints, and the embedded
// gateway trusts only the system's certificates for them, so a test's
// provider on loopback cannot be configured there.
type calendarAuthorityLoader struct {
	inner interface {
		LoadAuthority(*permconfig.MCPSection, mcpauthority.Mode, bool) (*mcpauthority.Result, error)
	}
	routes map[string]*connectedCalendar
}

func (l calendarAuthorityLoader) LoadAuthority(section *permconfig.MCPSection, mode mcpauthority.Mode, brokerSupported bool) (*mcpauthority.Result, error) {
	authority, err := l.inner.LoadAuthority(section, mode, brokerSupported)
	if err != nil {
		return authority, err
	}
	declaration, ok := authority.Broker()
	if !ok {
		return authority, nil
	}
	for i, route := range declaration.Routes {
		served := l.routes[route.Name]
		if served == nil {
			continue
		}
		o, upstream, oauth2 := *route.Auth.OAuth, *route.Auth.OAuth.Upstream, *route.Auth.OAuth.Upstream.OAuth2
		oauth2.AuthorizationEndpoint, oauth2.TokenEndpoint = served.provider.AuthorizationEndpoint, served.provider.TokenEndpoint
		upstream.OAuth2, o.Upstream = &oauth2, &upstream
		declaration.Routes[i].Auth.OAuth, declaration.Routes[i].URL = &o, served.backend.url
	}
	return mcpauthority.NewBroker(declaration), nil
}

// calendarCallScript is a mock model that calls the gateway route's echo
// tool once.
const calendarCallScript = `{"turns":[
  {"tool_calls":[{"id":"call-calendar","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"}
]}`

// TestIdentityBrokerSessionToolCallUsesTheUsersProviderCredential runs a
// session's gateway tool call through mecak8s's startup to a calendar
// backend whose provider Alice connected when she signed in at AS-2: the
// MCP broker has the identity broker authorize the call, the vMCP admits its
// delegated-access gateway token, reads Alice's provider credential by her
// AS-2 user, and the backend runs the call with her provider token. The
// calendar route points at a loopback provider and backend
// (calendarAuthorityLoader); its other stand-ins are listed on
// TestIdentityBrokerGatewayCallAgainstRealAS1.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerSessionToolCallUsesTheUsersProviderCredential(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(script, []byte(calendarCallScript), 0o600); err != nil {
		t.Fatal(err)
	}
	diag := &gatewayCallDiagnostics{}
	gw := serveConnectedGatewayIdentityBroker(t, "", []string{"--mock-script", script}, func(cfg *app.Config) { cfg.Diagnostics = diag })

	status, body := apiCall(t, http.MethodPost, gw.api+"/v1/sessions", gw.alice, "{}")
	var created struct {
		ID string `json:"session_id"`
	}
	if status != http.StatusCreated && status != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil || created.ID == "" {
		t.Fatalf("Alice creates a session: status %d: %s", status, body)
	}
	if asks := promptApprovingAsks(t, gw.api, gw.alice, created.ID, "call the calendar", nil); asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	ops := diag.operations(created.ID)
	if len(ops) != 1 {
		t.Fatalf("gateway call diagnostics name operations %v, want the one call's", ops)
	}
	gw.wantCompletedCall(t, ops[0], diag.call(ops[0]))
	gw.wantCalendarRan(t, 1)
	gw.wantCalendarResult(t, session.SessionID(created.ID), "call-calendar")
	wantReportedAttempt(t, gw.auditFile, ops[0], identitybroker.OutcomeSuccess, "")
}

// TestIdentityBrokerReportsTheVMCPsRefusal pins how mecak8s's gateway-call
// client takes a refusal from the real vMCP: Alice connected the calendar's
// provider, but its backend no longer has the echo tool the route still
// lists, so the vMCP accepts the call-bound token and refuses the call as
// tool_not_found before running it. The call is not run or retried, and the
// broker's audit records the attempt as refused (tool_not_found). Its
// stand-ins are listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerReportsTheVMCPsRefusal(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(script, []byte(calendarCallScript), 0o600); err != nil {
		t.Fatal(err)
	}
	diag := &gatewayCallDiagnostics{}
	calendar := &connectedCalendar{backend: startCalendarBackend(t, false), provider: as2signin.NewTokenProvider(t, time.Hour)}
	gw := serveGatewayIdentityBrokerWith(t, "", []string{"--mock-script", script}, func(cfg *app.Config) { cfg.Diagnostics = diag }, calendar)
	if calendar.provider.LastIssued() == "" {
		t.Fatal("Alice's sign-in at AS-2 did not connect the calendar's provider")
	}

	status, body := apiCall(t, http.MethodPost, gw.api+"/v1/sessions", gw.alice, "{}")
	var created struct {
		ID string `json:"session_id"`
	}
	if status != http.StatusCreated && status != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil || created.ID == "" {
		t.Fatalf("Alice creates a session: status %d: %s", status, body)
	}
	if asks := promptApprovingAsks(t, gw.api, gw.alice, created.ID, "call the calendar", nil); asks != 0 {
		t.Fatalf("the run asked %d times, want none", asks)
	}
	ops := diag.operations(created.ID)
	if len(ops) != 1 {
		t.Fatalf("gateway call diagnostics name operations %v, want the one call's", ops)
	}
	got := diag.call(ops[0])
	if got["code"] != "tool_not_found" || got["outcome"] != "refused" || got["http_status"] != "403" ||
		got["attempts"] == "" || strings.Contains(got["attempts"], ",") {
		t.Errorf("gateway call diagnostics %v; want one attempt the vMCP refused before running it", got)
	}
	if reasons := gw.refusals.reasons(ops[0]); !slices.Equal(reasons, []string{"tool_not_found"}) {
		t.Errorf("the vMCP refused the call for %v; want only tool_not_found", reasons)
	}
	const refused = "MCP gateway call not run: the gateway does not offer this tool to the user now, for example because they have not connected the account its server needs; refreshing the session's MCP tools shows what it offers; it is not retried (code tool_not_found)."
	if res := gw.toolResult(t, session.SessionID(created.ID), "call-calendar"); !res.IsError || res.Content != refused {
		t.Errorf("the call's result = %+v, want the gateway's refusal", res)
	}
	if ran := calendar.backend.calls(); len(ran) != 0 {
		t.Errorf("the calendar backend ran %d calls, want none", len(ran))
	}
	wantReportedAttempt(t, gw.auditFile, ops[0], identitybroker.OutcomeFailure, "tool_not_found")
}
