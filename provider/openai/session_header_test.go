package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

const completedResponseSSE = "event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":0,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"

func drainSessionHeaderStream(ctx context.Context, t *testing.T, p *Provider, model string) {
	t.Helper()
	seq, err := p.Stream(ctx, port.LLMRequest{Model: model, Messages: []session.Message{session.NewUserMessage("hi")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for _, err := range seq {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
	}
}

type sessionHeaderVector struct {
	Name          string `json:"name"`
	Value         string `json:"value"`
	Legal         bool   `json:"legal"`
	ProviderLegal *bool  `json:"provider_legal"`
}

func sessionHeaderVectors(t *testing.T) []sessionHeaderVector {
	t.Helper()
	data, err := os.ReadFile("testdata/session_header_values.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []sessionHeaderVector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func TestSessionHeaderLegalValueParity(t *testing.T) {
	if sessionIDHeaderName != "X-Mecatl-Session-ID" {
		t.Fatalf("sessionIDHeaderName = %q", sessionIDHeaderName)
	}
	for _, vector := range sessionHeaderVectors(t) {
		t.Run(vector.Name, func(t *testing.T) {
			expected := vector.Legal
			if vector.ProviderLegal != nil {
				expected = *vector.ProviderLegal
			}
			if got := validHTTPHeaderValue(vector.Value); got != expected {
				t.Errorf("validHTTPHeaderValue(%q) = %v, want retained provider decision %v", vector.Value, got, expected)
			}
		})
	}
}

func sessionHeaderFallbackRequest(model string) port.LLMRequest {
	assistant := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_bad", Blob: "opaque-blob"}}), nil)
	assistant.ReasoningItemID = "rs_bad"
	return port.LLMRequest{Model: model, Messages: []session.Message{session.NewUserMessage("hi"), assistant}}
}

func drainSessionHeaderFallbackStream(ctx context.Context, t *testing.T, p *Provider, model string) {
	t.Helper()
	seq, err := p.Stream(ctx, sessionHeaderFallbackRequest(model))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for _, err := range seq {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
	}
}

func TestProviderSessionHeaderExact(t *testing.T) {
	const id = "session/exact:42?node=a&b=c"
	headers := make(chan string, 4)
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get(sessionIDHeaderName)
		requests++
		if requests%2 == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The encrypted content for item rs_bad could not be verified. Reason: Encrypted content could not be decrypted or parsed"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedResponseSSE)
	}))
	defer srv.Close()
	p := New(WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP())
	ctx := port.WithSessionID(context.Background(), id)
	for range 2 {
		drainSessionHeaderFallbackStream(ctx, t, p, "model")
	}
	close(headers)
	if requests != 4 {
		t.Fatalf("request count = %d, want initial+fallback and retry+fallback", requests)
	}
	for got := range headers {
		if got != id {
			t.Errorf("session header = %q, want exact %q", got, id)
		}
	}
}

func TestProviderSessionHeaderOptional(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "absent", ctx: context.Background()},
		{name: "empty", ctx: port.WithSessionID(context.Background(), "")},
		{name: "illegal", ctx: port.WithSessionID(context.Background(), "bad\nid")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header <- r.Header.Get(sessionIDHeaderName)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedResponseSSE)
			}))
			defer srv.Close()
			drainSessionHeaderStream(tc.ctx, t, New(WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP()), "model")
			if got := <-header; got != "" {
				t.Errorf("optional session header = %q, want omitted", got)
			}
		})
	}
}

type sessionHeaderPairBarrier struct {
	mu      sync.Mutex
	waiting int
	gate    chan struct{}
}

func newSessionHeaderPairBarrier() *sessionHeaderPairBarrier {
	return &sessionHeaderPairBarrier{gate: make(chan struct{})}
}

func (b *sessionHeaderPairBarrier) wait(ctx context.Context) error {
	b.mu.Lock()
	gate := b.gate
	b.waiting++
	if b.waiting == 2 {
		b.waiting = 0
		b.gate = make(chan struct{})
		close(gate)
	}
	b.mu.Unlock()
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestProviderSessionHeaderConcurrentIsolationRace(t *testing.T) {
	var (
		mu       sync.Mutex
		captured = map[string]int{}
		barrier  = newSessionHeaderPairBarrier()
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := barrier.wait(r.Context()); err != nil {
			return
		}
		id := r.Header.Get(sessionIDHeaderName)
		mu.Lock()
		captured[id]++
		attempt := captured[id]
		mu.Unlock()
		if attempt%2 == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The encrypted content for item rs_bad could not be verified. Reason: Encrypted content could not be decrypted or parsed"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedResponseSSE)
	}))
	defer srv.Close()
	p := New(WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, id := range []session.SessionID{"session-one", "session-two"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 2 {
				drainSessionHeaderFallbackStream(port.WithSessionID(ctx, id), t, p, string(id))
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if captured["session-one"] != 4 || captured["session-two"] != 4 || len(captured) != 2 {
		t.Fatalf("captured session headers = %v, want initial/fallback and retry/fallback for each originating session only", captured)
	}
}
