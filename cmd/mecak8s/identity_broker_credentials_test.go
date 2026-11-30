package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// connectedCalendar is the calendar route served for real: its MCP server
// at url, behind provider.
type connectedCalendar struct {
	url      string
	provider *mcpbrokertest.TokenProvider
}

// calendarAuthorityLoader loads the operator's MCP authority with inner and
// points the calendar route at calendar. settings.yaml takes only https
// provider endpoints, and the embedded gateway trusts only the system's
// certificates for them, so a test's provider on loopback cannot be
// configured there.
type calendarAuthorityLoader struct {
	inner interface {
		LoadAuthority(*permconfig.MCPSection, mcpauthority.Mode, bool) (*mcpauthority.Result, error)
	}
	calendar *connectedCalendar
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
		if route.Name != "calendar" {
			continue
		}
		o, upstream, oauth2 := *route.Auth.OAuth, *route.Auth.OAuth.Upstream, *route.Auth.OAuth.Upstream.OAuth2
		oauth2.AuthorizationEndpoint, oauth2.TokenEndpoint = l.calendar.provider.AuthorizationEndpoint, l.calendar.provider.TokenEndpoint
		upstream.OAuth2, o.Upstream = &oauth2, &upstream
		declaration.Routes[i].Auth.OAuth, declaration.Routes[i].URL = &o, l.calendar.url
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

	script := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(script, []byte(calendarCallScript), 0o600); err != nil {
		t.Fatal(err)
	}
	diag := &gatewayCallDiagnostics{}
	gw := serveGatewayIdentityBrokerWith(t, "", []string{"--mock-script", script}, func(cfg *app.Config) { cfg.Diagnostics = diag },
		&connectedCalendar{url: backend.URL, provider: provider})
	connected := provider.LastIssued()
	if connected == "" {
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
	if got := diag.call(ops[0]); got["outcome"] != "completed" || got["attempts"] == "" {
		t.Errorf("gateway call %s diagnostics %v; want one completed attempt", ops[0], got)
	}
	mu.Lock()
	ran := slices.Clone(bearers)
	mu.Unlock()
	if !slices.Equal(ran, []string{"Bearer " + connected}) {
		t.Fatalf("the calendar backend ran %d calls; want one, with the provider token Alice connected", len(ran))
	}
	owner := session.WithPrincipal(t.Context(), &session.Principal{Issuer: gw.h.IdP.Issuer(), Subject: identityharness.Alice, GrantType: session.GrantTypeUser})
	sess, err := gw.built.Service.GetSession(owner, session.SessionID(created.ID))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	var result *session.ToolResult
	for _, m := range sess.Conversation.Messages {
		if m.ToolResult != nil && m.ToolResult.CallID == "call-calendar" {
			result = m.ToolResult
		}
	}
	if result == nil || result.IsError || result.Content != "echoed" {
		t.Fatalf("the call's result = %+v, want the backend's", result)
	}
	wantReportedAttempt(t, gw.auditFile, ops[0], identitybroker.OutcomeSuccess, "")
}
