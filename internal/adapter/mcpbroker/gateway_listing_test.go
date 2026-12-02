package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/inprocesshttp"
)

// anonymousMCPProfile serves an anonymous MCP backend, offline, with tools,
// each named and read-only as given, and returns its profile.
func anonymousMCPProfile(t *testing.T, name string, tools map[string]bool) ToolHiveProfile {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "v1"}, nil)
	for tool, readOnly := range tools {
		var outputSchema any
		if tool == "echo" {
			outputSchema = echoOutputSchema()
		}
		mcpsdk.AddTool(server, &mcpsdk.Tool{Name: tool, Description: name + " " + tool, OutputSchema: outputSchema, Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: readOnly}},
			func(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
				return &mcpsdk.CallToolResult{}, nil, nil
			})
	}
	backend := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	t.Cleanup(backend.Close)
	return ToolHiveProfile{Name: name, URL: backend.URL, Auth: authNone}
}

// echoOutputSchema is the output schema every test backend's echo tool
// declares.
func echoOutputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}
}

// embeddedGatewayProcess is a ToolHive process with the embedded gateway in
// front of its real vMCP, reached in process, and two anonymous backends. Its
// gateway lists within limits.
func embeddedGatewayProcess(t *testing.T, limits mcpadapter.GatewayListLimits) *Process {
	t.Helper()
	t.Setenv("MECATL_TEST_CLIENT_SECRET", "construction-only-secret")
	t.Setenv("TMPDIR", t.TempDir())
	calls := GatewayCalls{Authorizer: &fakeAuthorizer{}, Reporter: &fakeAuthorizer{}, Credentials: &fakeCredentials{}, Servers: []string{"private", "notes", "other"}, ListLimits: limits}
	process, err := NewToolHiveProcess(t.Context(), ToolHiveConfig{
		CallbackURL: as2TestCallbackURL, BrokerClient: newAS2BrokerClient(t).config, GatewayCalls: &calls,
		Profiles: []ToolHiveProfile{
			staticProtectedProfile("private"),
			anonymousMCPProfile(t, "notes", map[string]bool{"echo": true, "ping": false}),
			anonymousMCPProfile(t, "other", map[string]bool{"ping": false}),
		},
		EmbeddedGatewayClient: func(vmcp http.Handler, endpoint string) (*http.Client, error) {
			target, err := url.Parse(endpoint)
			if err != nil {
				return nil, err
			}
			return inprocesshttp.NewStreamingClient(vmcp, func(u *url.URL) error {
				if u.Host != target.Host || u.Path != target.Path {
					return fmt.Errorf("not the gateway endpoint: %s", u)
				}
				return nil
			}), nil
		},
	})
	if err != nil {
		t.Fatalf("NewToolHiveProcess: %v", err)
	}
	t.Cleanup(func() { _ = process.Close() })
	return process
}

// vmcpToken is a token the vMCP accepts for one listing of server's tools:
// signed by the embedded authorization server for the vMCP's resource, with
// the list entry the identity broker asks for.
func vmcpToken(t *testing.T, process *Process, server string) string {
	t.Helper()
	signing, err := process.auth.KeyProvider().SigningKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token := jwt.NewWithClaims(jwt.GetSigningMethod(signing.Algorithm), jwt.MapClaims{
		"iss": as2TestIssuer, "aud": []string{process.Gateway.Resource()}, "sub": "alice",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(), "jti": "list-" + server + "-" + strconv.FormatInt(now.UnixNano(), 36),
		"authorization_details": []any{map[string]any{"type": identitybroker.CallEntryType, "server": server, "method": identitybroker.MethodToolsList}},
	})
	token.Header["kid"] = signing.KeyID
	signed, err := token.SignedString(signing.Key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestEmbeddedGatewayListsOnlyTheServersTools(t *testing.T) {
	process := embeddedGatewayProcess(t, mcpadapter.GatewayListLimits{})
	for server, want := range map[string][]GatewayTool{
		"notes": {
			{Name: "echo", Description: "notes echo", ReadOnly: true},
			{Name: "ping", Description: "notes ping"},
		},
		"other": {{Name: "ping", Description: "other ping"}},
	} {
		listed, err := process.Gateway.ListTools(t.Context(), server, identitybroker.NewToken(vmcpToken(t, process, server)))
		if err != nil {
			t.Fatalf("ListTools(%s): %v", server, err)
		}
		for i := range listed {
			if listed[i].InputSchema["type"] != "object" {
				t.Fatalf("ListTools(%s) tool %q schema = %v, want an object schema", server, listed[i].Name, listed[i].InputSchema)
			}
			listed[i].InputSchema = nil
			// The vMCP passes a declared output schema on, normalised (it adds
			// an empty "required"), and invents none for a tool without one.
			if listed[i].Name == "echo" {
				if listed[i].OutputSchema["type"] != "object" ||
					!reflect.DeepEqual(listed[i].OutputSchema["properties"], echoOutputSchema()["properties"]) {
					t.Fatalf("ListTools(%s) tool echo output schema = %v, want %v", server, listed[i].OutputSchema, echoOutputSchema())
				}
			} else if len(listed[i].OutputSchema) != 0 {
				t.Fatalf("ListTools(%s) tool %q output schema = %v, want none", server, listed[i].Name, listed[i].OutputSchema)
			}
			listed[i].OutputSchema = nil
		}
		if !reflect.DeepEqual(listed, want) {
			t.Fatalf("ListTools(%s) = %+v, want %+v", server, listed, want)
		}
	}
	if listed, err := process.Gateway.ListTools(t.Context(), "private", identitybroker.NewToken(vmcpToken(t, process, "private"))); err == nil {
		t.Fatalf("ListTools(private) without an upstream credential = %+v; want an error", listed)
	}
	// A token listing another server's tools fails the listing: they are not
	// this server's.
	if listed, err := process.Gateway.ListTools(t.Context(), "notes", identitybroker.NewToken(vmcpToken(t, process, "other"))); !errors.Is(err, mcpadapter.ErrGatewayList) || listed != nil {
		t.Fatalf("ListTools(notes) with other's listing token = %+v, %v; want nil and ErrGatewayList", listed, err)
	}
	if _, err := process.Gateway.ListTools(t.Context(), "notes", identitybroker.NewToken("not-a-vmcp-token")); !errors.Is(err, mcpadapter.ErrGatewayList) {
		t.Fatalf("ListTools with a token the vMCP refuses = %v, want ErrGatewayList", err)
	}
}

// TestEmbeddedGatewayListsWithinGatewayCallsLimits lists within the limits
// GatewayCalls sets: the vMCP lists two tools, over a one-tool limit.
func TestEmbeddedGatewayListsWithinGatewayCallsLimits(t *testing.T) {
	process := embeddedGatewayProcess(t, mcpadapter.GatewayListLimits{MaxTools: 1})
	if listed, err := process.Gateway.ListTools(t.Context(), "notes", identitybroker.NewToken(vmcpToken(t, process, "notes"))); !errors.Is(err, mcpadapter.ErrGatewayList) || listed != nil {
		t.Fatalf("ListTools over the tool limit = %+v, %v; want nil and ErrGatewayList", listed, err)
	}
}

// gatewayListingTestKey is the test attachment's main agent, whose
// credential its gateway listings use.
var gatewayListingTestKey = agentcredential.Key{RootSessionID: "session", AgentSessionID: "session"}

// gatewayListingTestRun is the run the test attachment's listings name.
var gatewayListingTestRun = agentcredential.Run{ID: "run_listing", Owner: gatewayTestOwner}

// gatewayListingCredentials holds the test attachment's main agent's
// credential.
func gatewayListingCredentials() *fakeCredentials {
	return &fakeCredentials{held: map[agentcredential.Key]agentcredential.Credential{
		gatewayListingTestKey: {BrokerSessionID: "broker-session", Token: identitybroker.NewToken("main-svid")},
	}}
}

// gatewayCatalogue is a runtime whose "first" backend is discovered in
// process and whose "second" is a gateway route listed by list, with tokens
// auth issues.
func gatewayCatalogue(t *testing.T, auth *fakeAuthorizer, list func(string, identitybroker.Token) ([]GatewayTool, error)) (*Attachment, *orderedCapabilityQueries, *recordingBrokerDiagnostics) {
	t.Helper()
	runtime := testAnonymousRuntime(t)
	diag := &recordingBrokerDiagnostics{}
	runtime.diag = diag
	queries := &orderedCapabilityQueries{responses: map[string]AuthenticatedCapabilities{
		"first": {Backend: "first", Tools: []ToolDefinition{{Backend: "first", Name: "mcp__first__one", Description: "one", Schema: json.RawMessage(`{"type":"object"}`)}}},
	}}
	testCatalogueProcess(runtime, queries, nil, "first", "second")
	WithGatewayCalls(testGateway{endpoint: "https://gateway.example/mcp", resource: "https://gateway.example/mcp", client: &http.Client{}, list: list},
		GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: gatewayListingCredentials(), Servers: []string{"second"}})(runtime)
	return testAttachment(t, runtime), queries, diag
}

// freezeListing freezes a's catalogue, discovering in process with
// enrollment and listing gateway routes in gatewayListingTestRun.
func freezeListing(t *testing.T, a *Attachment, enrollment string) error {
	t.Helper()
	_, _, err := a.freezeAuthenticatedCatalogue(t.Context(), testEnrollmentRef(), catalogueCredential{
		oauth: staticTokenSource(enrollment), listing: &gatewayListing{r: a.runtime, root: "session", run: gatewayListingTestRun},
	}, true)
	return err
}

func objectSchema() map[string]any { return map[string]any{"type": "object"} }

func TestFreezeListsGatewayRoutesThroughTheGateway(t *testing.T) {
	var mu sync.Mutex
	var listedServers, bearers []string
	auth := &fakeAuthorizer{tokenPrefix: "listing-token-"}
	attachment, queries, _ := gatewayCatalogue(t, auth, func(server string, token identitybroker.Token) ([]GatewayTool, error) {
		mu.Lock()
		listedServers, bearers = append(listedServers, server), append(bearers, token.Value())
		mu.Unlock()
		return []GatewayTool{{Name: "two", Description: "two", InputSchema: objectSchema(), ReadOnly: true}}, nil
	})
	if err := freezeListing(t, attachment, "enrollment-token"); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if !reflect.DeepEqual(queries.order, []string{"first"}) {
		t.Fatalf("in-process queries = %v, want only the non-gateway backend", queries.order)
	}
	if !reflect.DeepEqual(listedServers, []string{"second"}) || !reflect.DeepEqual(bearers, []string{"listing-token-1"}) {
		t.Fatalf("gateway listings = %v with %v, want second with the identity broker's token", listedServers, bearers)
	}
	// The listing was authorized as the main agent's listing of second, in
	// the enrollment's run.
	requests := auth.calls()
	if len(requests) != 1 {
		t.Fatalf("AuthorizeCall requests = %+v, want one", requests)
	}
	got := requests[0]
	if got.Method != identitybroker.MethodToolsList || got.Server != "second" || got.Tool != "" || got.ArgumentsSHA256 != "" ||
		got.SessionID != "broker-session" || got.Credential.Value() != "main-svid" ||
		got.RunID != gatewayListingTestRun.ID || got.RunOwner != gatewayListingTestRun.Owner || !strings.HasPrefix(got.OperationID, "op_") {
		t.Fatalf("AuthorizeCall request = %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("the listing's request is not valid: %v", err)
	}
	if got, want := toolNames(attachment.Tools()), []string{"mcp__anonymous__status", "mcp__first__one", "mcp__second__two"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	r, ok := attachment.lookupRoute("mcp__second__two")
	if !ok || r.backend != "second" || !r.broker || !r.readOnly || string(r.spec.Schema) != `{"type":"object"}` {
		t.Fatalf("gateway route = %+v, %v", r, ok)
	}
	if server, routed, err := attachment.runtime.gateway.Route(r.backend, r.spec.Name); server != "second" || routed != "second.two" || err != nil {
		t.Fatalf("Route = %q, %q, %v", server, routed, err)
	}
}

// TestFreezeAdmitsASignInRoute: a server that lists only the gateway's
// sign-in tool freezes as one sign-in route under Mecatl's description,
// beside the other servers' tools.
func TestFreezeAdmitsASignInRoute(t *testing.T) {
	auth := &fakeAuthorizer{tokenPrefix: "listing-token-"}
	attachment, _, _ := gatewayCatalogue(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) {
		// Read-only, so the route's own read-only flag shows it is Mecatl's.
		return []GatewayTool{{Name: gatewaySignInTool, Description: "list tools again", InputSchema: map[string]any{"type": "object", "additionalProperties": false}, ReadOnly: true, SignIn: true}}, nil
	})
	if err := freezeListing(t, attachment, "enrollment-token"); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if got, want := toolNames(attachment.Tools()), []string{"mcp__anonymous__status", "mcp__first__one", "mcp__second__sign_in"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	r, ok := attachment.lookupRoute("mcp__second__sign_in")
	if !ok || !r.signIn || !r.broker || r.readOnly || r.backend != "second" || r.spec.Description != fmt.Sprintf(signInDescription, "second") {
		t.Fatalf("sign-in route = %+v, %v; want a broker sign-in route with Mecatl's description", r, ok)
	}
	if r, _ := attachment.lookupRoute("mcp__first__one"); r.signIn {
		t.Fatal("a real tool's route is marked as a sign-in route")
	}
}

func TestFreezeFailsClosedOnAGatewayListing(t *testing.T) {
	for name, tc := range map[string]struct {
		authErr error
		listed  []GatewayTool
		err     error
		want    error
		reason  string
	}{
		"not authorized": {
			authErr: identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, ""), want: identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, ""),
			reason: diagnosticReasonListingNotAuthorized,
		},
		"listing error": {err: mcpadapter.ErrGatewayList, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"no tools":      {want: errGatewayListedNoTools, reason: diagnosticReasonNoTools},
		"the sign-in tool beside a tool": {
			listed: []GatewayTool{{Name: "two", InputSchema: objectSchema()}, {Name: gatewaySignInTool, InputSchema: objectSchema(), SignIn: true}},
			want:   errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed,
		},
		"duplicate tool": {listed: []GatewayTool{{Name: "two", InputSchema: objectSchema()}, {Name: "two", InputSchema: objectSchema()}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"private string": {listed: []GatewayTool{{Name: "two", Description: "see listing-token-1", InputSchema: objectSchema()}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"private schema": {listed: []GatewayTool{{Name: "two", InputSchema: map[string]any{"type": "object", "default": "listing-token-1"}}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"invalid name":   {listed: []GatewayTool{{Name: "two words", InputSchema: objectSchema()}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"invalid UTF-8":  {listed: []GatewayTool{{Name: "two", Description: "\xff", InputSchema: objectSchema()}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
		"no schema":      {listed: []GatewayTool{{Name: "two"}}, want: errGatewayListingFailed, reason: diagnosticReasonDiscoveryFailed},
	} {
		t.Run(name, func(t *testing.T) {
			auth := &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{tc.authErr}}
			attachment, _, diag := gatewayCatalogue(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) { return tc.listed, tc.err })
			err := freezeListing(t, attachment, "enrollment-token")
			if !errors.Is(err, tc.want) || !errors.Is(err, ErrAuthenticatedDiscovery) {
				t.Fatalf("FreezeAuthenticatedCatalogue = %v, want %v", err, tc.want)
			}
			if got := toolNames(attachment.Tools()); !reflect.DeepEqual(got, []string{"mcp__anonymous__status"}) {
				t.Fatalf("a failed freeze published %v", got)
			}
			// The recorder joins arguments as fmt.Sprint does, without spaces.
			if !strings.Contains(diag.String(), "reason"+tc.reason+"backend_index1") {
				t.Fatalf("diagnostics %s, want reason %s for backend 1", diag.String(), tc.reason)
			}
		})
	}
}

// TestSignInMarkNamesTheServersSignInTool: only the vMCP's sign-in key, on
// the sign-in tool, naming the listed server, marks a sign-in tool; a mark
// on another tool or for another server fails the listing.
func TestSignInMarkNamesTheServersSignInTool(t *testing.T) {
	mark := func(server any) map[string]any {
		return map[string]any{"com.stacklok.toolhive/sign_in": map[string]any{"server": server, "provider": "github"}}
	}
	for name, c := range map[string]struct {
		meta   map[string]any
		tool   string
		signIn bool
		fails  bool
	}{
		"no meta":            {nil, gatewaySignInTool, false, false},
		"another key":        {map[string]any{"com.example/sign_in": true}, gatewaySignInTool, false, false},
		"the sign-in tool":   {mark("second"), gatewaySignInTool, true, false},
		"another server":     {mark("third"), gatewaySignInTool, false, true},
		"a server not named": {mark(nil), gatewaySignInTool, false, true},
		"a mark that is not an object": {
			map[string]any{"com.stacklok.toolhive/sign_in": "second"}, gatewaySignInTool, false, true,
		},
		"another tool": {mark("second"), "two", false, true},
	} {
		signIn, err := signInMark(c.meta, "second", c.tool)
		if signIn != c.signIn || (err != nil) != c.fails || (err != nil && !errors.Is(err, mcpadapter.ErrGatewayList)) {
			t.Errorf("%s: signInMark = %v, %v; want %v, failing %v", name, signIn, err, c.signIn, c.fails)
		}
	}
}

// TestGatewayListingNeverLeaksTheBearer lists through the embedded gateway
// against a gateway that echoes the bearer in its refusals and in a tool, and
// checks no error or diagnostic carries it.
func TestGatewayListingNeverLeaksTheBearer(t *testing.T) {
	const canary = "LEAKCANARY-enrollment"
	for name, respond := range map[string]func(http.ResponseWriter, *http.Request){
		"refused": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "refused "+r.Header.Get("Authorization"), http.StatusUnauthorized)
		},
		"server error": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "failed "+r.Header.Get("Authorization"), http.StatusInternalServerError)
		},
		"tool echoes it": nil,
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var authorizations []string
			echo := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "gateway", Version: "v1"}, nil)
			mcpsdk.AddTool(echo, &mcpsdk.Tool{Name: "second.two", Description: "token " + canary + "1"},
				func(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
					return &mcpsdk.CallToolResult{}, nil, nil
				})
			mcp := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return echo }, nil)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				authorizations = append(authorizations, r.Header.Get("Authorization"))
				mu.Unlock()
				if respond != nil {
					respond(w, r)
					return
				}
				mcp.ServeHTTP(w, r)
			}))
			t.Cleanup(gateway.Close)
			embedded := embeddedGateway{endpoint: gateway.URL, resource: gateway.URL, client: gateway.Client()}
			attachment, _, diag := gatewayCatalogue(t, &fakeAuthorizer{tokenPrefix: canary}, func(server string, token identitybroker.Token) ([]GatewayTool, error) {
				return embedded.ListTools(t.Context(), server, token)
			})
			freezeErr := freezeListing(t, attachment, "enrollment-token")
			_, listErr := embedded.ListTools(t.Context(), "second", identitybroker.NewToken(canary))
			if freezeErr == nil {
				t.Fatal("the freeze succeeded")
			}
			if respond != nil && listErr == nil {
				t.Fatal("a refused listing succeeded")
			}
			for _, s := range []string{fmt.Sprintf("%v %+v", freezeErr, freezeErr), fmt.Sprintf("%v %+v", listErr, listErr), diag.String()} {
				if strings.Contains(s, canary) {
					t.Fatalf("the bearer leaked: %q", s)
				}
			}
			// Positive control: the gateway got the bearer, in the
			// Authorization header.
			mu.Lock()
			defer mu.Unlock()
			if len(authorizations) == 0 || authorizations[0] != "Bearer "+canary+"1" {
				t.Fatalf("Authorization headers = %q, want the bearer", authorizations)
			}
		})
	}
}

// TestGatewayListingRetriesARejectedTokenOnce: a listing token the gateway
// rejects as invalid is reported to the identity broker in the same
// operation, and the listing runs once more with the fresh token; a second
// rejection, or a refusal that is not a rejected token, fails it.
func TestGatewayListingRetriesARejectedTokenOnce(t *testing.T) {
	two := []GatewayTool{{Name: "two", InputSchema: objectSchema()}}
	for name, tc := range map[string]struct {
		answers []error
		want    error
		// bearers are the tokens the gateway was sent, in order.
		bearers []string
	}{
		"rejected, then listed": {
			answers: []error{mcpadapter.ErrGatewayListTokenRejected, nil},
			bearers: []string{"listing-token-1", "listing-token-2"},
		},
		"rejected twice": {
			answers: []error{mcpadapter.ErrGatewayListTokenRejected, mcpadapter.ErrGatewayListTokenRejected},
			want:    errGatewayListingFailed, bearers: []string{"listing-token-1", "listing-token-2"},
		},
		"failed otherwise": {
			answers: []error{mcpadapter.ErrGatewayList},
			want:    errGatewayListingFailed, bearers: []string{"listing-token-1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var bearers []string
			auth := &fakeAuthorizer{tokenPrefix: "listing-token-"}
			attachment, _, _ := gatewayCatalogue(t, auth, func(_ string, token identitybroker.Token) ([]GatewayTool, error) {
				mu.Lock()
				defer mu.Unlock()
				bearers = append(bearers, token.Value())
				if err := tc.answers[len(bearers)-1]; err != nil {
					return nil, err
				}
				return two, nil
			})
			err := freezeListing(t, attachment, "enrollment-token")
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("freeze = %v, want %v", err, tc.want)
			}
			if !reflect.DeepEqual(bearers, tc.bearers) {
				t.Fatalf("the gateway was sent %v, want %v", bearers, tc.bearers)
			}
			requests := auth.calls()
			if len(requests) != len(tc.bearers) || requests[0].RejectedAttemptID != "" {
				t.Fatalf("AuthorizeCall requests = %+v, want %d, the first reporting nothing", requests, len(tc.bearers))
			}
			if len(requests) == 2 && (requests[1].RejectedAttemptID != "att_1" || requests[1].OperationID != requests[0].OperationID) {
				t.Fatalf("the retry's request = %+v, want the first attempt reported in the same operation", requests[1])
			}
		})
	}
}

// TestGatewayRoutesNeverListWithTheOAuthSignIn: a catalogue built with only
// the MCP broker's own sign-in, as a freeze outside workspace enrollment or a
// lazy refresh is, fails closed on a gateway route rather than listing it
// with that sign-in or discovering it in process.
func TestGatewayRoutesNeverListWithTheOAuthSignIn(t *testing.T) {
	listed := false
	auth := &fakeAuthorizer{}
	attachment, queries, _ := gatewayCatalogue(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) {
		listed = true
		return nil, nil
	})
	_, err := attachment.FreezeAuthenticatedCatalogue(t.Context(), testEnrollmentRef(), staticTokenSource("enrollment-token"))
	if !errors.Is(err, errGatewayListingFailed) {
		t.Fatalf("FreezeAuthenticatedCatalogue with the OAuth sign-in = %v, want errGatewayListingFailed", err)
	}
	if listed || len(auth.calls()) != 0 || slices.Contains(queries.order, "second") {
		t.Fatalf("the gateway route was listed (%t), authorized (%d), or discovered in process (%v)", listed, len(auth.calls()), queries.order)
	}
}
