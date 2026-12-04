package mcpbroker

import (
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// setupListingRuntime is a runtime whose gateway routes servers, listed by
// list with tokens auth issues, to the test attachment's main agent.
func setupListingRuntime(t *testing.T, auth *fakeAuthorizer, servers []string, list func(string, identitybroker.Token) ([]GatewayTool, error)) *Runtime {
	t.Helper()
	runtime := testAnonymousRuntime(t)
	WithGatewayCalls(testGateway{endpoint: "https://gateway.example/mcp", resource: "https://gateway.example/mcp", client: &http.Client{}, list: list},
		GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: gatewayListingCredentials(), Servers: servers})(runtime)
	return runtime
}

// TestScheduleSetupListingLeavesOutUnconnectedServers: setup's listing
// reports each server's real tools, sorted and without the sign-in tool, as
// the main agent in setup's run, and leaves out a server that lists none,
// only its sign-in tool, or whose listing AS-2 refuses with subject_unknown
// or consent_required. A tool whose name a catalogue would refuse is not
// recorded.
func TestScheduleSetupListingLeavesOutUnconnectedServers(t *testing.T) {
	servers := []string{"github", "calendar", "empty", "tasks", "notes"}
	auth := &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{
		nil, nil, nil,
		identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, ""),
		identitybroker.ReasonError(identitybroker.ReasonConsentRequired, ""),
	}}
	runtime := setupListingRuntime(t, auth, servers, func(server string, _ identitybroker.Token) ([]GatewayTool, error) {
		switch server {
		case "github":
			return []GatewayTool{{Name: "list_issues"}, {Name: "create_issue"}, {Name: "list_issues"}, {Name: "bad\nname"}}, nil
		case "calendar":
			return []GatewayTool{{Name: gatewaySignInTool, SignIn: true}}, nil
		default:
			return nil, nil
		}
	})
	listed, err := runtime.ListScheduleSetupTools(t.Context(), "session", gatewayListingTestRun, servers)
	if err != nil {
		t.Fatalf("ListScheduleSetupTools: %v", err)
	}
	if want := map[string][]string{"github": {"create_issue", "list_issues"}}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed = %v, want %v", listed, want)
	}
	requests := auth.calls()
	if len(requests) != len(servers) {
		t.Fatalf("AuthorizeCall requests = %d, want one per server", len(requests))
	}
	for i, r := range requests {
		if r.Server != servers[i] || r.Method != identitybroker.MethodToolsList || r.SessionID != "broker-session" ||
			r.RunID != gatewayListingTestRun.ID || r.RunOwner != gatewayListingTestRun.Owner {
			t.Fatalf("request %d = %+v, want the main agent's listing of %s in setup's run", i, r, servers[i])
		}
	}
}

// TestScheduleSetupListingFailsOnAnyOtherFailure: any other refusal or
// listing failure fails the whole listing, as does a server the gateway does
// not route or a missing run.
func TestScheduleSetupListingFailsOnAnyOtherFailure(t *testing.T) {
	denied := identitybroker.ReasonError(identitybroker.ReasonDenied, "")
	listFailed := errors.New("vMCP answered 503")
	for name, tc := range map[string]struct {
		authErr error
		listErr error
		servers []string
		run     agentcredential.Run
	}{
		"a refusal":           {authErr: denied, servers: []string{"github"}, run: gatewayListingTestRun},
		"a failed listing":    {listErr: listFailed, servers: []string{"github"}, run: gatewayListingTestRun},
		"a server not routed": {servers: []string{"jira"}, run: gatewayListingTestRun},
		"no run":              {servers: []string{"github"}},
	} {
		t.Run(name, func(t *testing.T) {
			auth := &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{tc.authErr}}
			runtime := setupListingRuntime(t, auth, []string{"github"}, func(string, identitybroker.Token) ([]GatewayTool, error) {
				return []GatewayTool{{Name: "list_issues"}}, tc.listErr
			})
			if listed, err := runtime.ListScheduleSetupTools(t.Context(), "session", tc.run, tc.servers); err == nil {
				t.Fatalf("ListScheduleSetupTools = %v, want an error", listed)
			}
			if tc.authErr != nil {
				if _, err := runtime.ListScheduleSetupTools(t.Context(), "session", tc.run, tc.servers); err != nil {
					t.Fatalf("the next listing, once AS-2 allows it: %v", err)
				}
			}
		})
	}
	// With no servers to list, a runtime without a gateway lists nothing.
	if listed, err := testAnonymousRuntime(t).ListScheduleSetupTools(t.Context(), "session", gatewayListingTestRun, nil); err != nil || len(listed) != 0 {
		t.Fatalf("listing no servers = %v, %v", listed, err)
	}
}
