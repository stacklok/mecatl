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

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// The connect link: an address on the gateway's host that a user who has
// never signed in at the gateway opens to sign in there, connecting their
// accounts (credentials-and-lifecycle.md, "Pauses and restart"). Each link
// is for one user, the one whose gateway call asked for it: it carries a
// marker of that user's company identity, sealed so it reveals nothing and
// cannot be altered or made elsewhere. Each open of a link with a valid
// marker starts a fresh sign-in at AS-2 through the connect client, a client
// at AS-2 only the connect link uses, asking for openid only; the callback
// finishes it, checks that the company identity AS-2's token names (its
// sub_id) is the marker's, names the account that signed in, and keeps no
// token.
//
// The sign-in keeps no server state: its state, PKCE verifier, and the
// marker's identity travel in an encrypted, authenticated cookie set on the
// browser that opened the link, and the callback accepts only that browser's
// cookie with the matching state. The key that seals markers and cookies
// lives in this process only: after a restart the user retries the call for
// a new link.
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
)

// connectFlow is the connect link's configuration.
type connectFlow struct {
	// route is the connect client at AS-2, asking for openid only, with no
	// refresh token.
	route oauthRoute
	// seals seals markers and sign-in cookies with a key made at start.
	seals cipher.AEAD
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
// client at AS-2.
func (r *Runtime) enableConnect(client *oauthRoute) error {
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
	r.connect = &connectFlow{route: route, seals: aead}
	return nil
}

// connectIdentity is the digest a marker and a sign-in cookie carry in
// place of owner, a company identity: an owner's issuer and subject are
// printable text, so the NUL between them is unambiguous.
func connectIdentity(owner identitybroker.Owner) []byte {
	sum := sha256.Sum256([]byte("mecatl/connect-identity\x00" + owner.Issuer + "\x00" + owner.Subject))
	return sum[:]
}

// connectLink is link with a marker for owner, the user whose gateway call
// asked for it, valid for connectLinkLifetime; empty without the connect
// link, for an incomplete owner, or when no marker can be made, so a call
// never carries a link that is not bound to its user.
func (r *Runtime) connectLink(link string, owner identitybroker.Owner) string {
	if r.connect == nil || owner.Issuer == "" || owner.Subject == "" {
		return ""
	}
	expiresAt := r.oauth.now().Add(connectLinkLifetime).Unix()
	plaintext := binary.BigEndian.AppendUint64(nil, uint64(expiresAt)) //nolint:gosec // G115: a Unix time after now, never negative.
	marker, err := r.seal(append(plaintext, connectIdentity(owner)...), connectMarkerData)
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
		exchangeCtx = context.WithValue(exchangeCtx, oauth2.HTTPClient, r.oauth.httpClient)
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
		signedIn, ok := signedInOwner(token.AccessToken)
		if !ok {
			// Never taken for the user the link is for.
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelWarn, "callback", "cause", "sub_id_missing")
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

// accessTokenPayload is the payload of an access token from AS-2, read
// without checking its signature: the token came straight from AS-2's token
// endpoint over TLS, in answer to the connect client's authenticated code
// exchange, and goes nowhere else.
func accessTokenPayload(accessToken string, claims any) bool {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && json.Unmarshal(payload, claims) == nil
}

// signedInOwner is the company identity an access token from AS-2 was
// issued to: its sub_id, which AS-2 sets from the company IdP's ID token at
// sign-in, as AS-1 sets the sub_id session owners come from. ok is false
// when the token carries no valid one.
func signedInOwner(accessToken string) (identitybroker.Owner, bool) {
	var claims struct {
		SubID json.RawMessage `json:"sub_id"`
	}
	if !accessTokenPayload(accessToken, &claims) || len(claims.SubID) == 0 {
		return identitybroker.Owner{}, false
	}
	owner, err := identitybroker.OwnerFromSubjectIdentifier(claims.SubID)
	return owner, err == nil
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
// DifferentAccount for one by someone the link is not for, and otherwise
// the landing page. Account names who signed in; the page never names the
// user the link is for.
type connectPageData struct {
	LinkInvalid      bool
	Failed           bool
	DifferentAccount bool
	Account          string
}

// connectPage is the connect link's pages. html/template escapes the
// account, which comes from the company IdP.
var connectPage = template.Must(template.New("connect").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>{{if .LinkInvalid}}Link expired{{else if .DifferentAccount}}Different account{{else if .Failed}}Sign-in not completed{{else}}Connected{{end}}</title></head>
<body style="font-family:system-ui,sans-serif;text-align:center;padding:4rem">
{{if .LinkInvalid}}<h1>Link expired</h1>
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
