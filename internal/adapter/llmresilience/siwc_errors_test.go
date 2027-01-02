package llmresilience

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	openaiadapter "github.com/stacklok/mecatl/provider/openai"
)

const siwcUpstreamCanary = "synthetic-siwc-upstream-canary"

const siwcSuccessSSE = "event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":0,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"recovered"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp_1","status":"completed","usage":{"input_tokens":1,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":2}}}` + "\n\n"

// siwcFailure writes one failing response for the given provider code in the
// given delivery mode: a pre-stream HTTP error or one of the three mid-stream
// error-event shapes.
func siwcFailure(w http.ResponseWriter, mode, code string) {
	switch mode {
	case "http429", "http503":
		w.Header().Set("Content-Type", "application/json")
		status := http.StatusTooManyRequests
		if mode == "http503" {
			status = http.StatusServiceUnavailable
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, siwcUpstreamCanary)
		return
	case "response.failed":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_f\",\"error\":{\"code\":%q,\"message\":%q}}}\n\n", code, siwcUpstreamCanary)
	case "error":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"error\",\"code\":%q,\"message\":%q}\n\n", code, siwcUpstreamCanary)
	default: // "sdk": the SDK intercepts any event carrying a nested error object
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":{\"code\":%q,\"message\":%q}}\n\n", code, siwcUpstreamCanary)
	}
}

var siwcModes = []string{"http429", "http503", "response.failed", "error", "sdk"}

func newSIWCProvider(url string, cfg Config) port.LLMProvider {
	return Wrap(openaiadapter.New(
		openaiadapter.WithAPIKey("test-key"),
		openaiadapter.WithBaseURL(url+"/v1"),
		openaiadapter.WithRequestOption(option.WithMaxRetries(0), option.WithUnsafeAllowHTTP()),
	), cfg)
}

func streamAll(t *testing.T, p port.LLMProvider) ([]port.Chunk, error) {
	t.Helper()
	seq, err := p.Stream(context.Background(), port.LLMRequest{Model: "gpt-test"})
	if err != nil {
		return nil, err
	}
	return drain(t, seq)
}

func TestSIWCRetryableCodesRetryAndSucceed(t *testing.T) {
	for _, code := range []string{"subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable"} {
		for _, mode := range siwcModes {
			t.Run(code+"/"+mode, func(t *testing.T) {
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if requests.Add(1) == 1 {
						siwcFailure(w, mode, code)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, siwcSuccessSSE)
				}))
				defer srv.Close()

				p := newSIWCProvider(srv.URL, Config{MaxAttempts: 3, BaseBackoff: time.Nanosecond, MaxBackoff: time.Nanosecond})
				chunks, err := streamAll(t, p)
				if err != nil {
					t.Fatalf("retryable SIWC failure did not recover: %v", err)
				}
				if got := requests.Load(); got != 2 {
					t.Fatalf("requests = %d, want 2 (one failure, one retry)", got)
				}
				if len(chunks) == 0 || chunks[0].Text != "recovered" {
					t.Fatalf("chunks = %+v, want recovered turn", chunks)
				}
			})
		}
	}
}

func TestSIWCPermanentCodesNeverRetryNorOpenBreaker(t *testing.T) {
	for _, code := range []string{
		"subscription_sharing_usage_limit_exceeded",
		"subscription_sharing_user_not_eligible",
		"subscription_sharing_unsupported_capability",
		"subscription_sharing_route_not_supported",
		"subscription_sharing_invalid_user",
		"chatpass_v2_scope_not_authorized",
		"chatpass_v2_invalid_authorization_context",
	} {
		for _, mode := range siwcModes {
			t.Run(code+"/"+mode, func(t *testing.T) {
				var requests atomic.Int32
				var quotaRecovered atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					if quotaRecovered.Load() {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, siwcSuccessSSE)
						return
					}
					siwcFailure(w, mode, code)
				}))
				defer srv.Close()

				const threshold = 2
				p := newSIWCProvider(srv.URL, Config{
					MaxAttempts: 3, BaseBackoff: time.Nanosecond, MaxBackoff: time.Nanosecond,
					BreakerThreshold: threshold, BreakerCooldown: time.Hour,
				})
				for call := range threshold + 2 {
					_, err := streamAll(t, p)
					if err == nil {
						t.Fatalf("call %d: want the permanent failure", call)
					}
					var breakerErr *BreakerError
					if errors.As(err, &breakerErr) {
						t.Fatalf("call %d: permanent SIWC failure opened the breaker: %v", call, err)
					}
					if dispositionOf(err) != session.RetryDispositionPermanent {
						t.Fatalf("call %d: disposition = %v, want permanent", call, dispositionOf(err))
					}
					if text := err.Error(); strings.Contains(text, siwcUpstreamCanary) || strings.Contains(text, "mecatui") || strings.Contains(text, "provider stream error event") {
						t.Fatalf("call %d: unsafe, host-specific, or degraded display: %q", call, text)
					}
				}
				if got, want := requests.Load(), int32(threshold+2); got != want {
					t.Fatalf("requests = %d, want %d (exactly one attempt per call)", got, want)
				}

				// Quota recovers: the very next call goes through immediately.
				quotaRecovered.Store(true)
				chunks, err := streamAll(t, p)
				if err != nil {
					t.Fatalf("call after recovery was refused: %v", err)
				}
				if len(chunks) == 0 || chunks[0].Text != "recovered" {
					t.Fatalf("chunks = %+v, want recovered turn", chunks)
				}
			})
		}
	}
}

// The usage-limit message is actionable and host-neutral on every path.
func TestSIWCUsageLimitMessageIsActionable(t *testing.T) {
	for _, mode := range siwcModes {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				siwcFailure(w, mode, "subscription_sharing_usage_limit_exceeded")
			}))
			defer srv.Close()
			_, err := streamAll(t, newSIWCProvider(srv.URL, tinyBackoffCfg(3)))
			if err == nil || !strings.Contains(err.Error(), "usage limit") || !strings.Contains(err.Error(), "ChatGPT Settings -> Usage") {
				t.Fatalf("err = %v, want the plan usage-limit guidance", err)
			}
		})
	}
}

// Context-overflow errors can ride HTTP 500/503; their permanent disposition
// keeps them off the shared breaker while genuine 5xx failures still open it.
func TestPermanentOverflowOnServerStatusIsBreakerNeutral(t *testing.T) {
	for _, status := range []int{500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			overflow := &dispositionStatusErr{status: status, disposition: session.RetryDispositionPermanent}
			f := &fakeProvider{steps: []step{{outerErr: overflow}}}
			cfg := tinyBackoffCfg(3)
			cfg.BreakerThreshold = 2
			cfg.BreakerCooldown = time.Hour
			p := Wrap(f, cfg)
			for call := range 4 {
				_, err := p.Stream(context.Background(), port.LLMRequest{})
				if !errors.Is(err, overflow) || errorsAsBreaker(err) {
					t.Fatalf("call %d: err = %v, want the overflow error with a closed breaker", call, err)
				}
			}
			if got := f.Calls(); got != 4 {
				t.Fatalf("provider calls = %d, want 4 (no retries)", got)
			}
		})
	}
}

// Non-SIWC errors keep their status-based retry and breaker behaviour.
func TestNonPermanentFailuresKeepBreakerSemantics(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		wantRetries bool
		wantBreaker bool
	}{
		{"429", apiErr(429), true, true},
		{"500", apiErr(500), true, true},
		{"409", apiErr(409), true, false},
		{"net error", &net.OpError{Op: "dial", Err: errors.New("refused")}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultClassifier(tc.err); got != tc.wantRetries {
				t.Fatalf("DefaultClassifier = %v, want %v", got, tc.wantRetries)
			}
			if got := isTransientForBreaker(tc.err); got != tc.wantBreaker {
				t.Fatalf("isTransientForBreaker = %v, want %v", got, tc.wantBreaker)
			}
		})
	}
}
