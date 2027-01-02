package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

var siwcCodes = []struct {
	code      string
	retryable bool
}{
	{"subscription_sharing_usage_unavailable", true},
	{"subscription_sharing_user_unavailable", true},
	{"subscription_sharing_usage_limit_exceeded", false},
	{"subscription_sharing_user_not_eligible", false},
	{"subscription_sharing_unsupported_capability", false},
	{"subscription_sharing_route_not_supported", false},
	{"subscription_sharing_invalid_user", false},
	{"chatpass_v2_scope_not_authorized", false},
	{"chatpass_v2_invalid_authorization_context", false},
}

const siwcCanary = "Bearer synthetic-siwc-canary"

func siwcWant(retryable bool) (session.RetryDisposition, int) {
	if retryable {
		return session.RetryDispositionRetryable, 503
	}
	return session.RetryDispositionPermanent, 0
}

func requireSIWCDisplay(t *testing.T, err error, code string) {
	t.Helper()
	text := fmt.Sprintf("%v %+v", err, fmt.Errorf("terminal: %w", err))
	if !strings.Contains(text, siwcErrorClasses[code].message) {
		t.Fatalf("display %q lacks the harness-authored message for %s", text, code)
	}
	if strings.Contains(text, siwcCanary) || strings.Contains(text, "mecatui") || strings.Contains(text, "provider stream error event") {
		t.Fatalf("unsafe, host-specific, or degraded display: %s", text)
	}
}

func TestSIWCErrorClassTableIsClosed(t *testing.T) {
	if len(siwcErrorClasses) != len(siwcCodes) {
		t.Fatalf("siwcErrorClasses has %d entries, want %d", len(siwcErrorClasses), len(siwcCodes))
	}
	for _, tc := range siwcCodes {
		class, ok := siwcErrorClasses[tc.code]
		if !ok || class.retryable != tc.retryable {
			t.Fatalf("%s: class = %+v, ok = %v", tc.code, class, ok)
		}
		if strings.Contains(class.message, "mecatui") {
			t.Fatalf("%s: message must be host-neutral: %q", tc.code, class.message)
		}
	}
	limit := siwcErrorClasses["subscription_sharing_usage_limit_exceeded"].message
	if !strings.Contains(limit, "usage limit") || !strings.Contains(limit, "ChatGPT Settings -> Usage") {
		t.Fatalf("usage-limit message is not actionable: %q", limit)
	}
}

func TestSIWCMidStreamErrors(t *testing.T) {
	for _, tc := range siwcCodes {
		want, status := siwcWant(tc.retryable)
		for _, mode := range []string{"response.failed", "error", "sdk"} {
			t.Run(tc.code+"/"+mode, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					switch mode {
					case "response.failed":
						fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_siwc\",\"error\":{\"code\":%q,\"message\":%q}}}\n\n", tc.code, siwcCanary)
					case "error":
						fmt.Fprintf(w, "data: {\"type\":\"error\",\"code\":%q,\"message\":%q}\n\n", tc.code, siwcCanary)
					default:
						fmt.Fprintf(w, "event: error\ndata: {\"error\":{\"code\":%q,\"message\":%q}}\n\n", tc.code, siwcCanary)
					}
				}))
				defer srv.Close()
				err := collectStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), testAllowLoopbackHTTP()), port.LLMRequest{Model: "test", Messages: []session.Message{session.NewUserMessage("hi")}})
				var classified *responseStreamError
				if !errors.As(err, &classified) {
					t.Fatalf("not a responseStreamError: %v", err)
				}
				if classified.RetryDisposition() != want || classified.StatusCode() != status || classified.ProviderErrorCode() != tc.code {
					t.Fatalf("disposition=%v status=%d code=%q, want %v/%d/%s", classified.RetryDisposition(), classified.StatusCode(), classified.ProviderErrorCode(), want, status, tc.code)
				}
				requireSIWCDisplay(t, err, tc.code)
			})
		}
	}
}

func TestSIWCHTTPErrors(t *testing.T) {
	for _, tc := range siwcCodes {
		want, _ := siwcWant(tc.retryable)
		for _, httpStatus := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s/%d", tc.code, httpStatus), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "7")
					w.Header().Set("X-Request-ID", "req_siwc")
					w.WriteHeader(httpStatus)
					fmt.Fprintf(w, `{"error":{"code":%q,"message":%q,"type":"invalid_request_error"}}`, tc.code, siwcCanary)
				}))
				defer srv.Close()
				err := collectStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), testAllowLoopbackHTTP()), port.LLMRequest{Model: "test", Messages: []session.Message{session.NewUserMessage("hi")}})
				var classifiedErr port.RetryDispositionError
				if !errors.As(err, &classifiedErr) || classifiedErr.RetryDisposition() != want {
					t.Fatalf("disposition lost: %v", err)
				}
				var classified *classifiedHTTPError
				var meta *httpMetadataError
				if !errors.As(err, &classified) || !errors.As(err, &meta) {
					t.Fatalf("classified wrapper or metadata lost: %T", err)
				}
				if classified.ProviderHTTPStatus() != httpStatus || classified.ProviderErrorCode() != tc.code ||
					classified.ProviderErrorCorrelationKind() != "request" || classified.ProviderErrorCorrelationID() != "req_siwc" {
					t.Fatalf("metadata lost: %d %q", classified.ProviderHTTPStatus(), classified.ProviderErrorCode())
				}
				if at, ok := classified.RetryNotBefore(); !ok || at.IsZero() {
					t.Fatal("Retry-After lost")
				}
				requireSIWCDisplay(t, err, tc.code)
			})
		}
	}
}

// A plain HTTP error must not carry an explicit disposition: llmresilience stops
// at the first RetryDispositionError match and would skip its status defaults.
func TestNonSIWCHTTPErrorHasNoExplicitDisposition(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"error":{"code":"rate_limit_exceeded","message":%q}}`, siwcCanary)
	}))
	defer srv.Close()
	err := collectStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), testAllowLoopbackHTTP()), port.LLMRequest{Model: "test", Messages: []session.Message{session.NewUserMessage("hi")}})
	var meta *httpMetadataError
	if !errors.As(err, &meta) {
		t.Fatalf("want *httpMetadataError, got %T", err)
	}
	var classifiedErr port.RetryDispositionError
	if errors.As(err, &classifiedErr) {
		t.Fatalf("non-SIWC HTTP error must not implement RetryDisposition: %T", classifiedErr)
	}
}
