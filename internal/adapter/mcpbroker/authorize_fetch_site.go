package mcpbroker

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
)

// maxAuthorizeFormBytes bounds the form body read to find the client of a
// POST to the authorization endpoint.
const maxAuthorizeFormBytes = 1 << 20

// requireConsentForCrossSite wraps AS-2's authorization endpoint so that a
// request for the connect client that a web page of another site sent
// through the browser is shown ToolHive's consent page, though the connect
// client is exempt from it.
//
// The browser sets Sec-Fetch-Site on every request, and a page can neither
// forge nor remove it. A request is let through untouched when the header is
// absent (a client that is not a browser, or a browser too old to send it) or
// is exactly one value, "none" (the user opened the link: from the TUI, a
// terminal, the address bar) or "same-origin". Any other case, including a
// repeated, empty or garbled header, counts as cross-site. For a cross-site
// request for the connect client the handler adds prompt=consent to the URL
// query of a copy of the request: ToolHive shows the consent page when any
// prompt token is "consent" and does not forward prompt to the company IdP.
// Requests for other clients are never touched. The Fetch Metadata
// specification computes the value over the whole redirect chain, so the check
// should hold when a page sends the victim to /connect, not only straight to
// the authorization endpoint. Chrome 158 behaved so in a manual check against
// the Kind demo: a link opened from outside a page arrived as "none" at both
// /connect and the authorization endpoint, and a link clicked on a page of
// another site arrived as "cross-site". Other browsers were not checked.
//
// note, when not nil, is called once for each request that gets the prompt,
// with "cross-site", "same-site" or "unknown".
func requireConsentForCrossSite(next http.Handler, connectClientID string, note func(context.Context, string)) http.Handler {
	if connectClientID == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site, allowed := fetchSiteAllowed(r.Header.Values("Sec-Fetch-Site"))
		if allowed || !requestIsForClient(r, connectClientID) {
			next.ServeHTTP(w, r)
			return
		}
		clone := r.Clone(r.Context())
		u := *r.URL
		if u.RawQuery == "" {
			u.RawQuery = "prompt=consent"
		} else {
			u.RawQuery += "&prompt=consent"
		}
		clone.URL = &u
		if note != nil {
			note(r.Context(), site)
		}
		next.ServeHTTP(w, clone)
	})
}

// fetchSiteAllowed reports whether the Sec-Fetch-Site values come from a
// request that needs no extra consent, and otherwise names the kind of
// arrival for the log.
func fetchSiteAllowed(values []string) (site string, allowed bool) {
	switch {
	case len(values) == 0:
		return "", true
	case len(values) > 1:
		return "unknown", false
	}
	switch values[0] {
	case "none", "same-origin":
		return values[0], true
	case "cross-site", "same-site":
		return values[0], false
	}
	return "unknown", false
}

// requestIsForClient reports whether any client_id value in the URL query or,
// for a form POST, in the body is clientID. It looks at every value because a
// request that repeats the parameter may be read differently here and in
// ToolHive. It restores the body for the handler. The body is read with a limit of
// maxAuthorizeFormBytes, one byte more is enough to see it is too long.
func requestIsForClient(r *http.Request, clientID string) bool {
	if slices.Contains(r.URL.Query()["client_id"], clientID) {
		return true
	}
	if r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody || !isFormContentType(r.Header.Get("Content-Type")) {
		return false
	}
	original := r.Body
	raw, err := io.ReadAll(io.LimitReader(original, maxAuthorizeFormBytes+1))
	r.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(raw), original), closer: original}
	if err != nil || len(raw) > maxAuthorizeFormBytes {
		// A body too large to read is not read for the client either way:
		// pretend it is for the connect client, so padding cannot get a
		// request past the check.
		return true
	}
	// A malformed form still yields the values before the error, as it does in
	// ToolHive.
	form, _ := url.ParseQuery(string(raw))
	return slices.Contains(form["client_id"], clientID)
}

// replayedBody is a request body that gives back the bytes already read.
type replayedBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayedBody) Close() error { return b.closer.Close() }

func isFormContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/x-www-form-urlencoded"
}
