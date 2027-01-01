package chatgpt

import (
	"context"
	"errors"
	"io"
	"net/http"
)

// UserAgent identifies mecatl honestly on OpenAI API requests.
const UserAgent = "mecatl"

// BearerSource supplies SIWC access tokens to RequestPolicy.
type BearerSource interface {
	// AccessToken returns a current access token.
	AccessToken(ctx context.Context) (string, error)
	// RefreshRejected returns a replacement for a token the API rejected.
	RefreshRejected(ctx context.Context, rejectedToken string) (string, error)
}

// RequestPolicy is the final HTTP transport for SIWC inference and model
// listing. It permits only POST /v1/responses and GET /v1/models on
// api.openai.com, rebuilds headers from owned constants, refuses redirects,
// and replays a replayable request once after a 401 with a refreshed token.
// Every other response, including a second 401 or a 403, is returned intact
// for the provider to classify.
type RequestPolicy struct {
	source BearerSource
	base   http.RoundTripper
}

// NewRequestPolicy returns a policy over source. base is the network
// transport; nil uses http.DefaultTransport.
func NewRequestPolicy(source BearerSource, base http.RoundTripper) (RequestPolicy, error) {
	if source == nil {
		return RequestPolicy{}, errInvalidRequestPolicy
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return RequestPolicy{source: source, base: base}, nil
}

// HTTPClient returns an inference client over this policy. It never follows
// a redirect and has no blanket timeout because responses stream.
func (p RequestPolicy) HTTPClient() *http.Client {
	return &http.Client{
		Transport: p,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// HTTPClientWithFinalTransport returns an inference client whose network
// transport is decorated after the policy rebuilds its headers. p itself is
// unchanged.
func (p RequestPolicy) HTTPClientWithFinalTransport(decorate func(http.RoundTripper) http.RoundTripper) *http.Client {
	if decorate != nil {
		p.base = decorate(p.base)
	}
	return p.HTTPClient()
}

// RoundTrip authorizes a clone of req; the caller's request is never mutated.
func (p RequestPolicy) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errRefusedRequest
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if !allowedRequest(req) {
		return nil, errRefusedRequest
	}
	token, err := p.source.AccessToken(req.Context())
	if err != nil {
		return nil, err
	}
	resp, err := p.send(req, token, false)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	refreshed, err := p.source.RefreshRejected(req.Context(), token)
	if err != nil {
		return nil, err
	}
	return p.send(req, refreshed, true)
}

// --- File-private state and helpers ---

var (
	errInvalidRequestPolicy = errors.New("chatgpt: invalid request policy")
	errRefusedRequest       = errors.New("chatgpt: refused endpoint override")
	errRedirectRefused      = errors.New("chatgpt: redirect refused")
	errEmptyResponse        = errors.New("chatgpt: empty transport response")
)

// send performs one attempt with rebuilt headers, refusing redirects.
func (p RequestPolicy) send(req *http.Request, token string, replay bool) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = ""
	if replay && req.Body != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = body
	}
	// Rebuild the complete header set from owned constants so no caller or
	// SDK header (including ChatGPT-Account-ID) reaches the network.
	header := make(http.Header)
	if req.Method == http.MethodPost {
		header.Set("Accept", "text/event-stream")
		header.Set("Content-Type", "application/json")
	} else {
		header.Set("Accept", "application/json")
	}
	header.Set("Authorization", "Bearer "+token)
	header.Set("User-Agent", UserAgent)
	header.Set("X-Stainless-Retry-Count", "0")
	clone.Header = header

	resp, err := p.base.RoundTrip(clone)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	if resp == nil {
		return nil, errEmptyResponse
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, errRedirectRefused
	}
	return resp, nil
}

// allowedRequest enforces RequestPolicy's endpoint allowlist, with no query,
// userinfo, fragment, or host override.
func allowedRequest(req *http.Request) bool {
	u := req.URL
	if u == nil || (req.Host != "" && req.Host != u.Host) || u.Scheme != "https" || u.Host != "api.openai.com" || u.User != nil ||
		u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" || u.Opaque != "" {
		return false
	}
	return (req.Method == http.MethodPost && u.Path == "/v1/responses") ||
		(req.Method == http.MethodGet && u.Path == "/v1/models")
}
