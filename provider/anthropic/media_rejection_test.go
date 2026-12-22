package anthropic

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

func TestHTTPErrorContentRejected(t *testing.T) {
	for _, tt := range []struct {
		name, msg string
		status    int
		want      bool
	}{
		{"bad request", "image input is not supported", 400, true},
		{"payload too large", "too large", 413, true},
		{"unsupported media type", "unsupported", 415, true},
		{"unprocessable entity", "unprocessable", 422, true},
		{"unauthorized", "no", 401, false},
		{"forbidden", "no", 403, false},
		{"not found", "no", 404, false},
		{"too many requests", "slow down", 429, false},
		{"internal error", "oops", 500, false},
		{"overflow message", "maximum context length exceeded", 400, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, tt.msg)
			}))
			defer srv.Close()
			err := displayStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), WithRequestOption(option.WithMaxRetries(0))))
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
	_, err := userBlocks(session.Message{Role: session.RoleUser, Parts: []session.Content{{Kind: session.MediaAudio, MIMEType: "audio/wav", Data: []byte("wav")}}})
	var rejection interface{ ContentRejected() bool }
	if !errors.As(err, &rejection) || !rejection.ContentRejected() {
		t.Fatalf("err = %v, want a content rejection", err)
	}
	var classified port.RetryDispositionError
	if !errors.As(err, &classified) || classified.RetryDisposition() != session.RetryDispositionPermanent {
		t.Fatalf("err = %v, want a permanent disposition", err)
	}
}
