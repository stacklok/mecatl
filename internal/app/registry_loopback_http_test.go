package app

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/provider/openai"
	"github.com/stacklok/mecatl/provider/openaichat"
)

func TestIsLoopbackHTTPBaseURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"http://127.0.0.1:14000/v1", true},
		{"http://127.0.0.2:8080/v1", true},
		{"http://localhost:11434/v1", true},
		{"HTTP://LOCALHOST/v1", true},
		{"http://[::1]:8080/v1", true},
		{"", false},
		{"https://127.0.0.1:14000/v1", false},
		{"https://localhost:8080/v1", false},
		{"http://example.invalid/v1", false},
		{"http://localhost.attacker.invalid/v1", false},
		{"http://10.0.0.1:8080/v1", false},
		{"http:opaque", false},
	}
	for _, tc := range cases {
		if got := isLoopbackHTTPBaseURL(tc.raw); got != tc.want {
			t.Errorf("isLoopbackHTTPBaseURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestRemotePlaintextHTTPRejectedBeforeDispatch(t *testing.T) {
	const remoteURL = "http://remote.example.invalid/v1"
	req := port.LLMRequest{Model: "gpt-test", Messages: []session.Message{session.NewUserMessage("hi")}}

	t.Run("openai-responses", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			t.Error("remote plaintext HTTP request reached transport")
			return nil, context.Canceled
		})}
		entry := newOpenAICompatEntry(Config{LLMMaxAttempts: 1}, providerOpenAI, "secret-key", remoteURL, openai.WithHTTPClient(client))
		seq, err := entry.provider.Stream(context.Background(), req)
		if err == nil && seq != nil {
			for _, streamErr := range seq {
				if streamErr != nil {
					err = streamErr
				}
			}
		}
		if err == nil {
			t.Fatal("expected error for remote plaintext HTTP endpoint")
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("transport calls = %d, want 0", got)
		}
	})

	t.Run("openai-chat-completions", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			t.Error("remote plaintext HTTP request reached transport")
			return nil, context.Canceled
		})}
		entry := newOpenCodeEntry(Config{LLMMaxAttempts: 1}, providerOpenCode, "secret-key", remoteURL, openaichat.WithHTTPClient(client))
		seq, err := entry.provider.Stream(context.Background(), req)
		if err == nil && seq != nil {
			for _, streamErr := range seq {
				if streamErr != nil {
					err = streamErr
				}
			}
		}
		if err == nil {
			t.Fatal("expected error for remote plaintext HTTP endpoint")
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("transport calls = %d, want 0", got)
		}
	})
}
