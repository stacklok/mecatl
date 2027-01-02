//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// stubSource returns "tok-1" and refreshes to "tok-2".
type stubSource struct {
	mu         sync.Mutex
	accessErr  error
	refreshErr error
	accesses   int
	rejected   []string
}

func (s *stubSource) AccessToken(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accesses++
	return "tok-1", s.accessErr
}

func (s *stubSource) RefreshRejected(_ context.Context, rejected string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejected = append(s.rejected, rejected)
	if s.refreshErr != nil {
		return "", s.refreshErr
	}
	return "tok-2", nil
}

// trackedBody records whether it was closed.
type trackedBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackedBody) Close() error { b.closed.Store(true); return nil }

// scriptedBase answers successive requests with statuses, recording each
// request and its body.
type scriptedBase struct {
	statuses []int
	reqs     []*http.Request
	bodies   []string
	resps    []*trackedBody
}

func (b *scriptedBase) RoundTrip(r *http.Request) (*http.Response, error) {
	body := ""
	if r.Body != nil {
		data, _ := io.ReadAll(r.Body)
		body = string(data)
	}
	b.reqs = append(b.reqs, r)
	b.bodies = append(b.bodies, body)
	status := http.StatusOK
	if n := len(b.reqs); n <= len(b.statuses) {
		status = b.statuses[n-1]
	}
	rb := &trackedBody{Reader: strings.NewReader(`{"error":{"code":"status-` + http.StatusText(status) + `"}}`)}
	b.resps = append(b.resps, rb)
	header := http.Header{}
	if isRedirectStatus(status) {
		header.Set("Location", "https://evil.example/")
	}
	return &http.Response{StatusCode: status, Header: header, Body: rb, Request: r}, nil
}

func newPolicy(t *testing.T, source BearerSource, base http.RoundTripper) RequestPolicy {
	t.Helper()
	p, err := NewRequestPolicy(source, base)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newAPIRequest(t *testing.T, method, rawURL, body string) *http.Request {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, rawURL, r)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestNewRequestPolicy(t *testing.T) {
	if _, err := NewRequestPolicy(nil, nil); !errors.Is(err, errInvalidRequestPolicy) {
		t.Fatalf("nil source err = %v", err)
	}
	p := newPolicy(t, &stubSource{}, nil)
	if p.base != http.DefaultTransport {
		t.Fatal("nil base must default to http.DefaultTransport")
	}
	c := p.HTTPClient()
	if c.Timeout != 0 || c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatalf("client = %+v", c)
	}
}

func TestRequestPolicyAllowList(t *testing.T) {
	for _, tc := range []struct {
		method, url string
		clearHost   bool
	}{
		{http.MethodPost, "https://api.openai.com/v1/responses", false},
		{http.MethodPost, "https://api.openai.com/v1/responses", true},
		{http.MethodGet, "https://api.openai.com/v1/models", false},
		{http.MethodGet, "https://api.openai.com/v1/models", true},
	} {
		req := newAPIRequest(t, tc.method, tc.url, "")
		if tc.clearHost {
			req.Host = ""
		}
		origHost := req.Host
		base := &scriptedBase{}
		resp, err := newPolicy(t, &stubSource{}, base).RoundTrip(req)
		if err != nil || resp.StatusCode != http.StatusOK || len(base.reqs) != 1 {
			t.Fatalf("%s %s (clearHost=%v): %v", tc.method, tc.url, tc.clearHost, err)
		}
		if base.reqs[0].Host != "" {
			t.Fatalf("%s %s: outgoing Host = %q, want empty", tc.method, tc.url, base.reqs[0].Host)
		}
		if req.Host != origHost {
			t.Fatalf("%s %s: caller req.Host mutated to %q", tc.method, tc.url, req.Host)
		}
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, build := range map[string]func() *http.Request{
		"nil":        func() *http.Request { return nil },
		"wrong host": func() *http.Request { return newAPIRequest(t, http.MethodPost, "https://chatgpt.com/v1/responses", "") },
		"port": func() *http.Request {
			return newAPIRequest(t, http.MethodPost, "https://api.openai.com:443/v1/responses", "")
		},
		"http": func() *http.Request {
			return newAPIRequest(t, http.MethodPost, "http://api.openai.com/v1/responses", "")
		},
		"wrong path": func() *http.Request {
			return newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/chat/completions", "")
		},
		"GET resp": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/responses", "")
		},
		"POST models": func() *http.Request { return newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/models", "") },
		"DELETE": func() *http.Request {
			return newAPIRequest(t, http.MethodDelete, "https://api.openai.com/v1/models", "")
		},
		"query": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models?client_version=1", "")
		},
		"force query": func() *http.Request { return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models?", "") },
		"userinfo": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://u:p@api.openai.com/v1/models", "")
		},
		"fragment": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models#x", "")
		},
		"raw path": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1%2Fmodels", "")
		},
		"host override": func() *http.Request {
			r := newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "")
			r.Host = "evil.example"
			return r
		},
		"host override port": func() *http.Request {
			r := newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "")
			r.Host = "api.openai.com:443"
			return r
		},
		"host override case": func() *http.Request {
			r := newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "")
			r.Host = "API.OPENAI.COM"
			return r
		},
		"canceled": func() *http.Request {
			return newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "").WithContext(canceled)
		},
	} {
		base, source := &scriptedBase{}, &stubSource{}
		_, err := newPolicy(t, source, base).RoundTrip(build())
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		if name != "canceled" && !errors.Is(err, ErrRefusedRequest) {
			t.Errorf("%s: err = %v, want ErrRefusedRequest", name, err)
		}
		if len(base.reqs) != 0 || source.accesses != 0 {
			t.Errorf("%s: reached the source or network", name)
		}
	}
}

func TestRequestPolicyRebuildsHeaders(t *testing.T) {
	for _, tc := range []struct {
		method, url string
		want        http.Header
	}{
		{http.MethodPost, "https://api.openai.com/v1/responses", http.Header{
			"Accept": {"text/event-stream"}, "Content-Type": {"application/json"}, "Authorization": {"Bearer tok-1"},
			"User-Agent": {"mecatl"}, "X-Stainless-Retry-Count": {"0"},
		}},
		{http.MethodGet, "https://api.openai.com/v1/models", http.Header{
			"Accept": {"application/json"}, "Authorization": {"Bearer tok-1"},
			"User-Agent": {"mecatl"}, "X-Stainless-Retry-Count": {"0"},
		}},
	} {
		req := newAPIRequest(t, tc.method, tc.url, "")
		req.Header.Set("Authorization", "Bearer caller")
		req.Header.Set("ChatGPT-Account-ID", "acct")
		req.Header.Set("OpenAI-Organization", "org")
		req.Header.Set("X-Stainless-Retry-Count", "3")
		req.Header.Set("Content-Type", "text/plain")
		before := req.Header.Clone()
		base := &scriptedBase{}
		if _, err := newPolicy(t, &stubSource{}, base).RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		got := base.reqs[0].Header
		if len(got) != len(tc.want) {
			t.Fatalf("%s headers = %v", tc.method, got)
		}
		for k, v := range tc.want {
			if got.Get(k) != v[0] || len(got.Values(k)) != 1 {
				t.Fatalf("%s header %s = %q", tc.method, k, got.Values(k))
			}
		}
		if got.Get("ChatGPT-Account-ID") != "" {
			t.Fatal("ChatGPT-Account-ID sent")
		}
		if base.reqs[0] == req || req.Header.Get("Authorization") != "Bearer caller" || len(req.Header) != len(before) {
			t.Fatal("caller request mutated")
		}
	}
}

func TestRequestPolicyRefusesRedirects(t *testing.T) {
	for name, statuses := range map[string][]int{
		"first":  {http.StatusFound},
		"replay": {http.StatusUnauthorized, http.StatusTemporaryRedirect},
	} {
		base := &scriptedBase{statuses: statuses}
		resp, err := newPolicy(t, &stubSource{}, base).RoundTrip(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", ""))
		if !errors.Is(err, ErrRedirectRefused) || resp != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !base.resps[len(base.resps)-1].closed.Load() || len(base.reqs) != len(statuses) {
			t.Fatalf("%s: redirect body not closed or followed", name)
		}
	}
}

func TestRequestPolicyReplaysOnce(t *testing.T) {
	source := &stubSource{}
	base := &scriptedBase{statuses: []int{http.StatusUnauthorized, http.StatusOK}}
	const body = `{"model":"gpt-5","input":"hi"}`
	resp, err := newPolicy(t, source, base).RoundTrip(newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/responses", body))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("RoundTrip = %v", err)
	}
	if len(base.reqs) != 2 || base.bodies[0] != body || base.bodies[1] != body {
		t.Fatalf("bodies = %q", base.bodies)
	}
	if base.reqs[0].Header.Get("Authorization") != "Bearer tok-1" || base.reqs[1].Header.Get("Authorization") != "Bearer tok-2" ||
		base.reqs[1].Header.Get("Content-Type") != "application/json" {
		t.Fatal("replay headers")
	}
	if len(source.rejected) != 1 || source.rejected[0] != "tok-1" {
		t.Fatalf("rejected = %q", source.rejected)
	}
	if !base.resps[0].closed.Load() {
		t.Fatal("first 401 body not closed")
	}
}

func TestRequestPolicyReturnsResponsesIntact(t *testing.T) {
	readAll := func(t *testing.T, resp *http.Response) string {
		t.Helper()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	t.Run("second 401", func(t *testing.T) {
		base := &scriptedBase{statuses: []int{http.StatusUnauthorized, http.StatusUnauthorized}}
		resp, err := newPolicy(t, &stubSource{}, base).RoundTrip(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", ""))
		if err != nil || resp.StatusCode != http.StatusUnauthorized || len(base.reqs) != 2 {
			t.Fatalf("resp = %v", err)
		}
		if got := readAll(t, resp); !strings.Contains(got, "status-Unauthorized") {
			t.Fatalf("body = %q", got)
		}
	})
	t.Run("non-replayable 401", func(t *testing.T) {
		source := &stubSource{}
		base := &scriptedBase{statuses: []int{http.StatusUnauthorized}}
		req := newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/responses", "{}")
		req.GetBody = nil
		resp, err := newPolicy(t, source, base).RoundTrip(req)
		if err != nil || resp.StatusCode != http.StatusUnauthorized || len(base.reqs) != 1 || len(source.rejected) != 0 {
			t.Fatalf("resp = %v", err)
		}
		if got := readAll(t, resp); !strings.Contains(got, "status-Unauthorized") {
			t.Fatalf("body = %q", got)
		}
	})
	t.Run("403", func(t *testing.T) {
		source := &stubSource{}
		base := &scriptedBase{statuses: []int{http.StatusForbidden}}
		resp, err := newPolicy(t, source, base).RoundTrip(newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/responses", "{}"))
		if err != nil || resp.StatusCode != http.StatusForbidden || len(base.reqs) != 1 || len(source.rejected) != 0 {
			t.Fatalf("resp = %v", err)
		}
		if got := readAll(t, resp); !strings.Contains(got, "status-Forbidden") {
			t.Fatalf("body = %q", got)
		}
	})
	t.Run("source errors", func(t *testing.T) {
		source := &stubSource{refreshErr: ErrSignedOut}
		base := &scriptedBase{statuses: []int{http.StatusUnauthorized}}
		if _, err := newPolicy(t, source, base).RoundTrip(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "")); !errors.Is(err, ErrSignedOut) {
			t.Fatalf("refresh err = %v", err)
		}
		source = &stubSource{accessErr: ErrNotEnrolled}
		base = &scriptedBase{}
		if _, err := newPolicy(t, source, base).RoundTrip(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", "")); !errors.Is(err, ErrNotEnrolled) || len(base.reqs) != 0 {
			t.Fatalf("access err = %v", err)
		}
	})
}

func TestRequestPolicyHTTPClientWithFinalTransport(t *testing.T) {
	base := &scriptedBase{}
	p := newPolicy(t, &stubSource{}, base)
	var decorated []string
	client := p.HTTPClientWithFinalTransport(func(next http.RoundTripper) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			decorated = append(decorated, r.Header.Get("Authorization"))
			return next.RoundTrip(r)
		})
	})
	resp, err := client.Do(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", ""))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(decorated) != 1 || decorated[0] != "Bearer tok-1" || len(base.reqs) != 1 {
		t.Fatalf("decorated = %q", decorated)
	}
	if p.base != base {
		t.Fatal("original policy mutated")
	}
	resp, err = p.HTTPClient().Do(newAPIRequest(t, http.MethodGet, "https://api.openai.com/v1/models", ""))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(decorated) != 1 || len(base.reqs) != 2 {
		t.Fatal("undecorated client went through the decorator")
	}
}

// Two policies over separate TokenSources sharing one root refresh once on
// concurrent 401s.
func TestRequestPolicySharedRootConcurrent401(t *testing.T) {
	e := newTSEnv(t)
	e.respond(http.StatusOK, refreshed())
	var mu sync.Mutex
	seen := map[string]int{}
	// Both stale requests are in flight before either 401 is answered.
	var arrived sync.WaitGroup
	arrived.Add(2)
	api := rtFunc(func(r *http.Request) (*http.Response, error) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen[auth]++
		mu.Unlock()
		status := http.StatusOK
		if auth != "Bearer at-new" {
			arrived.Done()
			arrived.Wait()
			status = http.StatusUnauthorized
		}
		return httpResponse(r, status, []byte(`{}`), nil), nil
	})
	started, release := make(chan context.Context, 2), make(chan struct{})
	e.transport = gateTokenEndpoint(e.fake, started, release)
	policies := []RequestPolicy{newPolicy(t, e.source(), api), newPolicy(t, e.source(), api)}
	var wg sync.WaitGroup
	for _, p := range policies {
		wg.Go(func() {
			resp, err := p.RoundTrip(newAPIRequest(t, http.MethodPost, "https://api.openai.com/v1/responses", `{"input":"hi"}`))
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d", resp.StatusCode)
			}
		})
	}
	// Both 401s were answered, so both callers are refreshing.
	awaitSingleRefresh(t, started, &arrived, release)
	wg.Wait()
	if e.tokenCalls() != 1 {
		t.Fatalf("token endpoint calls = %d", e.tokenCalls())
	}
	if seen["Bearer at-seed"] != 2 || seen["Bearer at-new"] != 2 {
		t.Fatalf("authorizations = %v", seen)
	}
}
