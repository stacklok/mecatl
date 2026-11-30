package mcpbroker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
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
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/inprocesshttp"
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
	// consentPages counts the consent pages AS-2 served.
	consentPages atomic.Int32
	// idpClientID is AS-2's client at the company IdP, set by
	// serveEntraGateway.
	idpClientID string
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
		if r.URL.Path != toolHiveBasePath+"/oauth/authorize" {
			mux.ServeHTTP(w, r)
			return
		}
		recorded := &recordingWriter{ResponseWriter: w}
		mux.ServeHTTP(recorded, r)
		if isConsentPage(recorded.status, recorded.body.String()) {
			g.consentPages.Add(1)
		}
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
	config := ToolHiveConfig{CallbackURL: callback, Profiles: []ToolHiveProfile{profile}, BrokerClient: g.broker.config, AuthStorage: g.store.MemoryStorage,
		ConnectTokenClient: inProcessTokenClient}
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

// inProcessTokenClient reaches as2, AS-2's token endpoint handler, in
// process at tokenEndpoint, as composition's does, and nothing else.
func inProcessTokenClient(as2 http.Handler, tokenEndpoint string) (*http.Client, error) {
	return inprocesshttp.NewClient(as2, func(u *url.URL) error {
		if u.String() != tokenEndpoint {
			return errors.New("not AS-2's token endpoint")
		}
		return nil
	}), nil
}

// serveEntraGateway is serveGateway trusting an AS-1 of its own, with the
// company IdP as Entra ID is: it gives AS-2's registration a sub of its own
// for each user (identityharness.PairwiseSubject), so AS-2's sub_id never
// names a user as AS-1's does, and AS-1 and AS-2 both key users on oid, the
// identifying claim.
func serveEntraGateway(t *testing.T) (trustedAS1, *servedGateway) {
	t.Helper()
	a := as1servertest.Start(t, identityharness.New(t, identityharness.Options{}), func(c *as1server.Config, _ *as1server.DelegateClient) {
		c.Upstream.SubjectClaim = "oid"
	})
	as1 := trustedAS1{
		a:     a,
		alice: a.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}),
		bob:   a.SignIn(t, as1servertest.SignIn{User: identityharness.Bob}),
	}
	var clientID string
	g := serveGatewayWith(t, as1, true, func(c *ToolHiveConfig) {
		c.AS1Trust.CompanyIdP.SubjectClaim = "oid"
		clientID = c.AS1Trust.CompanyIdP.ClientID
		a.Harness.IdP.GivePairwiseSubjects(t, clientID)
	})
	g.idpClientID = clientID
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

// connectLinkFor is the connect link on the gateway's host for user.
func (g *servedGateway) connectLinkFor(t *testing.T, user identitybroker.UpstreamSubject) string {
	t.Helper()
	link := g.process.Runtime.connectLink(g.server.URL+connectPath, user)
	if link == "" {
		t.Fatal("no connect link")
	}
	return link
}

// connectAlice and connectBob are users connect links are made for in the
// tests on a stand-in AS-2.
var (
	connectAlice = identitybroker.UpstreamSubject{Issuer: "https://login.example.com", Claim: "oid", Value: "alice-204"}
	connectBob   = identitybroker.UpstreamSubject{Issuer: "https://login.example.com", Claim: "oid", Value: "bob-117"}
)

// upstreamSubjectValue is the upstream_subject claim's value naming user,
// as AS-1 and AS-2 set it.
func upstreamSubjectValue(user identitybroker.UpstreamSubject) map[string]any {
	return map[string]any{"iss": user.Issuer, "claim": user.Claim, "value": user.Value}
}

// jwtClaim is claim name of a JWT, read without the code under test; nil
// when it has none.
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

// upstreamSubjectOf is the user a JWT from AS-1, such as an ID-JAG or the
// access token one is made from, names in upstream_subject.
func upstreamSubjectOf(t *testing.T, token string) identitybroker.UpstreamSubject {
	t.Helper()
	claim := jwtClaim(t, token, upstreamSubjectClaim)
	issuer, _ := claim["iss"].(string)
	name, _ := claim["claim"].(string)
	value, _ := claim["value"].(string)
	user := identitybroker.UpstreamSubject{Issuer: issuer, Claim: name, Value: value}
	if !user.Complete() {
		t.Fatalf("the token carries upstream_subject %v, want a complete one", claim)
	}
	return user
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

// wantSignInCookie fails unless header sets the connect sign-in cookie
// with the __Host- prefix, Secure, HttpOnly, SameSite=Lax, Path=/, no
// Domain, and the sign-in's lifetime.
func wantSignInCookie(t *testing.T, header http.Header) {
	t.Helper()
	cookies := (&http.Response{Header: header}).Cookies()
	if len(cookies) != 1 {
		t.Fatalf("Set-Cookie %q, want one sign-in cookie", header.Values("Set-Cookie"))
	}
	c := cookies[0]
	if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode ||
		c.Path != "/" || c.Domain != "" || c.MaxAge != int(defaultAuthorizationTTL/time.Second) || c.Value == "" {
		t.Fatalf("sign-in cookie %q, want __Host-, Secure, HttpOnly, SameSite=Lax, Path=/, no Domain, Max-Age %d", header.Get("Set-Cookie"), int(defaultAuthorizationTTL/time.Second))
	}
}

// TestConnectLinkStartsAFreshSignInAtAS2: each GET of a connect link for a
// user, unauthenticated, sets a sign-in cookie on the browser and redirects
// to AS-2's authorization endpoint with the connect client, not the
// protected client, its callback on AS-2's origin, scope openid only, the
// vMCP resource, and a state and S256 PKCE challenge of its own. The link
// without its marker starts no sign-in.
func TestConnectLinkStartsAFreshSignInAtAS2(t *testing.T) {
	g := serveGateway(t, startTrustedAS1(t), true)
	connectClient := g.process.Runtime.connect.route.clientID
	if connectClient == "" || connectClient == g.process.protectedTarget.clientID {
		t.Fatalf("connect client %q, want a client of its own, not the protected client", connectClient)
	}
	browser := g.browser(t, false)
	link := g.connectLinkFor(t, connectAlice)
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
			len(q.Get("code_challenge")) != 43 || q.Get("state") == "" || q.Has("access_type") || q.Has("prompt") {
			t.Fatalf("connect link redirects to %s, want AS-2's authorization endpoint for the connect client, openid only, with S256 PKCE", location)
		}
		if seen[q.Get("state")] || seen[q.Get("code_challenge")] {
			t.Fatal("two opens of the connect link share a state or a PKCE challenge")
		}
		seen[q.Get("state")], seen[q.Get("code_challenge")] = true, true
		if header.Get("Cache-Control") != "no-store" {
			t.Fatalf("connect redirect Cache-Control = %q, want no-store", header.Get("Cache-Control"))
		}
		wantSignInCookie(t, header)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, link, nil)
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
	status, page, header := get(t, browser, g.server.URL+connectPath)
	if status != http.StatusBadRequest || !strings.Contains(page, "This link has expired or is not valid.") ||
		header.Get("Location") != "" || len(header.Values("Set-Cookie")) != 0 {
		t.Fatalf("the connect link without a marker: status %d, Location %q, Set-Cookie %q; want the expired-link page and no sign-in",
			status, header.Get("Location"), header.Values("Set-Cookie"))
	}
}

// TestEmbeddedGatewayKeepsConnectLinksOnAS2sOrigin: with gateway calls on,
// the embedded gateway's connect origin, the only origin a backend's connect
// link is shown on, is AS-2's issuer's origin, and its connect link for a
// user is the MCP broker's on it, with a marker that opens to that user's
// identity and shows nothing of it. Another user, even one differing in only
// the issuer or the claim, gets another marker; a user with an incomplete
// identity gets no link.
func TestEmbeddedGatewayKeepsConnectLinksOnAS2sOrigin(t *testing.T) {
	g := serveGatewayWith(t, startTrustedAS1(t), true, func(c *ToolHiveConfig) {
		auth := &fakeAuthorizer{}
		c.GatewayCalls = &GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: &fakeCredentials{}, Servers: []string{"private"}}
		c.EmbeddedGatewayClient = func(http.Handler, string) (*http.Client, error) { return &http.Client{}, nil }
	})
	gw := g.process.Gateway
	if gw == nil {
		t.Fatal("no embedded gateway")
	}
	issuer, err := url.Parse(g.process.AS2.Issuer)
	if err != nil {
		t.Fatal(err)
	}
	if want := issuer.Scheme + "://" + issuer.Host; gw.ConnectOrigin() != want || want != g.server.URL {
		t.Fatalf("gateway connect origin = %q, want AS-2's issuer's origin %q", gw.ConnectOrigin(), want)
	}
	link := gw.ConnectLink(connectAlice)
	marker, ok := strings.CutPrefix(link, g.server.URL+connectPath+"?for=")
	if !ok {
		t.Fatalf("gateway connect link = %q, want the connect link with a marker", link)
	}
	wantOpaqueMarker(t, marker, connectAlice)
	if identity, cause := g.process.Runtime.openConnectMarker(marker); cause != "" || !bytes.Equal(identity, connectIdentity(connectAlice)) {
		t.Fatalf("the marker opens to %x (%s), want Alice's identity", identity, cause)
	}
	bobs, _ := strings.CutPrefix(gw.ConnectLink(connectBob), g.server.URL+connectPath+"?for=")
	if identity, cause := g.process.Runtime.openConnectMarker(bobs); cause != "" || bytes.Equal(identity, connectIdentity(connectAlice)) {
		t.Fatalf("Bob's marker opens to Alice's identity (%s)", cause)
	}
	// Users who differ in one part only get markers of their own.
	for _, other := range []identitybroker.UpstreamSubject{
		{Issuer: "https://other.example", Claim: connectAlice.Claim, Value: connectAlice.Value},
		{Issuer: connectAlice.Issuer, Claim: "sub", Value: connectAlice.Value},
	} {
		marker, _ := strings.CutPrefix(gw.ConnectLink(other), g.server.URL+connectPath+"?for=")
		if identity, cause := g.process.Runtime.openConnectMarker(marker); cause != "" || bytes.Equal(identity, connectIdentity(connectAlice)) {
			t.Fatalf("%+v's marker opens to Alice's identity (%s)", other, cause)
		}
	}
	for _, user := range []identitybroker.UpstreamSubject{{}, {Issuer: connectAlice.Issuer, Claim: connectAlice.Claim},
		{Issuer: connectAlice.Issuer, Value: connectAlice.Value}, {Claim: connectAlice.Claim, Value: connectAlice.Value}} {
		if got := gw.ConnectLink(user); got != "" {
			t.Fatalf("connect link for %+v = %q, want none", user, got)
		}
	}
}

// wantOpaqueMarker fails unless marker, base64url, shows nothing of user.
func wantOpaqueMarker(t *testing.T, marker string, user identitybroker.UpstreamSubject) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(marker)
	if err != nil {
		t.Fatalf("marker %q is not base64url: %v", marker, err)
	}
	for _, s := range []string{user.Issuer, user.Value, "login.example", "alice"} {
		if strings.Contains(marker, s) || bytes.Contains(raw, []byte(s)) {
			t.Fatalf("marker %q shows %q", marker, s)
		}
	}
	sum := connectIdentity(user)
	if bytes.Contains(raw, sum) {
		t.Fatal("the marker shows the identity's digest")
	}
}

// signInWith opens link with browser, following redirects, and returns the
// final status and body and the URLs the browser was redirected to.
func signInWith(t *testing.T, browser *http.Client, link string) (int, string, []*url.URL) {
	t.Helper()
	var redirects []*url.URL
	b := *browser
	b.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		redirects = append(redirects, r.URL)
		return nil
	}
	status, body, _ := get(t, &b, link)
	return status, body, redirects
}

// connectTokens records the access tokens the connect client gets from
// AS-2's token endpoint, which the MCP broker discards.
func connectTokens(t *testing.T, r *Runtime) func() []string {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	base := r.connect.tokenClient
	client := *base
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(request)
		if err != nil || request.URL.Path != toolHiveBasePath+"/oauth/token" {
			return response, err
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			return nil, err
		}
		var token struct {
			AccessToken string `json:"access_token"`
		}
		if json.Unmarshal(body, &token) == nil && token.AccessToken != "" {
			mu.Lock()
			tokens = append(tokens, token.AccessToken)
			mu.Unlock()
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	})
	r.connect.tokenClient = &client
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(tokens)
	}
}

// TestConnectLinkConnectsTheUserItIsFor is the connect link end to end
// with the real AS-1 and the real embedded AS-2, at a company IdP that, like
// Entra ID, gives AS-1's and AS-2's registrations different subs for a user:
// Alice has never signed in at the gateway, so AS-2 refuses her ID-JAG as
// subject_unknown; she opens the connect link made for the user that ID-JAG
// names in upstream_subject, signs in through the company IdP and the
// provider without ToolHive's consent page, and the landing page names her
// account. AS-2's token for the connect client names her in upstream_subject
// as the ID-JAG does, under oid, though its sub_id is not AS-1's. The MCP
// broker keeps no token from the sign-in, and AS-2 issued it no refresh
// token. Her next gateway call runs with the provider token she connected,
// and the sign-in's callback cannot be replayed.
func TestConnectLinkConnectsTheUserItIsFor(t *testing.T) {
	as1, g := serveEntraGateway(t)
	as2 := g.process.AS2
	issued := connectTokens(t, g.process.Runtime)

	status, body, idJAG := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-before")
	if status != http.StatusBadRequest || body["error"] != "access_denied" || refusalReason(body) != "subject_unknown" {
		t.Fatalf("redemption before Alice connected: status %d, body %v; want access_denied subject_unknown", status, body)
	}
	alice := upstreamSubjectOf(t, idJAG)
	if alice.Claim != "oid" || alice.Value != identityharness.OID(identityharness.Alice) {
		t.Fatalf("the refused ID-JAG names %+v, want Alice by oid", alice)
	}

	as1.a.Harness.IdP.SignInNextAs(identityharness.Alice)
	browser := g.browser(t, true)
	status, page, redirects := signInWith(t, browser, g.connectLinkFor(t, alice))
	if status != http.StatusOK || !strings.Contains(page, "Connected as "+identityharness.Alice+"@example.com.") ||
		!strings.Contains(page, "Go back to your session and retry.") {
		t.Fatalf("landing page: status %d, body %s; want one naming Alice's account", status, page)
	}
	tokens := issued()
	if len(tokens) != 1 {
		t.Fatalf("the connect client got %d tokens, want 1", len(tokens))
	}
	if got := upstreamSubjectOf(t, tokens[0]); got != alice {
		t.Fatalf("AS-2's connect token names %+v in upstream_subject, want the ID-JAG's %+v", got, alice)
	}
	as1SubID, as2SubID := jwtClaim(t, as1.alice.Value(), "sub_id"), jwtClaim(t, tokens[0], "sub_id")
	if as2SubID["sub"] != identityharness.PairwiseSubject(identityharness.Alice, g.idpClientID) || maps.Equal(as1SubID, as2SubID) {
		t.Fatalf("AS-2's connect token sub_id %v, want Alice's sub at AS-2's registration, not AS-1's %v", as2SubID, as1SubID)
	}
	if n := g.consentPages.Load(); n != 0 {
		t.Fatalf("AS-2 served %d consent pages during the connect sign-in, want none", n)
	}
	connected := g.provider.LastIssued()
	if connected == "" {
		t.Fatal("the sign-in did not connect the provider")
	}

	// Nothing of the sign-in is kept: no MCP broker session or callback
	// state, no AS-2 refresh token, and no sign-in cookie in the browser.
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
	if n := g.store.Stats().RefreshTokens; n != 0 {
		t.Fatalf("AS-2 holds %d refresh tokens after the connect, want none", n)
	}
	gatewayURL, err := url.Parse(g.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range browser.Jar.Cookies(gatewayURL) {
		if c.Name == connectCookieName {
			t.Fatal("the browser keeps the sign-in cookie after the connect, want it cleared")
		}
	}

	token := echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-after")
	wantRan(t, "Alice's gateway call after she connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-after"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + connected}) {
		t.Fatalf("the backend ran calls with %v, want the provider token Alice connected", got)
	}

	// The callback the sign-in ended at, replayed in the same browser, is
	// refused: its cookie is gone.
	var callback string
	for _, u := range redirects {
		if u.Path == connectCallbackPath {
			callback = u.String()
		}
	}
	if callback == "" {
		t.Fatalf("the sign-in never reached the connect callback: %v", redirects)
	}
	if status, page, _ := get(t, browser, callback); status != http.StatusBadRequest || !strings.Contains(page, "Sign-in not completed") {
		t.Fatalf("replayed callback: status %d, body %s; want refused", status, page)
	}
}

// TestConnectLinkOpenedByAnotherUser: Alice's connect link opened in a
// browser where Bob signs in gets the different-account page, which names
// Bob, not Alice, and the MCP broker keeps nothing. Alice is still unknown
// to AS-2. Bob is now known, with the provider he connected: the check
// detects the wrong account but cannot stop AS-2's sign-in (the shortcut
// stacklok/toolhive#7189 removes). Alice's link still works for Alice. The
// company IdP gives AS-1's and AS-2's registrations different subs, so only
// the identifying claim tells the two users apart, and identifies Alice.
func TestConnectLinkOpenedByAnotherUser(t *testing.T) {
	as1, g := serveEntraGateway(t)
	as2 := g.process.AS2
	alice := upstreamSubjectOf(t, as1.alice.Value())
	link := g.connectLinkFor(t, alice)

	as1.a.Harness.IdP.SignInNextAs(identityharness.Bob)
	status, page, _ := signInWith(t, g.browser(t, true), link)
	if status != http.StatusForbidden || !strings.Contains(page, "This link is for a different account") ||
		!strings.Contains(page, "You signed in as "+identityharness.Bob+"@example.com,") || !strings.Contains(page, "Sign out of your company account") ||
		strings.Contains(page, "Connected") || strings.Contains(page, alice.Value) || strings.Contains(page, identityharness.Alice) {
		t.Fatalf("Alice's link signed in as Bob: status %d, body %s; want the different-account page naming only Bob", status, page)
	}
	r := g.process.Runtime
	r.mu.RLock()
	sessions := len(r.sessions)
	r.mu.RUnlock()
	r.stateMu.Lock()
	states := len(r.states)
	r.stateMu.Unlock()
	if sessions != 0 || states != 0 || g.store.Stats().RefreshTokens != 0 {
		t.Fatalf("after the mismatch: %d broker sessions, %d callback states, %d refresh tokens; want none", sessions, states, g.store.Stats().RefreshTokens)
	}

	status, body, _ := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-alice")
	if status != http.StatusBadRequest || refusalReason(body) != "subject_unknown" {
		t.Fatalf("Alice's redemption after Bob opened her link: status %d, body %v; want subject_unknown", status, body)
	}
	bobs := g.provider.LastIssued()
	if bobs == "" {
		t.Fatal("Bob's sign-in did not reach the provider")
	}
	token := echoGatewayToken(t, as1, g.broker, as2, as1.bob, "op-bob")
	wantRan(t, "Bob's gateway call after he opened Alice's link", sendEcho(t, as2.Resource, g.server.Client(), token, "op-bob"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + bobs}) {
		t.Fatalf("the backend ran calls with %v, want the provider token Bob connected", got)
	}

	as1.a.Harness.IdP.SignInNextAs(identityharness.Alice)
	if status, page, _ := signInWith(t, g.browser(t, true), link); status != http.StatusOK || !strings.Contains(page, "Connected as "+identityharness.Alice+"@example.com.") {
		t.Fatalf("Alice opening her link: status %d, body %s; want connected", status, page)
	}
	token = echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-alice-after")
	wantRan(t, "Alice's gateway call after she connected", sendEcho(t, as2.Resource, g.server.Client(), token, "op-alice-after"))
}

// TestWorkspaceEnrollmentKeepsToolHivesConsentPage is the regression for a
// login CSRF: with AS-2's trust on, the protected client, which workspace
// enrollment uses and whose callback is not bound to the browser that
// started it, still gets ToolHive's consent page. Alice's session starts an
// enrollment; Bob's browser opening its authorization URL is shown the
// consent page, not sent on to the company IdP, and Alice's session gets no
// broker credential; only once the consent is approved does the sign-in
// complete. The connect client alone is exempt.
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

// TestConsentPageSkippedOnlyForTheConnectClient: with AS-2's trust in AS-1,
// AS-2's authorization endpoint sends the connect client straight to the
// company IdP, and shows the protected client ToolHive's consent page;
// without the trust there is no connect client or connect link, and the
// protected client gets the consent page.
func TestConsentPageSkippedOnlyForTheConnectClient(t *testing.T) {
	as1 := startTrustedAS1(t)
	idp, err := url.Parse(as1.a.Harness.IdP.Issuer())
	if err != nil {
		t.Fatal(err)
	}
	for _, trust := range []bool{true, false} {
		g := serveGateway(t, as1, trust)
		authorize := func(clientID, redirectURI string) (consentPage, toIdP bool) {
			link := g.process.AS2.Issuer + "/oauth/authorize?" + url.Values{
				"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
				"scope": {"openid"}, "state": {"consent-page-state"}, "resource": {g.process.AS2.Resource},
				"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"},
			}.Encode()
			status, page, header := get(t, g.browser(t, false), link)
			location, _ := url.Parse(header.Get("Location"))
			return isConsentPage(status, page), status >= 300 && status < 400 && location != nil && location.Host == idp.Host
		}
		if consent, _ := authorize(g.process.protectedTarget.clientID, g.server.URL+"/callback"); !consent {
			t.Fatalf("trust %v: the protected client was not shown the consent page", trust)
		}
		if !trust {
			if g.process.Runtime.connect != nil || g.process.Handlers.Connect != nil || g.process.Handlers.ConnectCallback != nil {
				t.Fatal("without the trust: a connect client or handler is present")
			}
			if status, _, _ := get(t, g.browser(t, false), g.server.URL+connectPath); status != http.StatusNotFound {
				t.Fatalf("without the trust the connect link answered %d, want it not served", status)
			}
			continue
		}
		connect := g.process.Runtime.connect.route
		if consent, toIdP := authorize(connect.clientID, connect.callbackURL); consent || !toIdP {
			t.Fatalf("the connect client: consent page %v, sent to the company IdP %v; want straight to the IdP", consent, toIdP)
		}
	}
}

// connectRuntime is a Runtime serving the connect link through a client at
// a stand-in AS-2 whose token endpoint is token, with clock now. Only the
// connect link's token client reaches token: the runtime's OAuth client,
// hardened, refuses its loopback address and certificate.
func connectRuntime(t *testing.T, token *httptest.Server, now func() time.Time) *Runtime {
	t.Helper()
	r, err := New(&Catalogue{}, func(context.Context, SessionRef, string, session.ToolCall) (session.ToolResult, error) {
		return session.ToolResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.oauth.now = now
	if err := r.enableConnect(&oauthRoute{
		authorizationEndpoint: "https://as2.example/v1/mcp/broker/oauth/authorize", tokenEndpoint: token.URL + "/oauth/token",
		callbackURL: "https://as2.example" + connectCallbackPath, clientID: "connect-client", clientSecret: "connect-secret",
		scopes: []string{connectScope}, resource: "https://as2.example/v1/mcp/broker/mcp",
	}, token.Client()); err != nil {
		t.Fatal(err)
	}
	return r
}

// started is a sign-in the connect link started: its state, its PKCE
// challenge, the cookie it set, and the response's header.
type started struct {
	state, challenge string
	cookie           *http.Cookie
	header           http.Header
}

// openLink answers a GET of link on r's connect link.
func openLink(t *testing.T, r *Runtime, link string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	r.connectHandler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, link, nil))
	return recorder
}

// standInLink is r's connect link for user on the stand-in AS-2.
func standInLink(t *testing.T, r *Runtime, user identitybroker.UpstreamSubject) string {
	t.Helper()
	link := r.connectLink("https://as2.example"+connectPath, user)
	if link == "" {
		t.Fatal("no connect link")
	}
	return link
}

// startConnect opens r's connect link for connectAlice.
func startConnect(t *testing.T, r *Runtime) started {
	t.Helper()
	recorder := openLink(t, r, standInLink(t, r, connectAlice))
	if recorder.Code != http.StatusFound {
		t.Fatalf("connect link: status %d", recorder.Code)
	}
	location, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("connect link set %d cookies, want 1", len(cookies))
	}
	return started{state: location.Query().Get("state"), challenge: location.Query().Get("code_challenge"), cookie: cookies[0], header: recorder.Header()}
}

// connectCallback answers the connect callback with query and cookie, if
// any, on r.
func connectCallback(t *testing.T, r *Runtime, query url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://as2.example"+connectCallbackPath+"?"+query.Encode(), nil)
	if cookie != nil {
		request.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	r.connectCallbackHandler().ServeHTTP(recorder, request)
	return recorder
}

// wantCookieCleared fails unless got clears the sign-in cookie.
func wantCookieCleared(t *testing.T, got *httptest.ResponseRecorder) {
	t.Helper()
	cookies := got.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != connectCookieName || cookies[0].MaxAge >= 0 || cookies[0].Value != "" ||
		!cookies[0].Secure || cookies[0].Path != "/" {
		t.Fatalf("callback Set-Cookie %q, want the sign-in cookie cleared", got.Header().Values("Set-Cookie"))
	}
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
// connect sign-in, with the browser's cookie, exchanges the code with the
// sign-in's verifier, the connect client's credentials, and the vMCP
// resource, names the account from the access token with HTML escaped,
// clears the cookie, and keeps nothing.
func TestConnectCallbackNamesTheAccountAndKeepsNoToken(t *testing.T) {
	var exchanged url.Values
	var basic bool
	var exchanges atomic.Int32
	accessToken := unsignedJWT(t, map[string]any{"sub": "u1", "name": `<script>alert("x")</script>`, "email": "alice@example.com", upstreamSubjectClaim: upstreamSubjectValue(connectAlice)})
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		_ = r.ParseForm()
		exchanged = r.PostForm
		user, secret, ok := r.BasicAuth()
		basic = ok && user == "connect-client" && secret == "connect-secret"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(token.Close)
	r := connectRuntime(t, token, time.Now)
	s := startConnect(t, r)
	wantSignInCookie(t, s.header)
	got := connectCallback(t, r, url.Values{"code": {"the-code"}, "state": {s.state}}, s.cookie)
	page := got.Body.String()
	if got.Code != http.StatusOK || !strings.Contains(page, "Connected as &lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; (alice@example.com).") || strings.Contains(page, "<script>") {
		t.Fatalf("landing page: status %d, body %s; want the account named and escaped", got.Code, page)
	}
	h := got.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("landing page headers %v, want no-store, nosniff, no-referrer and a restrictive CSP", h)
	}
	wantCookieCleared(t, got)
	verifier := exchanged.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if !basic || exchanged.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != s.challenge ||
		exchanged.Get("resource") != "https://as2.example/v1/mcp/broker/mcp" || exchanged.Get("redirect_uri") != "https://as2.example"+connectCallbackPath {
		t.Fatalf("token request %v (basic %v), want the code, the sign-in's verifier, the resource, and the client's credentials", exchanged, basic)
	}
	r.mu.RLock()
	sessions := len(r.sessions)
	r.mu.RUnlock()
	if sessions != 0 || len(r.states) != 0 {
		t.Fatalf("after the callback: %d sessions, %d states; want nothing kept", sessions, len(r.states))
	}
	// Replayed after completion, the browser no longer sends the cookie.
	if again := connectCallback(t, r, url.Values{"code": {"the-code"}, "state": {s.state}}, nil); again.Code != http.StatusBadRequest || strings.Contains(again.Body.String(), "Connected") {
		t.Fatalf("replayed callback: status %d, body %s; want refused", again.Code, again.Body.String())
	}
	if n := exchanges.Load(); n != 1 {
		t.Fatalf("%d code exchanges, want 1", n)
	}
}

// TestConnectCallbackRefusesCallbacksNotBoundToTheBrowser: a callback
// without the sign-in cookie, with a tampered cookie or one sealed by
// another process, with an expired cookie, or with a state that is not the
// cookie's (another browser's sign-in) gets a page naming no account,
// clears the cookie, and exchanges no code. A refused sign-in exchanges no
// code either, and a failed exchange gets the same page.
func TestConnectCallbackRefusesCallbacksNotBoundToTheBrowser(t *testing.T) {
	var exchanges atomic.Int32
	var tokenStatus atomic.Int32
	tokenStatus.Store(http.StatusOK)
	accessToken := unsignedJWT(t, map[string]any{upstreamSubjectClaim: upstreamSubjectValue(connectAlice)})
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(tokenStatus.Load()))
		if tokenStatus.Load() != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(token.Close)
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	r := connectRuntime(t, token, now)
	other := connectRuntime(t, token, now)

	refused := func(name string, query url.Values, cookie *http.Cookie, wantStatus int) {
		t.Helper()
		before := exchanges.Load()
		got := connectCallback(t, r, query, cookie)
		if got.Code != wantStatus || !strings.Contains(got.Body.String(), "Sign-in not completed") || strings.Contains(got.Body.String(), "Connected") {
			t.Fatalf("%s: status %d, body %s; want %d and the failure page", name, got.Code, got.Body.String(), wantStatus)
		}
		wantCookieCleared(t, got)
		if wantStatus != http.StatusBadGateway && exchanges.Load() != before {
			t.Fatalf("%s: the code was exchanged", name)
		}
	}

	browser1, browser2 := startConnect(t, r), startConnect(t, r)
	code := func(state string) url.Values { return url.Values{"code": {"c"}, "state": {state}} }
	refused("no cookie", code(browser1.state), nil, http.StatusBadRequest)
	tampered := *browser1.cookie
	raw, err := base64.RawURLEncoding.DecodeString(tampered.Value)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	tampered.Value = base64.RawURLEncoding.EncodeToString(raw)
	refused("tampered cookie", code(browser1.state), &tampered, http.StatusBadRequest)
	refused("garbage cookie", code(browser1.state), &http.Cookie{Name: connectCookieName, Value: "not-base64!"}, http.StatusBadRequest)
	foreign := startConnect(t, other)
	refused("another process's cookie", code(foreign.state), foreign.cookie, http.StatusBadRequest)
	// Browser 2 cannot finish browser 1's sign-in with its own cookie.
	refused("another browser's state", code(browser1.state), browser2.cookie, http.StatusBadRequest)
	refused("refused sign-in", url.Values{"error": {"access_denied"}, "state": {browser1.state}}, browser1.cookie, http.StatusBadRequest)

	expiring := startConnect(t, r)
	mu.Lock()
	clock = clock.Add(r.oauth.ttl)
	mu.Unlock()
	refused("expired cookie", code(expiring.state), expiring.cookie, http.StatusBadRequest)

	tokenStatus.Store(http.StatusBadRequest)
	failing := startConnect(t, r)
	refused("failed exchange", code(failing.state), failing.cookie, http.StatusBadGateway)

	// The controls: the same callbacks with the right cookie and state go
	// through.
	tokenStatus.Store(http.StatusOK)
	ok := startConnect(t, r)
	if got := connectCallback(t, r, code(ok.state), ok.cookie); got.Code != http.StatusOK {
		t.Fatalf("bound callback: status %d, body %s", got.Code, got.Body.String())
	}
}

// TestConnectLinkRefusesLinksWithoutAValidMarker: a connect link with no
// marker, an empty, garbled, tampered, or expired one, one another process
// sealed, a sign-in cookie in its place, or other query parameters gets the
// expired-link page, sets no cookie, and redirects nowhere. A marker is good
// until connectLinkLifetime has passed.
func TestConnectLinkRefusesLinksWithoutAValidMarker(t *testing.T) {
	token := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(token.Close)
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	r := connectRuntime(t, token, now)
	other := connectRuntime(t, token, now)
	base := "https://as2.example" + connectPath

	link := standInLink(t, r, connectAlice)
	marker := mustQuery(t, link).Get(connectForParameter)
	wantOpaqueMarker(t, marker, connectAlice)
	raw, err := base64.RawURLEncoding.DecodeString(marker)
	if err != nil {
		t.Fatal(err)
	}
	tampered := slices.Clone(raw)
	tampered[len(tampered)-1] ^= 1
	tamperedExpiry := slices.Clone(raw)
	tamperedExpiry[r.connect.seals.NonceSize()] ^= 1
	cookie := startConnect(t, r).cookie.Value
	with := func(values url.Values) string { return base + "?" + values.Encode() }
	refused := func(name, link string) {
		t.Helper()
		got := openLink(t, r, link)
		if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "This link has expired or is not valid. Go back to your session and retry the call to get a new link.") ||
			got.Header().Get("Location") != "" || len(got.Header().Values("Set-Cookie")) != 0 || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: status %d, Location %q, Set-Cookie %q, body %s; want the expired-link page and no sign-in",
				name, got.Code, got.Header().Get("Location"), got.Header().Values("Set-Cookie"), got.Body.String())
		}
	}
	refused("no marker", base)
	refused("empty marker", with(url.Values{connectForParameter: {""}}))
	refused("garbled marker", with(url.Values{connectForParameter: {"not-base64!"}}))
	refused("short marker", with(url.Values{connectForParameter: {"AAAA"}}))
	refused("tampered marker", with(url.Values{connectForParameter: {base64.RawURLEncoding.EncodeToString(tampered)}}))
	refused("tampered expiry", with(url.Values{connectForParameter: {base64.RawURLEncoding.EncodeToString(tamperedExpiry)}}))
	refused("another process's marker", with(url.Values{connectForParameter: {mustQuery(t, standInLink(t, other, connectAlice)).Get(connectForParameter)}}))
	refused("a sign-in cookie as the marker", with(url.Values{connectForParameter: {cookie}}))
	refused("two markers", with(url.Values{connectForParameter: {marker, marker}}))
	refused("another parameter", with(url.Values{connectForParameter: {marker}, "next": {"https://evil.example"}}))
	refused("an oversized query", with(url.Values{connectForParameter: {marker}})+"&"+strings.Repeat("x", maxCallbackQueryBytes))

	// The control: the link itself starts a sign-in until it expires.
	advance(connectLinkLifetime - time.Second)
	if got := openLink(t, r, link); got.Code != http.StatusFound {
		t.Fatalf("the link a second before it expires: status %d, want a sign-in", got.Code)
	}
	advance(time.Second)
	refused("expired marker", link)
}

// TestConnectLinkIsRateLimited: the connect link and its callback share one
// global limit. Past connectBurst requests in an instant, an open of a valid
// link starts no sign-in, sets no cookie, and gets 429 with a page asking the
// user to wait, as does a callback, which exchanges no code; the limit refills
// at connectRatePerSec.
func TestConnectLinkIsRateLimited(t *testing.T) {
	var exchanges atomic.Int32
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exchanges.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(token.Close)
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	r := connectRuntime(t, token, now)
	link := standInLink(t, r, connectAlice)
	busy := func(name string, got *httptest.ResponseRecorder) {
		t.Helper()
		h := got.Header()
		if got.Code != http.StatusTooManyRequests || !strings.Contains(got.Body.String(), "Wait a moment, then open the link again.") ||
			h.Get("Location") != "" || len(h.Values("Set-Cookie")) != 0 || h.Get("Retry-After") == "" ||
			h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Fatalf("%s: status %d, header %v, body %s; want 429 and the wait page, and no sign-in", name, got.Code, h, got.Body.String())
		}
	}

	var signIn started
	for i := range connectBurst {
		got := openLink(t, r, link)
		if got.Code != http.StatusFound {
			t.Fatalf("open %d of %d in an instant: status %d, want a sign-in", i+1, connectBurst, got.Code)
		}
		location, _ := url.Parse(got.Header().Get("Location"))
		signIn = started{state: location.Query().Get("state"), cookie: got.Result().Cookies()[0]}
	}
	busy("an open past the burst", openLink(t, r, link))
	busy("a callback past the burst", connectCallback(t, r, url.Values{"code": {"c"}, "state": {signIn.state}}, signIn.cookie))
	if n := exchanges.Load(); n != 0 {
		t.Fatalf("%d code exchanges past the burst, want none", n)
	}

	mu.Lock()
	clock = clock.Add(time.Second / connectRatePerSec)
	mu.Unlock()
	if got := openLink(t, r, link); got.Code != http.StatusFound {
		t.Fatalf("an open once the limit refilled: status %d, want a sign-in", got.Code)
	}
	busy("the open after", openLink(t, r, link))
}

// TestConnectLinkSealsItsUserInTheSignInCookie: the sign-in a link starts
// carries the identity of the user the link is for in its cookie, sealed.
func TestConnectLinkSealsItsUserInTheSignInCookie(t *testing.T) {
	token := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(token.Close)
	r := connectRuntime(t, token, time.Now)
	for _, user := range []identitybroker.UpstreamSubject{connectAlice, connectBob} {
		got := openLink(t, r, standInLink(t, r, user))
		cookies := got.Result().Cookies()
		if got.Code != http.StatusFound || len(cookies) != 1 {
			t.Fatalf("%s's link: status %d, %d cookies", user.Value, got.Code, len(cookies))
		}
		raw, err := base64.RawURLEncoding.DecodeString(cookies[0].Value)
		if err != nil || bytes.Contains(raw, []byte(user.Value)) || bytes.Contains(raw, connectIdentity(user)) {
			t.Fatalf("%s's sign-in cookie shows the user (%v)", user.Value, err)
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://as2.example"+connectCallbackPath, nil)
		request.AddCookie(&http.Cookie{Name: cookies[0].Name, Value: cookies[0].Value})
		signIn, cause := r.openConnectCookie(request)
		if cause != "" || !bytes.Equal(signIn.For, connectIdentity(user)) {
			t.Fatalf("%s's sign-in cookie carries %x (%s), want the link's user", user.Value, signIn.For, cause)
		}
	}
}

// TestConnectCallbackChecksTheLinksUser: after the code exchange, the
// callback shows the landing page only when the upstream_subject of AS-2's
// token is the user the link is for: the same issuer, identifying claim, and
// value. Another user, the same value at another IdP or under another claim,
// or the link's user named only by sub_id, gets the different-account page,
// naming who signed in but not whom the link is for; a token with no valid
// upstream_subject gets the failure page. The MCP broker keeps nothing
// either way.
func TestConnectCallbackChecksTheLinksUser(t *testing.T) {
	var accessToken atomic.Value
	token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken.Load(), "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(token.Close)
	r := connectRuntime(t, token, time.Now)
	bob := map[string]any{"name": "Bob", "email": "bob@example.com"}
	claims := func(upstream any) map[string]any {
		c := maps.Clone(bob)
		if upstream != nil {
			c[upstreamSubjectClaim] = upstream
		}
		return c
	}
	with := func(edit func(*identitybroker.UpstreamSubject)) map[string]any {
		user := connectAlice
		edit(&user)
		return claims(upstreamSubjectValue(user))
	}
	for _, c := range []struct {
		name   string
		claims map[string]any
		status int
		want   string
	}{
		{"the link's user", map[string]any{"name": "Alice", upstreamSubjectClaim: upstreamSubjectValue(connectAlice)}, http.StatusOK, "Connected as Alice."},
		{"the link's user with a sub_id of their own at AS-2", map[string]any{"name": "Alice", upstreamSubjectClaim: upstreamSubjectValue(connectAlice),
			"sub_id": map[string]any{"format": "iss_sub", "iss": connectAlice.Issuer, "sub": "pairwise-alice"}}, http.StatusOK, "Connected as Alice."},
		{"another user", claims(upstreamSubjectValue(connectBob)), http.StatusForbidden, "You signed in as Bob (bob@example.com), which is not the account this link is for."},
		{"the same value at another IdP", with(func(u *identitybroker.UpstreamSubject) { u.Issuer = "https://other.example" }), http.StatusForbidden, "This link is for a different account"},
		{"the same value under another claim", with(func(u *identitybroker.UpstreamSubject) { u.Claim = "sub" }), http.StatusForbidden, "This link is for a different account"},
		{"no upstream_subject", claims(nil), http.StatusBadGateway, "Sign-in not completed"},
		{"the link's user by sub_id only", map[string]any{"name": "Alice", "sub_id": map[string]any{"format": "iss_sub", "iss": connectAlice.Issuer, "sub": connectAlice.Value}}, http.StatusBadGateway, "Sign-in not completed"},
		{"an upstream_subject without a value", claims(map[string]any{"iss": connectAlice.Issuer, "claim": connectAlice.Claim}), http.StatusBadGateway, "Sign-in not completed"},
		{"an upstream_subject with an empty claim", claims(map[string]any{"iss": connectAlice.Issuer, "claim": "", "value": connectAlice.Value}), http.StatusBadGateway, "Sign-in not completed"},
		{"an upstream_subject whose value is not a string", claims(map[string]any{"iss": connectAlice.Issuer, "claim": connectAlice.Claim, "value": 7}), http.StatusBadGateway, "Sign-in not completed"},
		{"an upstream_subject that is not an object", claims(connectAlice.Value), http.StatusBadGateway, "Sign-in not completed"},
		{"a null upstream_subject", map[string]any{"name": "Bob", upstreamSubjectClaim: nil}, http.StatusBadGateway, "Sign-in not completed"},
	} {
		accessToken.Store(unsignedJWT(t, c.claims))
		s := startConnect(t, r)
		got := connectCallback(t, r, url.Values{"code": {"c"}, "state": {s.state}}, s.cookie)
		page := got.Body.String()
		if got.Code != c.status || !strings.Contains(page, c.want) {
			t.Fatalf("%s: status %d, body %s; want %d and %q", c.name, got.Code, page, c.status, c.want)
		}
		if c.status != http.StatusOK && (strings.Contains(page, "Connected") || strings.Contains(page, connectAlice.Value)) {
			t.Fatalf("%s: page %s connects or names the link's user", c.name, page)
		}
		if c.status == http.StatusForbidden && !strings.Contains(page, "Sign out of your company account in this browser, then open the link again.") {
			t.Fatalf("%s: page %s, want it to say to sign out", c.name, page)
		}
		wantCookieCleared(t, got)
		r.mu.RLock()
		sessions := len(r.sessions)
		r.mu.RUnlock()
		if sessions != 0 || len(r.states) != 0 {
			t.Fatalf("%s: %d sessions, %d states; want nothing kept", c.name, sessions, len(r.states))
		}
	}
}

// TestSignedInAccount: the landing page names the account "name (email)",
// or by whichever of the two is there, trimmed, dropping a value longer
// than maxAccountDisplayBytes.
func TestSignedInAccount(t *testing.T) {
	long := strings.Repeat("n", maxAccountDisplayBytes+1)
	limit := strings.Repeat("n", maxAccountDisplayBytes)
	for _, c := range []struct {
		name   string
		claims map[string]any
		want   string
	}{
		{"name and email", map[string]any{"name": "Alice", "email": "alice@example.com"}, "Alice (alice@example.com)"},
		{"name only", map[string]any{"name": "Alice"}, "Alice"},
		{"email only", map[string]any{"email": "alice@example.com"}, "alice@example.com"},
		{"neither", map[string]any{"sub": "u1"}, ""},
		{"trimmed", map[string]any{"name": "  Alice \n", "email": " alice@example.com "}, "Alice (alice@example.com)"},
		{"blank name", map[string]any{"name": "   ", "email": "alice@example.com"}, "alice@example.com"},
		{"name at the cap", map[string]any{"name": limit}, limit},
		{"name over the cap", map[string]any{"name": long, "email": "alice@example.com"}, "alice@example.com"},
		{"email over the cap", map[string]any{"name": "Alice", "email": long}, "Alice"},
		{"both over the cap", map[string]any{"name": long, "email": long}, ""},
		{"claims not strings", map[string]any{"name": 7}, ""},
	} {
		if got := signedInAccount(unsignedJWT(t, c.claims)); got != c.want {
			t.Errorf("%s: signedInAccount = %q, want %q", c.name, got, c.want)
		}
	}
	for _, token := range []string{"", "opaque", "a.b", "a.!!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".c"} {
		if got := signedInAccount(token); got != "" {
			t.Errorf("signedInAccount(%q) = %q, want empty", token, got)
		}
	}
}
