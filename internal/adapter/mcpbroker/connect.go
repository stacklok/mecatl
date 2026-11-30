package mcpbroker

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/time/rate"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// The connect link: an address on the gateway's host that a user who has
// never signed in at the gateway opens to sign in there, connecting their
// accounts (credentials-and-lifecycle.md, "Pauses and restart"). Each link
// is for one user, the one whose gateway call asked for it: it carries a
// marker of that user's company identity under the identifying claim
// (credentials-and-lifecycle.md, "Identifying claim"), as the ID-JAG AS-2
// refused named it in upstream_subject, sealed so it reveals nothing and
// cannot be altered or made elsewhere. Each open of a link with a valid
// marker starts a fresh sign-in at AS-2 through the connect client, a client
// at AS-2 only the connect link uses, asking for openid only; the callback
// finishes it, checks that the company identity AS-2's token names in
// upstream_subject is the marker's, names the account that signed in, and
// keeps no token. Not sub_id: AS-1 and AS-2 are separate registrations at the
// company IdP, which may give each its own sub, as Entra does.
//
// The sign-in keeps no server state: its state, PKCE verifier, and the
// marker's identity travel in an encrypted, authenticated cookie set on the
// browser that opened the link, and the callback accepts only that browser's
// cookie with the matching state. The key that seals markers and cookies
// lives in this process only: after a restart the user retries the call for
// a new link. Both routes are anonymous, so one global rate limit bounds
// them; the callback exchanges its code at AS-2's token endpoint in process.
//
// Shortcut: the check at the callback detects a sign-in by someone other than the user the link is for, but does not prevent it: by then AS-2 has signed that person in and connected their providers under their own user; only the user the link is for is protected, told to sign out instead of being asked to connect again and again; removed by stacklok/toolhive#7189 (ToolHive's connect entry point, which binds the connect to the user whose token asked before the provider legs run).
const (
	// connectPath is the connect link's path, under AS-2's issuer.
	connectPath = toolHiveBasePath + "/connect"
	// connectCallbackPath is the connect client's only redirect URI's path.
	connectCallbackPath = connectPath + "/callback"
	// connectScope is the only scope the connect link's sign-in asks for, so
	// AS-2 issues no refresh token.
	connectScope = scopeOpenID
	// connectCookieName carries a sign-in from the connect link to its
	// callback. The __Host- prefix makes browsers require Secure and Path=/
	// and refuse a Domain, so no other host can set it.
	connectCookieName = "__Host-mecatl-connect"
	// connectForParameter is the connect link's query parameter carrying
	// the marker of the user the link is for.
	connectForParameter = "for"
	// connectMarkerData is the additional data a marker is sealed with, so a
	// cookie, sealed with the same key, is never taken for a marker.
	connectMarkerData = "mecatl-connect-for"
	// connectLinkLifetime is how long a connect link's marker is accepted.
	connectLinkLifetime = 24 * time.Hour
	// maxAccountDisplayBytes bounds the name and the email the landing page
	// shows.
	maxAccountDisplayBytes = 256
	// connectRatePerSec and connectBurst bound the requests the connect
	// link's two routes answer, together: each open that the browser follows
	// makes AS-2 store a pending authorization before anyone signs in. Global,
	// as AS-1's are: behind an ingress every user has the same peer address.
	connectRatePerSec = 10
	connectBurst      = 50
	// upstreamSubjectClaimKey is the claim AS-2's access tokens name their
	// user's company identity under the identifying claim in: ToolHive's
	// upstream_subject (claimnames.UpstreamSubjectKey).
	upstreamSubjectClaimKey = "https://toolhive.dev/upstream_subject"
)

// connectFlow is the connect link's configuration.
type connectFlow struct {
	// route is the connect client at AS-2, asking for openid only, with no
	// refresh token.
	route oauthRoute
	// seals seals markers and sign-in cookies with a key made at start.
	seals cipher.AEAD
	// tokenClient reaches AS-2's token endpoint in process, and nothing
	// else, for the callback's code exchange.
	tokenClient *http.Client
	// limit bounds the requests both routes answer, on the runtime's clock.
	limit *rate.Limiter
}

// connectSignIn is what the sign-in cookie carries. For is the
// connectIdentity of the user the link was for.
type connectSignIn struct {
	State     string `json:"s"`
	Verifier  string `json:"v"`
	For       []byte `json:"f"`
	ExpiresAt int64  `json:"e"`
}

// enableConnect serves the connect link through client, the connect
// client at AS-2, exchanging codes through tokenClient, which reaches AS-2's
// token endpoint in process.
func (r *Runtime) enableConnect(client *oauthRoute, tokenClient *http.Client) error {
	key := make([]byte, 32)
	if _, err := r.oauth.random(key); err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	route := *client
	route.scopes = []string{connectScope}
	route.requestRefresh = false
	r.connect = &connectFlow{route: route, seals: aead, tokenClient: tokenClient, limit: rate.NewLimiter(connectRatePerSec, connectBurst)}
	return nil
}

// connectIdentity is the digest a marker and a sign-in cookie carry in
// place of user, a company identity under the identifying claim. Its parts
// are JSON-encoded together, so no two users share an encoding.
func connectIdentity(user identitybroker.UpstreamSubject) []byte {
	parts, _ := json.Marshal([]string{user.Issuer, user.Claim, user.Value}) // strings always encode
	sum := sha256.Sum256(append([]byte("mecatl/connect-identity\x00"), parts...))
	return sum[:]
}

// connectLink is link with a marker for user, whose gateway call asked for
// it, valid for connectLinkLifetime; empty without the connect link, for an
// incomplete user, or when no marker can be made, so a call never carries a
// link that is not bound to its user.
func (r *Runtime) connectLink(link string, user identitybroker.UpstreamSubject) string {
	if r.connect == nil || !user.Complete() {
		return ""
	}
	expiresAt := r.oauth.now().Add(connectLinkLifetime).Unix()
	plaintext := binary.BigEndian.AppendUint64(nil, uint64(expiresAt)) //nolint:gosec // G115: a Unix time after now, never negative.
	marker, err := r.seal(append(plaintext, connectIdentity(user)...), connectMarkerData)
	if err != nil {
		return ""
	}
	return link + "?" + url.Values{connectForParameter: {marker}}.Encode()
}

// openConnectMarker returns the identity the marker of a connect link
// carries, if the marker was sealed by this process, is unaltered, and is
// unexpired; cause names why not.
func (r *Runtime) openConnectMarker(marker string) (identity []byte, cause string) {
	plaintext, ok := r.open(marker, connectMarkerData)
	if !ok || len(plaintext) != 8+sha256.Size {
		return nil, "link_invalid"
	}
	expiresAt := int64(binary.BigEndian.Uint64(plaintext[:8])) //nolint:gosec // G115: sealed by this process from a Unix time.
	if !r.oauth.now().Before(time.Unix(expiresAt, 0)) {
		return nil, "link_expired"
	}
	return plaintext[8:], ""
}

// seal encrypts and authenticates plaintext with data under the process's
// key, as unpadded base64url.
func (r *Runtime) seal(plaintext []byte, data string) (string, error) {
	aead := r.connect.seals
	nonce := make([]byte, aead.NonceSize())
	if _, err := r.oauth.random(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, plaintext, []byte(data))), nil
}

// open is the plaintext seal sealed as value with data, if this process's
// key sealed it and it is unaltered.
func (r *Runtime) open(value, data string) ([]byte, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	aead := r.connect.seals
	if err != nil || len(sealed) < aead.NonceSize() {
		return nil, false
	}
	plaintext, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(data))
	return plaintext, err == nil
}

// connectHandler starts a fresh sign-in at AS-2 on each GET of a link with
// a valid marker: it sets the sign-in cookie, carrying the marker's
// identity, and redirects the browser to AS-2's authorization endpoint. A
// link without one gets a page asking for a new link, and no sign-in.
func (r *Runtime) connectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !r.connectAllowed(w) {
			return
		}
		if request.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx := request.Context()
		identity, cause := []byte(nil), "link_invalid"
		if len(request.URL.RawQuery) <= maxCallbackQueryBytes {
			if values, err := url.ParseQuery(request.URL.RawQuery); err == nil && len(values) == 1 && len(values[connectForParameter]) == 1 {
				identity, cause = r.openConnectMarker(values.Get(connectForParameter))
			}
		}
		if cause != "" {
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonConnectRefused, port.LevelInfo, "", "cause", cause)
			writeConnectPage(w, http.StatusBadRequest, connectPageData{LinkInvalid: true})
			return
		}
		location, cookie, err := r.startConnect(identity)
		if err != nil {
			cause := "unclassified"
			if errors.Is(err, contract.ErrStateUnavailable) {
				cause = "closed"
			}
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonConnectRefused, port.LevelWarn, "", "cause", cause)
			http.Error(w, "the sign-in could not be started; try again later", http.StatusServiceUnavailable)
			return
		}
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonRequestStarted, port.LevelDebug, "")
		http.SetCookie(w, cookie)
		w.Header().Set("Cache-Control", "no-store")
		//nolint:gosec // G710: location is AS-2's authorization endpoint from configuration; the request's marker reaches only the sealed cookie.
		http.Redirect(w, request, location, http.StatusFound)
	})
}

// startConnect makes a sign-in for identity, a marker's, with its own state
// and PKCE verifier and returns AS-2's authorization URL for it and the
// cookie carrying it.
func (r *Runtime) startConnect(identity []byte) (string, *http.Cookie, error) {
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return "", nil, contract.ErrStateUnavailable
	}
	state, err := opaque(r.oauth.random)
	if err != nil {
		return "", nil, err
	}
	verifier, err := opaque(r.oauth.random)
	if err != nil {
		return "", nil, err
	}
	plaintext, err := json.Marshal(connectSignIn{State: state, Verifier: verifier, For: identity, ExpiresAt: r.oauth.now().Add(r.oauth.ttl).Unix()})
	if err != nil {
		return "", nil, err
	}
	sealed, err := r.seal(plaintext, connectCookieName)
	if err != nil {
		return "", nil, err
	}
	cookie := connectCookie(sealed, int(r.oauth.ttl/time.Second))
	transaction := r.connectTransaction(verifier)
	return transaction.oauthConfig(transaction.clientSecret).AuthCodeURL(state, transaction.authCodeOptions()...), cookie, nil
}

// connectTransaction is the authorization transaction of a connect
// sign-in, for the request builders every authorization shares.
func (r *Runtime) connectTransaction(verifier string) *authorizationTransaction {
	route := r.connect.route
	return &authorizationTransaction{route: &route, verifier: verifier, clientSecret: route.clientSecret}
}

// connectCookie is the sign-in cookie with value, kept maxAge seconds; a
// negative maxAge clears it.
func connectCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: connectCookieName, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// openConnectCookie returns the sign-in the request's cookie carries, if
// the cookie is there, unaltered, and unexpired; cause names why not.
func (r *Runtime) openConnectCookie(request *http.Request) (signIn connectSignIn, cause string) {
	cookie, err := request.Cookie(connectCookieName)
	if err != nil {
		return connectSignIn{}, "cookie_missing"
	}
	plaintext, ok := r.open(cookie.Value, connectCookieName)
	if !ok || json.Unmarshal(plaintext, &signIn) != nil || signIn.State == "" || signIn.Verifier == "" || len(signIn.For) != sha256.Size {
		return connectSignIn{}, "cookie_invalid"
	}
	if !r.oauth.now().Before(time.Unix(signIn.ExpiresAt, 0)) {
		return connectSignIn{}, "cookie_expired"
	}
	return signIn, ""
}

// connectCallbackHandler answers the connect client's redirect URI: it
// accepts only the callback of the sign-in the browser's cookie carries,
// exchanges the code with that sign-in's verifier, which proves the
// sign-in completed, reads who signed in from the access token, discards
// the tokens, and shows the landing page if they are the user the link was
// for, or a page saying the link is for another account if not. The cookie
// is cleared whatever the outcome, so a callback is answered once.
func (r *Runtime) connectCallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !r.connectAllowed(w) {
			return
		}
		ctx := request.Context()
		if request.Method != http.MethodGet || request.Body != nil && request.ContentLength > 0 || len(request.URL.RawQuery) > maxCallbackQueryBytes {
			writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
			return
		}
		http.SetCookie(w, connectCookie("", -1))
		values, err := url.ParseQuery(request.URL.RawQuery)
		if err != nil || !exactCallbackValues(values) {
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelInfo, "callback", "cause", "invalid_query")
			writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
			return
		}
		signIn, cause := r.openConnectCookie(request)
		if cause == "" && subtle.ConstantTimeCompare([]byte(values.Get("state")), []byte(signIn.State)) != 1 {
			cause = "state_mismatch"
		}
		if cause != "" {
			reason := diagnosticReasonCallbackFailed
			if cause == "cookie_expired" {
				reason = diagnosticReasonCallbackExpired
			}
			r.logAuthorization(ctx, "", diagnosticEventConnect, reason, port.LevelInfo, "callback", "cause", cause)
			writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
			return
		}
		if oauthError := values.Get("error"); oauthError != "" {
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackDenied, port.LevelInfo, "callback", "oauth_error", diagnosticOAuthErrorCode(oauthError))
			writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
			return
		}
		exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.oauth.timeout)
		defer cancel()
		exchangeCtx = context.WithValue(exchangeCtx, oauth2.HTTPClient, r.connect.tokenClient)
		transaction := r.connectTransaction(signIn.Verifier)
		token, err := transaction.oauthConfig(transaction.clientSecret).Exchange(exchangeCtx, values.Get("code"),
			oauth2.VerifierOption(signIn.Verifier), oauth2.SetAuthURLParam("resource", transaction.route.resource))
		if err != nil || !validBearerToken(token) {
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelWarn, "callback", "cause", "exchange_failed")
			writeConnectPage(w, http.StatusBadGateway, connectPageData{Failed: true})
			return
		}
		// Only who signed in is read; the tokens go no further than here.
		account := signedInAccount(token.AccessToken)
		signedIn, ok := signedInUser(token.AccessToken)
		if !ok {
			// Never taken for the user the link is for.
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelWarn, "callback", "cause", "upstream_subject_missing")
			writeConnectPage(w, http.StatusBadGateway, connectPageData{Failed: true})
			return
		}
		if subtle.ConstantTimeCompare(connectIdentity(signedIn), signIn.For) != 1 {
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelInfo, "callback", "cause", "account_mismatch")
			writeConnectPage(w, http.StatusForbidden, connectPageData{DifferentAccount: true, Account: account})
			return
		}
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackSucceeded, port.LevelInfo, "callback")
		writeConnectPage(w, http.StatusOK, connectPageData{Account: account})
	})
}

// connectAllowed reports whether the connect link's limit has room for
// another request, answering one it has none for with 429 and a page asking
// the user to wait.
func (r *Runtime) connectAllowed(w http.ResponseWriter) bool {
	if r.connect.limit.AllowN(r.oauth.now(), 1) {
		return true
	}
	w.Header().Set("Retry-After", "1")
	writeConnectPage(w, http.StatusTooManyRequests, connectPageData{Busy: true})
	return false
}

// accessTokenPayload is the payload of an access token from AS-2, read
// without checking its signature: the token came straight from AS-2's token
// endpoint, reached in process, in answer to the connect client's
// authenticated code exchange, and goes nowhere else.
func accessTokenPayload(accessToken string, claims any) bool {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && json.Unmarshal(payload, claims) == nil
}

// signedInUser is the company identity an access token from AS-2 was issued
// to under the identifying claim: its upstream_subject, which AS-2 sets from
// the company IdP's ID token at sign-in, as AS-1 sets the upstream_subject
// of the ID-JAGs a marker's user comes from. ok is false unless the claim is
// an object whose iss, claim, and value are non-empty strings.
func signedInUser(accessToken string) (identitybroker.UpstreamSubject, bool) {
	var claims map[string]json.RawMessage
	if !accessTokenPayload(accessToken, &claims) {
		return identitybroker.UpstreamSubject{}, false
	}
	var subject struct {
		Issuer string `json:"iss"`
		Claim  string `json:"claim"`
		Value  string `json:"value"`
	}
	if json.Unmarshal(claims[upstreamSubjectClaimKey], &subject) != nil {
		return identitybroker.UpstreamSubject{}, false
	}
	user := identitybroker.UpstreamSubject{Issuer: subject.Issuer, Claim: subject.Claim, Value: subject.Value}
	return user, user.Complete()
}

// signedInAccount names the user an access token from AS-2 was issued to,
// from its name and email claims, which AS-2 copies from the company IdP's
// ID token at sign-in; empty when it carries neither.
func signedInAccount(accessToken string) string {
	var claims struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if !accessTokenPayload(accessToken, &claims) {
		return ""
	}
	name, email := displayValue(claims.Name), displayValue(claims.Email)
	switch {
	case name != "" && email != "":
		return name + " (" + email + ")"
	case name != "":
		return name
	default:
		return email
	}
}

// displayValue is s trimmed, or empty when it is longer than
// maxAccountDisplayBytes.
func displayValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxAccountDisplayBytes {
		return ""
	}
	return s
}

// connectPageData selects the connect page: LinkInvalid for a link without
// a valid marker, Failed for a sign-in that did not complete,
// DifferentAccount for one by someone the link is not for, Busy for a
// request over the rate limit, and otherwise the landing page. Account names
// who signed in; the page never names the user the link is for.
type connectPageData struct {
	Busy             bool
	LinkInvalid      bool
	Failed           bool
	DifferentAccount bool
	Account          string
}

// connectPage is the connect link's pages. html/template escapes the
// account, which comes from the company IdP.
var connectPage = template.Must(template.New("connect").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>{{if .Busy}}Try again shortly{{else if .LinkInvalid}}Link expired{{else if .DifferentAccount}}Different account{{else if .Failed}}Sign-in not completed{{else}}Connected{{end}}</title></head>
<body style="font-family:system-ui,sans-serif;text-align:center;padding:4rem">
{{if .Busy}}<h1>Try again shortly</h1>
<p>The gateway is handling too many sign-ins right now. Wait a moment, then open the link again.</p>
{{else if .LinkInvalid}}<h1>Link expired</h1>
<p>This link has expired or is not valid. Go back to your session and retry the call to get a new link.</p>
{{else if .DifferentAccount}}<h1>This link is for a different account</h1>
<p>{{if .Account}}You signed in as {{.Account}}, which is not the account this link is for.{{else}}You signed in with an account this link is not for.{{end}} Sign out of your company account in this browser, then open the link again.</p>
{{else if .Failed}}<h1>Sign-in not completed</h1>
<p>The sign-in at the gateway did not complete. Open the link from your session again, in this browser, to retry.</p>
{{else}}<h1>Connected</h1>
<p>{{if .Account}}Connected as {{.Account}}.{{else}}Your accounts are connected.{{end}} Go back to your session and retry.</p>
{{end}}</body></html>
`))

func writeConnectPage(w http.ResponseWriter, status int, data connectPageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = connectPage.Execute(w, data)
}
