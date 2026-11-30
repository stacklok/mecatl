package mcpbroker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/time/rate"

	"github.com/stacklok/mecatl/engine/port"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// The connect link: a stable address on the gateway's host, the same for
// every user, that a user who has never signed in at the gateway opens to
// sign in there, connecting their accounts (credentials-and-lifecycle.md,
// "Pauses and restart"). Each open starts a fresh sign-in at AS-2 through
// the MCP broker's protected client, asking for openid only; the callback
// finishes it, names the account that signed in, and keeps no token.
// Whoever signs in is who gets connected, so the link needs no
// authentication. Pending sign-ins live in this process only: after a
// restart the user opens the link again.
const (
	// connectPath is the connect link's path, under AS-2's issuer.
	connectPath = toolHiveBasePath + "/connect"
	// maxPendingConnects caps the sign-ins started at the connect link and not
	// yet finished; each expires after the OAuth transaction TTL.
	maxPendingConnects = 256
	// connectBurst and connectRate limit how fast the connect link starts
	// sign-ins, across all callers.
	connectBurst = 20
	connectRate  = rate.Limit(2)
	// connectScope is the only scope the connect link's sign-in asks for, so
	// AS-2 issues no refresh token.
	connectScope = "openid"
	// maxAccountDisplayBytes bounds the name and the email the landing page
	// shows.
	maxAccountDisplayBytes = 256
)

// errConnectsFull refuses a sign-in at the connect link while
// maxPendingConnects are pending.
var errConnectsFull = errors.New("mcpbroker: too many sign-ins are pending at the connect link")

// connectFlow is the connect link's configuration and limits.
type connectFlow struct {
	// route is the protected target's client asking for openid only, with
	// no refresh token.
	route   oauthRoute
	limiter *rate.Limiter
	// pending counts the connect transactions in Runtime.states; guarded by
	// Runtime.stateMu.
	pending int
}

// enableConnect serves the connect link through target, the protected
// ToolHive target's client at AS-2.
func (r *Runtime) enableConnect(target *oauthRoute) {
	route := *target
	route.scopes = []string{connectScope}
	route.requestRefresh = false
	r.connect = &connectFlow{route: route, limiter: rate.NewLimiter(connectRate, connectBurst)}
}

// connectHandler starts a fresh sign-in at AS-2 on each GET and redirects
// the browser to AS-2's authorization endpoint.
func (r *Runtime) connectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !r.connect.limiter.Allow() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many sign-ins are starting; try again shortly", http.StatusTooManyRequests)
			return
		}
		location, err := r.startConnect()
		if err != nil {
			r.logAuthorization(request.Context(), "", diagnosticEventConnect, diagnosticReasonConnectRefused, port.LevelWarn, "", "cause", connectRefusalCause(err))
			http.Error(w, "the sign-in could not be started; try again later", http.StatusServiceUnavailable)
			return
		}
		r.logAuthorization(request.Context(), "", diagnosticEventConnect, diagnosticReasonRequestStarted, port.LevelDebug, "")
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, request, location, http.StatusFound)
	})
}

func connectRefusalCause(err error) string {
	switch {
	case errors.Is(err, errConnectsFull):
		return "pending_full"
	case errors.Is(err, contract.ErrStateUnavailable):
		return "closed"
	default:
		return "unclassified"
	}
}

// startConnect records a connect transaction with its own state and PKCE
// verifier and returns AS-2's authorization URL for it.
func (r *Runtime) startConnect() (string, error) {
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return "", contract.ErrStateUnavailable
	}
	state, err := opaque(r.oauth.random)
	if err != nil {
		return "", err
	}
	verifier, err := opaque(r.oauth.random)
	if err != nil {
		return "", err
	}
	now := r.oauth.now()
	route := r.connect.route
	transaction := &authorizationTransaction{
		route: &route, state: callbackToken{value: state}, verifier: verifier, clientSecret: route.clientSecret,
		expiresAt: now.Add(r.oauth.ttl), connect: true,
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.connect.pending >= maxPendingConnects {
		for s, indexed := range r.states {
			if indexed.transaction.connect && !now.Before(indexed.transaction.expiresAt) {
				delete(r.states, s)
				r.connect.pending--
			}
		}
	}
	if r.connect.pending >= maxPendingConnects {
		return "", errConnectsFull
	}
	if _, exists := r.states[state]; exists {
		return "", errors.New("mcpbroker: create unique callback state")
	}
	r.states[state] = callbackState{transaction: transaction}
	r.connect.pending++
	return transaction.oauthConfig(transaction.clientSecret).AuthCodeURL(state, transaction.authCodeOptions()...), nil
}

// claimConnectState removes and returns the connect transaction state
// names, if it names one.
func (r *Runtime) claimConnectState(state string) (*authorizationTransaction, bool) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	indexed, ok := r.states[state]
	if !ok || !indexed.transaction.connect {
		return nil, false
	}
	delete(r.states, state)
	r.connect.pending--
	return indexed.transaction, true
}

// finishConnect answers the callback of a connect transaction: it exchanges
// the code with the transaction's verifier, which proves the sign-in
// completed, reads who signed in from the access token, discards the
// tokens, and shows the landing page.
func (r *Runtime) finishConnect(w http.ResponseWriter, request *http.Request, transaction *authorizationTransaction, values url.Values) {
	ctx := request.Context()
	verifier, secret := transaction.verifier, transaction.clientSecret
	transaction.verifier, transaction.clientSecret, transaction.state = "", "", callbackToken{}
	switch {
	case values.Get("error") != "":
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackDenied, port.LevelInfo, "callback", "oauth_error", diagnosticOAuthErrorCode(values.Get("error")))
		writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
		return
	case !r.oauth.now().Before(transaction.expiresAt):
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackExpired, port.LevelInfo, "callback")
		writeConnectPage(w, http.StatusBadRequest, connectPageData{Failed: true})
		return
	}
	exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.oauth.timeout)
	defer cancel()
	exchangeCtx = context.WithValue(exchangeCtx, oauth2.HTTPClient, r.oauth.httpClient)
	token, err := transaction.oauthConfig(secret).Exchange(exchangeCtx, values.Get("code"),
		oauth2.VerifierOption(verifier), oauth2.SetAuthURLParam("resource", transaction.route.resource))
	if err != nil || !validBearerToken(token) {
		r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelWarn, "callback")
		writeConnectPage(w, http.StatusBadGateway, connectPageData{Failed: true})
		return
	}
	// Only who signed in is read; the tokens go no further than here.
	account := signedInAccount(token.AccessToken)
	r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackSucceeded, port.LevelInfo, "callback")
	writeConnectPage(w, http.StatusOK, connectPageData{Account: account})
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
<p>The sign-in at the gateway did not complete. Open the link from your session again to retry.</p>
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
