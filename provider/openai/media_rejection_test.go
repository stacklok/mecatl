package openai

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

func contentRejected(err error) bool {
	var rejection interface{ ContentRejected() bool }
	return errors.As(err, &rejection) && rejection.ContentRejected()
}

func imageRequest() port.LLMRequest {
	image := session.Content{Kind: session.MediaImage, MIMEType: "image/png", Data: []byte("png")}
	return port.LLMRequest{Model: "test", Messages: []session.Message{session.NewUserMessageWithParts("look", []session.Content{image})}}
}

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
		{"encrypted reasoning", "invalid_encrypted_content", "no", 400, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				fmt.Fprintf(w, `{"error":{"message":%q,"code":%q}}`, tt.msg, tt.code)
			}))
			defer srv.Close()
			p := New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP())
			err := collectStreamError(t, p, imageRequest())
			var meta interface{ ProviderHTTPStatus() int }
			if !errors.As(err, &meta) || meta.ProviderHTTPStatus() != tt.status {
				t.Fatalf("err = %v, want HTTP status %d", err, tt.status)
			}
			if got := contentRejected(err); got != tt.want {
				t.Errorf("ContentRejected() = %v, want %v (err %v)", got, tt.want, err)
			}
		})
	}
}

func TestInBandErrorContentRejected(t *testing.T) {
	for _, tt := range []struct {
		name, event string
		want        bool
	}{
		{"response.failed image code", `{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"invalid_image_format","message":"bad image"}}}`, true},
		{"error event image code", `{"type":"error","code":"image_too_large","message":"too large"}`, true},
		{"image code with overflow message", `{"type":"error","code":"invalid_image","message":"maximum context length exceeded"}`, false},
		{"other permanent code", `{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"invalid_prompt","message":"no"}}}`, false},
		{"transient code", `{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"server_error","message":"oops"}}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\n", tt.event)
			}))
			defer srv.Close()
			err := collectStreamError(t, New(WithAPIKey("synthetic"), WithBaseURL(srv.URL), testAllowLoopbackHTTP()), imageRequest())
			var streamErr *responseStreamError
			if !errors.As(err, &streamErr) {
				t.Fatalf("err = %v, want an in-band stream error", err)
			}
			if got := contentRejected(err); got != tt.want {
				t.Errorf("ContentRejected() = %v, want %v", got, tt.want)
			}
			if tt.want && streamErr.RetryDisposition() != session.RetryDispositionPermanent {
				t.Errorf("disposition = %v, want permanent", streamErr.RetryDisposition())
			}
		})
	}
}

func TestMediaEncodingRefusalIsContentRejection(t *testing.T) {
	_, err := userContentList(session.Message{Role: session.RoleUser, Parts: []session.Content{{Kind: session.MediaAudio, MIMEType: "audio/wav", Data: []byte("wav")}}})
	if !contentRejected(err) {
		t.Fatalf("err = %v, want a content rejection", err)
	}
	var classified port.RetryDispositionError
	if !errors.As(err, &classified) || classified.RetryDisposition() != session.RetryDispositionPermanent {
		t.Fatalf("err = %v, want a permanent disposition", err)
	}
}
