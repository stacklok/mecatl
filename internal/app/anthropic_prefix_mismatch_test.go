package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/fstools"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// prefixCheckingAPI applies Anthropic's prefix check to messages: a thinking block
// is valid only behind the exact messages it was produced from. Its signature is a
// digest of them. It scripts one file read per turn, then a final answer.
type prefixCheckingAPI struct {
	reads []string

	mu       sync.Mutex
	statuses []int
}

func (a *prefixCheckingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type block struct {
		Type      string          `json:"type"`
		Text      string          `json:"text,omitempty"`
		Signature string          `json:"signature,omitempty"`
		Content   json.RawMessage `json:"content,omitempty"`
	}
	var body struct {
		Thinking struct {
			BlockBinding struct {
				Behavior string `json:"prefix_mismatch_behavior"`
			} `json:"block_binding"`
		} `json:"thinking"`
		Messages []struct {
			Role    string  `json:"role"`
			Content []block `json:"content"`
		} `json:"messages"`
	}
	raw, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	prefix, turns, mismatch := sha256.New(), 0, false
	for _, m := range body.Messages {
		if m.Role == "assistant" {
			turns++
		}
		for _, b := range m.Content {
			if b.Type == "thinking" {
				mismatch = mismatch || b.Signature != fmt.Sprintf("%x", prefix.Sum(nil))
				continue
			}
			// cache_control is not decoded, so moving it is not a change.
			_ = json.NewEncoder(prefix).Encode([]any{m.Role, b})
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if mismatch && body.Thinking.BlockBinding.Behavior != "drop_block" {
		a.statuses = append(a.statuses, http.StatusBadRequest)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid signature in thinking block. The block is bound to a different conversation."}}`)
		return
	}
	a.statuses = append(a.statuses, http.StatusOK)
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(kind, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data) }
	event("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
	event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`)
	event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"%x"}}`, prefix.Sum(nil)))
	event("content_block_stop", `{"type":"content_block_stop","index":0}`)
	stop := "end_turn"
	if turns < len(a.reads) {
		stop = "tool_use"
		args, _ := json.Marshal(map[string]string{"path": a.reads[turns]})
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_%d","name":"Read","input":{}}}`, turns))
		event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":%q}}`, args))
	} else {
		event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
		event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`)
	}
	event("content_block_stop", `{"type":"content_block_stop","index":1}`)
	event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":1}}`, stop))
	event("message_stop", `{"type":"message_stop"}`)
}

// TestAnthropicRunSurvivesNestedInstructions covers issue #3421 through the real
// provider factory: a nested AGENTS.md found mid-run changes the prompt prefix, and
// the run must finish instead of ending on a permanent 400.
func TestAnthropicRunSurvivesNestedInstructions(t *testing.T) {
	const notice = "prompt prefix changed; dropping earlier thinking blocks for this session"
	for _, tc := range []struct {
		name   string
		nested bool
		want   []int
	}{
		{"unchanged prefix keeps the strict check", false, []int{200, 200, 200, 200}},
		{"nested AGENTS.md costs one rejected request", true, []int{200, 200, 400, 200, 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &prefixCheckingAPI{reads: []string{"a.txt", "engine/b.txt", "a.txt"}}
			srv := httptest.NewServer(api)
			defer srv.Close()
			ws := memfs.NewWorkspace("/ws")
			files := map[string]string{"AGENTS.md": "root", "a.txt": "a", "engine/b.txt": "b"}
			if tc.nested {
				files["engine/AGENTS.md"] = "nested"
			}
			for name, content := range files {
				if err := ws.Write(t.Context(), name, []byte(content)); err != nil {
					t.Fatal(err)
				}
			}
			diag := &recordingDiag{}
			entry := newAnthropicEntryFor(Config{Diagnostics: diag, LLMMaxAttempts: 1}, providerAnthropic, "sk-test", srv.URL, newLiveMetaStore(), false)
			catalog := tool.NewCatalog()
			catalog.MustRegister(fstools.ReadTool{})
			engine := agent.NewEngine(agent.Deps{
				LLM: entry.provider, Model: "claude-opus-5-6", Catalog: catalog,
				Policy:       permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
				Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", SourcePrefix: "."},
			})
			ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
			sess := session.New("prefix", session.ModeDefault, ref, session.Limits{}, time.Unix(0, 0))
			var result *session.ResultPayload
			for ev := range engine.Run(t.Context(), sess, tool.MustEnvironment(ref, ws, memledger.New(), nil), agent.RunRequest{Text: "go"}).Events() {
				if ev.Type == session.EvResult {
					result = ev.Result
				}
			}
			if result == nil || result.Stop != session.StopEndTurn || result.Text != "done" {
				t.Fatalf("result = %+v, want a completed run", result)
			}
			if !slices.Equal(api.statuses, tc.want) {
				t.Fatalf("statuses = %v, want %v", api.statuses, tc.want)
			}
			if got := diag.has(notice); got != tc.nested {
				t.Fatalf("notice logged = %v, want %v", got, tc.nested)
			}
			if id, ok := diag.attr("session"); tc.nested && (!ok || id != "prefix") {
				t.Fatalf("notice session = %v, want prefix", id)
			}
		})
	}
}
