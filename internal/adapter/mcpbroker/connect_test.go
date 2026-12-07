package mcpbroker

import (
	"bytes"
	"context"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/toolhive/pkg/oauthproto"
	"github.com/stacklok/toolhive/pkg/vmcp/callbinding"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
	"github.com/stacklok/mecatl/internal/testutil/oauthbrowser"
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
	// consentPages counts the consent pages AS-2 served; tokenRequests the
	// requests that reached AS-2's token endpoint through the gateway's host.
	consentPages, tokenRequests atomic.Int32
}

// serveGateway starts a servedGateway; with trust, AS-2 trusts as1.
func serveGateway(t *testing.T, as1 trustedAS1, trust bool) *servedGateway {
	t.Helper()
	return serveGatewayWith(t, as1, trust, nil)
}

// serveGatewayWith is serveGateway with edit applied to the configuration.
func serveGatewayWith(t *testing.T, as1 trustedAS1, trust bool, edit func(*ToolHiveConfig)) *servedGateway {
	t.Helper()
	h := as1.a.Harness
	g := &servedGateway{as1: as1, broker: newAS2BrokerClient(t), provider: as2signin.NewTokenProvider(t, time.Hour),
		backend: startBearerBackend(t), store: as2signin.NewStore()}
	mux := http.NewServeMux()
	g.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case toolHiveBasePath + "/oauth/token":
			g.tokenRequests.Add(1)
		case toolHiveBasePath + "/oauth/authorize":
			recorded := &recordingWriter{ResponseWriter: w}
			mux.ServeHTTP(recorded, r)
			if isConsentPage(recorded.status, recorded.body.String()) {
				g.consentPages.Add(1)
			}
			return
		}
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
	if edit != nil {
		edit(&config)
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

// serveEntraGateway is serveGateway trusting an AS-1 of its own, with the
// company IdP as Entra ID is: it gives AS-2's registration a sub of its own
// for each user (identityharness.PairwiseSubject), so only the identifying
// claim, oid, on which AS-1 and AS-2 both key users, names a user the same
// at both.
func serveEntraGateway(t *testing.T) (trustedAS1, *servedGateway) {
	t.Helper()
	a := as1servertest.Start(t, identityharness.New(t), func(c *as1server.Config, _ *as1server.DelegateClient) {
		c.Upstream.SubjectClaim = "oid"
	})
	as1 := trustedAS1{
		a:     a,
		alice: a.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}),
		bob:   a.SignIn(t, as1servertest.SignIn{User: identityharness.Bob}),
	}
	g := serveGatewayWith(t, as1, true, func(c *ToolHiveConfig) {
		c.AS1Trust.CompanyIdP.SubjectClaim = "oid"
		a.Harness.IdP.GivePairwiseSubjects(t, c.AS1Trust.CompanyIdP.ClientID)
	})
	return as1, g
}

// recordingWriter records the status and the body of a response.
type recordingWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *recordingWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

// isConsentPage reports whether a response from AS-2's authorization
// endpoint is ToolHive's consent page: ToolHive renders it in answer to the
// GET, as a form that posts the decision to its consent endpoint.
func isConsentPage(status int, body string) bool {
	return status == http.StatusOK && strings.Contains(body, `name="handle"`) &&
		strings.Contains(body, `name="decision" value="approve"`) && strings.Contains(body, "/oauth/consent")
}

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

// get makes a GET request to link with browser and returns the status, the
// body, and the header.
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

// connectAs opens the connect link in a new browser where user signs in at
// the company IdP, and returns the final status and page. The connect client
// is exempt from ToolHive's consent page, so there is nothing to approve.
func (g *servedGateway) connectAs(t *testing.T, user string) (int, string) {
	t.Helper()
	g.as1.a.Harness.IdP.SignInNextAs(user)
	status, page, _ := get(t, g.browser(t, true), g.process.Runtime.connectLink())
	return status, page
}

// connectRetryHint is what the retry page tells a user who is asked to
// connect again.
const connectRetryHint = "If you're asked to connect again, you signed in with a different company account: sign out of it in this browser and open the new link."

// wantRetryPage fails unless the connect callback answered with the page
// asking the user to go back and retry.
func wantRetryPage(t *testing.T, name string, status int, page string) {
	t.Helper()
	if status != http.StatusOK || !strings.Contains(page, "If you finished signing in, go back and retry the call.") || !strings.Contains(page, connectRetryHint) {
		t.Fatalf("%s: status %d, page %s; want the retry page", name, status, page)
	}
}

// TestConnectLinkStartsAFreshSignInAtAS2: with AS-2's trust in AS-1, the
// connect link is on AS-2's issuer's origin, the embedded gateway's connect
// origin, and the same for every user. Each GET, unauthenticated, redirects
// to AS-2's authorization endpoint with the connect client, not the
// protected client, its callback on AS-2's origin, scope openid only, the
// vMCP resource, and a state and S256 PKCE challenge of its own, and sets no
// cookie. Only GET is served.
func TestConnectLinkStartsAFreshSignInAtAS2(t *testing.T) {
	g := serveGatewayWith(t, startTrustedAS1(t), true, func(c *ToolHiveConfig) {
		auth := &fakeAuthorizer{}
		c.GatewayCalls = &GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: &fakeCredentials{}, Servers: []string{"private"}}
		c.EmbeddedGatewayClient = func(http.Handler, string) (*http.Client, error) { return &http.Client{}, nil }
	})
	issuer, err := url.Parse(g.process.AS2.Issuer)
	if err != nil {
		t.Fatal(err)
	}
	origin := issuer.Scheme + "://" + issuer.Host
	link := g.process.Runtime.connectLink()
	if origin != g.server.URL || g.process.Gateway.ConnectOrigin() != origin || link != origin+connectPath {
		t.Fatalf("connect link %q, gateway connect origin %q; want the link on AS-2's issuer's origin %q", link, g.process.Gateway.ConnectOrigin(), origin)
	}
	connectClient := g.process.Runtime.connect.route.clientID
	if connectClient == "" || connectClient == g.process.protectedTarget.clientID {
		t.Fatalf("connect client %q, want a client of its own, not the protected client", connectClient)
	}
	browser := g.browser(t, false)
	seen := map[string]bool{}
	for range 2 {
		status, _, header := get(t, browser, link)
		location, err := url.Parse(header.Get("Location"))
		if status != http.StatusFound || err != nil {
			t.Fatalf("connect link: status %d, Location %q", status, header.Get("Location"))
		}
		q := location.Query()
		if location.Scheme+"://"+location.Host+location.Path != g.process.AS2.Issuer+"/oauth/authorize" ||
			q.Get("response_type") != "code" || q.Get("client_id") != connectClient ||
			q.Get("redirect_uri") != g.process.AS2.Issuer+"/connect/callback" || q.Get("scope") != "openid" ||
			q.Get("resource") != g.process.AS2.Resource || q.Get("code_challenge_method") != "S256" ||
			len(q.Get("code_challenge")) != 43 || len(q.Get("state")) < 32 || q.Has("access_type") || q.Has("prompt") {
			t.Fatalf("connect link redirects to %s, want AS-2's authorization endpoint for the connect client, openid only, with S256 PKCE", location)
		}
		if seen[q.Get("state")] || seen[q.Get("code_challenge")] {
			t.Fatal("two opens of the connect link share a state or a PKCE challenge")
		}
		seen[q.Get("state")], seen[q.Get("code_challenge")] = true, true
		if header.Get("Cache-Control") != "no-store" || len(header.Values("Set-Cookie")) != 0 {
			t.Fatalf("connect redirect Cache-Control %q, Set-Cookie %q; want no-store and no cookie", header.Get("Cache-Control"), header.Values("Set-Cookie"))
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodHead} {
		request, err := http.NewRequestWithContext(t.Context(), method, link, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := browser.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Location") != "" {
			t.Fatalf("%s to the connect link: status %d, want 405", method, response.StatusCode)
		}
	}
}

// TestConnectLinkConnectsAUserWhoNeverSignedIn is the connect link end to
// end with the real AS-1 and the real embedded AS-2, at a company IdP that,
// like Entra ID, gives AS-1's and AS-2's registrations different subs for a
// user: Alice has never signed in at the gateway, so AS-2 refuses her
// ID-JAG as subject_unknown. She opens the connect link, signs in through the
// company IdP and the provider, and the callback asks her to retry. Nothing
// redeems the sign-in's code: no request reaches AS-2's token endpoint and
// AS-2 holds no token from it, and the MCP broker keeps nothing. Her retried
// redemption, resolved by oid, runs her gateway call with the provider token
// she connected.
func TestConnectLinkConnectsAUserWhoNeverSignedIn(t *testing.T) {
	as1, g := serveEntraGateway(t)
	as2 := g.process.AS2

	status, body, idJAG := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-before")
	if status != http.StatusBadRequest || body["error"] != "access_denied" || refusalReason(body) != "subject_unknown" {
		t.Fatalf("redemption before Alice connected: status %d, body %v; want access_denied subject_unknown", status, body)
	}
	if named := jwtClaim(t, idJAG, upstreamSubjectClaim); named["claim"] != "oid" || named["value"] != identityharness.OID(identityharness.Alice) {
		t.Fatalf("the refused ID-JAG names %v, want Alice by oid", named)
	}

	wantRetryPage(t, "Alice's connect", http.StatusOK, mustConnect(t, g, identityharness.Alice))
	if n := g.consentPages.Load(); n != 0 {
		t.Fatalf("AS-2 served %d consent pages during the connect sign-in, want 0", n)
	}
	connected := g.provider.LastIssued()
	if connected == "" {
		t.Fatal("the sign-in did not connect the provider")
	}
	stats := g.store.Stats()
	if n := g.tokenRequests.Load(); n != 0 || stats.AccessTokens != 0 || stats.RefreshTokens != 0 || stats.InvalidatedCodes != 0 {
		t.Fatalf("after the connect: %d token requests, AS-2 store %+v; want no code redeemed and no token", n, stats)
	}
	r := g.process.Runtime
	r.mu.RLock()
	sessions := len(r.sessions)
	r.mu.RUnlock()
	r.stateMu.Lock()
	states := len(r.states)
	r.stateMu.Unlock()
	if sessions != 0 || states != 0 {
		t.Fatalf("after the connect: %d broker sessions, %d callback states; want none", sessions, states)
	}

	token := echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-after")
	wantRan(t, "Alice's gateway call after she connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-after"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + connected}) {
		t.Fatalf("the backend ran calls with %v, want the provider token Alice connected", got)
	}
}

// mustConnect is connectAs's page, failing unless the sign-in reached a page.
func mustConnect(t *testing.T, g *servedGateway, user string) string {
	t.Helper()
	status, page := g.connectAs(t, user)
	if status != http.StatusOK {
		t.Fatalf("%s's connect: status %d, page %s", user, status, page)
	}
	return page
}

// TestConnectLinkOpenedByAnotherUser: the connect link opened in a browser
// where Bob signs in connects only Bob's providers, under his own user, and
// ends on the same retry page. Alice is still unknown to AS-2, so her
// redemption is refused as subject_unknown, and the identifying claim keeps
// the two apart though the company IdP gives AS-2 subs of its own. Once
// Alice connects too, her call runs with her own provider token, never
// Bob's.
func TestConnectLinkOpenedByAnotherUser(t *testing.T) {
	as1, g := serveEntraGateway(t)
	as2 := g.process.AS2

	wantRetryPage(t, "Bob's connect", http.StatusOK, mustConnect(t, g, identityharness.Bob))
	bobs := g.provider.LastIssued()
	if bobs == "" {
		t.Fatal("Bob's sign-in did not reach the provider")
	}
	if status, body, _ := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-alice"); status != http.StatusBadRequest || refusalReason(body) != "subject_unknown" {
		t.Fatalf("Alice's redemption after Bob connected: status %d, body %v; want subject_unknown", status, body)
	}
	token := echoGatewayToken(t, as1, g.broker, as2, as1.bob, "op-bob")
	wantRan(t, "Bob's gateway call after he connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-bob"))

	wantRetryPage(t, "Alice's connect", http.StatusOK, mustConnect(t, g, identityharness.Alice))
	alices := g.provider.LastIssued()
	if alices == "" || alices == bobs {
		t.Fatalf("Alice's sign-in connected %q, want a provider token of her own", alices)
	}
	token = echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-alice-after")
	wantRan(t, "Alice's gateway call after she connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-alice-after"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + bobs, "Bearer " + alices}) {
		t.Fatalf("the backend ran calls with %v, want Bob's with his token and Alice's with hers", got)
	}
}

// jwtClaim is claim name of a JWT, an object, read without the code under
// test; nil when it has none.
func jwtClaim(t *testing.T, token, name string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claim, _ := claims[name].(map[string]any)
	return claim
}

// TestWorkspaceEnrollmentKeepsToolHivesConsentPage is the regression for a
// login CSRF: with AS-2's trust on, the protected client, which workspace
// enrollment uses and whose callback is not bound to the browser that
// started it, still gets ToolHive's consent page. Alice's session starts an
// enrollment; Bob's browser opening its authorization URL is shown the
// consent page, not sent on to the company IdP, and Alice's session gets no
// broker credential; only once the consent is approved does the sign-in
// complete.
func TestWorkspaceEnrollmentKeepsToolHivesConsentPage(t *testing.T) {
	as1 := startTrustedAS1(t)
	g := serveGateway(t, as1, true)

	attached, _, err := g.process.Runtime.AttachSession(t.Context(), "alice-enrollment")
	if err != nil {
		t.Fatalf("AttachSession: %v", err)
	}
	t.Cleanup(func() { _, _ = attached.Close(context.Background()) })
	presentation, err := attached.(contract.WorkspaceEnrollmentAttachment).BeginWorkspaceEnrollment(t.Context())
	if err != nil || !presentation.Valid() {
		t.Fatalf("BeginWorkspaceEnrollment = (%+v, %v)", presentation, err)
	}
	if q := mustQuery(t, presentation.URL); q.Get("client_id") != g.process.protectedTarget.clientID {
		t.Fatalf("enrollment client %q, want the protected client", q.Get("client_id"))
	}
	logical := attached.(*Attachment).logical
	credential := func() bool {
		logical.mu.Lock()
		defer logical.mu.Unlock()
		return logical.brokerCredential != nil
	}

	as1.a.Harness.IdP.SignInNextAs(identityharness.Bob)
	status, page, _ := get(t, g.browser(t, true), presentation.URL)
	if !isConsentPage(status, page) || g.consentPages.Load() != 1 {
		t.Fatalf("Bob's browser opening Alice's enrollment: status %d, %d consent pages; want ToolHive's consent page", status, g.consentPages.Load())
	}
	if credential() || g.provider.LastIssued() != "" {
		t.Fatal("Alice's session holds a broker credential, or the provider issued a token, without the consent being approved")
	}

	// Only the consent page stands between the URL and the sign-in.
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, presentation.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := oauthbrowser.Approve(g.browser(t, true), request)
	if err != nil {
		t.Fatalf("approve the consent: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || !credential() {
		t.Fatalf("after the consent was approved: callback status %d, credential %v; want the sign-in completed", response.StatusCode, credential())
	}
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// redeemEcho redeems an ID-JAG of user bound to the echo call of op at as2
// and returns AS-2's status and body, and the ID-JAG.
func redeemEcho(t *testing.T, as1 trustedAS1, broker as2BrokerClient, as2 *AS2, user identitybroker.Token, op string) (int, map[string]any, string) {
	t.Helper()
	sum, err := callbinding.ArgumentsSHA256(echoArguments)
	if err != nil {
		t.Fatal(err)
	}
	details := []any{map[string]any{
		"type": identitybroker.CallEntryType, "server": "private", "tool": "private.echo", "arguments_sha256": sum, "operation_id": op,
	}}
	idJAG := as1.jwtOf(t, user, as2, as2.Issuer, idJAGType, map[string]any{"resource": as2.Resource, "act": as1.act(), "authorization_details": details})
	status, body := postAS2Token(t, as2, url.Values{
		"grant_type": {oauthproto.GrantTypeJWTBearer}, "assertion": {idJAG}, "resource": {as2.Resource},
		"client_assertion_type": {clientAssertionTyp}, "client_assertion": {broker.assertion(t, as2.Issuer)},
	})
	return status, body, idJAG
}

// authorizeLink is the authorization request a client makes at AS-2.
func authorizeLink(g *servedGateway, clientID, redirectURI string) string {
	return g.process.AS2.Issuer + "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"scope": {"openid"}, "state": {"consent-page-state"}, "resource": {g.process.AS2.Resource},
		"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"},
	}.Encode()
}

// TestEnrollmentClientShowsConsentPage: with and without AS-2's trust in
// AS-1, AS-2's authorization endpoint shows ToolHive's consent page to the
// protected (enrollment) client. Without the trust there is no connect client
// or connect link.
func TestEnrollmentClientShowsConsentPage(t *testing.T) {
	as1 := startTrustedAS1(t)
	for _, trust := range []bool{true, false} {
		g := serveGateway(t, as1, trust)
		status, page, _ := get(t, g.browser(t, false), authorizeLink(g, g.process.protectedTarget.clientID, g.server.URL+"/callback"))
		if !isConsentPage(status, page) {
			t.Fatalf("trust %v: the protected client was not shown the consent page", trust)
		}
		if !trust {
			if g.process.Runtime.connect != nil || g.process.Handlers.Connect != nil || g.process.Handlers.ConnectCallback != nil {
				t.Fatal("without the trust: a connect client or handler is present")
			}
			if status, _, _ := get(t, g.browser(t, false), g.server.URL+connectPath); status != http.StatusNotFound {
				t.Fatalf("without the trust the connect link answered %d, want it not served", status)
			}
		}
	}
}

// TestConnectClientSkipsConsentPage: the connect client is exempt from
// ToolHive's consent page, so its authorization request goes straight on to
// the company IdP, while the enrollment client's, made the same way, still
// gets the consent page.
func TestConnectClientSkipsConsentPage(t *testing.T) {
	g := serveGateway(t, startTrustedAS1(t), true)
	connect := g.process.Runtime.connect.route
	status, page, header := get(t, g.browser(t, false), authorizeLink(g, connect.clientID, connect.callbackURL))
	idp, err := url.Parse(g.as1.a.Harness.IdP.AuthorizationEndpoint())
	if err != nil {
		t.Fatalf("parse the company IdP's authorization endpoint: %v", err)
	}
	location, err := url.Parse(header.Get("Location"))
	if err != nil {
		t.Fatalf("parse the connect client's redirect %q: %v", header.Get("Location"), err)
	}
	toIdP := location.Scheme == idp.Scheme && location.Host == idp.Host && location.Path == idp.Path
	if isConsentPage(status, page) || (status != http.StatusFound && status != http.StatusSeeOther) || !toIdP {
		t.Fatalf("the connect client's authorization request: status %d, consent page %v, location %q; want a redirect to the company IdP", status, isConsentPage(status, page), header.Get("Location"))
	}
	if n := g.consentPages.Load(); n != 0 {
		t.Fatalf("the connect client's request served %d consent pages, want 0", n)
	}
	status, page, _ = get(t, g.browser(t, false), authorizeLink(g, g.process.protectedTarget.clientID, g.server.URL+"/callback"))
	if !isConsentPage(status, page) || g.consentPages.Load() != 1 {
		t.Fatalf("the enrollment client's request: status %d, %d consent pages; want ToolHive's consent page", status, g.consentPages.Load())
	}
}

// TestConsentExemptClientIDs: the exempt list is the connect client's ID and
// nothing else, and is empty, never a blank ID, without a connect client.
func TestConsentExemptClientIDs(t *testing.T) {
	if ids := consentExemptClientIDs(nil); len(ids) != 0 {
		t.Fatalf("no connect client: exempt %q, want none", ids)
	}
	if ids := consentExemptClientIDs(&oauthRoute{}); len(ids) != 0 {
		t.Fatalf("connect client without an ID: exempt %q, want none", ids)
	}
	connect, err := newToolHiveConnectClient("https://as2.example/v1/mcp/broker", "https://as2.example/v1/mcp/broker/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if ids := consentExemptClientIDs(connect); len(ids) != 1 || ids[0] != connect.clientID || connect.clientID == "" {
		t.Fatalf("exempt %q, want exactly the connect client %q", ids, connect.clientID)
	}
}

// connectRuntime is a Runtime serving the connect link through a client at
// a stand-in AS-2 whose token endpoint is token.
func connectRuntime(t *testing.T, token *httptest.Server) *Runtime {
	t.Helper()
	r, err := New(&Catalogue{}, func(context.Context, SessionRef, string, session.ToolCall) (session.ToolResult, error) {
		return session.ToolResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.enableConnect("https://as2.example"+connectPath, &oauthRoute{
		authorizationEndpoint: "https://as2.example/v1/mcp/broker/oauth/authorize", tokenEndpoint: token.URL + "/oauth/token",
		callbackURL: "https://as2.example" + connectCallbackPath, clientID: "connect-client", clientSecret: "connect-secret",
		scopes: []string{connectScope}, resource: "https://as2.example/v1/mcp/broker/mcp",
	})
	return r
}

// TestConnectCallbackShowsAStaticPage: the connect callback answers a code
// with the page asking the user to retry, telling them what being asked
// again means, and an error, such as a cancelled company IdP sign-in, with a page
// saying the sign-in did not complete; anything else, a non-GET, a body, an
// oversized query, duplicate or unknown parameters, neither or both of code
// and error, or no state, gets the invalid-callback page. Every page carries
// the security headers, and no code is ever exchanged.
func TestConnectCallbackShowsAStaticPage(t *testing.T) {
	var exchanges atomic.Int32
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exchanges.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(token.Close)
	r := connectRuntime(t, token)
	base := "https://as2.example" + connectCallbackPath
	callback := func(method, query, body string) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		recorder := httptest.NewRecorder()
		r.connectCallbackHandler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), method, base+"?"+query, reader))
		h := recorder.Header()
		if h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || len(h.Values("Set-Cookie")) != 0 {
			t.Fatalf("%s ?%s: headers %v, want text/html, no-store, nosniff, no-referrer, a restrictive CSP, and no cookie", method, query, h)
		}
		return recorder
	}

	got := callback(http.MethodGet, url.Values{"code": {"the-code"}, "state": {"s"}}.Encode(), "")
	wantRetryPage(t, "a code", got.Code, got.Body.String())
	got = callback(http.MethodGet, url.Values{"code": {"the-code"}, "state": {"s"}, "scope": {"openid"}}.Encode(), "")
	wantRetryPage(t, "a code with its scope", got.Code, got.Body.String())
	got = callback(http.MethodGet, url.Values{"error": {"access_denied"}, "error_description": {"<script>"}, "state": {"s"}}.Encode(), "")
	if page := got.Body.String(); got.Code != http.StatusOK || !strings.Contains(page, "Sign-in not completed; open the link again.") || strings.Contains(page, "retry the call") || strings.Contains(page, "<script>") {
		t.Fatalf("an error: status %d, page %s; want the not-completed page", got.Code, page)
	}
	for _, c := range []struct{ name, method, query, body string }{
		{"a POST", http.MethodPost, url.Values{"code": {"c"}, "state": {"s"}}.Encode(), ""},
		{"a body", http.MethodGet, url.Values{"code": {"c"}, "state": {"s"}}.Encode(), "code=c"},
		{"an oversized query", http.MethodGet, url.Values{"code": {"c"}, "state": {"s"}}.Encode() + "&x=" + strings.Repeat("x", maxCallbackQueryBytes), ""},
		{"neither code nor error", http.MethodGet, url.Values{"state": {"s"}}.Encode(), ""},
		{"no query", http.MethodGet, "", ""},
		{"both code and error", http.MethodGet, url.Values{"code": {"c"}, "error": {"access_denied"}, "state": {"s"}}.Encode(), ""},
		{"no state", http.MethodGet, url.Values{"code": {"c"}}.Encode(), ""},
		{"two codes", http.MethodGet, "code=c&code=d&state=s", ""},
		{"another parameter", http.MethodGet, url.Values{"code": {"c"}, "state": {"s"}, "next": {"https://evil.example"}}.Encode(), ""},
		{"an unparseable query", http.MethodGet, "code=%zz&state=s", ""},
	} {
		got := callback(c.method, c.query, c.body)
		if page := got.Body.String(); got.Code != http.StatusBadRequest || !strings.Contains(page, "Invalid sign-in response") || strings.Contains(page, connectRetryHint) {
			t.Fatalf("%s: status %d, page %s; want the invalid-callback page", c.name, got.Code, page)
		}
	}
	if n := exchanges.Load(); n != 0 {
		t.Fatalf("%d code exchanges, want none", n)
	}
}

// TestConnectLinkClosedRuntime: once the runtime is closed, the connect link
// starts no sign-in.
func TestConnectLinkClosedRuntime(t *testing.T) {
	token := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(token.Close)
	r := connectRuntime(t, token)
	open := func() *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		r.connectHandler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, r.connectLink(), nil))
		return recorder
	}
	if got := open(); got.Code != http.StatusFound {
		t.Fatalf("open before close: status %d, want a sign-in", got.Code)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := open(); got.Code != http.StatusServiceUnavailable || got.Header().Get("Location") != "" {
		t.Fatalf("open after close: status %d, Location %q; want 503 and no sign-in", got.Code, got.Header().Get("Location"))
	}
}
