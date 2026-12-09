package anthropic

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
		{"stream error: bad request", 400, true},
		{"stream error: payload too large", 413, true},
		{"stream error: unsupported media type", 415, true},
		{"stream error: unprocessable entity", 422, true},
		{"stream error: unauthorized", 401, false},
		{"stream error: forbidden", 403, false},
		{"stream error: not found", 404, false},
		{"stream error: too many requests", 429, false},
		{"stream error: internal error", 500, false},
		{"stream error: maximum context length exceeded", 400, false},
	} {
		e := &anthropicStreamError{msg: tt.msg, status: tt.status}
		if got := e.ContentRejected(); got != tt.want {
			t.Errorf("ContentRejected() = %v for msg=%q status=%d, want %v", got, tt.msg, tt.status, tt.want)
		}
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
