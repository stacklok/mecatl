package anthropic

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// prefixMismatchMessage identifies the 400 Anthropic returns when a replayed
// thinking block no longer matches the system prompt, tools and messages that
// preceded it when it was produced. Anthropic documents this sentence as the only
// way to recognise the error: its type is the generic invalid_request_error, and
// the rest of the message can change.
const prefixMismatchMessage = "The block is bound to a different conversation"

// maxMismatchedConversations bounds what one Provider remembers. An evicted
// conversation pays one more rejected request and is then remembered again.
const maxMismatchedConversations = 1024

// WithPrefixMismatchNotice registers a callback for each conversation that starts
// dropping thinking blocks because its prompt prefix changed. The recovery is
// otherwise invisible, and it costs the model its earlier reasoning, so composition
// uses this to report it. The callback receives the request context. It must be
// safe for concurrent use.
func WithPrefixMismatchNotice(notice func(ctx context.Context)) Option {
	return func(c *config) { c.prefixMismatchNotice = notice }
}

// isPrefixMismatch reports whether err is the prefix-check rejection. The API
// raises it before any output, so the request is safe to send again.
func isPrefixMismatch(err error) bool {
	var sdkErr *sdk.Error
	return errors.As(err, &sdkErr) && sdkErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(anthropicHTTPErrorMessage(sdkErr), prefixMismatchMessage)
}

// dropMismatchedBlocks asks the API to drop the thinking blocks that fail the
// prefix check instead of rejecting the request. Everything else in the request
// stays byte-identical. The header is added, not set, to keep a caller's own betas.
func dropMismatchedBlocks() []option.RequestOption {
	return []option.RequestOption{
		option.WithHeaderAdd("anthropic-beta", sdk.AnthropicBetaThinkingBindingControls2026_08_01),
		option.WithJSONSet("thinking.block_binding.prefix_mismatch_behavior", sdk.BetaThinkingPrefixMismatchBehaviorDropBlock),
	}
}

// openStream sends params and recovers once from a prefix mismatch.
//
// A mismatch is permanent for a conversation: the changed prefix is replayed on
// every later turn. So the conversation keeps dropping the invalid blocks from then
// on, while every other conversation keeps the strict check. The choice lives in
// memory only: after a restart, one more rejected request restores it.
//
// Only adaptive thinking is eligible, because the API refuses the setting when
// thinking is off.
func (p *Provider) openStream(ctx context.Context, params sdk.MessageNewParams, opts []option.RequestOption) *ssestream.Stream[sdk.MessageStreamEventUnion] {
	if params.Thinking.OfAdaptive == nil {
		return p.client.NewStreaming(ctx, params, opts...)
	}
	id, _ := port.SessionIDFromContext(ctx)
	key := conversationKey{id: id, model: params.Model}
	dropping := slices.Concat(opts, dropMismatchedBlocks())
	if p.mismatched.has(key) {
		return p.client.NewStreaming(ctx, params, dropping...)
	}
	stream := p.client.NewStreaming(ctx, params, opts...)
	if !isPrefixMismatch(stream.Err()) {
		return stream
	}
	_ = stream.Close()
	stream = p.client.NewStreaming(ctx, params, dropping...)
	// Remember only what worked: an endpoint that rejects the setting must not
	// change what later turns send.
	if stream.Err() == nil {
		p.mismatched.add(key)
		if p.prefixMismatchNotice != nil {
			p.prefixMismatchNotice(ctx)
		}
	}
	return stream
}

// conversationKey scopes the recovery to one session on one model. Models differ
// in which thinking blocks they check.
type conversationKey struct {
	id    session.SessionID
	model string
}

// conversationSet is a bounded, concurrency-safe set that evicts its oldest entry.
// The zero value is ready to use.
type conversationSet struct {
	mu      sync.Mutex
	members map[conversationKey]struct{}
	order   []conversationKey
}

// add remembers key. A request without a session id is not a conversation, so it
// is never remembered.
func (s *conversationSet) add(key conversationKey) {
	if key.id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.members[key]; ok {
		return
	}
	if s.members == nil {
		s.members = make(map[conversationKey]struct{})
	}
	if len(s.order) == maxMismatchedConversations {
		delete(s.members, s.order[0])
		s.order = slices.Delete(s.order, 0, 1)
	}
	s.members[key] = struct{}{}
	s.order = append(s.order, key)
}

func (s *conversationSet) has(key conversationKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.members[key]
	return ok
}
