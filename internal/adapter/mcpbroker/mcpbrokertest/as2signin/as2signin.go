// Package as2signin signs users in at the MCP broker's embedded AS-2 for
// tests, as a browser would: through the company IdP, AS-2's first upstream,
// where AS-2 records the user that it later resolves ID-JAGs to, and then
// through each provider upstream. It is separate from mcpbrokertest so the
// mcpbroker package's own tests can use it; mcpbrokertest imports mcpbroker.
//
// It is the one ToolHive import leaf among the broker's test fixtures,
// alongside the adapter's own (TestToolHiveImportsStayBehindApprovedAdapterLeaves).
// The package is test code; production packages never import it.
package as2signin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

	"github.com/stacklok/toolhive/pkg/authserver/storage"
	"github.com/stacklok/toolhive/pkg/oauthproto"

	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
	"github.com/stacklok/mecatl/identitybroker/testutil/oauthbrowser"
)

const (
	// ClientID is the public client SignIn signs users in through, which AS-2
	// adds to its store when its test seam names it, as
	// mcpbrokertest.SignInSeam's does.
	ClientID = "as2signin"
	// RedirectURI is ClientID's only redirect URI. SignIn never contacts it.
	RedirectURI = "https://sign-in.example/callback"
)

// Store is an in-memory store for AS-2, for ToolHiveConfig.AuthStorage.
type Store struct{ *storage.MemoryStorage }

// NewStore returns an empty Store.
func NewStore() Store { return Store{storage.NewMemoryStorage()} }

// RegisterAtIdP registers AS-2 at issuer as a new client at h's IdP, with
// AS-2's upstream callback as its redirect URI, and returns what AS-2's
// company IdP configuration names: the client ID, its secret's file, and
// the CA certificate that verifies the IdP. Each call registers another
// client, so AS-2s sharing an issuer and an IdP keep their own secrets.
func RegisterAtIdP(t testing.TB, h *identityharness.Harness, issuer string) (clientID, secretFile, caFile string) {
	t.Helper()
	dir := t.TempDir()
	clientID = "as2-" + strings.ToLower(rand.Text())
	// The harness registers any OIDC client whose redirect URI is
	// <issuer>/oauth/callback this way, AS-2 included.
	secretFile = h.RegisterAS1Upstream(t, dir, clientID, issuer)
	return clientID, secretFile, h.WriteCACert(t, dir)
}

// Provider starts a fake OAuth provider on loopback for a protected
// upstream: it approves every authorization at once and issues an hour's
// access token for any code. Its endpoints let SignIn complete the provider
// legs that follow the company IdP. It is a TokenProvider whose tokens no
// test reads.
func Provider(t testing.TB) (authorizationEndpoint, tokenEndpoint string) {
	t.Helper()
	p := NewTokenProvider(t, time.Hour)
	return p.AuthorizationEndpoint, p.TokenEndpoint
}

// TokenProvider is a fake OAuth provider on loopback, like Provider's, that
// issues each sign-in an access token and a refresh token of its own, which
// a test reads with LastIssued after the sign-in, and answers a refresh
// token grant for a refresh token it issued with a new access token. After
// Deny it answers each authorization with access_denied, as when the user
// cancels consent; after RevokeRefreshTokens it refuses the refresh tokens
// it issued.
type TokenProvider struct {
	// AuthorizationEndpoint and TokenEndpoint are the provider's endpoints.
	AuthorizationEndpoint, TokenEndpoint string

	mu             sync.Mutex
	lifetime       int
	denying        bool
	authorizations int
	refused        int
	issued         []string
	refreshTokens  map[string]bool
	refreshed      []string
}

// NewTokenProvider starts a TokenProvider whose access tokens from a sign-in
// last lifetime, a whole number of seconds; refreshed ones last an hour.
func NewTokenProvider(t testing.TB, lifetime time.Duration) *TokenProvider {
	t.Helper()
	p := &TokenProvider{lifetime: int(lifetime / time.Second), refreshTokens: map[string]bool{}}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.AuthorizationEndpoint, p.TokenEndpoint = server.URL+"/authorize", server.URL+"/token"
	return p
}

func (p *TokenProvider) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/authorize":
		q := r.URL.Query()
		back := url.Values{"code": {rand.Text()}, "state": {q.Get("state")}}
		p.mu.Lock()
		p.authorizations++
		if p.denying {
			back = url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}
		}
		p.mu.Unlock()
		//nolint:gosec // G710: a loopback test provider, redirecting back to the AS-2 under test as any OAuth provider does.
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	case "/token":
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		var body map[string]any
		switch r.PostForm.Get("grant_type") {
		case oauthproto.GrantTypeAuthorizationCode:
			n := len(p.issued) + 1
			access, refresh := fmt.Sprintf("provider-access-%d-%s", n, rand.Text()), fmt.Sprintf("provider-refresh-%d-%s", n, rand.Text())
			p.issued = append(p.issued, access)
			p.refreshTokens[refresh] = true
			body = map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": p.lifetime}
		case oauthproto.GrantTypeRefreshToken:
			refresh := r.PostForm.Get("refresh_token")
			if !p.refreshTokens[refresh] {
				p.refused++
				p.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			access := fmt.Sprintf("provider-refreshed-%d-%s", len(p.refreshed)+1, rand.Text())
			p.refreshed = append(p.refreshed, access)
			body = map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600}
		}
		p.mu.Unlock()
		if body == nil {
			http.Error(w, "unsupported grant", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	default:
		http.NotFound(w, r)
	}
}

// Deny makes the provider answer every authorization from now on with
// error=access_denied, as when the user cancels its consent. It issues no
// code, so the sign-in gets no token from it.
func (p *TokenProvider) Deny() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.denying = true
}

// Allow undoes Deny: the provider answers authorizations with a code again.
func (p *TokenProvider) Allow() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.denying = false
}

// RevokeRefreshTokens makes the provider refuse every refresh token it has
// issued with invalid_grant, so a stored credential of it cannot be
// refreshed once its access token expires.
func (p *TokenProvider) RevokeRefreshTokens() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.refreshTokens)
}

// Authorizations is how many authorizations the provider was asked for,
// denied ones included.
func (p *TokenProvider) Authorizations() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authorizations
}

// RefusedRefreshes is how many refresh token grants the provider refused.
func (p *TokenProvider) RefusedRefreshes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

// LastIssued is the access token the latest sign-in got, empty before any.
func (p *TokenProvider) LastIssued() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.issued) == 0 {
		return ""
	}
	return p.issued[len(p.issued)-1]
}

// Refreshed are the access tokens issued for refresh token grants, oldest
// first.
func (p *TokenProvider) Refreshed() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.refreshed)
}

// SignIn signs user in at AS-2, at issuer for resource, through ClientID,
// which AS-2's test seam registered: it plays the browser from AS-2's
// authorization endpoint through its consent page, the company IdP at h,
// and each provider upstream, until AS-2 redirects to RedirectURI with a
// code, and returns the user's access token from that code. as2 serves
// AS-2's routes at issuer's host, such as the process's mounted handlers;
// every other host, the IdP and the providers, is reached over the network,
// trusting h's certificate. It selects user at the IdP, so it must not run
// concurrently with another sign-in at h's IdP.
func SignIn(t testing.TB, h *identityharness.Harness, as2 http.Handler, issuer, resource, user string) string {
	t.Helper()
	browser, verifier, state, location := browse(t, h, as2, issuer, resource, user, func(u *url.URL) bool {
		return strings.HasPrefix(u.String(), RedirectURI+"?")
	})
	back := location.Query()
	if !strings.HasPrefix(location.String(), RedirectURI+"?") || back.Get("state") != state || back.Get("code") == "" {
		t.Fatalf("as2signin: sign %s in at AS-2: redirect to %s?error=%q&error_description=%q", user, location.Redacted(), back.Get("error"), back.Get("error_description"))
	}
	token, err := browser.PostForm(issuer+"/oauth/token", url.Values{
		"grant_type": {oauthproto.GrantTypeAuthorizationCode}, "client_id": {ClientID}, "code": {back.Get("code")},
		"redirect_uri": {RedirectURI}, "code_verifier": {verifier}, "resource": {resource},
	})
	if err != nil {
		t.Fatalf("as2signin: code exchange: %v", err)
	}
	defer func() { _ = token.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(token.Body).Decode(&body); err != nil || token.StatusCode != http.StatusOK || body.AccessToken == "" {
		t.Fatalf("as2signin: code exchange: status %d, error %q, decode %v", token.StatusCode, body.Error, err)
	}
	return body.AccessToken
}

// Authorize plays SignIn's browser for user until AS-2 redirects to
// RedirectURI, and returns that redirect's query, with a code or an error,
// without redeeming a code. It fails t on a redirect anywhere else or with
// another state.
func Authorize(t testing.TB, h *identityharness.Harness, as2 http.Handler, issuer, resource, user string) url.Values {
	t.Helper()
	_, _, state, location := browse(t, h, as2, issuer, resource, user, func(u *url.URL) bool {
		return strings.HasPrefix(u.String(), RedirectURI+"?")
	})
	back := location.Query()
	if !strings.HasPrefix(location.String(), RedirectURI+"?") || back.Get("state") != state {
		t.Fatalf("as2signin: authorize %s at AS-2: redirect to %s, want one to %s with the state sent", user, location.Redacted(), RedirectURI)
	}
	return back
}

// SignInAtCompanyIdP is SignIn through the company IdP only: it stops where
// AS-2 sends the browser on to the first provider upstream, leaving the
// sign-in unfinished. AS-2 records the user at the company IdP's leg, so it
// resolves ID-JAGs naming them from then on, but holds no provider credential
// for them, and the providers are never contacted.
func SignInAtCompanyIdP(t testing.TB, h *identityharness.Harness, as2 http.Handler, issuer, resource, user string) {
	t.Helper()
	idp, err := url.Parse(h.IdP.Issuer())
	if err != nil {
		t.Fatalf("as2signin: IdP issuer: %v", err)
	}
	base, err := url.Parse(issuer)
	if err != nil {
		t.Fatalf("as2signin: issuer: %v", err)
	}
	_, _, _, location := browse(t, h, as2, issuer, resource, user, func(u *url.URL) bool {
		return u.Host != base.Host && u.Host != idp.Host
	})
	if location.Host == base.Host || location.Host == idp.Host || strings.HasPrefix(location.String(), RedirectURI+"?") {
		t.Fatalf("as2signin: sign %s in at AS-2's company IdP: redirect to %s, want one to a provider upstream", user, location.Redacted())
	}
}

// Connect opens link, the connect link for one provider that the gateway
// answers a sign-in tool's call with, as user's browser would: through the
// company IdP, where AS-2 finds the user it already knows, and the provider,
// back to AS-2's callback. It returns AS-2's closing page, which says whether
// the provider was connected. as2 serves AS-2's routes at link's host; see
// SignIn. It must not run concurrently with another sign-in at h's IdP.
func Connect(t testing.TB, h *identityharness.Harness, as2 http.Handler, link, user string) (status int, page string) {
	t.Helper()
	base, err := url.Parse(link)
	if err != nil {
		t.Fatalf("as2signin: connect link: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	network := h.HTTPClient().Transport
	browser := &http.Client{
		Timeout: 10 * time.Second,
		Jar:     jar,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == base.Host {
				return serve(as2, r), nil
			}
			return network.RoundTrip(r)
		}),
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.IdP.SignInNextAs(user)
	defer h.IdP.ClearSignInNextAs()
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("as2signin: connect %s through %s: %v", user, base.Redacted(), err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("as2signin: connect %s: read the closing page: %v", user, err)
	}
	if response.Request.URL.Host != base.Host {
		t.Fatalf("as2signin: connect %s: ended at %s, want AS-2's closing page", user, response.Request.URL.Redacted())
	}
	return response.StatusCode, string(body)
}

// browse plays the browser for user from AS-2's authorization endpoint, at
// issuer for resource, through its consent page and on until stop accepts a
// redirect, which it returns with the browser, the PKCE verifier, and the
// state it sent; see SignIn.
func browse(t testing.TB, h *identityharness.Harness, as2 http.Handler, issuer, resource, user string, stop func(*url.URL) bool) (browser *http.Client, verifier, state string, location *url.URL) {
	t.Helper()
	base, err := url.Parse(issuer)
	if err != nil {
		t.Fatalf("as2signin: issuer: %v", err)
	}
	network := h.HTTPClient().Transport
	browser = &http.Client{
		Timeout: 10 * time.Second,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == base.Host {
				return serve(as2, r), nil
			}
			return network.RoundTrip(r)
		}),
		CheckRedirect: func(r *http.Request, _ []*http.Request) error {
			if stop(r.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	verifier = rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	state = rand.Text()
	authorize := issuer + "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {ClientID}, "redirect_uri": {RedirectURI},
		"scope": {"openid"}, "state": {state}, "resource": {resource},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, authorize, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.IdP.SignInNextAs(user)
	response, err := oauthbrowser.Approve(browser, request)
	if err != nil {
		h.IdP.ClearSignInNextAs()
		t.Fatalf("as2signin: sign %s in at AS-2: %v", user, err)
	}
	_ = response.Body.Close()
	if location, err = response.Location(); err != nil {
		h.IdP.ClearSignInNextAs()
		t.Fatalf("as2signin: sign %s in at AS-2: status %d without a redirect", user, response.StatusCode)
	}
	return browser, verifier, state, location
}

// serve answers r, a client request, with handler in process.
func serve(handler http.Handler, r *http.Request) *http.Response {
	in := r.Clone(r.Context())
	if in.Body == nil {
		in.Body = http.NoBody
	}
	in.Host, in.RequestURI, in.RemoteAddr = r.URL.Host, r.URL.RequestURI(), "192.0.2.1:1234"
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, in)
	response := recorder.Result()
	response.Request = r
	return response
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
