package anthropic

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/stacklok/mecatl/kernel/adapter/history/mem"
	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelexec"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/value"
)

const testAPIKey = "sk-ant-sentinel-never-leak-4b1d"

// completedSSE is a minimal successful turn.
var completedSSE = msgStart("msg_ok", `{"input_tokens":1}`) + textBlock(0, "ok") + endTurn()

// serveFixed answers every request with status, headers, and body, counting hits.
func serveFixed(t *testing.T, status int, header http.Header, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		for k, vs := range header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	return srv, hits
}

func mustNew(t *testing.T, opts ...Option) *Invoker {
	t.Helper()
	inv, err := New(opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return inv
}

func newTestInvoker(t *testing.T, srv *httptest.Server, opts ...Option) *Invoker {
	t.Helper()
	return mustNew(t, append([]Option{WithAPIKey(testAPIKey), WithBaseURL(srv.URL), WithHTTPClient(srv.Client())}, opts...)...)
}

func invokeOK(ctx context.Context, t *testing.T, inv *Invoker) modelexec.Outcome {
	t.Helper()
	out, err := inv.Invoke(ctx, buildTestRequest(t, requestFixtureConfig{model: testModel}), nil)
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	return out
}

func assertNoLeak(t *testing.T, out modelexec.Outcome, secrets ...string) {
	t.Helper()
	blob, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, s := range append(secrets, testAPIKey) {
		if strings.Contains(string(blob), s) {
			t.Errorf("Outcome leaks %q: %s", s, blob)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestInvokerTransportIsolation is nonparallel (t.Setenv, global propagator):
// ambient ANTHROPIC_* / OTEL_* state and caller request options never displace
// the enforced endpoint, credential, client, retry, or OTel settings.
func TestInvokerTransportIsolation(t *testing.T) {
	var poisonHits atomic.Int32
	poison := newTestServer(t, func(http.ResponseWriter, *http.Request) { poisonHits.Add(1) })
	t.Setenv("ANTHROPIC_API_KEY", "sk-poisoned-env-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "poisoned-auth-token")
	t.Setenv("ANTHROPIC_BASE_URL", poison.URL)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Poisoned: yes")
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", poison.URL)
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_PROPAGATORS", "tracecontext,baggage")

	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, Remote: true,
	}))

	var callerClientHits atomic.Int32
	callerClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		callerClientHits.Add(1)
		return nil, errors.New("caller client used")
	})}
	callerOpts := WithRequestOption(
		option.WithBaseURL(poison.URL),
		option.WithHeader("X-Api-Key", "caller-key"),
		option.WithMaxRetries(5),
		option.WithHTTPClient(callerClient),
		option.WithOpenTelemetryTraces(true),
		option.WithOpenTelemetryPropagation(true),
	)

	t.Run("headers", func(t *testing.T) {
		var mu sync.Mutex
		var got http.Header
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = r.Header.Clone()
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedSSE)
		})
		out := invokeOK(ctx, t, newTestInvoker(t, srv, callerOpts))
		if out.Response == nil {
			t.Fatalf("Outcome = %+v", out)
		}
		mu.Lock()
		defer mu.Unlock()
		if v := got.Values("X-Api-Key"); len(v) != 1 || v[0] != testAPIKey {
			t.Errorf("X-Api-Key = %q, want the explicit key", v)
		}
		if v := got.Values("anthropic-version"); len(v) != 1 || v[0] != "2023-06-01" {
			t.Errorf("anthropic-version = %q", v)
		}
		for _, h := range []string{"Authorization", "X-Poisoned", "traceparent", "tracestate", "baggage"} {
			if v := got.Get(h); v != "" {
				t.Errorf("%s = %q, want absent", h, v)
			}
		}
	})

	for _, status := range []int{529, 500, 429} {
		t.Run(fmt.Sprintf("no_sdk_retries_%d", status), func(t *testing.T) {
			srv, hits := serveFixed(t, status, http.Header{"Content-Type": {"application/json"}, "Retry-After": {"0"}, "X-Should-Retry": {"true"}},
				`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
			out := invokeOK(context.Background(), t, newTestInvoker(t, srv, callerOpts))
			if out.Failure == nil || hits.Load() != 1 {
				t.Fatalf("hits = %d, Outcome = %+v; want one attempt and a Failure", hits.Load(), out)
			}
		})
	}

	if poisonHits.Load() != 0 || callerClientHits.Load() != 0 {
		t.Errorf("poison hits = %d, caller client hits = %d, want 0", poisonHits.Load(), callerClientHits.Load())
	}
}

func TestInvokerHTTPErrorClassification(t *testing.T) {
	const canary = "CANARY-upstream-prose-7731"
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	errBody := func(typ, msg string) string {
		return `{"type":"error","error":{"type":"` + typ + `","message":"` + msg + ` ` + canary + `"},"request_id":"req_body_ignored"}`
	}
	cases := []struct {
		name        string
		status      int
		body        string
		retryAfter  []string
		class       session.InvocationFailureClass
		disposition modelexec.RetryDisposition
		unhealthy   bool
		wantAfter   time.Duration
		explanation string
	}{
		{"400_prefix_mismatch", 400, errBody("invalid_request_error", "messages.1.content.0: The block is bound to a different conversation."), nil,
			session.InvocationFailureInvalidRequest, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages thinking block prefix mismatch"},
		{"400_context_overflow", 400, errBody("invalid_request_error", "prompt is too long: 250000 tokens > 200000 maximum"), nil,
			session.InvocationFailureContextOverflow, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 400 (type: invalid_request_error)"},
		{"413_context_window", 413, errBody("request_too_large", "Input exceeds the context window"), nil,
			session.InvocationFailureContextOverflow, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 413 (type: request_too_large)"},
		{"400_invalid_request", 400, errBody("invalid_request_error", "bad field"), nil,
			session.InvocationFailureInvalidRequest, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 400 (type: invalid_request_error)"},
		{"401", 401, errBody("authentication_error", "invalid x-api-key"), nil,
			session.InvocationFailureAuth, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 401 (type: authentication_error)"},
		{"401_non_json", 401, "<html>" + canary + "</html>", nil,
			session.InvocationFailureAuth, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 401"},
		{"402", 402, errBody("billing_error", "credit balance too low"), nil,
			session.InvocationFailureQuota, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 402 (type: billing_error)"},
		{"402_non_json", 402, "payment required " + canary, nil,
			session.InvocationFailureQuota, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 402"},
		{"403", 403, errBody("permission_error", "no access"), nil,
			session.InvocationFailureAuth, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 403 (type: permission_error)"},
		{"403_non_json", 403, "forbidden " + canary, nil,
			session.InvocationFailureAuth, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 403"},
		{"404", 404, errBody("not_found_error", "model: nope"), nil,
			session.InvocationFailureNotFound, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 404 (type: not_found_error)"},
		{"404_non_json", 404, "not found " + canary, nil,
			session.InvocationFailureNotFound, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 404"},
		{"408_non_json", 408, "<html>" + canary + "</html>", nil,
			session.InvocationFailureTimeout, modelexec.RetryDispositionRetryable, true, 0, "anthropic-messages HTTP 408"},
		{"413_request_too_large", 413, errBody("request_too_large", "Request exceeds the maximum allowed number of bytes"), nil,
			session.InvocationFailureInvalidRequest, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 413 (type: request_too_large)"},
		{"418_unknown_type", 418, errBody("teapot_error", "short and stout"), nil,
			session.InvocationFailureInvalidRequest, modelexec.RetryDispositionPermanent, false, 0, "anthropic-messages HTTP 418"},
		{"429_delta_seconds", 429, errBody("rate_limit_error", "slow down"), []string{"7"},
			session.InvocationFailureRateLimit, modelexec.RetryDispositionRetryable, true, 7 * time.Second, "anthropic-messages HTTP 429 (type: rate_limit_error)"},
		{"429_non_json", 429, "<html>rate limited " + canary + "</html>", []string{"5"},
			session.InvocationFailureRateLimit, modelexec.RetryDispositionRetryable, true, 5 * time.Second, "anthropic-messages HTTP 429"},
		{"429_http_date", 429, errBody("rate_limit_error", "slow down"), []string{now.Add(30 * time.Second).Format(http.TimeFormat)},
			session.InvocationFailureRateLimit, modelexec.RetryDispositionRetryable, true, 30 * time.Second, "anthropic-messages HTTP 429 (type: rate_limit_error)"},
		{"429_multiple_retry_after_ignored", 429, errBody("rate_limit_error", "slow down"), []string{"3", "4"},
			session.InvocationFailureRateLimit, modelexec.RetryDispositionRetryable, true, 0, ""},
		{"500", 500, errBody("api_error", "internal"), nil,
			session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, true, 0, "anthropic-messages HTTP 500 (type: api_error)"},
		{"502_non_json", 502, "Bad Gateway " + canary, nil,
			session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, true, 0, "anthropic-messages HTTP 502"},
		{"503", 503, errBody("overloaded_error", "unavailable"), nil,
			session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, true, 0, "anthropic-messages HTTP 503 (type: overloaded_error)"},
		{"504", 504, "gateway timeout " + canary, nil,
			session.InvocationFailureTimeout, modelexec.RetryDispositionRetryable, true, 0, "anthropic-messages HTTP 504"},
		{"529_overloaded", 529, errBody("overloaded_error", "Overloaded"), []string{"2"},
			session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, true, 2 * time.Second, "anthropic-messages HTTP 529 (type: overloaded_error)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"Content-Type": {"application/json"}, "Request-Id": {"req_011Corr"}}
			for _, v := range tc.retryAfter {
				header.Add("Retry-After", v)
			}
			srv, hits := serveFixed(t, tc.status, header, tc.body)
			out := invokeOK(context.Background(), t, newTestInvoker(t, srv, WithClock(func() time.Time { return now })))
			assertFailure(t, out, tc.class, tc.disposition, tc.explanation)
			want := modelexec.FailureMetadata{
				RetryDisposition:  tc.disposition,
				ProviderUnhealthy: tc.unhealthy,
				RetryAfter:        tc.wantAfter,
				HTTPStatus:        tc.status,
			}
			if out.FailureMetadata == nil || *out.FailureMetadata != want {
				t.Errorf("FailureMetadata = %+v, want %+v", out.FailureMetadata, want)
			}
			if hits.Load() != 1 {
				t.Errorf("hits = %d, want 1", hits.Load())
			}
			assertCorrelation(t, out.Failure.Evidence, "req_011Corr")
			if out.Usage != nil {
				t.Errorf("Usage = %+v, want nil before message_start", out.Usage)
			}
			assertNoLeak(t, out, canary, "teapot", "req_body_ignored")
		})
	}
}

func TestInvokerMidStreamErrorEvents(t *testing.T) {
	t.Run("structured_json", func(t *testing.T) {
		srv, _ := serveFixed(t, 200, http.Header{"Request-Id": {"req_mid"}}, loadFixture(t, "midstream_error.sse"))
		var deltas []string
		out, err := newTestInvoker(t, srv).Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: testModel}), func(p modelexec.Progress) {
			if p.ContentDelta != nil {
				deltas = append(deltas, p.ContentDelta.Text)
			}
		})
		if err != nil {
			t.Fatalf("Invoke err = %v", err)
		}
		assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, "anthropic-messages stream error (type: overloaded_error)")
		if want := (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}); *out.FailureMetadata != want {
			t.Errorf("FailureMetadata = %+v, want %+v (HTTPStatus 0 for a mid-stream event)", *out.FailureMetadata, want)
		}
		assertCorrelation(t, out.Failure.Evidence, "req_mid")
		c := singleBucket(t, out.Usage).Counters
		assertCounter(t, "Input", c.Input, n(23))
		assertCounter(t, "CacheRead", c.CacheRead, n(3))
		assertCounter(t, "Output", c.Output, n(2))
		if strings.Join(deltas, "") != "partial" {
			t.Errorf("deltas = %q", deltas)
		}
		assertNoLeak(t, out, "SECRET")
	})
	t.Run("structured_falls_back_to_message_id", func(t *testing.T) {
		srv, _ := serveFixed(t, 200, nil, loadFixture(t, "midstream_error.sse"))
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv))
		assertCorrelation(t, out.Failure.Evidence, "msg_01MidError")
	})
	t.Run("unparseable_raw_text", func(t *testing.T) {
		body := msgStart("msg_raw", `{"input_tokens":5}`) + "event: error\ndata: upstream exploded SECRET-RAW-BODY " + testAPIKey + "\n\n"
		srv, _ := serveFixed(t, 200, nil, body)
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv))
		assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages stream error")
		if *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}) {
			t.Errorf("FailureMetadata = %+v", *out.FailureMetadata)
		}
		assertCorrelation(t, out.Failure.Evidence, "msg_raw")
		assertCounter(t, "Input", singleBucket(t, out.Usage).Counters.Input, n(5))
		assertNoLeak(t, out, "SECRET", "exploded")
	})
	t.Run("unknown_type_json", func(t *testing.T) {
		body := msgStart("msg_unk", `{}`) + frame("error", `{"type":"error","error":{"type":"weird_SECRET","message":"x"}}`)
		srv, _ := serveFixed(t, 200, nil, body)
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv))
		assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages stream error")
		assertNoLeak(t, out, "SECRET")
	})
	t.Run("context_overflow", func(t *testing.T) {
		body := msgStart("msg_ovf", `{}`) + frame("error", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`)
		srv, _ := serveFixed(t, 200, nil, body)
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv))
		assertFailure(t, out, session.InvocationFailureContextOverflow, modelexec.RetryDispositionPermanent, "anthropic-messages stream error (type: invalid_request_error)")
	})
}

func TestClassifyStreamErrorFallbacks(t *testing.T) {
	const secret = "SECRET-https://example.com/?token=leak"
	cases := []struct {
		name        string
		err         error
		class       session.InvocationFailureClass
		meta        modelexec.FailureMetadata
		explanation string
	}{
		{"plain_stream_error", fmt.Errorf("received error while streaming: %s", secret), session.InvocationFailureUpstream,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}, "anthropic-messages stream error"},
		{"max_bytes", fmt.Errorf("read: %w", &http.MaxBytesError{Limit: 1}), session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}, "anthropic-messages response exceeded byte limit"},
		{"redirect", &url.Error{Op: "Post", URL: secret, Err: providerhttp.ErrRedirectRefused}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}, "anthropic-messages redirect refused"},
		{"unexpected_eof", &url.Error{Op: "Post", URL: secret, Err: io.ErrUnexpectedEOF}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureUnexpectedEOF}, "anthropic-messages stream transport error"},
		{"dial", &net.OpError{Op: "dial", Err: errors.New(secret)}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnect}, "anthropic-messages stream transport error"},
		{"dial_timeout", &net.OpError{Op: "dial", Err: fakeTimeoutNetError(secret)}, session.InvocationFailureTimeout,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}, "anthropic-messages request timed out"},
		{"deadline", fmt.Errorf("%s: %w", secret, context.DeadlineExceeded), session.InvocationFailureTimeout,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}, "anthropic-messages request timed out"},
		{"json_syntax", fmt.Errorf("decode: %w", &json.SyntaxError{}), session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureDecode}, "anthropic-messages stream JSON decode failed"},
		{"json_type", fmt.Errorf("decode: %w", &json.UnmarshalTypeError{Value: secret}), session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown, TransportKind: modelexec.TransportFailureDecode}, "anthropic-messages stream JSON decode failed"},
		{"local_tls", x509.HostnameError{Certificate: &x509.Certificate{}, Host: secret}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, TransportKind: modelexec.TransportFailureTLS}, "anthropic-messages TLS trust or hostname verification failed"},
		{"wrapped_local_tls", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{Cert: &x509.Certificate{}}}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, TransportKind: modelexec.TransportFailureTLS}, "anthropic-messages TLS trust or hostname verification failed"},
		{"edge_tls_record_header", tls.RecordHeaderError{Msg: secret}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureTLS}, "anthropic-messages stream transport error"},
		{"dns", &net.DNSError{Err: "no such host", Name: secret}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureDNS}, "anthropic-messages stream transport error"},
		{"conn_reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnectionReset}, "anthropic-messages stream transport error"},
		{"generic_net_err", fakeNetError(secret), session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}, "anthropic-messages stream transport error"},
		{"unknown", errors.New(secret), session.InvocationFailureTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}, "anthropic-messages stream transport error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fail, meta := classifyStreamError(tc.err, "msg_corr", time.Now)
			out := modelexec.Outcome{Failure: fail, FailureMetadata: meta}
			assertFailure(t, out, tc.class, tc.meta.RetryDisposition, tc.explanation)
			if *meta != tc.meta {
				t.Errorf("FailureMetadata = %+v, want %+v", *meta, tc.meta)
			}
			assertCorrelation(t, fail.Evidence, "msg_corr")
			assertNoLeak(t, out, "SECRET", "token=leak")
		})
	}
}

type fakeNetError string

func (e fakeNetError) Error() string { return string(e) }
func (fakeNetError) Timeout() bool   { return false }
func (fakeNetError) Temporary() bool { return false }

type fakeTimeoutNetError string

func (e fakeTimeoutNetError) Error() string { return string(e) }
func (fakeTimeoutNetError) Timeout() bool   { return true }
func (fakeTimeoutNetError) Temporary() bool { return false }

func TestInvokerMidStreamCancellation(t *testing.T) {
	started := make(chan struct{})
	released := make(chan struct{})
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, msgStart("msg_cancel", `{"input_tokens":3}`)+blockStart(0, `{"type":"text","text":""}`)+blockDelta(0, textDelta("hello")))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(released)
	})
	inv := newTestInvoker(t, srv)
	req := buildTestRequest(t, requestFixtureConfig{model: testModel})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var out modelexec.Outcome
	var err error
	go func() {
		defer close(done)
		out, err = inv.Invoke(ctx, req, nil)
	}()
	<-started
	cancel()
	<-done
	<-released

	if err != context.Canceled {
		t.Fatalf("err = %v (%T), want exact context.Canceled", err, err)
	}
	if out.Response != nil || out.Failure != nil || out.FailureMetadata != nil || out.Usage != nil {
		t.Fatalf("Outcome = %+v, want zero on cancellation", out)
	}
}

func TestInvokerTruncatedEOF(t *testing.T) {
	srv, _ := serveFixed(t, 200, nil, loadFixture(t, "truncated_eof.sse"))
	out := invokeOK(context.Background(), t, newTestInvoker(t, srv))
	assertFailure(t, out, session.InvocationFailureTransport, modelexec.RetryDispositionRetryable, "anthropic-messages stream ended without message_stop")
	want := modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		TransportKind:     modelexec.TransportFailureUnexpectedEOF,
	}
	if *out.FailureMetadata != want {
		t.Errorf("FailureMetadata = %+v, want %+v", *out.FailureMetadata, want)
	}
	assertCorrelation(t, out.Failure.Evidence, "msg_01Eof")
	assertCounter(t, "Input", singleBucket(t, out.Usage).Counters.Input, n(9))
}

func TestInvokerResponseByteLimit(t *testing.T) {
	permanent := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"sse_stream":      {200, loadFixture(t, "full_turn.sse")},
		"keepalive_flood": {200, strings.Repeat(": OPENROUTER PROCESSING\n\n", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := serveFixed(t, tc.status, nil, tc.body)
			out := invokeOK(context.Background(), t, newTestInvoker(t, srv, WithMaxResponseBytes(256)))
			assertFailure(t, out, session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, "anthropic-messages response exceeded byte limit")
			if *out.FailureMetadata != permanent {
				t.Errorf("FailureMetadata = %+v, want %+v", *out.FailureMetadata, permanent)
			}
		})
	}
	// The SDK classifies an error status by its (capped) truncated body
	// rather than failing the read, so the status still decides the class.
	t.Run("error_body_truncated_keeps_status", func(t *testing.T) {
		srv, _ := serveFixed(t, 500, http.Header{"Content-Type": {"application/json"}},
			`{"type":"error","error":{"type":"api_error","message":"`+strings.Repeat("x", 1024)+`"}}`)
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv, WithMaxResponseBytes(256)))
		assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionRetryable, "anthropic-messages HTTP 500")
	})
	t.Run("error_body_1mib_cap_under_default_limit", func(t *testing.T) {
		const totalBytes = 4 << 20
		var readBytes atomic.Int64
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				prefix := `{"type":"error","error":{"type":"invalid_request_error","message":"`
				body := &countingReader{
					r: io.MultiReader(
						strings.NewReader(prefix),
						io.LimitReader(repeatReader('x'), totalBytes-int64(len(prefix))),
					),
					n: &readBytes,
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(body),
				}, nil
			}),
		}
		inv := mustNew(t, WithAPIKey(testAPIKey), WithBaseURL("https://api.anthropic.com"), WithHTTPClient(client))
		out := invokeOK(context.Background(), t, inv)
		assertFailure(t, out, session.InvocationFailureInvalidRequest, modelexec.RetryDispositionPermanent, "anthropic-messages HTTP 400")
		if got := readBytes.Load(); got > providerhttp.DefaultMaxErrorResponseBytes+64 {
			t.Errorf("read %d bytes from 4 MiB HTTP 400 body, want <= ~%d (1 MiB cap)", got, providerhttp.DefaultMaxErrorResponseBytes)
		}
	})
	t.Run("under_limit_succeeds", func(t *testing.T) {
		srv, _ := serveFixed(t, 200, nil, completedSSE)
		out := invokeOK(context.Background(), t, newTestInvoker(t, srv, WithMaxResponseBytes(int64(len(completedSSE)))))
		if out.Response == nil {
			t.Fatalf("Outcome = %+v", out)
		}
	})
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

type repeatReader byte

func (b repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestInvokerRedirectPolicy(t *testing.T) {
	newPair := func(t *testing.T) (target, redirector *httptest.Server, targetHits *atomic.Int32, targetKey *atomic.Value) {
		t.Helper()
		targetHits = new(atomic.Int32)
		targetKey = new(atomic.Value)
		target = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			targetKey.Store(r.Header.Get("X-Api-Key"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedSSE)
		})
		redirector = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/messages", http.StatusTemporaryRedirect)
		})
		return target, redirector, targetHits, targetKey
	}

	t.Run("default_client_refuses", func(t *testing.T) {
		target, redirector, targetHits, targetKey := newPair(t)
		out := invokeOK(context.Background(), t, mustNew(t, WithAPIKey(testAPIKey), WithBaseURL(redirector.URL)))
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target hit %d times (X-Api-Key %v), want 0", targetHits.Load(), targetKey.Load())
		}
		assertFailure(t, out, session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, "anthropic-messages redirect refused")
		assertNoLeak(t, out, redirector.URL, target.URL)
		// The default client keeps idle connections; release them for goleak.
		http.DefaultClient.CloseIdleConnections()
	})

	t.Run("custom_client_nil_check_redirect_refuses_without_mutating", func(t *testing.T) {
		target, redirector, targetHits, targetKey := newPair(t)
		custom := &http.Client{Transport: redirector.Client().Transport}
		out := invokeOK(context.Background(), t, mustNew(t, WithAPIKey(testAPIKey), WithBaseURL(redirector.URL), WithHTTPClient(custom)))
		if custom.CheckRedirect != nil {
			t.Fatal("New mutated caller's *http.Client CheckRedirect")
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target hit %d times (X-Api-Key %v), want 0", targetHits.Load(), targetKey.Load())
		}
		assertFailure(t, out, session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, "anthropic-messages redirect refused")
		assertNoLeak(t, out, redirector.URL, target.URL)
	})

	t.Run("custom_client_explicit_check_redirect_preserved", func(t *testing.T) {
		_, redirector, targetHits, _ := newPair(t)
		var checkCalled atomic.Bool
		custom := &http.Client{
			Transport: redirector.Client().Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				checkCalled.Store(true)
				return nil
			},
		}
		out := invokeOK(context.Background(), t, mustNew(t, WithAPIKey(testAPIKey), WithBaseURL(redirector.URL), WithHTTPClient(custom)))
		if !checkCalled.Load() || targetHits.Load() != 1 || out.Response == nil {
			t.Fatalf("checkCalled=%v targetHits=%d Outcome=%+v; want explicit CheckRedirect honored", checkCalled.Load(), targetHits.Load(), out)
		}
	})
}

func testRequestID(t *testing.T, sessionULID string) session.ModelRequestID {
	t.Helper()
	sid, err := sessionid.ParseSessionID(sessionULID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	runID, err := session.NewRunID(sid, 1)
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	reqID, err := session.NewModelRequestID(runID, 1)
	if err != nil {
		t.Fatalf("NewModelRequestID: %v", err)
	}
	return reqID
}

func TestInvokerSessionIDHeader(t *testing.T) {
	reqID := testRequestID(t, "SES1111111111111111111111")
	var mu sync.Mutex
	var got []http.Header
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedSSE)
	})
	invoke := func(t *testing.T, ctx context.Context, inv *Invoker) http.Header {
		t.Helper()
		if out := invokeOK(ctx, t, inv); out.Response == nil {
			t.Fatalf("Outcome = %+v", out)
		}
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}

	t.Run("stamped_from_request_id", func(t *testing.T) {
		h := invoke(t, modelexec.WithRequestID(context.Background(), reqID), newTestInvoker(t, srv))
		if v := h.Values(providerhttp.SessionHeaderName); len(v) != 1 || v[0] != reqID.RunID().SessionID().String() {
			t.Fatalf("%s = %v", providerhttp.SessionHeaderName, v)
		}
	})
	t.Run("absent_without_request_id", func(t *testing.T) {
		if v := invoke(t, context.Background(), newTestInvoker(t, srv)).Values(providerhttp.SessionHeaderName); len(v) != 0 {
			t.Fatalf("%s = %v, want absent", providerhttp.SessionHeaderName, v)
		}
	})
	t.Run("overrides_static_header_across_calls", func(t *testing.T) {
		inv := newTestInvoker(t, srv, WithRequestOption(option.WithHeader(providerhttp.SessionHeaderName, "static-forged")))
		other := testRequestID(t, "SES2222222222222222222222")
		for _, id := range []session.ModelRequestID{reqID, other, reqID} {
			h := invoke(t, modelexec.WithRequestID(context.Background(), id), inv)
			if v := h.Values(providerhttp.SessionHeaderName); len(v) != 1 || v[0] != id.RunID().SessionID().String() {
				t.Fatalf("%s = %v, want [%s]", providerhttp.SessionHeaderName, v, id.RunID().SessionID())
			}
		}
		if v := invoke(t, context.Background(), inv).Get(providerhttp.SessionHeaderName); v != "static-forged" {
			t.Fatalf("static header = %q, want static-forged", v)
		}
	})
	t.Run("combined_with_prefix_mismatch_options", func(t *testing.T) {
		req := buildTestRequest(t, requestFixtureConfig{model: testModel, settings: modelOptionsSettings(t, ModelOptions{ThinkingMode: ThinkingModeAdaptive}, nil, nil)})
		inv := newTestInvoker(t, srv, WithThinkingPrefixMismatch(ThinkingPrefixMismatchDropBlock))
		if _, err := inv.Invoke(modelexec.WithRequestID(context.Background(), reqID), req, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		h := got[len(got)-1]
		mu.Unlock()
		if h.Get(providerhttp.SessionHeaderName) == "" || h.Get("anthropic-beta") != "thinking-binding-controls-2026-08-01" {
			t.Fatalf("headers = %v", h)
		}
	})
}

// testBindingView commits binding into a fresh Session and returns its view.
func testBindingView(t *testing.T, binding session.ModelBinding) session.ModelBindingView {
	t.Helper()
	pol := runtimetest.DefaultPolicies()
	h, err := history.New(mem.NewUnfenced(), pol.History)
	if err != nil {
		t.Fatalf("history.New: %v", err)
	}
	sid := sessionid.NewSessionID()
	s, err := session.New(h, sid, session.Config{Policy: pol.Session, InstanceID: 1})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	b, err := s.BeginCommit()
	if err != nil {
		t.Fatalf("BeginCommit: %v", err)
	}
	defer b.Discard()
	if err := b.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := b.ReplaceModelBinding(sid, binding); err != nil {
		t.Fatalf("ReplaceModelBinding: %v", err)
	}
	if _, err := s.SubmitCommit(context.Background(), b); err != nil {
		t.Fatalf("SubmitCommit: %v", err)
	}
	view, ok := s.Snapshot().ModelBinding()
	if !ok {
		t.Fatal("snapshot has no ModelBinding")
	}
	return view
}

func TestInvokerNormalizeBindingDelegates(t *testing.T) {
	in := session.ModelBinding{Route: "r", APIFlavor: APIFlavor, Model: "m", Settings: session.ModelSettings{
		MaxOutputTokens: new(int64(256)),
		Options:         value.Map{"thinking_mode": value.String("")},
	}}
	want, wantErr := NormalizeModelBinding(in)
	got, err := mustNew(t).NormalizeBinding(in)
	if wantErr != nil || err != nil || !reflect.DeepEqual(got, want) || got.Settings.Options != nil {
		t.Fatalf("NormalizeBinding = %+v, %v; want %+v, %v", got, err, want, wantErr)
	}
	in.APIFlavor = "openai-responses"
	if _, err := mustNew(t).NormalizeBinding(in); err == nil {
		t.Fatal("NormalizeBinding accepted a foreign APIFlavor")
	}
}

func TestInvokerReplayParameters(t *testing.T) {
	const route, model = "route-a", "claude-model-a"
	target := testBindingView(t, session.ModelBinding{Route: route, APIFlavor: APIFlavor, Model: model,
		Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}})
	sel := func(adapter, srcRoute, srcModel, kind string, version int64) modelrequestformat.PrivateReplaySelector {
		return modelrequestformat.PrivateReplaySelector{
			SourceRoute: srcRoute, SourceAPIFlavor: APIFlavor, SourceModel: srcModel,
			Adapter: adapter, Kind: kind, Version: version,
		}
	}
	thinking := sel(Adapter, route, model, PrivateKindThinking, PrivateVersion)
	redacted := sel(Adapter, route, model, PrivateKindRedactedThinking, PrivateVersion)
	toolUse := sel(Adapter, route, model, PrivateKindToolUse, PrivateVersion)

	cases := []struct {
		name     string
		observed []modelrequestformat.PrivateReplaySelector
		want     modelrequestformat.ParametersV1
		wantErr  bool
	}{
		{name: "none_observed"},
		{name: "same_target_kinds", observed: []modelrequestformat.PrivateReplaySelector{thinking, redacted},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{thinking, redacted}}},
		{name: "tool_use_selected_for_same_target", observed: []modelrequestformat.PrivateReplaySelector{thinking, toolUse},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{thinking, toolUse}}},
		{name: "tool_use_other_model_omitted", observed: []modelrequestformat.PrivateReplaySelector{toolUse, sel(Adapter, route, "claude-model-b", PrivateKindToolUse, PrivateVersion)},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{toolUse}, OmitUnmatchedPrivate: true}},
		{name: "tool_use_other_route_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, "route-b", model, PrivateKindToolUse, PrivateVersion)},
			want: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}},
		{name: "tool_use_unsupported_version_same_target_fails", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, model, PrivateKindToolUse, PrivateVersion+1)}, wantErr: true},
		{name: "other_model_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, "claude-model-b", PrivateKindThinking, PrivateVersion)},
			want: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}},
		{name: "other_route_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, "route-b", model, PrivateKindThinking, PrivateVersion)},
			want: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}},
		{name: "foreign_adapter_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel("openai-responses", route, model, "reasoning", 1)},
			want: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}},
		{name: "mixed", observed: []modelrequestformat.PrivateReplaySelector{thinking, sel(Adapter, route, "claude-model-b", PrivateKindThinking, PrivateVersion)},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{thinking}, OmitUnmatchedPrivate: true}},
		{name: "unknown_kind_same_target_fails", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, model, "future_kind", PrivateVersion)}, wantErr: true},
		{name: "unsupported_version_same_target_fails", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, model, PrivateKindThinking, PrivateVersion+1)}, wantErr: true},
		{name: "unknown_kind_other_model_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, "claude-model-b", "future_kind", 9)},
			want: modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}},
	}
	inv := mustNew(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := inv.ReplayParameters(target, tc.observed)
			if tc.wantErr {
				if err == nil || !reflect.DeepEqual(got, modelrequestformat.ParametersV1{}) {
					t.Fatalf("ReplayParameters = %+v, %v; want zero, error", got, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ReplayParameters = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}

	foreign := testBindingView(t, session.ModelBinding{Route: route, APIFlavor: "openai-responses", Model: model})
	if _, err := inv.ReplayParameters(foreign, nil); err == nil {
		t.Fatal("ReplayParameters accepted a foreign APIFlavor target")
	}
}
