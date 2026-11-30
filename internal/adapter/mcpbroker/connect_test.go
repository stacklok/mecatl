package mcpbroker

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/toolhive/pkg/oauthproto"
	"github.com/stacklok/toolhive/pkg/vmcp/callbinding"
	"golang.org/x/time/rate"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// The tests in this file drive the connect link (connect.go). None is
// parallel: the real AS-1's sign-ins select users at a shared IdP.

// servedGateway is an MCP broker process with AS-2, trusting the real AS-1
// or not, served on loopback TLS as mecak8s serves it, with its callback at
// /callback and one protected upstream, "private": a bearerBackend behind a
// TokenProvider.
type servedGateway struct {
	process  *Process
	as1      trustedAS1
	broker   as2BrokerClient
	provider *as2signin.TokenProvider
	backend  *bearerBackend
	store    as2signin.Store
	server   *httptest.Server
	// browserRoots verifies the gateway and the company IdP.
	browserRoots *x509.CertPool
	// paths are the paths the browsers requested on the gateway's host.
	mu    sync.Mutex
	paths []string
}

// serveGateway starts a servedGateway; with trust, AS-2 trusts as1.
func serveGateway(t *testing.T, as1 trustedAS1, trust bool) *servedGateway {
	t.Helper()
	h := as1.a.Harness
	g := &servedGateway{as1: as1, broker: newAS2BrokerClient(t), provider: as2signin.NewTokenProvider(t, time.Hour),
		backend: startBearerBackend(t), store: as2signin.NewStore()}
	mux := http.NewServeMux()
	g.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.paths = append(g.paths, r.URL.Path)
		g.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	g.server.StartTLS()
	t.Cleanup(g.server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(g.server.Certificate())

	callback := g.server.URL + "/callback"
	issuer, _, _, err := AS2Endpoints(callback)
	if err != nil {
		t.Fatal(err)
	}
	profile := staticProtectedProfile("private")
	profile.URL = g.backend.url
	profile.OAuth.AuthorizationEndpoint, profile.OAuth.TokenEndpoint = g.provider.AuthorizationEndpoint, g.provider.TokenEndpoint
	config := ToolHiveConfig{CallbackURL: callback, Profiles: []ToolHiveProfile{profile}, BrokerClient: g.broker.config, AuthStorage: g.store.MemoryStorage}
	clientID, secretFile, caFile := as2signin.RegisterAtIdP(t, h, issuer)
	if trust {
		config.AS1Trust = &AS1Trust{
			Issuer: as1.a.Issuer(), JWKSURL: as1.a.JWKSURL(), CAFile: caFile, AllowPrivateAddresses: true, ActorIssuer: as2TestActorIssuer,
			CompanyIdP: AS2CompanyIdP{Issuer: h.IdP.Issuer(), ClientID: clientID, ClientSecretFile: secretFile, CAFile: caFile, AllowPrivateAddresses: true},
		}
	}
	g.process, err = newToolHiveProcess(t.Context(), config,
		toolHiveProcessOptions{runtimeOptions: []Option{WithOAuthLoopbackForTest(t, roots)}, brokerHTTPClient: g.server.Client()})
	if err != nil {
		t.Fatalf("NewToolHiveProcess: %v", err)
	}
	t.Cleanup(func() { _ = g.process.Close() })
	if err := g.process.Handlers.Mount(mux, "/callback"); err != nil {
		t.Fatalf("mount handlers: %v", err)
	}
	g.browserRoots = roots.Clone()
	if !g.browserRoots.AppendCertsFromPEM(readFile(t, caFile)) {
		t.Fatal("the company IdP's CA certificate does not parse")
	}
	return g
}

// connectLink is the connect link on the gateway's host.
func (g *servedGateway) connectLink() string { return g.server.URL + connectPath }

// browser is a browser with its own cookies, trusting the gateway and the
// company IdP; with follow false it does not follow redirects.
func (g *servedGateway) browser(t *testing.T, follow bool) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, Jar: jar,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: g.browserRoots, MinVersion: tls.VersionTLS12}}}
	if !follow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client
}

// visited reports whether a browser requested path on the gateway's host.
func (g *servedGateway) visited(path string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.paths, path)
}

// get makes a GET request to link with browser and returns the status and
// the body.
func get(t *testing.T, browser *http.Client, link string) (int, string, http.Header) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", link, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body), response.Header
}

// pendingConnects is how many sign-ins at the connect link are pending.
func pendingConnects(r *Runtime) int {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.connect.pending
}

// TestConnectLinkStartsAFreshSignInAtAS2: each GET of the connect link,
// unauthenticated, redirects to AS-2's authorization endpoint with the MCP
// broker's protected client, its callback, scope openid only, the vMCP
// resource, and a state and S256 PKCE challenge of its own.
func TestConnectLinkStartsAFreshSignInAtAS2(t *testing.T) {
	g := serveGateway(t, startTrustedAS1(t), true)
	if got := g.process.Gateway; got != nil && got.ConnectLink() != g.connectLink() {
		t.Fatalf("gateway connect link = %q, want %q", got.ConnectLink(), g.connectLink())
	}
	browser := g.browser(t, false)
	seen := map[string]bool{}
	for range 2 {
		status, _, header := get(t, browser, g.connectLink())
		location, err := url.Parse(header.Get("Location"))
		if status != http.StatusFound || err != nil {
			t.Fatalf("connect link: status %d, Location %q", status, header.Get("Location"))
		}
		q := location.Query()
		if location.Scheme+"://"+location.Host+location.Path != g.process.AS2.Issuer+"/oauth/authorize" ||
			q.Get("response_type") != "code" || q.Get("client_id") != g.process.protectedTarget.clientID ||
			q.Get("redirect_uri") != g.server.URL+"/callback" || q.Get("scope") != "openid" ||
			q.Get("resource") != g.process.AS2.Resource || q.Get("code_challenge_method") != "S256" ||
			len(q.Get("code_challenge")) != 43 || q.Get("state") == "" || q.Has("access_type") || q.Has("prompt") {
			t.Fatalf("connect link redirects to %s, want AS-2's authorization endpoint for the protected client, openid only, with S256 PKCE", location)
		}
		if seen[q.Get("state")] || seen[q.Get("code_challenge")] {
			t.Fatal("two opens of the connect link share a state or a PKCE challenge")
		}
		seen[q.Get("state")], seen[q.Get("code_challenge")] = true, true
		if header.Get("Cache-Control") != "no-store" {
			t.Fatalf("connect redirect Cache-Control = %q, want no-store", header.Get("Cache-Control"))
		}
	}
	if n := pendingConnects(g.process.Runtime); n != 2 {
		t.Fatalf("%d sign-ins pending, want 2", n)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, g.connectLink(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST to the connect link: status %d, want 405", response.StatusCode)
	}
}

// TestConnectLinkConnectsTheUserWhoSignsIn is the connect link end to end
// with the real AS-1 and the real embedded AS-2: Alice has never signed in at
// the gateway, so AS-2 refuses her ID-JAG as subject_unknown; she opens the
// connect link, signs in through the company IdP and the provider without
// ToolHive's consent page, and the landing page names her account; the MCP
// broker keeps no token from the sign-in, and AS-2 issued it no refresh
// token. Her next gateway call runs with the provider token she connected.
func TestConnectLinkConnectsTheUserWhoSignsIn(t *testing.T) {
	as1 := startTrustedAS1(t)
	g := serveGateway(t, as1, true)
	as2 := g.process.AS2

	status, body := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-before")
	if status != http.StatusBadRequest || body["error"] != "access_denied" || refusalReason(body) != "subject_unknown" {
		t.Fatalf("redemption before Alice connected: status %d, body %v; want access_denied subject_unknown", status, body)
	}

	as1.a.Harness.IdP.SignInNextAs(identityharness.Alice)
	status, page, header := get(t, g.browser(t, true), g.connectLink())
	if status != http.StatusOK || !strings.Contains(page, "Connected as "+identityharness.Alice+"@example.com.") ||
		!strings.Contains(page, "Go back to your session and retry.") {
		t.Fatalf("landing page: status %d, body %s; want one naming Alice's account", status, page)
	}
	if header.Get("Cache-Control") != "no-store" || !strings.Contains(header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("landing page headers %v, want no-store and a restrictive CSP", header)
	}
	if g.visited(toolHiveBasePath + "/oauth/consent") {
		t.Fatal("the sign-in went through ToolHive's consent page")
	}
	connected := g.provider.LastIssued()
	if connected == "" {
		t.Fatal("the sign-in did not connect the provider")
	}

	// Nothing of the sign-in is kept: no MCP broker session or grant, no
	// pending state, and no AS-2 refresh token.
	r := g.process.Runtime
	r.mu.RLock()
	sessions := len(r.sessions)
	r.mu.RUnlock()
	r.stateMu.Lock()
	states := len(r.states)
	r.stateMu.Unlock()
	if sessions != 0 || states != 0 || pendingConnects(r) != 0 {
		t.Fatalf("after the connect: %d broker sessions, %d callback states, %d pending; want none", sessions, states, pendingConnects(r))
	}
	if n := g.store.Stats().RefreshTokens; n != 0 {
		t.Fatalf("AS-2 holds %d refresh tokens after the connect, want none", n)
	}

	token := echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-after")
	wantRan(t, "Alice's gateway call after she connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-after"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + connected}) {
		t.Fatalf("the backend ran calls with %v, want the provider token Alice connected", got)
	}
	// The state is spent: replaying the callback is refused.
	status, _, _ = get(t, g.browser(t, false), g.server.URL+"/callback?code=replayed&state=unknown")
	if status != http.StatusBadRequest {
		t.Fatalf("callback with an unknown state: status %d, want 400", status)
	}
}

// redeemEcho redeems an ID-JAG of user bound to the echo call of op at as2
// and returns AS-2's status and body.
func redeemEcho(t *testing.T, as1 trustedAS1, broker as2BrokerClient, as2 *AS2, user identitybroker.Token, op string) (int, map[string]any) {
	t.Helper()
	sum, err := callbinding.ArgumentsSHA256(echoArguments)
	if err != nil {
		t.Fatal(err)
	}
	details := []any{map[string]any{
		"type": identitybroker.CallEntryType, "server": "private", "tool": "private.echo", "arguments_sha256": sum, "operation_id": op,
	}}
	idJAG := as1.jwtOf(t, user, as2, as2.Issuer, idJAGType, map[string]any{"resource": as2.Resource, "act": as1.act(), "authorization_details": details})
	return postAS2Token(t, as2, url.Values{
		"grant_type": {oauthproto.GrantTypeJWTBearer}, "assertion": {idJAG}, "resource": {as2.Resource},
		"client_assertion_type": {clientAssertionTyp}, "client_assertion": {broker.assertion(t, as2.Issuer)},
	})
}

// TestConsentPageSkippedOnlyWithTheTrust: with AS-2's trust in AS-1,
// AS-2's authorization endpoint sends the MCP broker's protected client
// straight to the company IdP; without it, ToolHive shows its consent page
// first, and there is no connect link.
func TestConsentPageSkippedOnlyWithTheTrust(t *testing.T) {
	as1 := startTrustedAS1(t)
	idp, err := url.Parse(as1.a.Harness.IdP.Issuer())
	if err != nil {
		t.Fatal(err)
	}
	for _, trust := range []bool{true, false} {
		g := serveGateway(t, as1, trust)
		authorize := g.process.AS2.Issuer + "/oauth/authorize?" + url.Values{
			"response_type": {"code"}, "client_id": {g.process.protectedTarget.clientID}, "redirect_uri": {g.server.URL + "/callback"},
			"scope": {"openid"}, "state": {"consent-page-state"}, "resource": {g.process.AS2.Resource},
			"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"},
		}.Encode()
		status, page, header := get(t, g.browser(t, false), authorize)
		location, _ := url.Parse(header.Get("Location"))
		consentPage := status == http.StatusOK && strings.Contains(page, `name="handle"`)
		toIdP := status >= 300 && status < 400 && location != nil && location.Host == idp.Host
		if trust && (consentPage || !toIdP) || !trust && !consentPage {
			t.Fatalf("trust %v: authorization endpoint answered %d, Location %q; want the consent page only without the trust", trust, status, header.Get("Location"))
		}
		if hasConnect := g.process.Handlers.Connect != nil; hasConnect != trust {
			t.Fatalf("trust %v: connect handler present = %v", trust, hasConnect)
		}
		if status, _, _ := get(t, g.browser(t, false), g.connectLink()); !trust && status != http.StatusNotFound {
			t.Fatalf("without the trust the connect link answered %d, want it not served", status)
		}
	}
}

// connectRuntime is a Runtime serving the connect link through a client at
// a stand-in AS-2 whose token endpoint is token, with clock now.
func connectRuntime(t *testing.T, token *httptest.Server, now func() time.Time) *Runtime {
	t.Helper()
	r, err := New(&Catalogue{}, func(context.Context, SessionRef, string, session.ToolCall) (session.ToolResult, error) {
		return session.ToolResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.oauth.now = now
	r.oauth.httpClient = token.Client()
	r.enableConnect(&oauthRoute{
		authorizationEndpoint: "https://as2.example/v1/mcp/broker/oauth/authorize", tokenEndpoint: token.URL + "/oauth/token",
		callbackURL: "https://as2.example/callback", clientID: "mecatl-client", clientSecret: "mecatl-secret",
		scopes: []string{"openid", "offline_access"}, requestRefresh: true, resource: "https://as2.example/v1/mcp/broker/mcp",
	})
	return r
}

// startConnect opens r's connect link and returns the state and the PKCE
// challenge of the sign-in it started, or the status when it started none.
func startConnect(t *testing.T, r *Runtime) (state, challenge string, status int) {
	t.Helper()
	recorder := httptest.NewRecorder()
	r.connectHandler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://as2.example"+connectPath, nil))
	if recorder.Code != http.StatusFound {
		return "", "", recorder.Code
	}
	location, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return location.Query().Get("state"), location.Query().Get("code_challenge"), recorder.Code
}

// connectCallback answers the callback with query on r.
func connectCallback(t *testing.T, r *Runtime, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	r.CallbackHandler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://as2.example/callback?"+query.Encode(), nil))
	return recorder
}

// unsignedJWT is a JWT with claims and no signature check possible.
func unsignedJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
}

// TestConnectCallbackNamesTheAccountAndKeepsNoToken: the callback of a
// connect sign-in exchanges the code with the sign-in's verifier, the
// protected client's credentials, and the vMCP resource, names the account
// from the access token with HTML escaped, and keeps nothing.
func TestConnectCallbackNamesTheAccountAndKeepsNoToken(t *testing.T) {
	var exchanged url.Values
	var basic bool
	accessToken := unsignedJWT(t, map[string]any{"sub": "u1", "name": `<script>alert("x")</script>`, "email": "alice@example.com"})
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		exchanged = r.PostForm
		user, secret, ok := r.BasicAuth()
		basic = ok && user == "mecatl-client" && secret == "mecatl-secret"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(token.Close)
	r := connectRuntime(t, token, time.Now)
	state, challenge, status := startConnect(t, r)
	if status != http.StatusFound {
		t.Fatalf("connect link: status %d", status)
	}
	got := connectCallback(t, r, url.Values{"code": {"the-code"}, "state": {state}})
	page := got.Body.String()
	if got.Code != http.StatusOK || !strings.Contains(page, "Connected as &lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; (alice@example.com).") || strings.Contains(page, "<script>") {
		t.Fatalf("landing page: status %d, body %s; want the account named and escaped", got.Code, page)
	}
	verifier := exchanged.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if !basic || exchanged.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge ||
		exchanged.Get("resource") != "https://as2.example/v1/mcp/broker/mcp" || exchanged.Get("redirect_uri") != "https://as2.example/callback" {
		t.Fatalf("token request %v (basic %v), want the code, the sign-in's verifier, the resource, and the client's credentials", exchanged, basic)
	}
	r.mu.RLock()
	sessions := len(r.sessions)
	r.mu.RUnlock()
	if sessions != 0 || len(r.states) != 0 || pendingConnects(r) != 0 {
		t.Fatalf("after the callback: %d sessions, %d states, %d pending; want nothing kept", sessions, len(r.states), pendingConnects(r))
	}
	// The state is spent.
	if again := connectCallback(t, r, url.Values{"code": {"the-code"}, "state": {state}}); again.Code != http.StatusBadRequest || strings.Contains(again.Body.String(), "Connected") {
		t.Fatalf("replayed callback: status %d, body %s; want refused", again.Code, again.Body.String())
	}
}

// TestConnectCallbackFailures: an unknown state, a sign-in the user or AS-2
// refused, an expired sign-in, and a failed exchange each get a page that
// names no account.
func TestConnectCallbackFailures(t *testing.T) {
	var tokenStatus int
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(tokenStatus)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(token.Close)
	clock := time.Now()
	r := connectRuntime(t, token, func() time.Time { return clock })

	if got := connectCallback(t, r, url.Values{"code": {"c"}, "state": {"unknown"}}); got.Code != http.StatusBadRequest || strings.Contains(got.Body.String(), "Connected") {
		t.Fatalf("unknown state: status %d, body %s", got.Code, got.Body.String())
	}
	state, _, _ := startConnect(t, r)
	if got := connectCallback(t, r, url.Values{"error": {"access_denied"}, "state": {state}}); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "Sign-in not completed") {
		t.Fatalf("refused sign-in: status %d, body %s", got.Code, got.Body.String())
	}
	state, _, _ = startConnect(t, r)
	clock = clock.Add(r.oauth.ttl)
	if got := connectCallback(t, r, url.Values{"code": {"c"}, "state": {state}}); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "Sign-in not completed") {
		t.Fatalf("expired sign-in: status %d, body %s", got.Code, got.Body.String())
	}
	tokenStatus = http.StatusBadRequest
	state, _, _ = startConnect(t, r)
	if got := connectCallback(t, r, url.Values{"code": {"c"}, "state": {state}}); got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), "Sign-in not completed") {
		t.Fatalf("failed exchange: status %d, body %s", got.Code, got.Body.String())
	}
	if n := pendingConnects(r); n != 0 {
		t.Fatalf("%d sign-ins pending, want none", n)
	}
}

// TestConnectLinkLimits: opening the connect link is rate limited, and the
// pending sign-ins are capped until they expire.
func TestConnectLinkLimits(t *testing.T) {
	token := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(token.Close)
	clock := time.Now()
	r := connectRuntime(t, token, func() time.Time { return clock })

	// The burst, then 429.
	for i := range connectBurst {
		if _, _, status := startConnect(t, r); status != http.StatusFound {
			t.Fatalf("open %d: status %d, want 302", i, status)
		}
	}
	if _, _, status := startConnect(t, r); status != http.StatusTooManyRequests {
		t.Fatalf("open past the burst: status %d, want 429", status)
	}

	// The cap: with the limiter out of the way, pending sign-ins stop at
	// maxPendingConnects until they expire.
	r.connect.limiter.SetLimit(rate.Inf)
	for pendingConnects(r) < maxPendingConnects {
		if _, _, status := startConnect(t, r); status != http.StatusFound {
			t.Fatalf("open with %d pending: status %d, want 302", pendingConnects(r), status)
		}
	}
	if _, _, status := startConnect(t, r); status != http.StatusServiceUnavailable {
		t.Fatalf("open at the cap: status %d, want 503", status)
	}
	clock = clock.Add(r.oauth.ttl)
	if _, _, status := startConnect(t, r); status != http.StatusFound || pendingConnects(r) != 1 {
		t.Fatalf("open after the pending sign-ins expired: status %d, %d pending; want 302 and only it", status, pendingConnects(r))
	}
}
