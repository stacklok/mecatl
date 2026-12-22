package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

const (
	prefixMismatchText = "messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. " +
		"Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \"drop_block\"."
	adaptiveModel = "claude-opus-5-6"
)

type prefixMismatchRequest struct {
	session string
	dropped bool
	betas   []string
	body    map[string]json.RawMessage
}

// prefixMismatchAPI answers like the Messages API for a conversation whose
// thinking no longer matches its prefix: 400 unless the request asks to drop the
// invalid blocks. reply, when set, overrides the answer.
type prefixMismatchAPI struct {
	mu       sync.Mutex
	requests []prefixMismatchRequest
	reply    func(n int, dropped bool) (status int, message string)
}

func (a *prefixMismatchAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	dropped := bytes.Contains(body["thinking"], []byte(`"block_binding":{"prefix_mismatch_behavior":"drop_block"}`))
	a.mu.Lock()
	a.requests = append(a.requests, prefixMismatchRequest{
		session: r.Header.Get(sessionIDHeaderName), dropped: dropped, betas: r.Header.Values("anthropic-beta"), body: body,
	})
	n := len(a.requests)
	a.mu.Unlock()
	status, message := http.StatusOK, ""
	if a.reply != nil {
		status, message = a.reply(n, dropped)
	} else if !dropped {
		status, message = http.StatusBadRequest, prefixMismatchText
	}
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, completedMessageSSE)
}

func (a *prefixMismatchAPI) dropped() []bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]bool, 0, len(a.requests))
	for _, r := range a.requests {
		out = append(out, r.dropped)
	}
	return out
}

func newPrefixMismatchProvider(t *testing.T, api *prefixMismatchAPI, opts ...Option) *Provider {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return New(append([]Option{WithAPIKey("k"), WithBaseURL(srv.URL), WithRequestOption(option.WithMaxRetries(0))}, opts...)...)
}

func streamOnce(t *testing.T, p *Provider, id session.SessionID, model string) error {
	t.Helper()
	ctx := t.Context()
	if id != "" {
		ctx = port.WithSessionID(ctx, id)
	}
	seq, err := p.Stream(ctx, port.LLMRequest{Model: model, Messages: []session.Message{
		session.NewUserMessage("hi"),
		session.NewAssistantMessage("hello", packReasoning([]reasoningBlock{{Kind: reasoningKindThinking, Thinking: "t", Signature: "sig"}}), nil),
		session.NewUserMessage("again"),
	}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	done := false
	for chunk, err := range seq {
		if err != nil {
			return err
		}
		done = done || chunk.Kind == port.ChunkDone
	}
	if !done {
		t.Fatal("stream ended without ChunkDone")
	}
	return nil
}

func TestPrefixMismatchRecoversAndIsRememberedPerConversation(t *testing.T) {
	api := &prefixMismatchAPI{}
	var notices []string
	p := newPrefixMismatchProvider(t, api, WithPrefixMismatchNotice(func(ctx context.Context) {
		id, _ := port.SessionIDFromContext(ctx)
		notices = append(notices, string(id))
	}))
	for _, step := range []struct {
		name  string
		id    session.SessionID
		model string
		want  []bool
	}{
		{"first failure is retried once", "a", adaptiveModel, []bool{false, true}},
		{"later turns go straight through", "a", adaptiveModel, []bool{true}},
		{"another session starts clean", "b", adaptiveModel, []bool{false, true}},
		{"another model starts clean", "a", "claude-sonnet-5-6", []bool{false, true}},
		{"no session id is never remembered", "", adaptiveModel, []bool{false, true}},
		{"no session id is retried again", "", adaptiveModel, []bool{false, true}},
	} {
		before := len(api.dropped())
		if err := streamOnce(t, p, step.id, step.model); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := api.dropped()[before:]; !slices.Equal(got, step.want) {
			t.Fatalf("%s: drop_block per request = %v, want %v", step.name, got, step.want)
		}
	}
	want := []string{"a", "b", "a", "", ""}
	if !slices.Equal(notices, want) {
		t.Fatalf("notices = %v, want %v", notices, want)
	}
}

func TestPrefixMismatchRetryChangesOnlyTheBinding(t *testing.T) {
	api := &prefixMismatchAPI{}
	p := newPrefixMismatchProvider(t, api, WithRequestOption(option.WithHeader("anthropic-beta", "caller-beta")))
	if err := streamOnce(t, p, "a", adaptiveModel); err != nil {
		t.Fatal(err)
	}
	first, second := api.requests[0], api.requests[1]
	if !slices.Equal(first.betas, []string{"caller-beta"}) {
		t.Fatalf("first betas = %v", first.betas)
	}
	if want := []string{"caller-beta", "thinking-binding-controls-2026-08-01"}; !slices.Equal(second.betas, want) {
		t.Fatalf("retry betas = %v, want %v", second.betas, want)
	}
	if first.session != "a" || second.session != "a" {
		t.Fatalf("session headers = %q, %q", first.session, second.session)
	}
	if got := string(second.body["thinking"]); !strings.Contains(got, `"type":"adaptive"`) || !strings.Contains(got, `"display":"summarized"`) {
		t.Fatalf("retry lost the thinking config: %s", got)
	}
	for _, field := range []string{"model", "max_tokens", "messages", "system", "tools", "stream"} {
		if a, b := first.body[field], second.body[field]; !bytes.Equal(a, b) {
			t.Errorf("retry changed %s: %s -> %s", field, a, b)
		}
	}
}

func TestPrefixMismatchLeavesOtherFailuresAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		model   string
		status  int
		message string
	}{
		{"invalid signature without the binding text", adaptiveModel, http.StatusBadRequest, "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{"binding text on another status", adaptiveModel, http.StatusInternalServerError, prefixMismatchText},
		{"model without adaptive thinking", "claude-haiku-4-5", http.StatusBadRequest, prefixMismatchText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &prefixMismatchAPI{reply: func(int, bool) (int, string) { return tc.status, tc.message }}
			err := streamOnce(t, newPrefixMismatchProvider(t, api), "a", tc.model)
			var sdkErr *sdk.Error
			if !errors.As(err, &sdkErr) || sdkErr.StatusCode != tc.status {
				t.Fatalf("err = %v, want status %d", err, tc.status)
			}
			if got := api.dropped(); !slices.Equal(got, []bool{false}) {
				t.Fatalf("drop_block per request = %v, want one plain request", got)
			}
		})
	}
}

func TestPrefixMismatchFailedRetryIsTerminalAndNotRemembered(t *testing.T) {
	const rejected = "thinking.adaptive.block_binding: Extra inputs are not permitted"
	api := &prefixMismatchAPI{reply: func(_ int, dropped bool) (int, string) {
		if dropped {
			return http.StatusBadRequest, rejected
		}
		return http.StatusBadRequest, prefixMismatchText
	}}
	noticed := 0
	p := newPrefixMismatchProvider(t, api, WithPrefixMismatchNotice(func(context.Context) { noticed++ }))
	for range 2 {
		var got *anthropicStreamError
		if err := streamOnce(t, p, "a", adaptiveModel); !errors.As(err, &got) || got.msg != rejected || got.RetryDisposition() != session.RetryDispositionPermanent {
			t.Fatalf("err = %v, want the permanent retry failure", err)
		}
	}
	if got := api.dropped(); !slices.Equal(got, []bool{false, true, false, true}) {
		t.Fatalf("drop_block per request = %v, want one retry per call and nothing remembered", got)
	}
	if noticed != 0 {
		t.Fatalf("notices = %d, want none without a recovery", noticed)
	}
}

func TestPrefixMismatchConversationsAreBounded(t *testing.T) {
	var set conversationSet
	key := func(i int) conversationKey {
		return conversationKey{id: session.SessionID(fmt.Sprint(i)), model: adaptiveModel}
	}
	for i := range maxMismatchedConversations + 1 {
		set.add(key(i))
		set.add(key(i))
	}
	if set.has(key(0)) || !set.has(key(1)) || !set.has(key(maxMismatchedConversations)) {
		t.Fatal("want only the oldest conversation evicted")
	}
	if len(set.members) != maxMismatchedConversations || len(set.order) != maxMismatchedConversations {
		t.Fatalf("size = %d/%d, want %d", len(set.members), len(set.order), maxMismatchedConversations)
	}
}

func TestPrefixMismatchConcurrentSessionsRace(t *testing.T) {
	api := &prefixMismatchAPI{}
	p := newPrefixMismatchProvider(t, api)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 3 {
				if err := streamOnce(t, p, session.SessionID(fmt.Sprint(i)), adaptiveModel); err != nil {
					t.Errorf("session %d: %v", i, err)
				}
			}
		})
	}
	wg.Wait()
	// Each session: one rejected request, one retry, two direct turns.
	if got := len(api.dropped()); got != 8*4 {
		t.Fatalf("requests = %d, want %d", got, 8*4)
	}
}
