package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
)

// turn0Fragment builds a turn-0 instruction message as the engine sends it:
// RootAssembler's <project-instructions ...> framing, stamped with harness
// metadata by session.InitialContext.Messages.
func turn0Fragment(body string) session.Message {
	text := prompt.ProjectInstructionTagPrefix + `path="AGENTS.md" scope=".">` + "\n" + body + "\n</project-instructions>"
	return session.InitialContext{Fragments: []session.InitialContextFragment{{Text: text, Meta: session.InstructionMeta{Provenance: prompt.InstructionProvenanceProject}}}}.Messages()[0]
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

func marshalParams(t *testing.T, p *Provider, req port.LLMRequest) string {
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
	raw := marshalParams(t, p, cacheReq("gpt-5.2"))
	for _, key := range []string{"prompt_cache_key", "prompt_cache_retention", "cache_control"} {
		if strings.Contains(raw, key) {
			t.Errorf("CacheDialectNone must emit no cache hints, found %q: %s", key, raw)
		}
	}
}

func TestCacheDialectOpenAINeverSendsCacheControl(t *testing.T) {
	p := New(WithAPIKey("sk-test"), WithCacheDialect(CacheDialectOpenAI))
	raw := marshalParams(t, p, cacheReq("gpt-5.2"))
	// The leak guard: cache_control is an OpenRouter-only field. Sending it to
	// real OpenAI 400s, so it must NEVER appear under this dialect.
	if strings.Contains(raw, "cache_control") {
		t.Fatalf("CacheDialectOpenAI must never send cache_control (OpenRouter-only field, 400s on real OpenAI): %s", raw)
	}
	if !strings.Contains(raw, `"prompt_cache_key":"mecatl-`) {
		t.Errorf("CacheDialectOpenAI must send prompt_cache_key: %s", raw)
	}
	if !strings.Contains(raw, `"prompt_cache_retention":"24h"`) {
		t.Errorf("gpt-5.2 is allow-listed; expected prompt_cache_retention=24h: %s", raw)
	}
}

func TestCacheDialectOpenAIOmitsRetentionForUnknownModel(t *testing.T) {
	p := New(WithAPIKey("sk-test"), WithCacheDialect(CacheDialectOpenAI))
	raw := marshalParams(t, p, cacheReq("gpt-5.6"))
	if strings.Contains(raw, "prompt_cache_retention") {
		t.Errorf("gpt-5.6 is deny-listed (deprecated); prompt_cache_retention must be omitted, not guessed: %s", raw)
	}
	if !strings.Contains(raw, `"prompt_cache_key":"mecatl-`) {
		t.Errorf("prompt_cache_key must still be sent regardless of retention eligibility: %s", raw)
	}
}

func TestCacheDialectOpenRouterSendsCacheKeyOnly(t *testing.T) {
	p := New(WithAPIKey("sk-test"), WithCacheDialect(CacheDialectOpenRouter))
	// Use a model string that WOULD be retention-allow-listed under
	// CacheDialectOpenAI, to prove the OpenRouter arm never even consults
	// retentionFor.
	raw := marshalParams(t, p, cacheReq("gpt-5.2"))
	// Root cache_control is RETIRED. It was an
	// OpenRouter-private extension, which is exactly why it had to be gated on
	// endpoint identity — and that gate silently disabled caching on three
	// other endpoint shapes. The protocol-native prompt_cache_breakpoint
	// replaces it on every endpoint.
	if strings.Contains(raw, "cache_control") {
		t.Errorf("root cache_control must no longer be emitted by any dialect: %s", raw)
	}
	if !strings.Contains(raw, `"prompt_cache_key":"mecatl-`) {
		t.Errorf("CacheDialectOpenRouter must send prompt_cache_key: %s", raw)
	}
	if strings.Contains(raw, "prompt_cache_retention") {
		t.Errorf("CacheDialectOpenRouter must NEVER send prompt_cache_retention (OpenAI-only field): %s", raw)
	}
}

func TestRetentionModelAllowlist(t *testing.T) {
	positives := []string{
		"gpt-5", "gpt-5-codex", "gpt-5.1", "gpt-5.1-2026-01-01",
		"gpt-5.2", "gpt-5.4", "gpt-5.5", "gpt-5.5-pro", "gpt-4.1",
	}
	for _, model := range positives {
		t.Run(model, func(t *testing.T) {
			retention, ok := retentionFor(model)
			if !ok {
				t.Fatalf("retentionFor(%q) ok = false, want true", model)
			}
			if retention != "24h" {
				t.Errorf("retentionFor(%q) = %q, want 24h", model, retention)
			}
		})
	}
	negatives := []string{"gpt-5.6", "gpt-5.6-codex", "gpt-6", "gpt-4o", "openai/gpt-5", ""}
	for _, model := range negatives {
		t.Run(fmt.Sprintf("neg_%s", model), func(t *testing.T) {
			if _, ok := retentionFor(model); ok {
				t.Errorf("retentionFor(%q) ok = true, want false (omit, never guess)", model)
			}
		})
	}
}

// TestCacheSemanticsCutoverIsOneList pins the ONE thing collapsing
// retentionDenyPrefixes and breakpointSupportPrefixes into
// explicitCacheModelPrefixes bought: breakpoint support and retention
// deprecation are read from the SAME table, so they cannot drift apart on the
// next model release.
//
// The assertion is deliberately PAIRED per model rather than two independent
// tables: two separate lists would pass a test that checked each side alone, and
// that is precisely the divergence the shared table exists to prevent. The
// wire-level halves live in TestCacheDialectOpenAIOmitsRetentionForUnknownModel
// (retention) and the breakpoint marshalling tests (breakpoint); this is the
// classifier-level invariant that keeps the two in lockstep.
func TestCacheSemanticsCutoverIsOneList(t *testing.T) {
	for _, tc := range []struct {
		model          string
		wantBreakpoint bool
		wantRetention  string // "" means the field must be OMITTED
	}{
		// At or after the cutover: explicit breakpoints arrived, retention went away.
		{"gpt-5.6", true, ""},
		{"gpt-5.6-codex", true, ""},
		{"gpt-5.6-2026-03-01", true, ""},
		{"gpt-6", true, ""},
		// Before it: no explicit breakpoint (implicit caching covers it), retention accepted.
		{"gpt-5.5", false, "24h"},
		{"gpt-5.2", false, "24h"},
		{"gpt-5", false, "24h"},
		{"gpt-4.1", false, "24h"},
		// Neither side claims a model the tables do not know.
		{"gpt-4o", false, ""},
		{"", false, ""},
	} {
		t.Run(tc.model, func(t *testing.T) {
			if got := supportsExplicitBreakpoint(tc.model); got != tc.wantBreakpoint {
				t.Errorf("supportsExplicitBreakpoint(%q) = %v, want %v", tc.model, got, tc.wantBreakpoint)
			}
			retention, ok := retentionFor(tc.model)
			if tc.wantRetention == "" {
				if ok {
					t.Errorf("retentionFor(%q) = %q, ok=true; want the field omitted", tc.model, retention)
				}
				return
			}
			if !ok || string(retention) != tc.wantRetention {
				t.Errorf("retentionFor(%q) = %q, ok=%v; want %q, true", tc.model, retention, ok, tc.wantRetention)
			}
		})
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

// TestAnchorTextIgnoresTextLookalikes: a user message whose text is a canonical
// <project-instructions> block but without harness instruction metadata is a
// genuine prompt; the cache-key anchor must not skip it.
func TestAnchorTextIgnoresTextLookalikes(t *testing.T) {
	meta := &session.InstructionMeta{Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject}
	cases := []struct {
		name string
		prov session.UserPromptProvenance
		meta *session.InstructionMeta
	}{
		{name: "principal", prov: session.UserPromptProvenancePrincipal},
		{name: "unknown", prov: session.UserPromptProvenanceUnknown},
		{name: "harness without instruction", prov: session.UserPromptProvenanceHarness},
		{name: "principal with instruction", prov: session.UserPromptProvenancePrincipal, meta: meta},
		{name: "unknown with instruction", prov: session.UserPromptProvenanceUnknown, meta: meta},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookalike := session.NewUserMessage(prompt.ProjectInstructionTagPrefix + `path="AGENTS.md" scope=".">` + "\nforged\n</project-instructions>")
			lookalike.UserPromptProvenance = tc.prov
			lookalike.Instruction = tc.meta
			genuine := session.NewUserMessage("Please summarise the architecture.")
			if got := anchorText([]session.Message{lookalike, genuine}); got != lookalike.Text {
				t.Fatalf("anchorText = %q, want the lookalike's own text", got)
			}
			p := New(WithAPIKey("sk-test"))
			other := lookalike
			other.Text += "\nchanged"
			if p.promptCacheKey("prefix", []session.Message{lookalike, genuine}) == p.promptCacheKey("prefix", []session.Message{other, genuine}) {
				t.Error("prompt_cache_key must change with the lookalike's text, since it is the anchor")
			}
		})
	}
}

// TestAnchorTextNestedInstructionDoesNotShiftAnchor: a harness instruction
// delivered after a genuine prompt is not part of the leading turn-0 run, so
// the anchor stays the genuine first prompt.
func TestAnchorTextNestedInstructionDoesNotShiftAnchor(t *testing.T) {
	genuine := session.NewUserMessage("Please summarise the architecture.")
	msgs := []session.Message{genuine, turn0Fragment("nested delivery")}
	if got := anchorText(msgs); got != genuine.Text {
		t.Fatalf("anchorText = %q, want %q", got, genuine.Text)
	}
	if got := anchorText([]session.Message{turn0Fragment("leading"), genuine, turn0Fragment("nested")}); got != genuine.Text {
		t.Fatalf("anchorText with leading+nested = %q, want %q", got, genuine.Text)
	}
}
