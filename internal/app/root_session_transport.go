package app

import (
	"net/http"

	openaioption "github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/port"
)

// withRootSessionCorrelation clones client and installs the final inference
// transport policy without changing the caller's shared client.
func withRootSessionCorrelation(client *http.Client) *http.Client {
	clone := &http.Client{}
	if client != nil {
		*clone = *client
	}
	base := clone.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = withRootSessionCorrelationTransport(base)
	return clone
}

func withRootSessionCorrelationTransport(base http.RoundTripper) http.RoundTripper {
	return sessionCorrelationRoundTripper{base: base}
}

// rootSessionCorrelationMiddleware stamps X-Mecatl-Root-Session-ID at the
// openai-go SDK middleware layer, which runs outside v4's directLoopbackTransport
// so loopback HTTP endpoints (such as ToolHive proxy mode) keep root-session
// correlation even when custom http.Client transports are bypassed.
func rootSessionCorrelationMiddleware() openaioption.Middleware {
	return func(req *http.Request, next openaioption.MiddlewareNext) (*http.Response, error) {
		out := req.Clone(req.Context())
		if out.Header == nil {
			out.Header = make(http.Header)
		}
		out.Header.Del(sessionaffinity.RootHeaderName)
		if id, ok := port.RootSessionIDFromContext(req.Context()); ok && sessionaffinity.ValidValue(string(id)) {
			out.Header.Set(sessionaffinity.RootHeaderName, string(id))
		}
		return next(out)
	}
}

// withSessionCorrelationTransport runs inside a subscription request policy
// (openai-codex, chatgpt), after its trusted header reconstruction. It derives
// both correlation fields from trusted context without broadening the policy's
// incoming allowlist.
func withSessionCorrelationTransport(base http.RoundTripper) http.RoundTripper {
	return sessionCorrelationRoundTripper{base: base, includeActive: true}
}

type sessionCorrelationRoundTripper struct {
	base          http.RoundTripper
	includeActive bool
}

func (t sessionCorrelationRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	if out.Header == nil {
		out.Header = make(http.Header)
	}
	out.Header.Del(sessionaffinity.RootHeaderName)
	if id, ok := port.RootSessionIDFromContext(req.Context()); ok && sessionaffinity.ValidValue(string(id)) {
		out.Header.Set(sessionaffinity.RootHeaderName, string(id))
	}
	if t.includeActive {
		out.Header.Del(sessionaffinity.HeaderName)
		if id, ok := port.SessionIDFromContext(req.Context()); ok && sessionaffinity.ValidValue(string(id)) {
			out.Header.Set(sessionaffinity.HeaderName, string(id))
		}
	}
	return t.base.RoundTrip(out)
}
