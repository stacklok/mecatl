package openaichat

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

func TestHTTPErrorContentRejected(t *testing.T) {
	for _, tt := range []struct {
		name, code, msg string
		status          int
		want            bool
	}{
		{"bad request", "", "image input is not supported", 400, true},
		{"payload too large", "", "too large", 413, true},
		{"unsupported media type", "", "unsupported", 415, true},
		{"unprocessable entity", "", "unprocessable", 422, true},
		{"unauthorized", "", "no", 401, false},
		{"forbidden", "", "no", 403, false},
		{"not found", "", "no", 404, false},
		{"too many requests", "", "slow down", 429, false},
		{"internal error", "", "oops", 500, false},
		{"overflow message", "", "maximum context length exceeded", 400, false},
		{"overflow code", "context_length_exceeded", "too long", 400, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				fmt.Fprintf(w, `{"error":{"message":%q,"code":%q}}`, tt.msg, tt.code)
			}))
			defer srv.Close()
			err := displayStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()))
			var meta interface{ ProviderHTTPStatus() int }
			if !errors.As(err, &meta) || meta.ProviderHTTPStatus() != tt.status {
				t.Fatalf("err = %v, want HTTP status %d", err, tt.status)
			}
			var rejection interface{ ContentRejected() bool }
			if got := errors.As(err, &rejection) && rejection.ContentRejected(); got != tt.want {
				t.Errorf("ContentRejected() = %v, want %v (err %v)", got, tt.want, err)
			}
		})
	}
}

func TestMediaEncodingRefusalIsContentRejection(t *testing.T) {
	_, err := userContent(session.Message{Role: session.RoleUser, Parts: []session.Content{{Kind: session.MediaAudio, MIMEType: "audio/wav", URL: "https://example.com/a.wav"}}})
	var rejection interface{ ContentRejected() bool }
	if !errors.As(err, &rejection) || !rejection.ContentRejected() {
		t.Fatalf("err = %v, want a content rejection", err)
	}
	var classified port.RetryDispositionError
	if !errors.As(err, &classified) || classified.RetryDisposition() != session.RetryDispositionPermanent {
		t.Fatalf("err = %v, want a permanent disposition", err)
	}
}
