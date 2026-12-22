package identityharness

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	idpKeyID        = "idp-key-1"
	idpCodeLifetime = time.Minute
	idpIDTokenLife  = 5 * time.Minute
)

// IdP stands in for the upstream company IdP. AS-1 is an ordinary OIDC client
// of it (design step (1)): the IdP signs users in with the authorization code
// flow and returns an ID token naming the company identity. It issues a
// refresh token only when the client asks for offline access the way OIDC
// Core §11 requires: the offline_access scope together with prompt=consent.
//
// Sign-in is headless. The user is the one SignInNextAs selected, else the
// one named by login_hint, else the default user; an unknown user is refused
// with access_denied.
type IdP struct {
	server *httptest.Server
	key    *rsa.PrivateKey

	mu      sync.Mutex
	users   []string
	next    []string // users SignInNextAs selected, oldest first
	clients map[string]idpClient
	codes   map[string]idpCode
	offline map[string]int // refresh tokens issued, by subject
	authz   []url.Values   // authorization request queries, oldest first
}

type idpClient struct {
	secret      string
	redirectURI string
	// pairwise gives the client's ID tokens a sub of its own for each user.
	pairwise bool
}

type idpCode struct {
	clientID, redirectURI, challenge, nonce, subject string
	offline                                          bool
	expires                                          time.Time
}

// newIdP starts an IdP that knows Alice, its default user, and Bob.
func newIdP(t testing.TB) *IdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("identityharness: IdP key: %v", err)
	}
	idp := &IdP{
		key:     key,
		users:   []string{Alice, Bob},
		clients: make(map[string]idpClient),
		codes:   make(map[string]idpCode),
		offline: make(map[string]int),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", idp.discovery)
	mux.HandleFunc("GET /authorize", idp.authorize)
	mux.HandleFunc("POST /token", idp.token)
	mux.HandleFunc("GET /jwks", idp.jwks)
	idp.server = httptest.NewTLSServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

// Issuer is the IdP's issuer, which AS-1 access tokens carry as sub_id.iss.
func (p *IdP) Issuer() string { return p.server.URL }

// AuthorizationEndpoint is the IdP's authorization endpoint, the one its
// discovery document advertises.
func (p *IdP) AuthorizationEndpoint() string { return p.server.URL + "/authorize" }

// OID is the stable object ID the IdP's ID tokens carry for subject in the
// oid claim, as Entra ID does. It differs from subject.
func OID(subject string) string { return "oid-" + subject }

// RegisterClient registers a confidential OIDC client that authenticates to
// the token endpoint with client_secret_basic or client_secret_post. A test
// running a real AS-1 registers it this way (Harness.RegisterAS1Upstream).
func (p *IdP) RegisterClient(id, secret, redirectURI string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[id] = idpClient{secret: secret, redirectURI: redirectURI}
}

// GivePairwiseSubjects makes the ID tokens the IdP issues to clientID, a
// registered client, name each user in sub by PairwiseSubject, a subject of
// that client's own, as Entra ID gives each application registration its own
// sub. The oid claim stays the same for every client.
func (p *IdP) GivePairwiseSubjects(t testing.TB, clientID string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	client, ok := p.clients[clientID]
	if !ok {
		t.Fatalf("identityharness: GivePairwiseSubjects for an unregistered client %q", clientID)
	}
	client.pairwise = true
	p.clients[clientID] = client
}

// PairwiseSubject is the sub the IdP's ID tokens to clientID give subject
// once GivePairwiseSubjects named that client.
func PairwiseSubject(subject, clientID string) string { return subject + "-at-" + clientID }

// SignInNextAs makes the next authorization request that signs a user in
// sign in user instead of the one its login_hint names or the default user,
// for a client such as the real AS-1 that does not forward login_hint. Calls
// queue, one authorization each. The queue is a FIFO bound to no request:
// whichever authorization reaches the IdP next takes the oldest selection, so
// it is unsafe for concurrent sign-ins on one IdP.
func (p *IdP) SignInNextAs(user string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = append(p.next, user)
}

// ClearSignInNextAs drops every selection SignInNextAs queued that no
// authorization has taken, such as after a sign-in that failed before
// reaching the IdP.
func (p *IdP) ClearSignInNextAs() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = nil
}

// RefreshTokensIssued reports how many upstream refresh tokens the IdP issued
// for subject, which shows whether AS-1 asked for offline access.
func (p *IdP) RefreshTokensIssued(subject string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.offline[subject]
}

// AuthorizeRequests returns a copy of the query of every authorization
// request the IdP received, refused ones included, oldest first, which
// shows what a client such as AS-1 or AS-2 asked the IdP for.
func (p *IdP) AuthorizeRequests() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	requests := make([]url.Values, len(p.authz))
	for i, q := range p.authz {
		requests[i] = make(url.Values, len(q))
		for k, v := range q {
			requests[i][k] = slices.Clone(v)
		}
	}
	return requests
}

func (p *IdP) discovery(w http.ResponseWriter, _ *http.Request) {
	base := p.server.URL
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                p.AuthorizationEndpoint(),
		"token_endpoint":                        base + "/token",
		"jwks_uri":                              base + "/jwks",
		"response_types_supported":              []string{responseTypeCode},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "email", "profile", "offline_access"},
		"grant_types_supported":                 []string{grantAuthorizationCode},
		"code_challenge_methods_supported":      []string{pkceS256},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
	})
}

func (p *IdP) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{rsaJWK(idpKeyID, &p.key.PublicKey)}})
}

func (p *IdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID, redirectURI, state := q.Get(paramClientID), q.Get("redirect_uri"), q.Get("state")
	p.mu.Lock()
	p.authz = append(p.authz, q)
	client, ok := p.clients[clientID]
	p.mu.Unlock()
	// An unknown client or redirect URI is never redirected to (RFC 6749
	// §4.1.2.1).
	if !ok || redirectURI != client.redirectURI {
		http.Error(w, "unknown client or redirect_uri", http.StatusBadRequest)
		return
	}
	// Redirect to the registered value, not the request's copy of it.
	redirectURI = client.redirectURI
	scopes := strings.Fields(q.Get("scope"))
	method := q.Get("code_challenge_method")
	switch {
	case q.Get("response_type") != responseTypeCode:
		redirectWithError(w, r, redirectURI, state, "unsupported_response_type")
		return
	case !slices.Contains(scopes, "openid"):
		redirectWithError(w, r, redirectURI, state, "invalid_scope")
		return
	case q.Get("code_challenge") != "" && method != pkceS256:
		redirectWithError(w, r, redirectURI, state, "invalid_request")
		return
	}
	subject, ok := p.signInUser(q.Get("login_hint"))
	if !ok {
		redirectWithError(w, r, redirectURI, state, "access_denied")
		return
	}
	code := randomToken("idp-code-")
	p.mu.Lock()
	p.codes[code] = idpCode{
		clientID: clientID, redirectURI: redirectURI, challenge: q.Get("code_challenge"),
		nonce: q.Get("nonce"), subject: subject,
		offline: slices.Contains(scopes, "offline_access") && slices.Contains(strings.Fields(q.Get("prompt")), "consent"),
		expires: time.Now().Add(idpCodeLifetime),
	}
	p.mu.Unlock()
	back := url.Values{"code": {code}}
	if state != "" {
		back.Set("state", state)
	}
	redirect(w, r, redirectURI, back)
}

// signInUser is the user an authorization with login_hint hint signs in: the
// next one SignInNextAs selected, which it consumes, or user(hint).
func (p *IdP) signInUser(hint string) (string, bool) {
	p.mu.Lock()
	if len(p.next) > 0 {
		hint = p.next[0]
		p.next = p.next[1:]
	}
	p.mu.Unlock()
	return p.user(hint)
}

func (p *IdP) user(hint string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if hint == "" {
		if len(p.users) == 0 {
			return "", false
		}
		return p.users[0], true
	}
	return hint, slices.Contains(p.users, hint)
}

func (p *IdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	clientID, ok := p.authenticateClient(r)
	if !ok {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if r.PostForm.Get("grant_type") != grantAuthorizationCode {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	p.mu.Lock()
	code, found := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code")) // single use
	p.mu.Unlock()
	if !found || code.clientID != clientID || code.redirectURI != r.PostForm.Get("redirect_uri") ||
		!time.Now().Before(code.expires) || code.challenge != "" && s256(r.PostForm.Get("code_verifier")) != code.challenge {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	sub := code.subject
	p.mu.Lock()
	if p.clients[clientID].pairwise {
		sub = PairwiseSubject(code.subject, clientID)
	}
	p.mu.Unlock()
	now := time.Now()
	claims := jwt.MapClaims{
		"iss": p.server.URL, "sub": sub, "aud": clientID,
		"iat": now.Unix(), "exp": now.Add(idpIDTokenLife).Unix(),
		"email": code.subject + "@example.com",
		"oid":   OID(code.subject),
	}
	if code.nonce != "" {
		claims["nonce"] = code.nonce
	}
	idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	idToken.Header["kid"] = idpKeyID
	signed, err := idToken.SignedString(p.key)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	body := map[string]any{
		"access_token": randomToken("idp-at-"), "token_type": "Bearer",
		"expires_in": int(idpIDTokenLife.Seconds()), "id_token": signed,
	}
	if code.offline {
		body["refresh_token"] = randomToken("idp-rt-")
		p.mu.Lock()
		p.offline[code.subject]++
		p.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, body)
}

// authenticateClient checks client_secret_basic or client_secret_post.
func (p *IdP) authenticateClient(r *http.Request) (string, bool) {
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get(paramClientID), r.PostForm.Get("client_secret")
	}
	p.mu.Lock()
	client, ok := p.clients[id]
	p.mu.Unlock()
	if !ok || subtle.ConstantTimeCompare([]byte(secret), []byte(client.secret)) != 1 {
		return "", false
	}
	return id, true
}
