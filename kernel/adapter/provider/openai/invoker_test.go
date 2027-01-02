package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/kernel/adapter/history/mem"
	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/value"
)

func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func mustNew(t *testing.T, opts ...Option) *Invoker {
	t.Helper()
	inv, err := New(opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return inv
}

func TestInvokerStreamingSuccessAndKeepalive(t *testing.T) {
	const apiKey = "sk-sentinel-never-leak-9f8e7d"
	var gotAuth string
	var gotStore any
	var hits atomic.Int32

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		gotStore = body["store"]

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		frames := []string{
			": ping keepalive\n\n",
			"event: keepalive\n\n",
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_live_1\",\"status\":\"in_progress\"}}\n\n",
			": another keepalive\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":\"ok \"}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"output_index\":0,\"content_index\":0,\"delta\":\"done\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"resp_live_1\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok done\"}]}],\"usage\":{\"input_tokens\":12,\"output_tokens\":4,\"total_tokens\":16}}}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			if flusher != nil {
				flusher.Flush()
			}
		}
	})

	inv := mustNew(t,
		WithAPIKey(apiKey),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})
	cidBefore := req.CID()

	var deltas []string
	var sawUsageSnap bool
	out, err := inv.Invoke(context.Background(), req, func(p modelexec.Progress) {
		if p.ContentDelta != nil {
			deltas = append(deltas, p.ContentDelta.Text)
		}
		if p.UsageSnapshot != nil {
			sawUsageSnap = true
		}
	})
	if err != nil {
		t.Fatalf("Invoke error: %v", err)
	}
	if req.CID() != cidBefore || req.Model() != "gpt-4.1-mini" {
		t.Fatal("Invoke mutated req")
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
	if gotAuth != "Bearer "+apiKey {
		t.Errorf("Authorization = %q, want Bearer <key>", gotAuth)
	}
	if gotStore != false {
		t.Errorf("store = %v, want false", gotStore)
	}
	if strings.Join(deltas, "") != "ok done" {
		t.Errorf("deltas = %v, want ok done", deltas)
	}
	if !sawUsageSnap {
		t.Error("expected UsageSnapshot progress event")
	}
	if out.Response == nil || out.Failure != nil {
		t.Fatalf("expected Response, got %+v", out)
	}
	if *out.Response.Items[0].Content.Parts[0].Text != "ok done" {
		t.Errorf("response text = %q", *out.Response.Items[0].Content.Parts[0].Text)
	}
	if out.Usage == nil || len(out.Usage.Buckets) != 1 || out.Usage.Buckets[0].SelectedRoute != nil {
		t.Errorf("Usage = %+v, want single bucket with nil SelectedRoute", out.Usage)
	}
}

func TestInvokerLocalValidationMakesZeroHTTPRequests(t *testing.T) {
	var hits atomic.Int32
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	inv := mustNew(t,
		WithAPIKey("sk-test"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)

	badReqs := []modelrequest.Request{
		{},
		buildTestRequest(t, requestFixtureConfig{api: "anthropic-messages"}),
		buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{ReasoningEffort: new("auto")}}),
		buildTestRequest(t, requestFixtureConfig{tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte("true")}}}),
	}
	for i, req := range badReqs {
		out, err := inv.Invoke(context.Background(), req, nil)
		if err != nil {
			t.Fatalf("case %d: unexpected err %v", i, err)
		}
		if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureLocal {
			t.Fatalf("case %d: expected InvocationFailureLocal, got %+v", i, out)
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}) {
			t.Fatalf("case %d: FailureMetadata = %+v, want permanent/healthy", i, out.FailureMetadata)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0 for local validation rejections", hits.Load())
	}
}

func TestInvokerSingleAttemptHTTPErrorsAndCredentialNonLeakage(t *testing.T) {
	const (
		apiKey         = "sk-sentinel-never-leak-9f8e7d"
		keySubstr      = "never-leak-9f8e7d"
		querySubstr    = "must-not-leak"
		bodyCanary     = "secret-canary-body-42"
		paramCanary    = "secret-canary-param-99"
		headerCanary   = "secret-canary-header-77"
		requestIDValid = "req_http_err_01"
	)
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		status    int
		headers   http.Header
		body      string
		wantClass session.InvocationFailureClass
		wantExpl  string
		wantMeta  modelexec.FailureMetadata
	}{
		{
			name:      "http_400_invalid_request",
			status:    http.StatusBadRequest,
			body:      fmt.Sprintf(`{"error":{"message":"bad param %s %s","type":"invalid_request_error","param":"%s"}}`, apiKey, bodyCanary, paramCanary),
			wantClass: session.InvocationFailureInvalidRequest,
			wantExpl:  "openai-responses HTTP 400",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 400},
		},
		{
			name:      "http_401_invalid_api_key_type_invalid_request",
			status:    http.StatusUnauthorized,
			body:      fmt.Sprintf(`{"error":{"message":"invalid key %s on query %s","type":"invalid_request_error","code":"invalid_api_key"}}`, apiKey, querySubstr),
			wantClass: session.InvocationFailureAuth,
			wantExpl:  "openai-responses HTTP 401",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 401},
		},
		{
			name:      "http_403_forbidden",
			status:    http.StatusForbidden,
			body:      fmt.Sprintf(`{"error":{"message":"denied %s","code":"access_denied"}}`, bodyCanary),
			wantClass: session.InvocationFailureAuth,
			wantExpl:  "openai-responses HTTP 403",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 403},
		},
		{
			name:      "http_402_payment_required_quota",
			status:    http.StatusPaymentRequired,
			body:      fmt.Sprintf(`{"error":{"message":"pay up %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureQuota,
			wantExpl:  "openai-responses HTTP 402",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, ProviderUnhealthy: false, HTTPStatus: 402},
		},
		{
			name:      "http_404_not_found",
			status:    http.StatusNotFound,
			body:      fmt.Sprintf(`{"error":{"message":"no model %s","code":"model_not_found"}}`, bodyCanary),
			wantClass: session.InvocationFailureNotFound,
			wantExpl:  "openai-responses HTTP 404",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 404},
		},
		{
			name:      "http_408_timeout",
			status:    http.StatusRequestTimeout,
			body:      fmt.Sprintf(`{"error":{"message":"slow %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses HTTP 408",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 408},
		},
		{
			name:      "http_409_conflict_retryable_breaker_neutral",
			status:    http.StatusConflict,
			headers:   http.Header{"Retry-After": []string{"4"}},
			body:      fmt.Sprintf(`{"error":{"message":"conflict %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureOther,
			wantExpl:  "openai-responses HTTP 409",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: false, RetryAfter: 4 * time.Second, HTTPStatus: 409},
		},
		{
			name:      "http_422_unprocessable",
			status:    http.StatusUnprocessableEntity,
			body:      fmt.Sprintf(`{"error":{"message":"invalid %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureInvalidRequest,
			wantExpl:  "openai-responses HTTP 422",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 422},
		},
		{
			name:      "http_429_rate_limit_delay_seconds",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"15"}},
			body:      fmt.Sprintf(`{"error":{"message":"slow down %s","code":"rate_limit_exceeded"}}`, bodyCanary),
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 15 * time.Second, HTTPStatus: 429},
		},
		{
			name:      "http_429_insufficient_quota_ignores_retry_after",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"30"}},
			body:      fmt.Sprintf(`{"error":{"message":"billing exhausted %s","type":"insufficient_quota","code":"insufficient_quota"}}`, bodyCanary),
			wantClass: session.InvocationFailureQuota,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, ProviderUnhealthy: false, HTTPStatus: 429},
		},
		{
			name:      "http_500_upstream",
			status:    http.StatusInternalServerError,
			body:      fmt.Sprintf(`{"error":{"message":"internal %s","code":"server_error"}}`, bodyCanary),
			wantClass: session.InvocationFailureUpstream,
			wantExpl:  "openai-responses HTTP 500",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 500},
		},
		{
			name:      "http_502_upstream",
			status:    http.StatusBadGateway,
			body:      fmt.Sprintf(`{"error":{"message":"bad gateway %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureUpstream,
			wantExpl:  "openai-responses HTTP 502",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 502},
		},
		{
			name:      "http_503_upstream_http_date_retry_after",
			status:    http.StatusServiceUnavailable,
			headers:   http.Header{"Retry-After": []string{fixedNow.Add(45 * time.Second).Format(http.TimeFormat)}},
			body:      fmt.Sprintf(`{"error":{"message":"overloaded %s","code":"service_unavailable"}}`, bodyCanary),
			wantClass: session.InvocationFailureUpstream,
			wantExpl:  "openai-responses HTTP 503",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 45 * time.Second, HTTPStatus: 503},
		},
		{
			name:      "http_504_gateway_timeout_status_fallback",
			status:    http.StatusGatewayTimeout,
			body:      fmt.Sprintf(`{"error":{"message":"timeout %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses HTTP 504",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 504},
		},
		{
			name:      "http_413_payload_too_large_status_fallback",
			status:    http.StatusRequestEntityTooLarge,
			body:      fmt.Sprintf(`{"error":{"message":"payload rejected %s"}}`, bodyCanary),
			wantClass: session.InvocationFailureInvalidRequest,
			wantExpl:  "openai-responses HTTP 413",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 413},
		},
		{
			name:      "http_429_insufficient_quota_type_only",
			status:    http.StatusTooManyRequests,
			body:      fmt.Sprintf(`{"error":{"message":"out of credits %s","type":"insufficient_quota"}}`, bodyCanary),
			wantClass: session.InvocationFailureQuota,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 429},
		},
		{
			name:      "http_429_near_miss_token_limit_stays_rate_limit",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"6"}},
			body:      fmt.Sprintf(`{"error":{"message":"You hit your per-minute token limit %s","code":"rate_limit_exceeded"}}`, bodyCanary),
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 6 * time.Second, HTTPStatus: 429},
		},
		{
			name:      "http_500_context_overflow_overrides_server_error",
			status:    http.StatusInternalServerError,
			headers:   http.Header{"Retry-After": []string{"10"}},
			body:      fmt.Sprintf(`{"error":{"message":"This model's maximum context length is 128000 tokens (%s)","code":"server_error","param":"%s"}}`, bodyCanary, paramCanary),
			wantClass: session.InvocationFailureContextOverflow,
			wantExpl:  "openai-responses HTTP 500",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, ProviderUnhealthy: false, HTTPStatus: 500},
		},
		{
			name:      "http_400_context_overflow_code",
			status:    http.StatusBadRequest,
			body:      fmt.Sprintf(`{"error":{"message":"too big %s","code":"context_length_exceeded"}}`, bodyCanary),
			wantClass: session.InvocationFailureContextOverflow,
			wantExpl:  "openai-responses HTTP 400",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, ProviderUnhealthy: false, HTTPStatus: 400},
		},
		{
			name:      "http_429_retry_after_overflow_saturates",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"99999999999999999999999"}},
			body:      `{"error":{"code":"rate_limit_exceeded"}}`,
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: time.Duration(math.MaxInt64), HTTPStatus: 429},
		},
		{
			name:      "http_429_retry_after_zero_ignored",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"0"}},
			body:      `{"error":{"code":"rate_limit_exceeded"}}`,
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 0, HTTPStatus: 429},
		},
		{
			name:      "http_429_retry_after_past_date_ignored",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{fixedNow.Add(-30 * time.Second).Format(http.TimeFormat)}},
			body:      `{"error":{"code":"rate_limit_exceeded"}}`,
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 0, HTTPStatus: 429},
		},
		{
			name:      "http_429_retry_after_malformed_ignored",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"soon"}},
			body:      `{"error":{"code":"rate_limit_exceeded"}}`,
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 0, HTTPStatus: 429},
		},
		{
			name:      "http_429_retry_after_multiple_headers_ignored",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": []string{"5", "10"}},
			body:      `{"error":{"code":"rate_limit_exceeded"}}`,
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, RetryAfter: 0, HTTPStatus: 429},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", requestIDValid)
				w.Header().Set("X-Upstream-Debug", headerCanary)
				for k, vals := range tc.headers {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			inv := mustNew(t,
				WithAPIKey(apiKey),
				WithBaseURL(srv.URL+"/v1"),
				WithHTTPClient(srv.Client()),
				WithClock(func() time.Time { return fixedNow }),
				WithRequestOption(option.WithUnsafeAllowHTTP(), option.WithQuery("token", querySubstr)),
			)
			req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

			var progressEvents []modelexec.Progress
			out, err := inv.Invoke(context.Background(), req, func(p modelexec.Progress) {
				progressEvents = append(progressEvents, p)
			})
			if err != nil {
				t.Fatalf("Invoke error: %v", err)
			}
			if hits.Load() != 1 {
				t.Errorf("hits = %d, want 1 (SDK retries must be disabled)", hits.Load())
			}
			if out.Response != nil || out.Failure == nil {
				t.Fatalf("expected Failure, got %+v", out)
			}
			if out.Failure.Class != tc.wantClass {
				t.Errorf("Class = %q, want %q", out.Failure.Class, tc.wantClass)
			}
			if out.Failure.Explanation == nil || *out.Failure.Explanation != tc.wantExpl {
				t.Errorf("Explanation = %v, want %q", out.Failure.Explanation, tc.wantExpl)
			}
			if out.FailureMetadata == nil || *out.FailureMetadata != tc.wantMeta {
				t.Errorf("FailureMetadata = %+v, want %+v", out.FailureMetadata, tc.wantMeta)
			}
			if out.FailureMetadata != nil {
				if err := out.FailureMetadata.Validate(); err != nil {
					t.Errorf("FailureMetadata.Validate() = %v", err)
				}
			}
			if out.Failure.Evidence == nil || out.Failure.Evidence.Correlation == nil || *out.Failure.Evidence.Correlation != requestIDValid {
				t.Errorf("Evidence = %+v, want correlation %s", out.Failure.Evidence, requestIDValid)
			}
			blob, _ := json.Marshal(out)
			for _, secret := range []string{apiKey, keySubstr, querySubstr, bodyCanary, paramCanary, headerCanary} {
				if strings.Contains(string(blob), secret) {
					t.Fatalf("secret %q leaked into Outcome: %s", secret, string(blob))
				}
			}
			if len(progressEvents) != 0 {
				t.Errorf("unexpected progress events on HTTP error: %+v", progressEvents)
			}
		})
	}
}

func TestInvokerMidStreamCancellation(t *testing.T) {
	const querySecret = "must-not-leak"
	started := make(chan struct{})
	released := make(chan struct{})

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-r.Context().Done()
		close(released)
	})

	inv := mustNew(t,
		WithAPIKey("sk-sentinel-never-leak-9f8e7d"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP(), option.WithQuery("token", querySecret)),
	)
	req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

	ctx, cancel := context.WithCancel(context.Background())
	var gotDelta atomic.Bool
	done := make(chan struct{})
	var out modelexec.Outcome
	var err error
	go func() {
		defer close(done)
		out, err = inv.Invoke(ctx, req, func(p modelexec.Progress) {
			if p.ContentDelta != nil && p.ContentDelta.Text == "hello" {
				gotDelta.Store(true)
			}
		})
	}()

	<-started
	cancel()
	<-done
	<-released

	if err != context.Canceled {
		t.Fatalf("err = %v (%T), want exact context.Canceled without url.Error wrapping", err, err)
	}
	if strings.Contains(err.Error(), querySecret) {
		t.Fatalf("query secret leaked in cancellation error: %v", err)
	}
	if out.Response != nil || out.Failure != nil || out.Usage != nil {
		t.Fatalf("expected zero Outcome on cancellation, got %+v", out)
	}
}

func TestInvokerHTTPClientTimeoutVsCallerContext(t *testing.T) {
	const querySecret = "must-not-leak"

	t.Run("http_client_timeout_maps_to_invocation_failure_timeout", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(unblock) })

		client := srv.Client()
		client.Timeout = 40 * time.Millisecond

		inv := mustNew(t,
			WithAPIKey("sk-sentinel-never-leak-9f8e7d"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(client),
			WithRequestOption(option.WithUnsafeAllowHTTP(), option.WithQuery("token", querySecret)),
		)
		req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

		out, err := inv.Invoke(context.Background(), req, nil)
		if err != nil {
			t.Fatalf("Invoke returned abort err %v, want Outcome{Failure: InvocationFailureTimeout}, nil", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureTimeout {
			t.Fatalf("expected InvocationFailureTimeout, got %+v", out)
		}
		wantTimeoutMeta := modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != wantTimeoutMeta {
			t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantTimeoutMeta)
		}
		blob, _ := json.Marshal(out)
		if strings.Contains(string(blob), querySecret) || strings.Contains(string(blob), "never-leak-9f8e7d") {
			t.Fatalf("secret leaked in timeout outcome: %s", string(blob))
		}
	})

	t.Run("caller_deadline_returns_deadline_exceeded_directly", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		})
		t.Cleanup(func() { close(unblock) })

		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP(), option.WithQuery("token", querySecret)),
		)
		req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		out, err := inv.Invoke(ctx, req, nil)
		if err != context.DeadlineExceeded {
			t.Fatalf("err = %v (%T), want exact context.DeadlineExceeded", err, err)
		}
		if out.Response != nil || out.Failure != nil || out.Usage != nil {
			t.Fatalf("expected zero Outcome on caller deadline, got %+v", out)
		}
	})

	t.Run("pre_cancelled_context_makes_zero_http_requests", func(t *testing.T) {
		var hits atomic.Int32
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		out, err := inv.Invoke(ctx, buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("hits = %d, want 0", hits.Load())
		}
		if out.Response != nil || out.Failure != nil || out.Usage != nil {
			t.Fatalf("expected zero Outcome, got %+v", out)
		}
	})
}

func TestInvokerTruncatedEOFOverHTTP(t *testing.T) {
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_eof_http\",\"status\":\"in_progress\"}}\n\n"))
		_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":\"partial\"}\n\n"))
	})

	inv := mustNew(t,
		WithAPIKey("sk-test"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
	if err != nil {
		t.Fatalf("Invoke err = %v, want sanitized transport failure", err)
	}
	if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
		t.Fatalf("expected InvocationFailureTransport, got %+v", out)
	}
	wantEOFMeta := modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		TransportKind:     modelexec.TransportFailureUnexpectedEOF,
	}
	if out.FailureMetadata == nil || *out.FailureMetadata != wantEOFMeta {
		t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantEOFMeta)
	}
	if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses stream ended without terminal event" {
		t.Errorf("Explanation = %v", out.Failure.Explanation)
	}
	if out.Failure.Evidence == nil || out.Failure.Evidence.Correlation == nil || *out.Failure.Evidence.Correlation != "resp_eof_http" {
		t.Errorf("Evidence = %+v, want correlation resp_eof_http", out.Failure.Evidence)
	}
}

func TestInvokerResponseByteLimit(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "sse_data_flood",
			body: strings.Repeat("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"aaaaaaaaaa\"}\n\n", 10),
		},
		{
			name: "sse_keepalive_flood",
			body: strings.Repeat(": keepalive padding 0123456789abcdef\n\n", 20),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.body))
			})

			inv := mustNew(t,
				WithAPIKey("sk-test"),
				WithBaseURL(srv.URL+"/v1"),
				WithHTTPClient(srv.Client()),
				WithMaxResponseBytes(128),
				WithRequestOption(option.WithUnsafeAllowHTTP()),
			)
			req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

			out, err := inv.Invoke(context.Background(), req, nil)
			if err != nil {
				t.Fatalf("Invoke err = %v, want Failure outcome", err)
			}
			if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
				t.Fatalf("expected InvocationFailureTransport, got %+v", out)
			}
			if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}) {
				t.Fatalf("FailureMetadata = %+v, want permanent/healthy", out.FailureMetadata)
			}
			if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses response exceeded byte limit" {
				t.Errorf("Explanation = %v", out.Failure.Explanation)
			}
		})
	}

	t.Run("under_limit_succeeds", func(t *testing.T) {
		body := "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"fits\"}]}]}}\n\n"
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(body))
		})
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithMaxResponseBytes(int64(len(body))),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil || out.Response == nil {
			t.Fatalf("expected under-limit response to succeed, got out=%+v err=%v", out, err)
		}
	})
}

func TestInvokerDefaultClientRefusesRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	redirector := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/responses", http.StatusFound)
	})

	// Deliberately omit WithHTTPClient so Invoker uses its default redirect-refusing client.
	inv := mustNew(t,
		WithAPIKey("sk-sentinel-never-leak-9f8e7d"),
		WithBaseURL(redirector.URL+"/v1"),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

	out, err := inv.Invoke(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Invoke err = %v, want Failure outcome", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0 (Authorization must not be forwarded)", targetHits.Load())
	}
	if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
		t.Fatalf("expected InvocationFailureTransport, got %+v", out)
	}
	if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}) {
		t.Fatalf("FailureMetadata = %+v, want permanent/healthy", out.FailureMetadata)
	}
	if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses redirect refused" {
		t.Errorf("Explanation = %v", out.Failure.Explanation)
	}
}

func TestNewBaseURLValidation(t *testing.T) {
	const apiKey = "sk-sentinel-never-leak-9f8e7d"

	invalid := []struct {
		name string
		url  string
		leak string
	}{
		{"bad_scheme", "ftp://leak-host.example/v1", "leak-host"},
		{"unparsable", "http://[::1", "::1"},
		{"missing_host", "https:///v1", ""},
		{"http_non_loopback", "http://leak-host.example/v1", "leak-host"},
		{"userinfo", "https://user:url-secret-77@leak-host.example/v1", "url-secret-77"},
		{"query", "https://leak-host.example/v1?token=url-secret-77", "url-secret-77"},
		{"fragment", "https://leak-host.example/v1#url-secret-77", "url-secret-77"},
		{"bare_fragment", "https://leak-host.example/v1#", "leak-host"},
	}
	for _, tc := range invalid {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			inv, err := New(WithAPIKey(apiKey), WithBaseURL(tc.url))
			if err == nil || inv != nil {
				t.Fatalf("New = (%v, %v), want (nil, error)", inv, err)
			}
			for _, leak := range []string{apiKey, "never-leak-9f8e7d", tc.url, tc.leak} {
				if leak != "" && strings.Contains(err.Error(), leak) {
					t.Errorf("error %q leaked %q", err, leak)
				}
			}
			if !strings.HasPrefix(err.Error(), APIFlavor+" ") {
				t.Errorf("error %q lacks %q prefix", err, APIFlavor)
			}
		})
	}

	valid := map[string]string{
		"omitted":      "",
		"default":      defaultBaseURL,
		"https":        "https://gateway.example.test/v1",
		"loopback_v4":  "http://127.0.0.1:8080/v1",
		"loopback_v6":  "http://[::1]:8080/v1",
		"localhost":    "http://localhost:8080/v1",
		"https_custom": "https://gateway.example.test:8443/openai/v1",
	}
	for name, u := range valid {
		t.Run("accepts_"+name, func(t *testing.T) {
			opts := []Option{WithAPIKey(apiKey)}
			if name != "omitted" {
				opts = append(opts, WithBaseURL(u))
			}
			if inv, err := New(opts...); err != nil || inv == nil {
				t.Fatalf("New = (%v, %v), want invoker", inv, err)
			}
		})
	}
	t.Run("accepts_explicit_empty", func(t *testing.T) {
		if inv, err := New(WithBaseURL("")); err != nil || inv == nil {
			t.Fatalf("New = (%v, %v), want invoker", inv, err)
		}
	})
}

func TestInvokerCustomClientRedirectPolicy(t *testing.T) {
	newRedirectFixture := func(t *testing.T) (redirectorURL string, targetHits *atomic.Int32) {
		t.Helper()
		targetHits = new(atomic.Int32)
		target := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		redirector := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/responses", http.StatusFound)
		})
		return redirector.URL, targetHits
	}

	t.Run("nil_check_redirect_refuses_without_mutating_caller", func(t *testing.T) {
		redirectorURL, targetHits := newRedirectFixture(t)
		client := &http.Client{}
		inv := mustNew(t,
			WithAPIKey("sk-sentinel-never-leak-9f8e7d"),
			WithBaseURL(redirectorURL+"/v1"),
			WithHTTPClient(client),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil {
			t.Fatalf("Invoke err = %v, want Failure outcome", err)
		}
		if client.CheckRedirect != nil {
			t.Fatal("caller's *http.Client.CheckRedirect was mutated")
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
			t.Fatalf("expected InvocationFailureTransport, got %+v", out)
		}
		if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses redirect refused" {
			t.Errorf("Explanation = %v", out.Failure.Explanation)
		}
	})

	t.Run("explicit_check_redirect_preserved", func(t *testing.T) {
		redirectorURL, targetHits := newRedirectFixture(t)
		errCustom := errors.New("custom redirect policy")
		var calls atomic.Int32
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			calls.Add(1)
			return errCustom
		}}
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(redirectorURL+"/v1"),
			WithHTTPClient(client),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil {
			t.Fatalf("Invoke err = %v, want Failure outcome", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("explicit CheckRedirect calls = %d, want 1", calls.Load())
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
		}
		if out.Failure == nil || out.Failure.Explanation == nil || *out.Failure.Explanation == "openai-responses redirect refused" {
			t.Fatalf("Failure = %+v, want the explicit policy to replace default refusal", out.Failure)
		}
	})
}

// countingBody counts raw response body bytes read beneath the adapter's
// response cap.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

func TestInvokerHTTPErrorBodyCappedAtOneMiB(t *testing.T) {
	const errorCap = 1 << 20
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("a", 4*errorCap)))
	})
	var read atomic.Int64
	// WithRequestOption middleware runs inside the adapter's response cap, so it
	// observes raw bytes pulled from the wire. (openai-go swaps in its own
	// loopback transport for http:// fixtures, so a custom Transport cannot.)
	countRaw := func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		res, err := next(req)
		if err == nil && res != nil && res.Body != nil {
			res.Body = countingBody{ReadCloser: res.Body, n: &read}
		}
		return res, err
	}
	inv := mustNew(t,
		WithAPIKey("sk-test"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP(), option.WithMiddleware(countRaw)),
	)

	out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
	if err != nil {
		t.Fatalf("Invoke err = %v, want Failure outcome", err)
	}
	if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
		t.Fatalf("expected InvocationFailureTransport, got %+v", out)
	}
	if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, ProviderUnhealthy: false}) {
		t.Fatalf("FailureMetadata = %+v, want permanent/healthy", out.FailureMetadata)
	}
	if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses response exceeded byte limit" {
		t.Errorf("Explanation = %v", out.Failure.Explanation)
	}
	// http.MaxBytesReader reads one byte past its limit to detect overflow.
	if got := read.Load(); got < errorCap || got > errorCap+1 {
		t.Errorf("raw bytes read = %d, want about %d", got, errorCap)
	}
}

func TestInvokerLoopbackSSEFailureAndUntrustedTLS(t *testing.T) {
	t.Run("loopback_sse_error_event", func(t *testing.T) {
		const canary = "secret-sse-canary-881"
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"boom %s\"}\n\n", canary)
		})
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil {
			t.Fatalf("Invoke error: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureUpstream {
			t.Fatalf("Failure = %+v, want upstream", out.Failure)
		}
		wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
		if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
			t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
		}
		blob, _ := json.Marshal(out)
		if strings.Contains(string(blob), canary) {
			t.Fatalf("canary leaked in SSE failure outcome: %s", string(blob))
		}
	})

	t.Run("untrusted_tls_server_classifies_tls", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(tlsSrv.Close)

		// Default HTTP client does not trust httptest's self-signed certificate.
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(tlsSrv.URL+"/v1"),
		)
		out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil {
			t.Fatalf("Invoke error: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
			t.Fatalf("Failure = %+v, want transport", out.Failure)
		}
		// Unknown authority is a local trust misconfiguration: permanent and
		// breaker-neutral.
		wantMeta := modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
			TransportKind:    modelexec.TransportFailureTLS,
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
			t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
		}
		if out.Failure.Explanation == nil || *out.Failure.Explanation != explanationLocalTLS {
			t.Fatalf("Explanation = %v, want %q", out.Failure.Explanation, explanationLocalTLS)
		}
	})
}

// TestInvokerAmbientEnvIsolation is deliberately nonparallel (uses t.Setenv)
// to verify that ambient OPENAI_* variables never influence routing,
// credentials, or headers.
func TestInvokerAmbientEnvIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-poisoned-env-key")
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1/poisoned")
	t.Setenv("OPENAI_ORG_ID", "org-poisoned")
	t.Setenv("OPENAI_PROJECT_ID", "proj-poisoned")
	t.Setenv("OPENAI_ADMIN_KEY", "sk-admin-poisoned")
	t.Setenv("OPENAI_WEBHOOK_SECRET", "whsec-poisoned")
	t.Setenv("OPENAI_CUSTOM_HEADERS", `{"X-Poisoned":"yes"}`)

	var gotHeaders http.Header
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_env\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"clean\"}]}]}}\n\n"))
	})

	inv := mustNew(t,
		WithAPIKey(""),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	req := buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"})

	out, err := inv.Invoke(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Invoke error: %v", err)
	}
	if out.Response == nil {
		t.Fatalf("expected Response, got %+v", out)
	}
	for _, forbidden := range []string{"Authorization", "OpenAI-Organization", "OpenAI-Project", "X-Poisoned"} {
		if v := gotHeaders.Get(forbidden); v != "" {
			t.Errorf("poisoned env leaked header %s = %q", forbidden, v)
		}
	}
}

func TestInvokerConcurrentInvoke(t *testing.T) {
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_%s\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"reply-%s\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n", model, model)
	})

	inv := mustNew(t,
		WithAPIKey("sk-concurrent"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			model := fmt.Sprintf("model_%d", idx)
			req := buildTestRequest(t, requestFixtureConfig{model: model})
			out, err := inv.Invoke(context.Background(), req, func(modelexec.Progress) {})
			if err != nil {
				t.Errorf("goroutine %d: err %v", idx, err)
				return
			}
			if out.Response == nil || *out.Response.Items[0].Content.Parts[0].Text != "reply-"+model {
				t.Errorf("goroutine %d: unexpected outcome %+v", idx, out)
			}
		}(i)
	}
	wg.Wait()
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

func completedSSE(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_h\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n"))
}

func TestInvokerSessionIDHeader(t *testing.T) {
	reqID := testRequestID(t, "SES1111111111111111111111")
	wantSID := reqID.RunID().SessionID().String()

	var mu sync.Mutex
	var got []http.Header
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Clone())
		mu.Unlock()
		completedSSE(w)
	})
	newInv := func(extra ...option.RequestOption) *Invoker {
		return mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
			WithRequestOption(extra...),
		)
	}
	invoke := func(t *testing.T, ctx context.Context, inv *Invoker) http.Header {
		t.Helper()
		out, err := inv.Invoke(ctx, buildTestRequest(t, requestFixtureConfig{model: "gpt-4.1-mini"}), nil)
		if err != nil || out.Response == nil {
			t.Fatalf("Invoke = %+v, %v", out, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}

	t.Run("stamped_from_request_id", func(t *testing.T) {
		h := invoke(t, modelexec.WithRequestID(context.Background(), reqID), newInv())
		if v := h.Values(providerhttp.SessionHeaderName); len(v) != 1 || v[0] != wantSID {
			t.Fatalf("%s = %v, want [%s]", providerhttp.SessionHeaderName, v, wantSID)
		}
	})
	t.Run("absent_without_request_id", func(t *testing.T) {
		h := invoke(t, context.Background(), newInv())
		if v := h.Values(providerhttp.SessionHeaderName); len(v) != 0 {
			t.Fatalf("%s = %v, want absent", providerhttp.SessionHeaderName, v)
		}
	})
	t.Run("absent_when_request_id_cleared", func(t *testing.T) {
		ctx := modelexec.WithRequestID(modelexec.WithRequestID(context.Background(), reqID), session.ModelRequestID{})
		h := invoke(t, ctx, newInv())
		if v := h.Values(providerhttp.SessionHeaderName); len(v) != 0 {
			t.Fatalf("%s = %v, want absent", providerhttp.SessionHeaderName, v)
		}
	})
	t.Run("overrides_static_extra_header_across_calls", func(t *testing.T) {
		extra := []option.RequestOption{option.WithHeader(providerhttp.SessionHeaderName, "static-forged")}
		inv := newInv(extra...)
		other := testRequestID(t, "SES2222222222222222222222")
		for _, id := range []session.ModelRequestID{reqID, other, reqID} {
			h := invoke(t, modelexec.WithRequestID(context.Background(), id), inv)
			want := id.RunID().SessionID().String()
			if v := h.Values(providerhttp.SessionHeaderName); len(v) != 1 || v[0] != want {
				t.Fatalf("%s = %v, want [%s]", providerhttp.SessionHeaderName, v, want)
			}
		}
		// Without a request identity, the static extra option is untouched.
		h := invoke(t, context.Background(), inv)
		if v := h.Get(providerhttp.SessionHeaderName); v != "static-forged" {
			t.Fatalf("static header = %q, want static-forged (extra must not be mutated)", v)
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
		Options: value.Map{reasoningSummaryKey: value.String("")},
	}}
	want, wantErr := NormalizeModelBinding(in)
	got, err := mustNew(t).NormalizeBinding(in)
	if wantErr != nil || err != nil || !reflect.DeepEqual(got, want) || got.Settings.Options != nil {
		t.Fatalf("NormalizeBinding = %+v, %v; want %+v, %v", got, err, want, wantErr)
	}
	in.APIFlavor = "anthropic-messages"
	if _, err := mustNew(t).NormalizeBinding(in); err == nil {
		t.Fatal("NormalizeBinding accepted a foreign APIFlavor")
	}
}

func TestInvokerReplayParameters(t *testing.T) {
	const route, model = "route-a", "gpt-model-a"
	target := testBindingView(t, session.ModelBinding{Route: route, APIFlavor: APIFlavor, Model: model})
	sel := func(adapter, srcRoute, srcFlavor, srcModel, kind string, version int64) modelrequestformat.PrivateReplaySelector {
		return modelrequestformat.PrivateReplaySelector{
			SourceRoute: srcRoute, SourceAPIFlavor: srcFlavor, SourceModel: srcModel,
			Adapter: adapter, Kind: kind, Version: version,
		}
	}
	fnCall := sel(Adapter, route, APIFlavor, model, PrivateKindFunctionCall, PrivateVersion)
	omit := modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}

	cases := []struct {
		name     string
		observed []modelrequestformat.PrivateReplaySelector
		want     modelrequestformat.ParametersV1
		wantErr  bool
	}{
		{name: "none_observed"},
		{name: "function_call_selected_for_same_target", observed: []modelrequestformat.PrivateReplaySelector{fnCall},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{fnCall}}},
		{name: "other_model_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, APIFlavor, "gpt-model-b", PrivateKindFunctionCall, PrivateVersion)}, want: omit},
		{name: "other_route_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, "route-b", APIFlavor, model, PrivateKindFunctionCall, PrivateVersion)}, want: omit},
		{name: "other_api_flavor_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, "other-flavor", model, PrivateKindFunctionCall, PrivateVersion)}, want: omit},
		{name: "foreign_adapter_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel("anthropic-messages", route, "anthropic-messages", model, "tool_use", 1)}, want: omit},
		{name: "mixed", observed: []modelrequestformat.PrivateReplaySelector{fnCall, sel("anthropic-messages", route, "anthropic-messages", "claude", "tool_use", 1)},
			want: modelrequestformat.ParametersV1{PrivateReplay: []modelrequestformat.PrivateReplaySelector{fnCall}, OmitUnmatchedPrivate: true}},
		{name: "unknown_kind_same_target_fails", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, APIFlavor, model, "future_kind", PrivateVersion)}, wantErr: true},
		{name: "unsupported_version_same_target_fails", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, APIFlavor, model, PrivateKindFunctionCall, PrivateVersion+1)}, wantErr: true},
		{name: "unknown_kind_other_model_omitted", observed: []modelrequestformat.PrivateReplaySelector{sel(Adapter, route, APIFlavor, "gpt-model-b", "future_kind", 9)}, want: omit},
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

	foreign := testBindingView(t, session.ModelBinding{Route: route, APIFlavor: "anthropic-messages", Model: "claude"})
	if _, err := inv.ReplayParameters(foreign, nil); err == nil {
		t.Fatal("ReplayParameters accepted a foreign APIFlavor target")
	}
}
