package openaichat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
)

// turn0Fragment builds a RoleUser message matching
// prompt.IsInjectedTurn0Fragment via the canonical <project-instructions ...>
// block framing rendered by RootAssembler.
func turn0Fragment(body string) session.Message {
	return session.NewUserMessage(prompt.ProjectInstructionTagPrefix + `path="AGENTS.md" scope=".">` + "\n" + body + "\n</project-instructions>")
}

// cacheReq builds a small but non-trivial conversation (a leading turn-0
// fragment, a genuine user prompt, and an assistant reply) for the cache
// dialect test suite.
func cacheReq(model string) port.LLMRequest {
	return port.LLMRequest{
		Model:  model,
		System: prompt.Layered{StablePrefix: "You are a coding agent.", VolatileSuffix: "cwd: /repo"},
		Messages: []session.Message{
			turn0Fragment("follow the layering rules"),
			session.NewUserMessage("Please summarise the architecture."),
			session.NewAssistantMessage("Sure, looking now.", "", nil),
		},
	}
}

func marshalMethodParams(t *testing.T, p *Provider, req port.LLMRequest) string {
	t.Helper()
	params, err := p.buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return string(raw)
}

func TestCacheDialectNoneEmitsNoHints(t *testing.T) {
	p := New(WithAPIKey("sk-test")) // CacheDialect unset -> CacheDialectNone
	raw := marshalMethodParams(t, p, cacheReq("gpt-4o"))
	for _, key := range []string{"prompt_cache_key", "prompt_cache_retention", "cache_control"} {
		if strings.Contains(raw, key) {
			t.Errorf("CacheDialectNone must emit no cache hints, found %q: %s", key, raw)
		}
	}
}

func TestCacheDialectOpenAISendsPromptCacheKeyOnly(t *testing.T) {
	p := New(WithAPIKey("sk-test"), WithCacheDialect(CacheDialectOpenAI))
	raw := marshalMethodParams(t, p, cacheReq("gpt-4o"))
	if !strings.Contains(raw, `"prompt_cache_key":"mecatl-`) {
		t.Errorf("CacheDialectOpenAI must send prompt_cache_key: %s", raw)
	}
	// openaichat scopes NO retention gating and has no OpenRouter dialect at
	// all (Chat Completions has no request-root cache_control extension) —
	// neither must ever appear.
	if strings.Contains(raw, "prompt_cache_retention") {
		t.Errorf("openaichat must never send prompt_cache_retention (out of scope for this adapter): %s", raw)
	}
	if strings.Contains(raw, "cache_control") {
		t.Errorf("openaichat has no OpenRouter dialect; cache_control must never appear: %s", raw)
	}
}

func TestPromptCacheKeyStableAcrossTurns(t *testing.T) {
	p := New(WithAPIKey("sk-test"))
	prefix := "You are a coding agent."
	turn1 := []session.Message{session.NewUserMessage("Please summarise the architecture.")}
	turn2 := []session.Message{
		session.NewUserMessage("Please summarise the architecture."),
		session.NewAssistantMessage("Looking now.", "", nil),
		session.NewToolMessage(session.NewToolResult("call_1", "package a")),
	}
	key1 := p.promptCacheKey(prefix, turn1)
	key2 := p.promptCacheKey(prefix, turn2)
	if key1 != key2 {
		t.Errorf("prompt_cache_key changed as the conversation grew: %q != %q", key1, key2)
	}
}

func TestPromptCacheKeyDiffersPerConversation(t *testing.T) {
	p := New(WithAPIKey("sk-test"))
	prefix := "You are a coding agent."
	keyA := p.promptCacheKey(prefix, []session.Message{session.NewUserMessage("Task A: summarise the architecture.")})
	keyB := p.promptCacheKey(prefix, []session.Message{session.NewUserMessage("Task B: fix the flaky test.")})
	if keyA == keyB {
		t.Errorf("two different conversations must not share a prompt_cache_key: %q", keyA)
	}
}

func TestPromptCacheKeySkipsTurn0Fragments(t *testing.T) {
	p := New(WithAPIKey("sk-test"))
	prefix := "You are a coding agent."
	genuine := "Please summarise the architecture."
	withFragmentA := []session.Message{
		turn0Fragment("fragment body A"),
		session.NewUserMessage(genuine),
	}
	withFragmentB := []session.Message{
		turn0Fragment("a COMPLETELY different fragment body"),
		session.NewUserMessage(genuine),
	}
	keyA := p.promptCacheKey(prefix, withFragmentA)
	keyB := p.promptCacheKey(prefix, withFragmentB)
	if keyA != keyB {
		t.Errorf("prompt_cache_key must be derived from the genuine user turn, not the leading fragment: %q != %q", keyA, keyB)
	}
}

func TestPromptCacheKeyMemoUnderAlternatingPrefixes(t *testing.T) {
	p := New(WithAPIKey("sk-test"))
	msgs := []session.Message{session.NewUserMessage("Please summarise the architecture.")}
	prefixA := "You are a coding agent. Variant A."
	prefixB := "You are a coding agent. Variant B."
	keyA1 := p.promptCacheKey(prefixA, msgs)
	_ = p.promptCacheKey(prefixB, msgs) // evicts the single-slot memo
	keyA2 := p.promptCacheKey(prefixA, msgs)
	if keyA1 != keyA2 {
		t.Errorf("prompt_cache_key for prefix A must be stable across an intervening prefix-B call (memo churn must not corrupt correctness): %q != %q", keyA1, keyA2)
	}
	keyB1 := p.promptCacheKey(prefixB, msgs)
	keyB2 := p.promptCacheKey(prefixB, msgs)
	if keyB1 != keyB2 {
		t.Errorf("prompt_cache_key for prefix B must be stable across repeated calls: %q != %q", keyB1, keyB2)
	}
	if keyA1 == keyB1 {
		t.Errorf("different prefixes must not share a prompt_cache_key: %q", keyA1)
	}
}

// BenchmarkPromptCacheKey measures the steady-state cost of promptCacheKey —
// repeated calls with the SAME StablePrefix (the common case: it is
// byte-identical across every turn of one Engine.Run), which should hit the
// single-slot memo and pay only a string-equality memcmp plus one anchor hash
// per call.
func BenchmarkPromptCacheKey(b *testing.B) {
	p := New(WithAPIKey("sk-test"))
	prefix := strings.Repeat("You are a careful coding agent. Follow the repository's layering rules. ", 200)
	msgs := []session.Message{session.NewUserMessage("Please summarise the architecture.")}
	var sink string
	b.ReportAllocs()
	for b.Loop() {
		sink = p.promptCacheKey(prefix, msgs)
	}
	_ = sink
}
