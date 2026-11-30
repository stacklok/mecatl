package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"golang.org/x/oauth2"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

func unusedBrokerCaller(context.Context, mcpbroker.SessionRef, string, session.ToolCall) (session.ToolResult, error) {
	return session.ToolResult{}, nil
}

func TestConfiguredMCPBrokerSelectsConfiguredPath(t *testing.T) {
	for name, configured := range map[string]ConfiguredMCPBroker{
		"discovered": {MCPBrokerDiscovered: []mcpbroker.ToolDefinition{{Backend: "b", Name: "mcp__b__t", Schema: json.RawMessage(`{"type":"object"}`)}}},
		"caller":     {MCPBrokerCaller: unusedBrokerCaller},
		"authorized caller": {MCPBrokerAuthorizedCaller: func(context.Context, mcpbroker.SessionRef, string, session.ToolCall, oauth2.TokenSource) (session.ToolResult, error) {
			return session.ToolResult{}, nil
		}},
		"query caller": {MCPBrokerQueryCaller: func(context.Context, mcpbroker.SessionRef, string, session.ToolCall, oauth2.TokenSource, string) (session.ToolResult, error) {
			return session.ToolResult{}, nil
		}},
		"options": {MCPBrokerOptions: []mcpbroker.Option{mcpbroker.WithOAuthLimits(0, 0)}},
	} {
		if !configured.selectsConfiguredMCPBroker() {
			t.Errorf("%s alone did not select the configured MCP broker path", name)
		}
	}
	if (ConfiguredMCPBroker{}).selectsConfiguredMCPBroker() {
		t.Error("empty ConfiguredMCPBroker selected the configured MCP broker path")
	}
}

const (
	brokerTestCallbackURL  = "https://broker.example/oauth/callback"
	brokerTestCallbackPath = "/oauth/callback"
	brokerAuthorizePath    = "/v1/mcp/broker/oauth/authorize"
)

// mountedBrokerRoutes mounts built's broker surface and reports whether the
// bundled authorization route and the callback route were registered.
func mountedBrokerRoutes(t *testing.T, built *Built) (authorize, callback bool) {
	t.Helper()
	mux := http.NewServeMux()
	if err := built.MountMCPBrokerHandlers(mux); err != nil {
		t.Fatalf("MountMCPBrokerHandlers: %v", err)
	}
	registered := func(path string) bool {
		_, pattern := mux.Handler(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: path}})
		return pattern != ""
	}
	return registered(brokerAuthorizePath), registered(brokerTestCallbackPath)
}

// The two tests below pin that enabling the identity broker leaves the MCP
// broker path unchanged: only ConfiguredMCPBroker selects it. #2536 passes the
// identity broker into buildMCPBroker on both paths; both tests must keep
// passing with it.

func TestBuildKeepsBundledMCPBrokerWithIdentityBroker(t *testing.T) {
	built, err := buildIsolated(t, t.Context(), Config{
		UseMock: true, NoSoul: true,
		IdentityBroker: true, identityBrokerCore: newClosableCore(t),
		MCPAuthority: mcpauthority.NewBroker(mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL, Routes: []permconfig.MCPServerProfile{protectedToolHiveRoute("calendar")}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(built.Close)
	if built.MCPBroker == nil || built.IdentityBroker == nil {
		t.Fatalf("broker=%v identity broker=%v, want both", built.MCPBroker != nil, built.IdentityBroker != nil)
	}
	if built.MCPBrokerCallbackPath != brokerTestCallbackPath {
		t.Fatalf("callback path = %q, want %q", built.MCPBrokerCallbackPath, brokerTestCallbackPath)
	}
	if authorize, callback := mountedBrokerRoutes(t, built); !authorize || !callback {
		t.Fatalf("bundled routes: authorize=%v callback=%v, want both", authorize, callback)
	}
	built.Close()
	if _, _, err := built.MCPBroker.AttachSession(context.Background(), "after-shutdown"); err == nil {
		t.Fatal("bundled broker accepted attachment after Built.Close")
	}
}

func TestBuildKeepsConfiguredMCPBrokerWithIdentityBroker(t *testing.T) {
	cfg := Config{
		UseMock: true, NoSoul: true,
		IdentityBroker: true, identityBrokerCore: newClosableCore(t),
		MCPAuthority: mcpauthority.NewBroker(mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL}),
	}
	cfg.MCPBrokerCaller = unusedBrokerCaller
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(built.Close)
	if built.MCPBroker == nil || built.IdentityBroker == nil {
		t.Fatalf("broker=%v identity broker=%v, want both", built.MCPBroker != nil, built.IdentityBroker != nil)
	}
	if authorize, callback := mountedBrokerRoutes(t, built); authorize || !callback {
		t.Fatalf("configured routes: authorize=%v callback=%v, want callback only", authorize, callback)
	}
}

// as2TestIssuer is AS-2's issuer for brokerTestCallbackURL.
const as2TestIssuer = "https://broker.example/v1/mcp/broker"

func protectedBrokerAuthority() *mcpauthority.Result {
	return mcpauthority.NewBroker(mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL, Routes: []permconfig.MCPServerProfile{protectedToolHiveRoute("calendar")}})
}

// protectedBrokerAuthorityWithKey is protectedBrokerAuthority with a new
// signing key for the embedded gateway, which an embedded gateway entry
// requires.
func protectedBrokerAuthorityWithKey(t *testing.T) *mcpauthority.Result {
	t.Helper()
	declaration, _ := protectedBrokerAuthority().Broker()
	declaration.SigningKeyFile = writeAS2Key(t, brokerconfigtest.NewKey(t))
	return mcpauthority.NewBroker(declaration)
}

// writeAS2Key writes key as the embedded gateway's signing key and returns
// its path.
func writeAS2Key(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	return brokerconfigtest.WriteKey(t, filepath.Join(t.TempDir(), "as2.pem"), key)
}

// embeddedEntry is the embedded gateway entry for protectedBrokerAuthority's
// embedded gateway, routing servers.
func embeddedEntry(servers ...string) []identitybroker.GatewayEntry {
	return []identitybroker.GatewayEntry{brokerconfigtest.EmbeddedGateway(as2TestIssuer, servers...)}
}

// unusedAS1 points the identity broker's session open at an AS-1 startup
// never calls.
func unusedAS1(issuer string) *IdentityBrokerAS1 {
	return &IdentityBrokerAS1{Issuer: issuer, TokenEndpoint: issuer + "/token", HTTPClient: &http.Client{}}
}

func newBrokerClientKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestBuildRecordsAS2 sets AS-2 up with the identity broker on, an embedded
// gateway entry routing no servers, and a protected route, for each AS-1 the
// broker may have: startup records AS-2's issuer, token endpoint, resource,
// and an in-process client, AS-2 knows the key the broker signs its client
// assertions with, and it publishes the operator's signing key.
func TestBuildRecordsAS2(t *testing.T) {
	h := identityharness.New(t, identityharness.Options{})
	for name, cfg := range map[string]Config{
		"external AS-1": {IdentityBrokerAS1: unusedAS1("https://as1.example")},
		"hosted AS-1":   {IdentityBrokerHostedAS1: hostedAS1Config(t, h, "https://as1.mecatl.test/as1")},
		// AS-1 on AS-2's host, under another path, has another issuer.
		"hosted AS-1 on AS-2's host": {IdentityBrokerHostedAS1: hostedAS1Config(t, h, "https://broker.example/as1")},
		"no AS-1":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.UseMock, cfg.NoSoul = true, true
			as2Key := newBrokerClientKey(t)
			declaration, _ := protectedBrokerAuthority().Broker()
			declaration.SigningKeyFile = writeAS2Key(t, as2Key)
			cfg.IdentityBroker, cfg.MCPAuthority = true, mcpauthority.NewBroker(declaration)
			cfg.IdentityBrokerConfigFile = brokerconfigtest.Write(t, brokerconfigtest.Options{
				HostedAS1: cfg.IdentityBrokerHostedAS1 != nil, Gateways: embeddedEntry(),
				Durations: map[string]string{"as2_request_timeout": "17s"},
			}).Path
			built, err := buildIsolated(t, t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(built.Close)
			as2 := built.identityBrokerAS2
			if as2 == nil {
				t.Fatal("startup recorded no AS-2")
			}
			if as2.Issuer != as2TestIssuer || as2.TokenEndpoint != as2TestIssuer+"/oauth/token" || as2.Resource != as2TestIssuer+"/mcp" {
				t.Fatalf("AS-2 = issuer %q, token endpoint %q, resource %q", as2.Issuer, as2.TokenEndpoint, as2.Resource)
			}
			// The configuration file's as2_request_timeout.
			if as2.HTTPClient == nil || as2.HTTPClient.Timeout != 17*time.Second {
				t.Fatalf("AS-2 client = %+v, want one bounded by the file's 17s", as2.HTTPClient)
			}
			// The in-process client serves the token endpoint and nothing else.
			for _, other := range []string{as2TestIssuer + "/.well-known/jwks.json", "https://other.example/v1/mcp/broker/oauth/token", as2.Resource} {
				if resp, err := as2.HTTPClient.Get(other); err == nil {
					_ = resp.Body.Close()
					t.Errorf("in-process client served %s", other)
				}
			}
			if built.identityBrokerClient == nil {
				t.Fatal("startup recorded no broker client signer")
			}
			// An exchange of a bogus token authenticates the broker client
			// first, so its key decides between invalid_client and a refused
			// grant.
			exchange := func(signer *identitybroker.ClientAssertionSigner) (int, string) {
				t.Helper()
				assertion, err := signer.ClientAssertion(as2.Issuer, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				resp, err := as2.HTTPClient.PostForm(as2.TokenEndpoint, url.Values{
					"grant_type":            {"urn:ietf:params:oauth:grant-type:token-exchange"},
					"subject_token":         {"not-a-token"},
					"subject_token_type":    {"urn:ietf:params:oauth:token-type:access_token"},
					"resource":              {as2.Resource},
					"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
					"client_assertion":      {assertion.Value()},
				})
				if err != nil {
					t.Fatalf("AS-2 token request: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				var body struct {
					Error string `json:"error"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&body)
				return resp.StatusCode, body.Error
			}
			if status, code := exchange(built.identityBrokerClient); status == http.StatusUnauthorized || code == "invalid_client" || code == "" {
				t.Fatalf("the broker client key does not authenticate at AS-2: %d %q", status, code)
			}
			other, err := identitybroker.NewClientAssertionSigner(newBrokerClientKey(t), 0)
			if err != nil {
				t.Fatal(err)
			}
			if status, code := exchange(other); status != http.StatusUnauthorized || code != "invalid_client" {
				t.Fatalf("another key at AS-2: %d %q, want 401 invalid_client", status, code)
			}
			if !as2PublishesKey(t, built, as2Key) {
				t.Fatal("AS-2 does not publish the operator's signing key")
			}
		})
	}
}

// as2PublishesKey reports whether built's embedded authorization server
// publishes key in its key set.
func as2PublishesKey(t *testing.T, built *Built, key *ecdsa.PrivateKey) bool {
	t.Helper()
	mux := http.NewServeMux()
	if err := built.MountMCPBrokerHandlers(mux); err != nil {
		t.Fatalf("MountMCPBrokerHandlers: %v", err)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, as2TestIssuer+"/.well-known/jwks.json", nil))
	var set identitybroker.JWKSet
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &set) != nil {
		t.Fatalf("AS-2 key set: status %d", recorder.Code)
	}
	signer, err := identitybroker.NewClientAssertionSigner(key, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := signer.JWKS().Keys[0]
	return slices.ContainsFunc(set.Keys, func(k identitybroker.JWK) bool { return k.X == want.X && k.Y == want.Y })
}

// TestBuildMCPBrokerSetsNoAS2WithoutAKeySetFile pins that no broker client
// key set file sets up no AS-2.
func TestBuildMCPBrokerSetsNoAS2WithoutAKeySetFile(t *testing.T) {
	parts, err := buildMCPBroker(t.Context(), Config{}, mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL, Routes: []permconfig.MCPServerProfile{protectedToolHiveRoute("calendar")}}, nil, mcpBrokerIdentity{})
	if err != nil {
		t.Fatalf("buildMCPBroker: %v", err)
	}
	t.Cleanup(parts.close)
	if parts.as2 != nil {
		t.Fatalf("no broker client key set set up AS-2 %+v", parts.as2)
	}
}

// TestBuildRecordsNoAS2: without an embedded gateway entry, the MCP broker
// sets no AS-2 up, as with the identity broker off.
func TestBuildRecordsNoAS2(t *testing.T) {
	for name, cfg := range map[string]Config{
		"identity broker off":   {MCPAuthority: protectedBrokerAuthority()},
		"injected core":         {IdentityBroker: true, identityBrokerCore: newClosableCore(t), MCPAuthority: protectedBrokerAuthority()},
		"no gateway entry":      {IdentityBroker: true, MCPAuthority: protectedBrokerAuthority()},
		"no protected route":    {IdentityBroker: true, MCPAuthority: mcpauthority.NewBroker(mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL})},
		"identity broker alone": {IdentityBroker: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.UseMock, cfg.NoSoul = true, true
			if cfg.IdentityBroker && cfg.identityBrokerCore == nil {
				cfg.IdentityBrokerConfigFile = testBrokerConfigFileFor(t, cfg)
			}
			built, err := buildIsolated(t, t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(built.Close)
			if built.identityBrokerAS2 != nil {
				t.Fatalf("startup recorded AS-2 %+v", built.identityBrokerAS2)
			}
		})
	}
}

// TestBuildRefusesAS2WithAS1sIssuer: the identity broker refuses a gateway
// entry whose AS-2 issuer is AS-1's.
func TestBuildRefusesAS2WithAS1sIssuer(t *testing.T) {
	h := identityharness.New(t, identityharness.Options{})
	for name, cfg := range map[string]Config{
		"hosted AS-1":   {IdentityBrokerHostedAS1: hostedAS1Config(t, h, as2TestIssuer)},
		"external AS-1": {IdentityBrokerAS1: unusedAS1(as2TestIssuer)},
		// The same issuer spelled differently is still AS-2's issuer.
		"external AS-1, other spelling": {IdentityBrokerAS1: unusedAS1("HTTPS://Broker.Example:443/v1/mcp/broker/")},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.UseMock, cfg.NoSoul = true, true
			cfg.IdentityBroker, cfg.MCPAuthority = true, protectedBrokerAuthorityWithKey(t)
			cfg.IdentityBrokerConfigFile = brokerconfigtest.Write(t, brokerconfigtest.Options{HostedAS1: cfg.IdentityBrokerHostedAS1 != nil, Gateways: embeddedEntry()}).Path
			built, err := buildIsolated(t, t.Context(), cfg)
			if err == nil {
				built.Close()
				t.Fatal("Build gave AS-2 AS-1's issuer")
			}
			if !strings.Contains(err.Error(), "gateways[0].as2_issuer") || !strings.Contains(err.Error(), "names AS-1's issuer") {
				t.Fatalf("Build error = %v, want the entry's AS-2 issuer refused as AS-1's", err)
			}
		})
	}
}

// TestConfiguredMCPBrokerWithoutBrokerAuthorityBuildsNoBroker pins that
// ConfiguredMCPBroker only chooses a path: without broker MCP authority, Build
// constructs no broker at all.
func TestConfiguredMCPBrokerWithoutBrokerAuthorityBuildsNoBroker(t *testing.T) {
	cfg := Config{Workspace: t.TempDir(), UseMock: true, NoSoul: true}
	cfg.MCPBrokerCaller = unusedBrokerCaller
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(built.Close)
	if built.MCPBroker != nil || built.MCPBrokerHandlers != nil {
		t.Fatal("ConfiguredMCPBroker built a broker without broker MCP authority")
	}
}

func TestBuildMCPBrokerFailuresKeepTheirErrors(t *testing.T) {
	configured := Config{}
	configured.MCPBrokerCaller = unusedBrokerCaller
	collision := configured
	collision.MCPBrokerDiscovered = []mcpbroker.ToolDefinition{{Backend: "calendar", Name: "Read", Schema: json.RawMessage(`{"type":"object"}`)}}
	for _, tc := range []struct {
		name        string
		cfg         Config
		declaration mcpauthority.BrokerConfig
		occupied    []string
		want        string
	}{
		{name: "configured catalogue", cfg: collision, declaration: mcpauthority.BrokerConfig{Routes: []permconfig.MCPServerProfile{{Name: "calendar", Auth: permconfig.MCPAuthProfile{Mode: "none"}}}}, occupied: []string{"Read"}, want: "build MCP broker catalogue: "},
		{name: "configured callback", cfg: configured, declaration: mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL + "?x=1"}, want: "build MCP broker handlers: "},
		{name: "bundled callback", declaration: mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL + "?x=1"}, want: "build bundled MCP broker: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := buildMCPBroker(t.Context(), tc.cfg, tc.declaration, tc.occupied, mcpBrokerIdentity{})
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				parts.close()
				t.Fatalf("buildMCPBroker error = %v, want prefix %q", err, tc.want)
			}
			if parts.service != nil || parts.closer != nil {
				t.Fatalf("failed construction returned broker parts: %+v", parts)
			}
		})
	}
}

// TestBuildMCPBrokerHandsOffPathSpecificParts pins what each path hands to
// the server: only the bundled process inspects connectors and may require
// workspace enrollment, and a broker without an HTTP surface hands over nil
// handlers, which the command roots treat as nothing to mount.
func TestBuildMCPBrokerHandsOffPathSpecificParts(t *testing.T) {
	configured := Config{}
	configured.MCPBrokerCaller = unusedBrokerCaller
	protected := mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL, Routes: []permconfig.MCPServerProfile{protectedToolHiveRoute("calendar")}}
	for _, tc := range []struct {
		name                       string
		cfg                        Config
		declaration                mcpauthority.BrokerConfig
		inspector, enrollment, web bool
	}{
		{name: "bundled without surface", inspector: true},
		{name: "bundled protected", declaration: protected, inspector: true, enrollment: true, web: true},
		{name: "configured without callback", cfg: configured},
		{name: "configured with callback", cfg: configured, declaration: mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL}, web: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := buildMCPBroker(t.Context(), tc.cfg, tc.declaration, nil, mcpBrokerIdentity{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(parts.close)
			if parts.service == nil {
				t.Fatal("no broker service")
			}
			if got := parts.inspector != nil; got != tc.inspector {
				t.Errorf("connector inspector = %v, want %v", got, tc.inspector)
			}
			if parts.workspaceEnrollment != tc.enrollment {
				t.Errorf("workspace enrollment = %v, want %v", parts.workspaceEnrollment, tc.enrollment)
			}
			if got := parts.handlers != nil; got != tc.web {
				t.Errorf("HTTP handlers = %v, want %v", got, tc.web)
			}
		})
	}
}

// TestBundledMCPBrokerClosesUnusedAuthRedisClient covers an anonymous-only
// bundled broker: the process never uses the auth Redis client, so closing
// the broker must still close it.
func TestBundledMCPBrokerClosesUnusedAuthRedisClient(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	parts, err := buildMCPBroker(t.Context(), Config{RedisURL: mr.Addr(), RedisAllowPlaintext: true}, mcpauthority.BrokerConfig{}, nil, mcpBrokerIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if mr.CurrentConnectionCount() == 0 {
		parts.close()
		t.Fatal("auth Redis client never connected; the test cannot observe its close")
	}
	parts.close()
	deadline := time.Now().Add(5 * time.Second)
	for mr.CurrentConnectionCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("auth Redis client still holds %d connections after close", mr.CurrentConnectionCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestToolHiveBrokerConfigCopiesParsedOperatorValues(t *testing.T) {
	routes := []permconfig.MCPServerProfile{{
		Name: "protected", URL: "https://mcp.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
			Issuer: "https://issuer.example", Scopes: []string{"read"},
			Client: permconfig.MCPOAuthClientProfile{Preregistered: &permconfig.MCPPreregisteredClientProfile{ID: "client", SecretEnv: "MECATL_CLIENT_SECRET"}},
			Tools:  []permconfig.MCPStaticToolProfile{{Name: "reviewed", Description: "comparison only", InputSchema: []byte(`{"type":"object"}`), ReadOnly: true}},
		}},
	}}
	config := toolHiveBrokerConfig(routes, "https://broker.example/callback", []string{"Read"}, nil, nil)
	routes[0].Auth.OAuth.Scopes[0] = "changed"
	routes[0].Auth.OAuth.Tools[0].InputSchema[0] = '['

	profile := config.Profiles[0]
	if profile.OAuth.Scopes[0] != "read" || string(profile.Static[0].Schema) != `{"type":"object"}` {
		t.Fatalf("adapter construction values alias permconfig input: %#v", profile)
	}
	if config.CallbackURL != "https://broker.example/callback" || config.Occupied[0] != "Read" {
		t.Fatalf("adapter construction boundary = %#v", config)
	}
}

func TestToolHiveBrokerConfigPreservesStaticOIDCClientVariants(t *testing.T) {
	for _, test := range []struct {
		name   string
		client permconfig.MCPOAuthClientProfile
		wantID string
	}{
		{name: "preregistered", client: permconfig.MCPOAuthClientProfile{Mode: "preregistered", Preregistered: &permconfig.MCPPreregisteredClientProfile{ID: "registered", SecretEnv: "MECATL_CLIENT_SECRET"}}, wantID: "registered"},
		{name: "cimd", client: permconfig.MCPOAuthClientProfile{Mode: "cimd", CIMD: &permconfig.MCPCIMDClientProfile{DocumentURL: "https://client.example/oauth-client.json"}}, wantID: "https://client.example/oauth-client.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			routes := []permconfig.MCPServerProfile{{Name: "protected", URL: "https://mcp.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
				Issuer: "https://issuer.example", Client: test.client, Scopes: []string{"read"},
				Tools: []permconfig.MCPStaticToolProfile{{Name: "read", InputSchema: []byte(`{"type":"object"}`)}},
			}}}}
			profile := toolHiveBrokerConfig(routes, "https://broker.example/callback", nil, nil, nil).Profiles[0]
			if profile.OAuth.Issuer != "https://issuer.example" || profile.OAuth.ClientID != test.wantID || len(profile.Static) != 1 {
				t.Fatalf("adapter profile = %#v", profile)
			}
		})
	}
}

func TestToolHiveConversionCarriesDCRConfig(t *testing.T) {
	routes := []permconfig.MCPServerProfile{{Name: "protected", URL: "https://mcp.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
		Upstream: &permconfig.MCPOAuthUpstreamProfile{Mode: "oauth2", OAuth2: &permconfig.MCPOAuth2UpstreamProfile{AuthorizationEndpoint: "https://auth.example/authorize", TokenEndpoint: "https://auth.example/token"}},
		Client:   permconfig.MCPOAuthClientProfile{Mode: "dcr", DCR: &permconfig.MCPDCRClientProfile{DiscoveryURL: "https://auth.example/.well-known/oauth-authorization-server"}}, Scopes: []string{"read"},
	}}}}
	profile := toolHiveBrokerConfig(routes, "https://broker.example", nil, nil, nil).Profiles[0]
	if profile.OAuth.ClientID != "" || profile.OAuth.DCRDiscoveryURL != "https://auth.example/.well-known/oauth-authorization-server" {
		t.Fatalf("DCR adapter profile = %#v", profile.OAuth)
	}
}

func TestToolHiveConversionCarriesTrust(t *testing.T) {
	route := permconfig.MCPServerProfile{Name: "protected", URL: "https://mcp.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
		Issuer: "https://issuer.example", Scopes: []string{"read"},
		Client: permconfig.MCPOAuthClientProfile{Preregistered: &permconfig.MCPPreregisteredClientProfile{ID: "client"}},
	}}}
	if oauth := toolHiveBrokerConfig([]permconfig.MCPServerProfile{route}, "https://broker.example", nil, nil, nil).Profiles[0].OAuth; oauth.CAFile != "" || oauth.AllowPrivateAddresses {
		t.Fatalf("untrusted adapter OAuth = %#v", oauth)
	}
	route.Auth.OAuth.Trust = &permconfig.MCPOAuthTrustProfile{CAFile: "/etc/mecatl/ca.crt", AllowPrivateAddresses: true}
	if oauth := toolHiveBrokerConfig([]permconfig.MCPServerProfile{route}, "https://broker.example", nil, nil, nil).Profiles[0].OAuth; oauth.CAFile != "/etc/mecatl/ca.crt" || !oauth.AllowPrivateAddresses {
		t.Fatalf("trusted adapter OAuth = %#v", oauth)
	}
	route.Auth.OAuth.Trust = &permconfig.MCPOAuthTrustProfile{AllowPrivateAddresses: true}
	if oauth := toolHiveBrokerConfig([]permconfig.MCPServerProfile{route}, "https://broker.example", nil, nil, nil).Profiles[0].OAuth; oauth.CAFile != "" || !oauth.AllowPrivateAddresses {
		t.Fatalf("private-address adapter OAuth = %#v", oauth)
	}
}

func TestDCRRequiresExplicitOAuth2Upstream(t *testing.T) {
	_, err := mcpbroker.NewToolHiveProcess(t.Context(), mcpbroker.ToolHiveConfig{CallbackURL: "https://broker.example", Profiles: []mcpbroker.ToolHiveProfile{{Name: "protected", URL: "https://mcp.example/mcp", Auth: "oauth", OAuth: &mcpbroker.ToolHiveOAuth{DCRDiscoveryURL: "https://auth.example/discovery"}}}})
	if err == nil {
		t.Fatal("DCR without explicit OAuth2 endpoints constructed successfully")
	}
}

func TestToolHiveBrokerConfigProjectsRefreshTokenRequest(t *testing.T) {
	for _, requestRefreshToken := range []bool{true, false} {
		t.Run("request_refresh_token="+strconv.FormatBool(requestRefreshToken), func(t *testing.T) {
			routes := []permconfig.MCPServerProfile{{
				Name: "protected", URL: "https://mcp.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
					Issuer: "https://issuer.example", Scopes: []string{"openid", "profile"}, RequestRefreshToken: requestRefreshToken,
					Client: permconfig.MCPOAuthClientProfile{Preregistered: &permconfig.MCPPreregisteredClientProfile{ID: "client"}},
				}},
			}}
			oauth := toolHiveBrokerConfig(routes, "https://broker.example/callback", nil, nil, nil).Profiles[0].OAuth
			if oauth.RequestRefreshToken != requestRefreshToken || !reflect.DeepEqual(oauth.Scopes, []string{"openid", "profile"}) {
				t.Fatalf("adapter OAuth = %#v", oauth)
			}
		})
	}
}

func TestToolHiveBrokerConfigBuildsEveryProtectedProviderMapping(t *testing.T) {
	routes := []permconfig.MCPServerProfile{protectedToolHiveRoute("GitHub_Cloud"), protectedToolHiveRoute("Calendar")}
	config := toolHiveBrokerConfig(routes, "https://broker.example/oauth/callback", nil, nil, nil)
	if got := config.Profiles; len(got) != 2 || got[0].Name != "GitHub_Cloud" || got[1].Name != "Calendar" {
		t.Fatalf("configured profiles = %#v", got)
	}

	process, err := mcpbroker.NewToolHiveProcess(t.Context(), config)
	if err != nil {
		t.Fatalf("NewToolHiveProcess: %v", err)
	}
	t.Cleanup(func() { _ = process.Close() })

	construction := reflect.ValueOf(process).Elem().FieldByName("construction")
	upstreams := construction.FieldByName("upstreams")
	backends := construction.FieldByName("backends")
	for i, want := range []string{"github-cloud", "calendar"} {
		if got := upstreams.Index(i).FieldByName("Name").String(); got != want {
			t.Fatalf("constructed upstream %d = %q, want %q", i, got, want)
		}
		provider := backends.Index(i).FieldByName("AuthConfig").Elem().FieldByName("UpstreamInject").Elem().FieldByName("ProviderName").String()
		if provider != want {
			t.Fatalf("backend %d provider = %q, want %q", i, provider, want)
		}
	}
}

func protectedToolHiveRoute(name string) permconfig.MCPServerProfile {
	return permconfig.MCPServerProfile{Name: name, URL: "https://mcp.example/" + name, Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
		Upstream: &permconfig.MCPOAuthUpstreamProfile{Mode: "oauth2", OAuth2: &permconfig.MCPOAuth2UpstreamProfile{
			AuthorizationEndpoint: "https://issuer.example/authorize", TokenEndpoint: "https://issuer.example/token",
		}},
		Client: permconfig.MCPOAuthClientProfile{Mode: "preregistered", Preregistered: &permconfig.MCPPreregisteredClientProfile{ID: name + "-client"}},
	}}}
}

// TestBuildToolHiveAuthRedisClientUsesRedisWhenConfigured proves the
// embedded ToolHive auth server is handed a live client to the operator's
// configured Redis instance — the same managed instance mecatl's own session
// store uses — rather than always falling back to storage.NewMemoryStorage()
// (composition itself never touches the vendored toolhive storage package;
// see TestToolHiveImportsStayBehindApprovedAdapterLeaves).
func TestBuildToolHiveAuthRedisClientUsesRedisWhenConfigured(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)

	client, closeClient, err := buildToolHiveAuthRedisClient(Config{RedisURL: mr.Addr(), RedisAllowPlaintext: true})
	if err != nil {
		t.Fatalf("buildToolHiveAuthRedisClient: %v", err)
	}
	t.Cleanup(closeClient)
	if client == nil {
		t.Fatal("buildToolHiveAuthRedisClient returned a nil client with Redis configured")
	}
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("Ping: %v (proves the client round-trips through the real Redis connection)", err)
	}
}

// TestBuildToolHiveAuthRedisClientFallsBackWithoutRedis proves the "drop-in,
// same interface" property when Redis isn't configured: no client is minted
// here at all, leaving mcpbroker.ToolHiveConfig.AuthRedisClient nil so
// newToolHiveProcess's own fallback selects storage.NewMemoryStorage() —
// unchanged behavior for non-HA/dev deployments.
func TestBuildToolHiveAuthRedisClientFallsBackWithoutRedis(t *testing.T) {
	client, closeClient, err := buildToolHiveAuthRedisClient(Config{})
	if err != nil {
		t.Fatalf("buildToolHiveAuthRedisClient: %v", err)
	}
	closeClient()
	if client != nil {
		t.Fatalf("buildToolHiveAuthRedisClient client = %#v, want nil", client)
	}
}

func TestToolHiveBrokerConfigMapsClientSecretSources(t *testing.T) {
	route := func(name string, client permconfig.MCPPreregisteredClientProfile) permconfig.MCPServerProfile {
		return permconfig.MCPServerProfile{Name: name, URL: "https://mcp.example/" + name, Auth: permconfig.MCPAuthProfile{Mode: "oauth", OAuth: &permconfig.MCPOAuthProfile{
			Issuer: "https://issuer.example", Scopes: []string{"read"},
			Client: permconfig.MCPOAuthClientProfile{Mode: "preregistered", Preregistered: &client},
		}}}
	}
	config := toolHiveBrokerConfig([]permconfig.MCPServerProfile{
		route("envroute", permconfig.MCPPreregisteredClientProfile{ID: "a", SecretEnv: "MECATL_CLIENT_SECRET"}),
		route("fileroute", permconfig.MCPPreregisteredClientProfile{ID: "b", SecretFile: "/run/secrets/client"}),
	}, "https://broker.example/callback", nil, nil, nil)
	if o := config.Profiles[0].OAuth; o.ClientSecretEnv != "MECATL_CLIENT_SECRET" || o.ClientSecretFile != "" {
		t.Fatalf("env route = %#v", o)
	}
	if o := config.Profiles[1].OAuth; o.ClientSecretFile != "/run/secrets/client" || o.ClientSecretEnv != "" {
		t.Fatalf("file route = %#v", o)
	}
}
