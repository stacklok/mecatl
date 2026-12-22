package mcpbroker

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"

	"github.com/stacklok/mecatl/engine/port"
	contract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// The connect link: an address on the gateway's host, the same for every
// user, that a user who has never signed in at the gateway opens to sign in
// there, connecting their accounts (credentials-and-lifecycle.md, "Pauses and
// restart"). Each open starts a fresh sign-in at AS-2 through the connect
// client, a client at AS-2 only the connect link uses, asking for openid
// only. AS-2 runs the company IdP and each provider, with no ToolHive
// consent page for this client, storing the user and their connections
// before it returns to the callback, which shows a static page: Mecatl
// redeems nothing and reads no token. The retried call is the check: AS-2
// resolves its user from the ID-JAG, so a sign-in by another account leaves
// the user who asked unknown, and the retry gets the link again.
//
// Shortcut: the link is unbound and the connect client skips ToolHive's consent page, so whoever signs in through it is signed in and connected under their own user, with no action at all when their company IdP session is live, they approved the providers before and the browser does not mark the request as coming from another site, and the user who asked is told only on the retry; removed by #3049 (Mecatl passes the expected identity, sealed; a sign-in without a valid expected identity is then refused or loses the exemption), after stacklok/toolhive#7411 (AS-2 refuses a sign-in by someone other than the expected user).
// Shortcut: AS-2's authorization routes, and the connect link and its callback, are not rate limited; removed by #2772 (rate limits on the embedded gateway's authorization server routes).
const (
	// connectPath is the connect link's path, under AS-2's issuer.
	connectPath = toolHiveBasePath + "/connect"
	// connectCallbackPath is the connect client's only redirect URI's path.
	connectCallbackPath = connectPath + "/callback"
	// providerConnectPath is the embedded authorization server's connect
	// entry point, under AS-2's issuer: the link in the vMCP's URL
	// elicitation for one provider.
	providerConnectPath = toolHiveBasePath + "/oauth/connect"
	// connectScope is the only scope the connect link's sign-in asks for.
	connectScope = scopeOpenID
)

// connectFlow is the connect link's configuration: the link, and the
// connect client at AS-2.
type connectFlow struct {
	link  string
	route oauthRoute
}

// enableConnect serves link, the connect link, through client, the connect
// client at AS-2.
func (r *Runtime) enableConnect(link string, client *oauthRoute) {
	r.connect = &connectFlow{link: link, route: *client}
}

// connectLink is the connect link, or empty without one.
func (r *Runtime) connectLink() string {
	if r.connect == nil {
		return ""
	}
	return r.connect.link
}

// connectHandler starts a fresh sign-in at AS-2 on each GET, redirecting the
// browser to AS-2's authorization endpoint.
func (r *Runtime) connectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx := request.Context()
		location, err := r.startConnect()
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
		w.Header().Set("Cache-Control", "no-store")
		//nolint:gosec // G710: location is AS-2's authorization endpoint from configuration; nothing of the request reaches it.
		http.Redirect(w, request, location, http.StatusFound)
	})
}

// startConnect returns AS-2's authorization URL for a fresh sign-in through
// the connect client, with a state and an S256 PKCE challenge of its own.
// Both are discarded: nothing redeems the code, but ToolHive requires PKCE.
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
	route := r.connect.route
	transaction := &authorizationTransaction{route: &route, verifier: verifier}
	return transaction.oauthConfig("").AuthCodeURL(state, transaction.authCodeOptions()...), nil
}

// connectCallbackHandler answers the connect client's redirect URI with a
// static page: with a code, asking the user to retry the call; with an
// error, such as a cancelled company IdP sign-in, saying the sign-in did not
// complete. A cancelled provider is skipped and still returns a code.
// It exchanges no code and reads nothing but the query's shape, so the page
// changes only a message; anything else gets the invalid-callback page.
func (r *Runtime) connectCallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		ctx := request.Context()
		var values url.Values
		cause := "invalid_request"
		if request.Method == http.MethodGet && (request.Body == nil || request.ContentLength <= 0) && len(request.URL.RawQuery) <= maxCallbackQueryBytes {
			var err error
			if values, err = url.ParseQuery(request.URL.RawQuery); err == nil && exactCallbackValues(values) {
				cause = ""
			} else {
				cause = "invalid_query"
			}
		}
		switch {
		case cause != "":
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackFailed, port.LevelInfo, "callback", "cause", cause)
			writeConnectPage(w, http.StatusBadRequest, connectPageInvalid)
		case values.Has("error"):
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackDenied, port.LevelInfo, "callback", "oauth_error", diagnosticOAuthErrorCode(values.Get("error")))
			writeConnectPage(w, http.StatusOK, connectPageNotCompleted)
		default:
			r.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonCallbackReturned, port.LevelInfo, "callback")
			writeConnectPage(w, http.StatusOK, connectPageRetry)
		}
	})
}

// The connect callback's pages.
const (
	connectPageRetry = iota
	connectPageNotCompleted
	connectPageInvalid
)

var connectPage = template.Must(template.New("connect").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>{{if eq . 0}}Go back and retry{{else if eq . 1}}Sign-in not completed{{else}}Invalid sign-in response{{end}}</title></head>
<body style="font-family:system-ui,sans-serif;text-align:center;padding:4rem">
{{if eq . 0}}<h1>Go back and retry</h1>
<p>If you finished signing in, go back and retry the call.</p>
<p>If you're asked to connect again, you signed in with a different company account: sign out of it in this browser and open the new link.</p>
{{else if eq . 1}}<h1>Sign-in not completed</h1>
<p>Sign-in not completed; open the link again.</p>
{{else}}<h1>Invalid sign-in response</h1>
<p>This page did not get a valid sign-in response. Go back to your session and retry the call to get a new link.</p>
{{end}}</body></html>
`))

func writeConnectPage(w http.ResponseWriter, status, page int) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = connectPage.Execute(w, page)
}
