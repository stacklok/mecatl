package providerhttp

import (
	"errors"
	"net/http"
	"time"
)

const (
	// DefaultMaxResponseBytes bounds the raw response body of one invocation
	// (64 MiB): large enough for max-length turns, small enough to bound
	// untrusted upstream traffic before commit-time payload limits run.
	DefaultMaxResponseBytes int64 = 64 << 20
	// DefaultMaxErrorResponseBytes bounds HTTP error (>= 400) response bodies
	// (1 MiB) regardless of a larger success-body limit.
	DefaultMaxErrorResponseBytes int64 = 1 << 20
	// DefaultResponseHeaderTimeout is the response-header wait installed on the
	// default transport built by [GuardHTTPClient].
	DefaultResponseHeaderTimeout = 60 * time.Second
)

// ErrRedirectRefused is returned by the CheckRedirect that [GuardHTTPClient]
// installs. Adapters match it with [errors.Is] to report a refused redirect.
var ErrRedirectRefused = errors.New("redirects are not allowed")

// GuardHTTPClient returns an HTTP client that refuses redirects unless the
// caller explicitly opted in, so credential headers are not forwarded to a
// redirect target.
//
// A nil client yields a new client with a cloned default transport and a
// [DefaultResponseHeaderTimeout]. A client with a nil CheckRedirect is
// shallow-copied with redirect refusal installed; the argument is never
// mutated. A client with a non-nil CheckRedirect is returned unchanged.
//
// An explicit CheckRedirect that allows redirects is the caller's
// responsibility: net/http strips only Authorization, Cookie, and Proxy-*
// headers across domains, so custom credential headers such as X-Api-Key can
// be forwarded to the redirect target.
func GuardHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return defaultHTTPClient()
	}
	if client.CheckRedirect != nil {
		return client
	}
	guarded := *client
	guarded.CheckRedirect = refuseRedirects
	return &guarded
}

// CapResponseBody bounds res.Body to maxBytes by replacing it with an
// [http.MaxBytesReader]; reading past the limit fails with
// [*http.MaxBytesError]. A maxBytes <= 0 selects [DefaultMaxResponseBytes].
// Responses with status >= 400 are further clamped to
// [DefaultMaxErrorResponseBytes]. A nil res or nil res.Body is left untouched.
// Call it once per response, before the body is read.
func CapResponseBody(res *http.Response, maxBytes int64) {
	if res == nil || res.Body == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	if res.StatusCode >= http.StatusBadRequest {
		maxBytes = min(maxBytes, DefaultMaxErrorResponseBytes)
	}
	res.Body = http.MaxBytesReader(nil, res.Body, maxBytes)
}

// --- File-private helpers ---

func refuseRedirects(*http.Request, []*http.Request) error {
	return ErrRedirectRefused
}

func defaultHTTPClient() *http.Client {
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	return &http.Client{
		Transport:     transport,
		CheckRedirect: refuseRedirects,
	}
}
