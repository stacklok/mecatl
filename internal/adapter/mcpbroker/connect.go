package mcpbroker

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/stacklok/mecatl/engine/port"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// The connect link: a stable address on the gateway's host, the same for
// every user, that a user who has never signed in at the gateway opens to
// sign in there, connecting their accounts (credentials-and-lifecycle.md,
// "Pauses and restart"). Each open starts a fresh sign-in at AS-2 through
// the connect client, a client at AS-2 only the connect link uses, asking
// for openid only; the callback finishes it, names the account that signed
// in, and keeps no token. Whoever signs in is who gets connected, so the
// link needs no authentication.
//
// The sign-in keeps no server state: its state and PKCE verifier travel in
// an encrypted, authenticated cookie set on the browser that opened the
// link, and the callback accepts only that browser's cookie with the
// matching state. The cookie key lives in this process only: after a
// restart the user opens the link again.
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
	// maxAccountDisplayBytes bounds the name and the email the landing page
	// shows.
	maxAccountDisplayBytes = 256
)

// connectFlow is the connect link's configuration.
type connectFlow struct {
	// route is the connect client at AS-2, asking for openid only, with no
	// refresh token.
	route oauthRoute
	// cookies seals the sign-in cookie with a key made at start.
	cookies cipher.AEAD
}

// connectSignIn is what the sign-in cookie carries.
type connectSignIn struct {
	State     string `json:"s"`
	Verifier  string `json:"v"`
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
	r.connect = &connectFlow{route: route, cookies: aead}
	return nil
}

// connectHandler starts a fresh sign-in at AS-2 on each GET: it sets the
// sign-in cookie and redirects the browser to AS-2's authorization
// endpoint.
func (r *Runtime) connectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		location, cookie, err := r.startConnect()
		if err != nil {
			cause := "unclassified"
			if errors.Is(err, contract.ErrStateUnavailable) {
				cause = "closed"
			}
			r.logAuthorization(request.Context(), "", diagnosticEventConnect, diagnosticReasonConnectRefused, port.LevelWarn, "", "cause", cause)
			http.Error(w, "the sign-in could not be started; try again later", http.StatusServiceUnavailable)
			return
		}
		r.logAuthorization(request.Context(), "", diagnosticEventConnect, diagnosticReasonRequestStarted, port.LevelDebug, "")
		http.SetCookie(w, cookie)
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, request, location, http.StatusFound)
	})
}

// startConnect makes a sign-in with its own state and PKCE verifier and
// returns AS-2's authorization URL for it and the cookie carrying it.
func (r *Runtime) startConnect() (string, *http.Cookie, error) {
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
	plaintext, err := json.Marshal(connectSignIn{State: state, Verifier: verifier, ExpiresAt: r.oauth.now().Add(r.oauth.ttl).Unix()})
	if err != nil {
		return "", nil, err
	}
	aead := r.connect.cookies
	nonce := make([]byte, aead.NonceSize())
	if _, err := r.oauth.random(nonce); err != nil {
		return "", nil, err
	}
	sealed := aead.Seal(nonce, nonce, plaintext, []byte(connectCookieName))
	cookie := connectCookie(base64.RawURLEncoding.EncodeToString(sealed), int(r.oauth.ttl/time.Second))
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
	sealed, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	aead := r.connect.cookies
	if err != nil || len(sealed) < aead.NonceSize() {
		return connectSignIn{}, "cookie_invalid"
	}
	plaintext, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(connectCookieName))
	if err != nil || json.Unmarshal(plaintext, &signIn) != nil || signIn.State == "" || signIn.Verifier == "" {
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
// the tokens, and shows the landing page. The cookie is cleared whatever
// the outcome, so a callback is answered once.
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
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackSucceeded, port.LevelInfo, "callback")
		writeConnectPage(w, http.StatusOK, connectPageData{Account: account})
	})
}

// signedInAccount names the user an access token from AS-2 was issued to,
// from its name and email claims, which AS-2 copies from the company IdP's
// ID token at sign-in; empty when it carries neither. The token came
// straight from AS-2's token endpoint over TLS and only names the account
// on the landing page, so its signature is not checked.
func signedInAccount(accessToken string) string {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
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

type connectPageData struct {
	Failed  bool
	Account string
}

// connectPage is the connect link's landing page. html/template escapes the
// account, which comes from the company IdP.
var connectPage = template.Must(template.New("connect").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>{{if .Failed}}Sign-in not completed{{else}}Connected{{end}}</title></head>
<body style="font-family:system-ui,sans-serif;text-align:center;padding:4rem">
{{if .Failed}}<h1>Sign-in not completed</h1>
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
