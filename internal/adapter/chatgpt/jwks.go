//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// --- Package-internal caller surface ---

// Outbound HTTP budgets and response caps.
const (
	discoveryTimeout = 15 * time.Second
	jwksTimeout      = 15 * time.Second
	tokenTimeout     = 30 * time.Second
	revocationBudget = 15 * time.Second
	modelsTimeout    = 5 * time.Second

	// maxOAuthBodyBytes caps discovery, JWKS, token, and revocation bodies.
	maxOAuthBodyBytes = 256 * 1024
	// maxModelsBodyBytes caps the /v1/models body.
	maxModelsBodyBytes = 1 << 20

	// issuerHost is the only origin (https, default port) trusted for
	// discovered OAuth endpoints.
	issuerHost = "auth.openai.com"

	defaultJWKSCooldown = 30 * time.Second
	idTokenLeeway       = 60 * time.Second
	minRSAKeyBits       = 2048
)

var (
	// errJWKSFetch reports that discovery or the JWKS could not be fetched or
	// parsed; verification is inconclusive, not a proven-bad token.
	errJWKSFetch = errors.New("chatgpt: signing keys unavailable")
	// errJWKSUnknownKID reports an id_token kid absent from the JWKS after the
	// cooldown-bounded refresh; verification is inconclusive.
	errJWKSUnknownKID = errors.New("chatgpt: id_token signing key not found")
	// errIDTokenInvalid reports a terminal id_token verification failure.
	errIDTokenInvalid = errors.New("chatgpt: id_token is invalid")
	// errJWKRejected reports a resolved signing key unusable for the token.
	errJWKRejected = errors.New("chatgpt: signing key rejected")

	errResponseTooLarge  = errors.New("chatgpt: response body too large")
	errMalformedResponse = errors.New("chatgpt: malformed response")
	errUnsafeEndpoint    = errors.New("chatgpt: endpoint is not on the issuer origin")
)

// newNoRedirectClient returns a client that never follows redirects, so no
// request or credential is ever forwarded off the requested URL.
func newNoRedirectClient(transport http.RoundTripper, timeout time.Duration) *http.Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func isRedirectStatus(code int) bool { return code >= 300 && code <= 399 }

// readBoundedBody reads r, failing when it holds more than limit bytes.
func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("chatgpt: read response: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errResponseTooLarge
	}
	return body, nil
}

// oidcMetadata is the subset of OpenID Provider metadata SIWC uses.
type oidcMetadata struct {
	Issuer             string `json:"issuer"`
	JWKSURI            string `json:"jwks_uri"`
	RevocationEndpoint string `json:"revocation_endpoint"`
}

// discoverOIDC fetches DiscoveryURL and validates that the issuer is exact and
// every endpoint it names is on the issuer origin.
func discoverOIDC(ctx context.Context, transport http.RoundTripper) (oidcMetadata, error) {
	var meta oidcMetadata
	if err := getJSON(ctx, transport, discoveryTimeout, DiscoveryURL, &meta); err != nil {
		return oidcMetadata{}, fmt.Errorf("chatgpt: discovery: %w", err)
	}
	if meta.Issuer != Issuer {
		return oidcMetadata{}, fmt.Errorf("chatgpt: discovery: %w", errMalformedResponse)
	}
	if meta.JWKSURI == "" || validateSameOriginAuthURL(meta.JWKSURI) != nil {
		return oidcMetadata{}, fmt.Errorf("chatgpt: discovery jwks_uri: %w", errUnsafeEndpoint)
	}
	if meta.RevocationEndpoint != "" && validateSameOriginAuthURL(meta.RevocationEndpoint) != nil {
		return oidcMetadata{}, fmt.Errorf("chatgpt: discovery revocation_endpoint: %w", errUnsafeEndpoint)
	}
	return meta, nil
}

// jwkEntry is a parsed JWK. err records unusable or ambiguous key material so
// a token naming this kid fails terminally instead of as an unknown kid.
type jwkEntry struct {
	use string
	alg string
	key crypto.PublicKey
	err error
}

// verificationKey returns the key for a token signed with alg, rejecting a
// key whose use, alg, family, or curve does not match.
func (e jwkEntry) verificationKey(alg string) (crypto.PublicKey, error) {
	if e.err != nil {
		return nil, e.err
	}
	if e.use != "" && e.use != "sig" {
		return nil, fmt.Errorf("%w: key use", errJWKRejected)
	}
	if e.alg != "" && e.alg != alg {
		return nil, fmt.Errorf("%w: key alg", errJWKRejected)
	}
	var wantCurve elliptic.Curve
	switch alg {
	case "RS256", "RS384", "RS512", "PS256":
		if _, ok := e.key.(*rsa.PublicKey); ok {
			return e.key, nil
		}
		return nil, fmt.Errorf("%w: key family", errJWKRejected)
	case "ES256":
		wantCurve = elliptic.P256()
	case "ES384":
		wantCurve = elliptic.P384()
	case "ES512":
		wantCurve = elliptic.P521()
	default:
		return nil, fmt.Errorf("%w: algorithm", errJWKRejected)
	}
	if pub, ok := e.key.(*ecdsa.PublicKey); ok && pub.Curve == wantCurve {
		return pub, nil
	}
	return nil, fmt.Errorf("%w: key family", errJWKRejected)
}

// idTokenExpectations are the caller-bound id_token checks.
type idTokenExpectations struct {
	ClientID string
	// Nonce is required on login and re-auth; empty skips the check (refresh).
	Nonce string
	// ExpectedSubject, when set, must equal sub or ErrIdentityMismatch results.
	ExpectedSubject string
}

// verifiedIDToken is the identity read from a verified id_token.
type verifiedIDToken struct {
	Subject string
	// Email is empty when absent or not a valid display email.
	Email string
}

// isTransientIDTokenError reports an inconclusive verification: the signing
// keys could not be fetched or did not contain the token's kid.
func isTransientIDTokenError(err error) bool {
	return errors.Is(err, errJWKSFetch) || errors.Is(err, errJWKSUnknownKID)
}

// idTokenVerifier verifies OpenAI id_tokens against a cached JWKS discovered
// from DiscoveryURL. It is safe for concurrent use.
type idTokenVerifier struct {
	transport http.RoundTripper
	now       func() time.Time
	cooldown  time.Duration

	mu        sync.Mutex
	jwksURI   string // set before first use to skip discovery
	keys      map[string]jwkEntry
	lastFetch time.Time
}

func newIDTokenVerifier(transport http.RoundTripper, now func() time.Time) *idTokenVerifier {
	if now == nil {
		now = time.Now
	}
	return &idTokenVerifier{transport: transport, now: now, cooldown: defaultJWKSCooldown}
}

// lookup resolves kid, refreshing the JWKS at most once per cooldown.
func (v *idTokenVerifier) lookup(ctx context.Context, kid string) (jwkEntry, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.keys[kid]; ok {
		return e, nil
	}
	now := v.now()
	if !v.lastFetch.IsZero() && now.Sub(v.lastFetch) < v.cooldown {
		return jwkEntry{}, errJWKSUnknownKID
	}
	v.lastFetch = now
	if err := v.refreshLocked(ctx); err != nil {
		return jwkEntry{}, fmt.Errorf("%w: %w", errJWKSFetch, err)
	}
	if e, ok := v.keys[kid]; ok {
		return e, nil
	}
	return jwkEntry{}, errJWKSUnknownKID
}

func (v *idTokenVerifier) refreshLocked(ctx context.Context) error {
	if v.jwksURI == "" {
		meta, err := discoverOIDC(ctx, v.transport)
		if err != nil {
			return err
		}
		v.jwksURI = meta.JWKSURI
	}
	if err := validateSameOriginAuthURL(v.jwksURI); err != nil {
		return err
	}
	var set struct {
		Keys []rawJWK `json:"keys"`
	}
	if err := getJSON(ctx, v.transport, jwksTimeout, v.jwksURI, &set); err != nil {
		return fmt.Errorf("chatgpt: jwks: %w", err)
	}
	v.keys = parseJWKS(set.Keys)
	return nil
}

func (v *idTokenVerifier) keyfunc(ctx context.Context) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if typ, present := t.Header["typ"]; present {
			s, ok := typ.(string)
			if !ok || strings.EqualFold(s, "at+jwt") || strings.EqualFold(s, "application/at+jwt") {
				return nil, fmt.Errorf("%w: typ", errIDTokenInvalid)
			}
		}
		kid, ok := t.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, fmt.Errorf("%w: kid", errIDTokenInvalid)
		}
		entry, err := v.lookup(ctx, kid)
		if err != nil {
			return nil, err
		}
		return entry.verificationKey(t.Method.Alg())
	}
}

// verifyIDToken verifies rawToken's signature and OIDC claims. Errors are
// transient per isTransientIDTokenError, wrap ErrIdentityMismatch for a
// subject mismatch, and otherwise wrap errIDTokenInvalid.
func (v *idTokenVerifier) verifyIDToken(ctx context.Context, rawToken string, want idTokenExpectations) (verifiedIDToken, error) {
	var claims idTokenClaims
	_, err := jwt.ParseWithClaims(rawToken, &claims, v.keyfunc(ctx),
		jwt.WithValidMethods(validIDTokenAlgs),
		jwt.WithTimeFunc(v.now),
		jwt.WithLeeway(idTokenLeeway),
		jwt.WithIssuer(Issuer),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
	)
	if err != nil {
		kind := errIDTokenInvalid
		switch {
		case errors.Is(err, errJWKSFetch):
			kind = errJWKSFetch
		case errors.Is(err, errJWKSUnknownKID):
			kind = errJWKSUnknownKID
		}
		return verifiedIDToken{}, &idTokenError{kind: kind, cause: err}
	}
	if err := checkIDTokenClaims(&claims, want, v.now()); err != nil {
		return verifiedIDToken{}, err
	}
	email := claims.Email
	if !validEmail(email) {
		email = ""
	}
	return verifiedIDToken{Subject: claims.Subject, Email: email}, nil
}

// --- File-private state and helpers ---

// validIDTokenAlgs are the only accepted id_token signing algorithms; none and
// every symmetric algorithm are excluded.
var validIDTokenAlgs = []string{"RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "PS256"}

// getJSON GETs rawURL and decodes a 200 JSON body into out. It rejects
// redirects, other statuses, and bodies over maxOAuthBodyBytes.
func getJSON(ctx context.Context, transport http.RoundTripper, timeout time.Duration, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("chatgpt: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := newNoRedirectClient(transport, timeout).Do(req)
	if err != nil {
		return fmt.Errorf("chatgpt: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if isRedirectStatus(resp.StatusCode) {
		return fmt.Errorf("chatgpt: redirect rejected: %w", &StatusError{Code: resp.StatusCode})
	}
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Code: resp.StatusCode}
	}
	body, err := readBoundedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return err
	}
	if json.Unmarshal(body, out) != nil {
		return errMalformedResponse
	}
	return nil
}

// validateSameOriginAuthURL accepts only https://auth.openai.com URLs on the
// default port, without userinfo, fragment, or opaque form.
func validateSameOriginAuthURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != issuerHost || u.User != nil ||
		u.Fragment != "" || u.Opaque != "" || strings.ContainsRune(raw, '#') {
		return errUnsafeEndpoint
	}
	return nil
}

// rawJWK is one JWK Set member as published.
type rawJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// parseJWKS indexes keys by kid. Keys without a kid are unreachable and
// skipped; a duplicated kid is ambiguous and always rejected.
func parseJWKS(keys []rawJWK) map[string]jwkEntry {
	out := make(map[string]jwkEntry, len(keys))
	for _, k := range keys {
		if k.Kid == "" {
			continue
		}
		if _, dup := out[k.Kid]; dup {
			out[k.Kid] = jwkEntry{err: fmt.Errorf("%w: duplicate kid", errJWKRejected)}
			continue
		}
		key, err := parseJWKKey(k)
		out[k.Kid] = jwkEntry{use: k.Use, alg: k.Alg, key: key, err: err}
	}
	return out
}

func parseJWKKey(k rawJWK) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		return parseRSAJWK(k)
	case "EC":
		return parseECJWK(k)
	default:
		return nil, fmt.Errorf("%w: unsupported key type", errJWKRejected)
	}
}

func parseRSAJWK(k rawJWK) (*rsa.PublicKey, error) {
	nb, errN := base64.RawURLEncoding.DecodeString(k.N)
	eb, errE := base64.RawURLEncoding.DecodeString(k.E)
	if errN != nil || errE != nil {
		return nil, fmt.Errorf("%w: invalid RSA encoding", errJWKRejected)
	}
	n := new(big.Int).SetBytes(nb)
	e := new(big.Int).SetBytes(eb)
	if n.Sign() <= 0 || n.BitLen() < minRSAKeyBits {
		return nil, fmt.Errorf("%w: RSA modulus too small", errJWKRejected)
	}
	// e must be an odd value of at least 3 that fits a positive int.
	if e.BitLen() > strconv.IntSize-1 || e.Cmp(big.NewInt(3)) < 0 || e.Bit(0) == 0 {
		return nil, fmt.Errorf("%w: invalid RSA exponent", errJWKRejected)
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

func parseECJWK(k rawJWK) (*ecdsa.PublicKey, error) {
	var curve elliptic.Curve
	var size int
	switch k.Crv {
	case "P-256":
		curve, size = elliptic.P256(), 32
	case "P-384":
		curve, size = elliptic.P384(), 48
	case "P-521":
		curve, size = elliptic.P521(), 66
	default:
		return nil, fmt.Errorf("%w: unsupported curve", errJWKRejected)
	}
	x, errX := base64.RawURLEncoding.DecodeString(k.X)
	y, errY := base64.RawURLEncoding.DecodeString(k.Y)
	// RFC 7518 §6.2.1.2: coordinates are fixed-length big-endian.
	if errX != nil || errY != nil || len(x) != size || len(y) != size {
		return nil, fmt.Errorf("%w: invalid EC coordinates", errJWKRejected)
	}
	point := make([]byte, 0, 1+2*size)
	point = append(point, 0x04)
	point = append(point, x...)
	point = append(point, y...)
	// Rejects points off the curve and the point at infinity.
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid EC point", errJWKRejected)
	}
	return pub, nil
}

type idTokenClaims struct {
	jwt.RegisteredClaims
	AuthorizedParty string `json:"azp"`
	Nonce           string `json:"nonce"`
	Email           string `json:"email"`
}

// idTokenError keeps a fixed message (token headers and claims are
// server-supplied) while preserving the cause chain for errors.Is.
type idTokenError struct {
	kind  error
	cause error
}

func (e *idTokenError) Error() string { return e.kind.Error() }

func (e *idTokenError) Unwrap() []error { return []error{e.kind, e.cause} }

// checkIDTokenClaims applies the OIDC Core §3.1.3.7 checks that remain after
// signature and registered-claim validation.
func checkIDTokenClaims(c *idTokenClaims, want idTokenExpectations, now time.Time) error {
	invalid := func(claim string) error {
		return &idTokenError{kind: errIDTokenInvalid, cause: errors.New("chatgpt: id_token claim " + claim)}
	}
	if c.Issuer != Issuer {
		return invalid("iss")
	}
	if want.ClientID == "" || !slices.Contains(c.Audience, want.ClientID) {
		return invalid("aud")
	}
	if (c.AuthorizedParty != "" || len(c.Audience) > 1) && c.AuthorizedParty != want.ClientID {
		return invalid("azp")
	}
	if c.ExpiresAt == nil || c.ExpiresAt.Unix() <= 0 || !now.Add(-idTokenLeeway).Before(c.ExpiresAt.Time) {
		return invalid("exp")
	}
	if c.IssuedAt == nil || c.IssuedAt.Unix() <= 0 || c.IssuedAt.After(now.Add(idTokenLeeway)) {
		return invalid("iat")
	}
	if want.Nonce != "" && subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(want.Nonce)) != 1 {
		return invalid("nonce")
	}
	if !validSubject(c.Subject) {
		return invalid("sub")
	}
	if want.ExpectedSubject != "" && c.Subject != want.ExpectedSubject {
		return &idTokenError{kind: ErrIdentityMismatch, cause: errors.New("chatgpt: id_token claim sub")}
	}
	return nil
}
