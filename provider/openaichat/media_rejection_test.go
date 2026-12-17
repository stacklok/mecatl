package openaichat

import (
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

func TestStreamErrorContentRejected(t *testing.T) {
	for _, tt := range []struct {
		msg    string
		status int
		want   bool
	}{
		{"request failed: bad request", 400, true},
		{"request failed: payload too large", 413, true},
		{"request failed: unsupported media type", 415, true},
		{"request failed: unprocessable entity", 422, true},
		{"request failed: unauthorized", 401, false},
		{"request failed: forbidden", 403, false},
		{"request failed: not found", 404, false},
		{"request failed: too many requests", 429, false},
		{"request failed: internal error", 500, false},
		{"request failed: maximum context length exceeded", 400, false},
	} {
		e := &openaichatStreamError{msg: tt.msg, status: tt.status}
		if got := e.ContentRejected(); got != tt.want {
			t.Errorf("ContentRejected() = %v for msg=%q status=%d, want %v", got, tt.msg, tt.status, tt.want)
		}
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
