package openai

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
		{"response failed: bad request", 400, true},
		{"response failed: payload too large", 413, true},
		{"response failed: unsupported media type", 415, true},
		{"response failed: unprocessable entity", 422, true},
		{"response failed: unauthorized", 401, false},
		{"response failed: forbidden", 403, false},
		{"response failed: not found", 404, false},
		{"response failed: too many requests", 429, false},
		{"response failed: internal error", 500, false},
		{"response failed: maximum context length exceeded", 400, false},
	} {
		e := &responseStreamError{msg: tt.msg, status: tt.status}
		if got := e.ContentRejected(); got != tt.want {
			t.Errorf("ContentRejected() = %v for msg=%q status=%d, want %v", got, tt.msg, tt.status, tt.want)
		}
	}
	if (&responseStreamError{msg: "response failed: bad request", status: 400, paramOverflow: true}).ContentRejected() {
		t.Error("ContentRejected() = true for a parameter context overflow")
	}
}

func TestMediaEncodingRefusalIsContentRejection(t *testing.T) {
	_, err := userContentList(session.Message{Role: session.RoleUser, Parts: []session.Content{{Kind: session.MediaAudio, MIMEType: "audio/wav", Data: []byte("wav")}}})
	var rejection interface{ ContentRejected() bool }
	if !errors.As(err, &rejection) || !rejection.ContentRejected() {
		t.Fatalf("err = %v, want a content rejection", err)
	}
	var classified port.RetryDispositionError
	if !errors.As(err, &classified) || classified.RetryDisposition() != session.RetryDispositionPermanent {
		t.Fatalf("err = %v, want a permanent disposition", err)
	}
}
