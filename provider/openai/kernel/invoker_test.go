package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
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
			"data:\n\n",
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

	inv := New(
		WithAPIKey(apiKey),
		WithBaseURL(srv.URL+"/v1"),
		WithSelectedRoute("loopback"),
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
	if out.Usage == nil || out.Usage.Buckets[0].SelectedRoute == nil || *out.Usage.Buckets[0].SelectedRoute != "loopback" {
		t.Errorf("Usage = %+v", out.Usage)
	}
}

func TestInvokerLocalValidationMakesZeroHTTPRequests(t *testing.T) {
	var hits atomic.Int32
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	inv := New(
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
		requestIDValid = "req_http_err_01"
	)

	cases := []struct {
		name      string
		status    int
		wantClass session.InvocationFailureClass
		wantExpl  string
	}{
		{"http_401", http.StatusUnauthorized, session.InvocationFailureOther, "openai-responses HTTP 401"},
		{"http_429", http.StatusTooManyRequests, session.InvocationFailureTransport, "openai-responses HTTP 429"},
		{"http_500", http.StatusInternalServerError, session.InvocationFailureTransport, "openai-responses HTTP 500"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", requestIDValid)
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid key %s on query %s","type":"auth_error"}}`, apiKey, querySubstr)
			})

			inv := New(
				WithAPIKey(apiKey),
				WithBaseURL(srv.URL+"/v1"),
				WithHTTPClient(srv.Client()),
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
			if out.Failure.Evidence == nil || out.Failure.Evidence.Correlation == nil || *out.Failure.Evidence.Correlation != requestIDValid {
				t.Errorf("Evidence = %+v, want correlation %s", out.Failure.Evidence, requestIDValid)
			}
			if len(progressEvents) != 0 {
				t.Errorf("unexpected progress events on HTTP error: %+v", progressEvents)
			}

			blob, _ := json.Marshal(out)
			text := string(blob)
			if strings.Contains(text, apiKey) || strings.Contains(text, keySubstr) || strings.Contains(text, querySubstr) {
				t.Fatalf("credential or query secret leaked into Outcome: %s", text)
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

	inv := New(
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

		inv := New(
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

		inv := New(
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
		inv := New(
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

	inv := New(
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

			inv := New(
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
		inv := New(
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
	inv := New(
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
	if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses redirect refused" {
		t.Errorf("Explanation = %v", out.Failure.Explanation)
	}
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

	inv := New(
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

	inv := New(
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
