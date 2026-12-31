//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testClientID = "app_test_client"
	testJWKSURI  = "https://auth.openai.com/.well-known/jwks.json"
	testRevoke   = "https://auth.openai.com/oauth/revoke"
	testSubject  = "user-abc123"
	testNonce    = "nonce-0123456789"
)

var testEpoch = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func httpResponse(req *http.Request, status int, body []byte, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    req,
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeOIDC serves discovery and JWKS offline and counts requests per URL.
type fakeOIDC struct {
	t  *testing.T
	mu sync.Mutex

	discovery       map[string]any
	discoveryStatus int
	keys            []map[string]any
	jwksStatus      int
	jwksBody        []byte
	jwksHeader      http.Header
	jwksErr         error
	hits            map[string]int
}

func newFakeOIDC(t *testing.T, keys ...map[string]any) *fakeOIDC {
	return &fakeOIDC{
		t: t,
		discovery: map[string]any{
			"issuer":              Issuer,
			"jwks_uri":            testJWKSURI,
			"revocation_endpoint": testRevoke,
		},
		keys: keys,
		hits: map[string]int{},
	}
}

func (f *fakeOIDC) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := req.URL.String()
	f.hits[u]++
	if req.Method != http.MethodGet || req.Header.Get("Accept") != "application/json" {
		return httpResponse(req, http.StatusBadRequest, nil, nil), nil
	}
	switch u {
	case DiscoveryURL:
		status := f.discoveryStatus
		if status == 0 {
			status = http.StatusOK
		}
		return httpResponse(req, status, mustJSON(f.t, f.discovery), nil), nil
	case testJWKSURI:
		if f.jwksErr != nil {
			return nil, f.jwksErr
		}
		status := f.jwksStatus
		if status == 0 {
			status = http.StatusOK
		}
		body := f.jwksBody
		if body == nil {
			body = mustJSON(f.t, map[string]any{"keys": f.keys})
		}
		return httpResponse(req, status, body, f.jwksHeader.Clone()), nil
	default:
		f.t.Errorf("unexpected request to %s", u)
		return httpResponse(req, http.StatusNotFound, nil, nil), nil
	}
}

func (f *fakeOIDC) count(u string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[u]
}

func (f *fakeOIDC) setKeys(keys ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = keys
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func rsaJWK(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": kid, "use": "sig",
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func ecJWK(t *testing.T, kid string, pub *ecdsa.PublicKey) map[string]any {
	t.Helper()
	point, err := pub.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	size := (len(point) - 1) / 2
	crv := map[int]string{32: "P-256", 48: "P-384", 66: "P-521"}[size]
	return map[string]any{
		"kty": "EC", "kid": kid, "crv": crv,
		"x": b64(point[1 : 1+size]), "y": b64(point[1+size:]),
	}
}

func with(m map[string]any, kv ...any) map[string]any {
	out := make(map[string]any, len(m)+len(kv)/2)
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		k := kv[i].(string)
		if kv[i+1] == nil {
			delete(out, k)
		} else {
			out[k] = kv[i+1]
		}
	}
	return out
}

func baseClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss":   Issuer,
		"aud":   testClientID,
		"sub":   testSubject,
		"exp":   now.Add(10 * time.Minute).Unix(),
		"iat":   now.Unix(),
		"nonce": testNonce,
		"email": "user@example.com",
	}
}

// sign signs claims with method and key; header values of nil delete a field.
func sign(t *testing.T, method jwt.SigningMethod, key any, kid string, claims map[string]any, header map[string]any) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, jwt.MapClaims(claims))
	if kid != "" {
		tok.Header["kid"] = kid
	}
	for k, v := range header {
		if v == nil {
			delete(tok.Header, k)
		} else {
			tok.Header[k] = v
		}
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type testKeys struct {
	rsa, rsaWeak     *rsa.PrivateKey
	p256, p384, p521 *ecdsa.PrivateKey
}

var (
	keysOnce sync.Once
	keysVal  testKeys
)

func loadKeys(t *testing.T) testKeys {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		must := func(e error) {
			if e != nil && err == nil {
				err = e
			}
		}
		var e error
		keysVal.rsa, e = rsa.GenerateKey(rand.Reader, 2048)
		must(e)
		keysVal.rsaWeak, e = rsa.GenerateKey(rand.Reader, 1024)
		must(e)
		keysVal.p256, e = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		must(e)
		keysVal.p384, e = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		must(e)
		keysVal.p521, e = ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		must(e)
		if err != nil {
			panic(err)
		}
	})
	return keysVal
}

func newTestVerifier(t *testing.T, keys ...map[string]any) (*idTokenVerifier, *fakeOIDC, *testClock) {
	t.Helper()
	f := newFakeOIDC(t, keys...)
	clock := &testClock{t: testEpoch}
	return newIDTokenVerifier(f, clock.now), f, clock
}

func wantExpectations() idTokenExpectations {
	return idTokenExpectations{ClientID: testClientID, Nonce: testNonce, ExpectedSubject: testSubject}
}

func TestDiscoveryValid(t *testing.T) {
	f := newFakeOIDC(t)
	meta, err := discoverOIDC(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Issuer != Issuer || meta.JWKSURI != testJWKSURI || meta.RevocationEndpoint != testRevoke {
		t.Fatalf("metadata = %+v", meta)
	}
	f.discovery = with(f.discovery, "revocation_endpoint", nil)
	if _, err := discoverOIDC(context.Background(), f); err != nil {
		t.Fatalf("optional revocation_endpoint: %v", err)
	}
}

func TestDiscoveryRejectsRedirects(t *testing.T) {
	for _, code := range []int{301, 302, 307, 308} {
		f := newFakeOIDC(t)
		f.discoveryStatus = code
		_, err := discoverOIDC(context.Background(), f)
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("%d: err = %v", code, err)
		}
	}
}

func TestDiscoveryRejectsStatusAndBody(t *testing.T) {
	f := newFakeOIDC(t)
	f.discoveryStatus = http.StatusInternalServerError
	if _, err := discoverOIDC(context.Background(), f); err == nil {
		t.Error("500 accepted")
	}

	oversized := rtFunc(func(req *http.Request) (*http.Response, error) {
		body := append([]byte(`{"issuer":"`+Issuer+`","pad":"`), bytes.Repeat([]byte("a"), maxOAuthBodyBytes)...)
		return httpResponse(req, http.StatusOK, append(body, `"}`...), nil), nil
	})
	if _, err := discoverOIDC(context.Background(), oversized); !errors.Is(err, errResponseTooLarge) {
		t.Errorf("oversized body: err = %v", err)
	}

	malformed := rtFunc(func(req *http.Request) (*http.Response, error) {
		return httpResponse(req, http.StatusOK, []byte("not json"), nil), nil
	})
	if _, err := discoverOIDC(context.Background(), malformed); !errors.Is(err, errMalformedResponse) {
		t.Errorf("malformed body: err = %v", err)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDiscoveryRejectsMetadata(t *testing.T) {
	bad := []string{
		"http://auth.openai.com/jwks",
		"https://evil.example/jwks",
		"https://auth.openai.com.evil.example/jwks",
		"https://auth.openai.com:8443/jwks",
		"https://auth.openai.com:443/jwks",
		"https://user@auth.openai.com/jwks",
		"https://auth.openai.com/jwks#frag",
		"https://auth.openai.com/jwks#",
		"https://104.18.0.1/jwks",
		"https://[::1]/jwks",
		"https:auth.openai.com/jwks",
		"//auth.openai.com/jwks",
	}
	cases := map[string]map[string]any{
		"issuer mismatch":   {"issuer": "https://auth.openai.com/"},
		"issuer other host": {"issuer": "https://evil.example"},
		"missing jwks_uri":  {"jwks_uri": nil},
	}
	for _, u := range bad {
		cases["jwks_uri "+u] = map[string]any{"jwks_uri": u}
		cases["revocation_endpoint "+u] = map[string]any{"revocation_endpoint": u}
	}
	for name, mods := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeOIDC(t)
			for k, v := range mods {
				f.discovery = with(f.discovery, k, v)
			}
			if _, err := discoverOIDC(context.Background(), f); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestDiscoveryNoRedirectClient(t *testing.T) {
	c := newNoRedirectClient(nil, discoveryTimeout)
	if c.Transport != http.DefaultTransport || c.Timeout != discoveryTimeout {
		t.Fatalf("client = %+v", c)
	}
	if err := c.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v", err)
	}
	if !isRedirectStatus(300) || !isRedirectStatus(399) || isRedirectStatus(200) || isRedirectStatus(400) {
		t.Fatal("isRedirectStatus")
	}
	if b, err := readBoundedBody(strings.NewReader("abcd"), 4); err != nil || string(b) != "abcd" {
		t.Fatalf("at limit: %q %v", b, err)
	}
	if _, err := readBoundedBody(strings.NewReader("abcde"), 4); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("over limit: %v", err)
	}
	// Budgets reused by token, revocation, and models requests.
	if tokenTimeout != 30*time.Second || revocationBudget != 15*time.Second ||
		modelsTimeout != 5*time.Second || maxModelsBodyBytes != 1<<20 || jwksTimeout != 15*time.Second {
		t.Fatal("outbound budgets changed")
	}
}

func TestDiscoveryRedirectNotFollowedOverRealClient(t *testing.T) {
	// A transport that would serve the target if a redirect were followed.
	var followed bool
	rt := rtFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != DiscoveryURL {
			followed = true
			return httpResponse(req, http.StatusOK, nil, nil), nil
		}
		h := http.Header{"Location": []string{"https://evil.example/.well-known/openid-configuration"}}
		return httpResponse(req, http.StatusFound, nil, h), nil
	})
	if _, err := discoverOIDC(context.Background(), rt); err == nil || followed {
		t.Fatalf("err = %v, followed = %v", err, followed)
	}
}

func TestIDTokenValid(t *testing.T) {
	k := loadKeys(t)
	jwks := []map[string]any{
		rsaJWK("rsa", &k.rsa.PublicKey),
		ecJWK(t, "p256", &k.p256.PublicKey),
		ecJWK(t, "p384", &k.p384.PublicKey),
		ecJWK(t, "p521", &k.p521.PublicKey),
	}
	cases := []struct {
		name   string
		method jwt.SigningMethod
		key    crypto.Signer
		kid    string
	}{
		{"RS256", jwt.SigningMethodRS256, k.rsa, "rsa"},
		{"RS384", jwt.SigningMethodRS384, k.rsa, "rsa"},
		{"RS512", jwt.SigningMethodRS512, k.rsa, "rsa"},
		{"PS256", jwt.SigningMethodPS256, k.rsa, "rsa"},
		{"ES256", jwt.SigningMethodES256, k.p256, "p256"},
		{"ES384", jwt.SigningMethodES384, k.p384, "p384"},
		{"ES512", jwt.SigningMethodES512, k.p521, "p521"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, f, clock := newTestVerifier(t, jwks...)
			single := sign(t, tc.method, tc.key, tc.kid, baseClaims(clock.now()), map[string]any{"typ": "JWT"})
			got, err := v.verifyIDToken(context.Background(), single, wantExpectations())
			if err != nil {
				t.Fatal(err)
			}
			if got.Subject != testSubject || got.Email != "user@example.com" {
				t.Fatalf("got %+v", got)
			}
			multi := sign(t, tc.method, tc.key, tc.kid,
				with(baseClaims(clock.now()), "aud", []string{"other", testClientID}, "azp", testClientID), nil)
			if _, err := v.verifyIDToken(context.Background(), multi, wantExpectations()); err != nil {
				t.Fatalf("multi aud: %v", err)
			}
			if f.count(DiscoveryURL) != 1 || f.count(testJWKSURI) != 1 {
				t.Fatalf("fetches: discovery %d jwks %d", f.count(DiscoveryURL), f.count(testJWKSURI))
			}
		})
	}
}

func TestIDTokenEmailAndNonceOptional(t *testing.T) {
	k := loadKeys(t)
	v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa",
		with(baseClaims(clock.now()), "nonce", nil, "email", "bad\x01email"), nil)
	got, err := v.verifyIDToken(context.Background(), tok, idTokenExpectations{ClientID: testClientID})
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != testSubject || got.Email != "" {
		t.Fatalf("got %+v", got)
	}
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); err == nil {
		t.Fatal("missing nonce accepted when required")
	}
}

// assertTerminal checks a terminal (non-transient) rejection.
func assertTerminal(t *testing.T, err error, want error) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted")
	}
	if isTransientIDTokenError(err) {
		t.Fatalf("classified transient: %v", err)
	}
	if want != nil && !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestIDTokenRejectsAlgorithms(t *testing.T) {
	k := loadKeys(t)
	jwk := rsaJWK("rsa", &k.rsa.PublicKey)
	v, f, clock := newTestVerifier(t, jwk)
	claims := baseClaims(clock.now())

	none := sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "rsa", claims, nil)
	_, err := v.verifyIDToken(context.Background(), none, wantExpectations())
	assertTerminal(t, err, jwt.ErrTokenSignatureInvalid)

	// HMAC keyed with the RSA modulus: classic key confusion.
	hs := sign(t, jwt.SigningMethodHS256, k.rsa.N.Bytes(), "rsa", claims, nil)
	_, err = v.verifyIDToken(context.Background(), hs, wantExpectations())
	assertTerminal(t, err, jwt.ErrTokenSignatureInvalid)

	if f.count(testJWKSURI) != 0 {
		t.Fatal("disallowed algorithm triggered a JWKS fetch")
	}

	// Signature by a different key under the right kid.
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	forged := sign(t, jwt.SigningMethodRS256, other, "rsa", claims, nil)
	_, err = v.verifyIDToken(context.Background(), forged, wantExpectations())
	assertTerminal(t, err, jwt.ErrTokenSignatureInvalid)
	if strings.Contains(err.Error(), "rsa") {
		t.Fatalf("error carries token-derived text: %q", err)
	}
}

func TestIDTokenRejectsHeaders(t *testing.T) {
	k := loadKeys(t)
	v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	claims := baseClaims(clock.now())
	headers := map[string]map[string]any{
		"typ at+jwt":             {"typ": "at+jwt"},
		"typ AT+JWT":             {"typ": "AT+JWT"},
		"typ application/at+jwt": {"typ": "Application/At+JWT"},
		"typ non-string":         {"typ": 7},
		"missing kid":            {"kid": nil},
		"empty kid":              {"kid": ""},
		"non-string kid":         {"kid": 1},
	}
	for name, h := range headers {
		t.Run(name, func(t *testing.T) {
			tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", claims, h)
			_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
			assertTerminal(t, err, errIDTokenInvalid)
		})
	}
}

func TestJWKSRejectsKeys(t *testing.T) {
	k := loadKeys(t)
	offCurve := ecJWK(t, "k", &k.p256.PublicKey)
	y, _ := base64.RawURLEncoding.DecodeString(offCurve["y"].(string))
	y[len(y)-1] ^= 1
	offCurve["y"] = b64(y)
	shortX := ecJWK(t, "k", &k.p256.PublicKey)
	x, _ := base64.RawURLEncoding.DecodeString(shortX["x"].(string))
	shortX["x"] = b64(x[1:])

	cases := []struct {
		name   string
		method jwt.SigningMethod
		key    crypto.Signer
		jwks   []map[string]any
	}{
		{"RSA 1024", jwt.SigningMethodRS256, k.rsaWeak, []map[string]any{rsaJWK("k", &k.rsaWeak.PublicKey)}},
		{"RSA even e", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "e", b64([]byte{1, 0, 0}))}},
		{"RSA e=1", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "e", b64([]byte{1}))}},
		{"RSA huge e", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "e", b64(bytes.Repeat([]byte{0xff}, 9)))}},
		{"RSA padded n", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "n", base64.URLEncoding.EncodeToString(k.rsa.N.Bytes()))}},
		{"EC off curve", jwt.SigningMethodES256, k.p256, []map[string]any{offCurve}},
		{"EC short coordinate", jwt.SigningMethodES256, k.p256, []map[string]any{shortX}},
		{"EC unsupported curve", jwt.SigningMethodES256, k.p256, []map[string]any{with(ecJWK(t, "k", &k.p256.PublicKey), "crv", "P-224")}},
		{"unsupported kty", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "kty", "oct")}},
		{"use enc", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "use", "enc")}},
		{"jwk alg mismatch", jwt.SigningMethodRS256, k.rsa, []map[string]any{with(rsaJWK("k", &k.rsa.PublicKey), "alg", "PS256")}},
		{"RSA key with ES256", jwt.SigningMethodES256, k.p256, []map[string]any{rsaJWK("k", &k.rsa.PublicKey)}},
		{"EC key with RS256", jwt.SigningMethodRS256, k.rsa, []map[string]any{ecJWK(t, "k", &k.p256.PublicKey)}},
		{"P-256 key with ES384", jwt.SigningMethodES384, k.p384, []map[string]any{ecJWK(t, "k", &k.p256.PublicKey)}},
		{"duplicate kid", jwt.SigningMethodRS256, k.rsa, []map[string]any{rsaJWK("k", &k.rsa.PublicKey), rsaJWK("k", &k.rsa.PublicKey)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, clock := newTestVerifier(t, tc.jwks...)
			tok := sign(t, tc.method, tc.key, "k", baseClaims(clock.now()), nil)
			_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
			assertTerminal(t, err, errJWKRejected)
		})
	}

	// An explicit matching alg and use are accepted.
	v, _, clock := newTestVerifier(t, with(rsaJWK("k", &k.rsa.PublicKey), "alg", "RS256"))
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "k", baseClaims(clock.now()), nil)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); err != nil {
		t.Fatal(err)
	}
}

func TestIDTokenRejectsClaims(t *testing.T) {
	k := loadKeys(t)
	cases := []struct {
		name string
		mods []any
		want error
	}{
		{"wrong iss", []any{"iss", "https://evil.example"}, jwt.ErrTokenInvalidIssuer},
		{"iss trailing slash", []any{"iss", Issuer + "/"}, jwt.ErrTokenInvalidIssuer},
		{"missing iss", []any{"iss", nil}, jwt.ErrTokenRequiredClaimMissing},
		{"missing aud", []any{"aud", nil}, errIDTokenInvalid},
		{"wrong aud", []any{"aud", "other"}, errIDTokenInvalid},
		{"multi aud without azp", []any{"aud", []string{testClientID, "other"}}, errIDTokenInvalid},
		{"multi aud wrong azp", []any{"aud", []string{testClientID, "other"}, "azp", "other"}, errIDTokenInvalid},
		{"single aud wrong azp", []any{"azp", "other"}, errIDTokenInvalid},
		{"missing exp", []any{"exp", nil}, jwt.ErrTokenRequiredClaimMissing},
		{"expired past skew", []any{"exp", testEpoch.Add(-61 * time.Second).Unix()}, jwt.ErrTokenExpired},
		{"missing iat", []any{"iat", nil}, errIDTokenInvalid},
		{"zero iat", []any{"iat", 0}, errIDTokenInvalid},
		{"future iat past skew", []any{"iat", testEpoch.Add(61 * time.Second).Unix()}, jwt.ErrTokenUsedBeforeIssued},
		{"wrong nonce", []any{"nonce", "other"}, errIDTokenInvalid},
		{"missing nonce", []any{"nonce", nil}, errIDTokenInvalid},
		{"missing sub", []any{"sub", nil}, errIDTokenInvalid},
		{"invalid sub", []any{"sub", "bad\nsub"}, errIDTokenInvalid},
		{"sub mismatch", []any{"sub", "user-other"}, ErrIdentityMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
			tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", with(baseClaims(clock.now()), tc.mods...), nil)
			_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
			assertTerminal(t, err, tc.want)
		})
	}

	t.Run("empty client id", func(t *testing.T) {
		v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
		tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", with(baseClaims(clock.now()), "aud", ""), nil)
		_, err := v.verifyIDToken(context.Background(), tok, idTokenExpectations{})
		assertTerminal(t, err, errIDTokenInvalid)
	})
	t.Run("sub mismatch is not invalid", func(t *testing.T) {
		v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
		tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", with(baseClaims(clock.now()), "sub", "user-other"), nil)
		_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
		if errors.Is(err, errIDTokenInvalid) {
			t.Fatalf("err = %v", err)
		}
		if _, err := v.verifyIDToken(context.Background(), tok, idTokenExpectations{ClientID: testClientID, Nonce: testNonce}); err != nil {
			t.Fatalf("no expected subject: %v", err)
		}
	})
}

func TestIDTokenSkewTolerance(t *testing.T) {
	k := loadKeys(t)
	v, _, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	now := clock.now()
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", with(baseClaims(now),
		"exp", now.Add(-59*time.Second).Unix(), "iat", now.Add(59*time.Second).Unix()), nil)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); err != nil {
		t.Fatal(err)
	}
}

func TestJWKSUnknownKIDRefresh(t *testing.T) {
	k := loadKeys(t)
	v, f, clock := newTestVerifier(t, rsaJWK("old", &k.rsa.PublicKey))
	tokOld := sign(t, jwt.SigningMethodRS256, k.rsa, "old", baseClaims(clock.now()), nil)
	if _, err := v.verifyIDToken(context.Background(), tokOld, wantExpectations()); err != nil {
		t.Fatal(err)
	}
	if f.count(testJWKSURI) != 1 {
		t.Fatalf("jwks fetches = %d", f.count(testJWKSURI))
	}

	// Rotation published, but the cooldown suppresses a refetch.
	f.setKeys(rsaJWK("old", &k.rsa.PublicKey), ecJWK(t, "new", &k.p256.PublicKey))
	clock.advance(10 * time.Second)
	tokNew := sign(t, jwt.SigningMethodES256, k.p256, "new", baseClaims(clock.now()), nil)
	_, err := v.verifyIDToken(context.Background(), tokNew, wantExpectations())
	if !isTransientIDTokenError(err) || !errors.Is(err, errJWKSUnknownKID) {
		t.Fatalf("within cooldown: err = %v", err)
	}
	if f.count(testJWKSURI) != 1 {
		t.Fatalf("refetched within cooldown: %d", f.count(testJWKSURI))
	}

	// After the cooldown, exactly one refresh finds the new key.
	clock.advance(20 * time.Second)
	if _, err := v.verifyIDToken(context.Background(), tokNew, wantExpectations()); err != nil {
		t.Fatal(err)
	}
	if f.count(testJWKSURI) != 2 || f.count(DiscoveryURL) != 1 {
		t.Fatalf("fetches: jwks %d discovery %d", f.count(testJWKSURI), f.count(DiscoveryURL))
	}

	// A kid absent even after a refresh is still transient, and the next
	// attempt within the cooldown does not refetch.
	clock.advance(30 * time.Second)
	tokGone := sign(t, jwt.SigningMethodRS256, k.rsa, "gone", baseClaims(clock.now()), nil)
	for i := 0; i < 2; i++ {
		_, err = v.verifyIDToken(context.Background(), tokGone, wantExpectations())
		if !isTransientIDTokenError(err) || !errors.Is(err, errJWKSUnknownKID) {
			t.Fatalf("unknown kid: err = %v", err)
		}
	}
	if f.count(testJWKSURI) != 3 {
		t.Fatalf("jwks fetches = %d, want 3", f.count(testJWKSURI))
	}
}

func TestJWKSFetchFailures(t *testing.T) {
	k := loadKeys(t)
	jwk := rsaJWK("rsa", &k.rsa.PublicKey)
	oversized := mustJSON(t, map[string]any{"keys": []any{jwk}, "pad": strings.Repeat("a", maxOAuthBodyBytes)})
	cases := map[string]func(f *fakeOIDC){
		"transport error":   func(f *fakeOIDC) { f.jwksErr = errors.New("connection reset") },
		"500":               func(f *fakeOIDC) { f.jwksStatus = http.StatusInternalServerError },
		"404":               func(f *fakeOIDC) { f.jwksStatus = http.StatusNotFound },
		"discovery 503":     func(f *fakeOIDC) { f.discoveryStatus = http.StatusServiceUnavailable },
		"off-origin jwks":   func(f *fakeOIDC) { f.discovery["jwks_uri"] = "https://evil.example/jwks" },
		"oversized body":    func(f *fakeOIDC) { f.jwksBody = oversized },
		"malformed body":    func(f *fakeOIDC) { f.jwksBody = []byte(`{"keys":"x"}`) },
		"redirect 301":      redirectJWKS(301),
		"redirect 302":      redirectJWKS(302),
		"redirect 307":      redirectJWKS(307),
		"redirect 308":      redirectJWKS(308),
		"discovery bad iss": func(f *fakeOIDC) { f.discovery["issuer"] = "https://evil.example" },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			v, f, clock := newTestVerifier(t, jwk)
			setup(f)
			tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", baseClaims(clock.now()), nil)
			_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
			if !isTransientIDTokenError(err) || !errors.Is(err, errJWKSFetch) {
				t.Fatalf("err = %v", err)
			}
			if errors.Is(err, errIDTokenInvalid) {
				t.Fatalf("fetch failure also terminal: %v", err)
			}
		})
	}
}

func redirectJWKS(code int) func(*fakeOIDC) {
	return func(f *fakeOIDC) {
		f.jwksStatus = code
		f.jwksHeader = http.Header{"Location": []string{"https://evil.example/jwks"}}
		f.jwksBody = mustJSON(f.t, map[string]any{"keys": []any{}})
	}
}

func TestJWKSFetchRecoversAfterCooldown(t *testing.T) {
	k := loadKeys(t)
	v, f, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	f.jwksStatus = http.StatusBadGateway
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", baseClaims(clock.now()), nil)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); !errors.Is(err, errJWKSFetch) {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	f.jwksStatus = 0
	f.mu.Unlock()
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); !errors.Is(err, errJWKSUnknownKID) {
		t.Fatalf("within cooldown: err = %v", err)
	}
	if defaultJWKSCooldown != 30*time.Second {
		t.Fatalf("defaultJWKSCooldown = %v", defaultJWKSCooldown)
	}
	clock.advance(29 * time.Second)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); !errors.Is(err, errJWKSUnknownKID) || f.count(testJWKSURI) != 1 {
		t.Fatalf("at +29s: err = %v, fetches = %d", err, f.count(testJWKSURI))
	}
	clock.advance(time.Second)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); err != nil {
		t.Fatal(err)
	}
	if f.count(testJWKSURI) != 2 {
		t.Fatalf("jwks fetches = %d", f.count(testJWKSURI))
	}
}

func TestJWKSPreconfiguredURIRevalidated(t *testing.T) {
	k := loadKeys(t)
	v, f, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	v.jwksURI = "https://evil.example/jwks"
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", baseClaims(clock.now()), nil)
	if _, err := v.verifyIDToken(context.Background(), tok, wantExpectations()); !errors.Is(err, errUnsafeEndpoint) {
		t.Fatalf("err = %v", err)
	}
	if len(f.hits) != 0 {
		t.Fatalf("requests = %v", f.hits)
	}
}

func TestIDTokenConcurrentVerify(t *testing.T) {
	k := loadKeys(t)
	v, f, clock := newTestVerifier(t, rsaJWK("rsa", &k.rsa.PublicKey))
	tok := sign(t, jwt.SigningMethodRS256, k.rsa, "rsa", baseClaims(clock.now()), nil)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			_, err := v.verifyIDToken(context.Background(), tok, wantExpectations())
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.count(testJWKSURI) != 1 {
		t.Fatalf("jwks fetches = %d", f.count(testJWKSURI))
	}
}
