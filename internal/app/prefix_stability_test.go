package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/memory"
)

// prefixRequests records every model request across the Builds of one test.
type prefixRequests struct {
	mu       sync.Mutex
	requests []port.LLMRequest
}

func (r *prefixRequests) provider(turns ...mockllm.Turn) *mockllm.Provider {
	return mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.requests = append(r.requests, req)
	})}, turns...)
}

func (r *prefixRequests) all() []port.LLMRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]port.LLMRequest(nil), r.requests...)
}

// assertRequestsAppendOnly requires every request to keep the previous
// request's system prompt and tools and extend its messages byte-for-byte.
func assertRequestsAppendOnly(t *testing.T, requests []port.LLMRequest) {
	t.Helper()
	for i := 1; i < len(requests); i++ {
		prev, curr := requests[i-1], requests[i]
		if curr.System != prev.System {
			t.Fatalf("request %d: system prompt changed:\nprev=%+v\ncurr=%+v", i, prev.System, curr.System)
		}
		if !reflect.DeepEqual(curr.Tools, prev.Tools) {
			t.Fatalf("request %d: tool definitions changed", i)
		}
		if len(curr.Messages) < len(prev.Messages) {
			t.Fatalf("request %d: shrank from %d to %d messages", i, len(prev.Messages), len(curr.Messages))
		}
		for j := range prev.Messages {
			if !reflect.DeepEqual(curr.Messages[j], prev.Messages[j]) {
				t.Fatalf("request %d: message %d rewritten:\nprev=%+v\ncurr=%+v", i, j, prev.Messages[j], curr.Messages[j])
			}
		}
	}
}

// prefixIndices returns the indices of request messages containing text.
func prefixIndices(req port.LLMRequest, text string) []int {
	var out []int
	for i, m := range req.Messages {
		if strings.Contains(m.Text, text) {
			out = append(out, i)
		}
	}
	return out
}

func prefixTag(file, scope string) string {
	return fmt.Sprintf(`%spath=%q scope=%q>`, prompt.ProjectInstructionTagPrefix, file, scope)
}

func prefixRead(id, path string) mockllm.Turn {
	return mockllm.ToolCallTurn(session.ToolCall{ID: session.ToolCallID(id), Name: "Read", Args: json.RawMessage(fmt.Sprintf(`{"path":%q}`, path))})
}

func prefixWriteTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func prefixMemTree(t *testing.T, files map[string]string) *memfs.Workspace {
	t.Helper()
	ws := memfs.NewWorkspace("/source-" + t.Name())
	for name, body := range files {
		if err := ws.Write(t.Context(), name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// prefixSettings selects the named instruction sources in combine mode.
func prefixSettings(t *testing.T, sources ...string) string {
	t.Helper()
	list := strings.Join(sources, ", ")
	file := filepath.Join(t.TempDir(), "settings.yaml")
	body := fmt.Sprintf(`harness_context:
  enabled_sources: [%s]
  kinds:
    instructions: {sources: [%s], mode: combine}
    commands: {sources: [], mode: combine}
    rules: {sources: [], mode: combine}
    skills: {sources: [], mode: combine}
    agent_defs: {sources: [], mode: combine}
`, list, list)
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func prefixSource(id string, source *memfs.Workspace, execPrefix session.SourcePath) HarnessSourceRegistration[prompt.InstructionAssembler] {
	return HarnessSourceRegistration[prompt.InstructionAssembler]{ID: HarnessSourceID(id), Provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, Bind: func(context.Context, HarnessSourceScope) (prompt.InstructionAssembler, func() error, error) {
		return prompt.RootAssembler{Source: source, SourceID: id, ExecPrefix: execPrefix}, nil, nil
	}}
}

// prefixBuild builds with test-owned store, memory, and user-model directories
// so the cold reload sees the same persisted state.
func prefixBuild(t *testing.T, cfg Config) *Built {
	t.Helper()
	cfg.UseMock, cfg.Headless, cfg.NoSoul, cfg.NoShell, cfg.AllowAllTools, cfg.GuardrailsDisabled = true, true, true, true, true, true
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return built
}

func prefixRunOK(t *testing.T, built *Built, id session.SessionID, text string) {
	t.Helper()
	events := harnessRun(t, built, t.Context(), id, text)
	for _, ev := range events {
		if ev.Type == session.EvToolResult && ev.ToolResult != nil && ev.ToolResult.IsError {
			t.Fatalf("tool failed: %+v", ev.ToolResult)
		}
		if ev.Type == session.EvResult && ev.Result.Stop != session.StopEndTurn {
			t.Fatalf("run %q stopped %q: %v", text, ev.Result.Stop, events)
		}
	}
}

func persistedInstructionMetas(t *testing.T, built *Built, id session.SessionID) []session.InstructionMeta {
	t.Helper()
	sess, err := built.Service.LoadSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []session.InstructionMeta
	for _, m := range sess.Conversation.Messages {
		if m.Instruction != nil && !m.Instruction.IsNotice() {
			out = append(out, *m.Instruction)
		}
	}
	return out
}

// TestRequestPrefixIsAppendOnly drives nested project-instruction delivery
// through the real internal/app composition (Build, harness instruction
// sources, the session service, and its on-disk store) across turns, Reopen,
// on-disk edits, and cold reloads, asserting each request extends the previous
// one byte-for-byte.
func TestRequestPrefixIsAppendOnly(t *testing.T) {
	t.Run("default source across reopen, disk edit, and cold reload", func(t *testing.T) {
		workspace, storeDir, memoryDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		prefixWriteTree(t, workspace, map[string]string{
			"AGENTS.md": "APP-ROOT-RULES", "engine/AGENTS.md": "APP-ENGINE-RULES", "engine/sub/AGENTS.md": "APP-SUB-RULES",
			"engine/foo.go": "package foo", "engine/bar.go": "package bar", "engine/sub/baz.go": "package baz", "engine/qux.go": "package qux",
		})
		rec := &prefixRequests{}
		cfg := func(provider *mockllm.Provider) Config {
			return Config{Workspace: workspace, StoreDir: storeDir, MemoryDir: memoryDir, UserModelDir: userModelDir, TrustProject: true, MockProvider: provider}
		}
		built := prefixBuild(t, cfg(rec.provider(
			prefixRead("r1", "engine/foo.go"), mockllm.TextTurn("done1"),
			mockllm.ToolCallTurn(
				session.ToolCall{ID: "r2", Name: "Read", Args: json.RawMessage(`{"path":"engine/bar.go"}`)},
				session.ToolCall{ID: "r3", Name: "Read", Args: json.RawMessage(`{"path":"engine/sub/baz.go"}`)}),
			mockllm.TextTurn("done2"))))
		id := harnessCreate(t, built, t.Context())
		prefixRunOK(t, built, id, "one")
		if err := os.WriteFile(filepath.Join(workspace, "engine/AGENTS.md"), []byte("MUTATED ON DISK"), 0o600); err != nil {
			t.Fatal(err)
		}
		prefixRunOK(t, built, id, "two")
		built.Close()

		cold := prefixBuild(t, cfg(rec.provider(prefixRead("r4", "engine/qux.go"), mockllm.TextTurn("done3"))))
		defer cold.Close()
		prefixRunOK(t, cold, id, "three")

		requests := rec.all()
		if len(requests) != 6 {
			t.Fatalf("requests = %d, want 6", len(requests))
		}
		assertRequestsAppendOnly(t, requests)
		for i, req := range requests {
			if got := prefixIndices(req, "APP-ROOT-RULES"); !reflect.DeepEqual(got, []int{0}) || !strings.HasPrefix(req.Messages[0].Text, prefixTag("AGENTS.md", ".")) {
				t.Fatalf("request %d: root AGENTS.md at %v, want only the turn-0 fragment", i, got)
			}
			if want := map[bool]int{true: 1, false: 0}[i >= 1]; len(prefixIndices(req, "APP-ENGINE-RULES")) != want {
				t.Fatalf("request %d: engine/AGENTS.md delivered %v, want %d", i, prefixIndices(req, "APP-ENGINE-RULES"), want)
			}
			if want := map[bool]int{true: 1, false: 0}[i >= 3]; len(prefixIndices(req, "APP-SUB-RULES")) != want {
				t.Fatalf("request %d: engine/sub/AGENTS.md delivered %v, want %d", i, prefixIndices(req, "APP-SUB-RULES"), want)
			}
			if len(prefixIndices(req, "MUTATED ON DISK")) != 0 {
				t.Fatalf("request %d: on-disk edit replaced delivered guidance", i)
			}
		}
		for i, tag := range map[int]string{1: prefixTag("engine/AGENTS.md", "engine"), 3: prefixTag("engine/sub/AGENTS.md", "engine/sub")} {
			msgs := requests[i].Messages
			if last := msgs[len(msgs)-1]; !strings.HasPrefix(last.Text, tag) || msgs[len(msgs)-2].Role != session.RoleTool {
				t.Fatalf("request %d: nested guidance not appended after the tool result: %+v", i, msgs)
			}
		}
		if len(requests[5].Messages) != len(requests[4].Messages)+2 {
			t.Fatalf("cold reload re-delivered guidance: %+v", requests[5].Messages[len(requests[4].Messages):])
		}
		if metas := persistedInstructionMetas(t, cold, id); len(metas) != 2 || metas[0].File != "engine/AGENTS.md" || metas[1].File != "engine/sub/AGENTS.md" {
			t.Fatalf("persisted nested instructions = %+v", metas)
		}
	})

	t.Run("combine sources with the same relative path", func(t *testing.T) {
		a := prefixMemTree(t, map[string]string{"AGENTS.md": "A-ROOT", "engine/AGENTS.md": "A-ENGINE"})
		b := prefixMemTree(t, map[string]string{"AGENTS.md": "B-ROOT", "engine/AGENTS.md": "B-ENGINE"})
		workspace, storeDir, memoryDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		prefixWriteTree(t, workspace, map[string]string{"engine/foo.go": "package foo", "engine/bar.go": "package bar"})
		settings := prefixSettings(t, "a", "b")
		rec := &prefixRequests{}
		cfg := func(provider *mockllm.Provider) Config {
			return Config{Workspace: workspace, StoreDir: storeDir, MemoryDir: memoryDir, UserModelDir: userModelDir, TrustProject: true, MockProvider: provider,
				PermissionConfigs: []string{settings}, HarnessInstructionSources: []HarnessSourceRegistration[prompt.InstructionAssembler]{prefixSource("a", a, "."), prefixSource("b", b, ".")}}
		}
		built := prefixBuild(t, cfg(rec.provider(prefixRead("r1", "engine/foo.go"), mockllm.TextTurn("done1"))))
		id := harnessCreate(t, built, t.Context())
		prefixRunOK(t, built, id, "one")
		before := persistedInstructionMetas(t, built, id)
		built.Close()

		cold := prefixBuild(t, cfg(rec.provider(prefixRead("r2", "engine/bar.go"), mockllm.TextTurn("done2"))))
		defer cold.Close()
		prefixRunOK(t, cold, id, "two")

		requests := rec.all()
		if len(requests) != 4 {
			t.Fatalf("requests = %d, want 4", len(requests))
		}
		assertRequestsAppendOnly(t, requests)
		for i, req := range requests {
			for _, text := range []string{"A-ROOT", "B-ROOT"} {
				if got := prefixIndices(req, text); len(got) != 1 || got[0] > 1 {
					t.Fatalf("request %d: %s at %v, want once in the turn-0 fragments", i, text, got)
				}
			}
			for _, text := range []string{"A-ENGINE", "B-ENGINE"} {
				if want := map[bool]int{true: 1, false: 0}[i >= 1]; len(prefixIndices(req, text)) != want {
					t.Fatalf("request %d: %s delivered %v, want %d", i, text, prefixIndices(req, text), want)
				}
			}
		}
		if len(requests[3].Messages) != len(requests[2].Messages)+2 {
			t.Fatalf("cold reload re-delivered a combine source: %+v", requests[3].Messages[len(requests[2].Messages):])
		}
		after := persistedInstructionMetas(t, cold, id)
		if len(before) != 2 || !reflect.DeepEqual(after, before) {
			t.Fatalf("persisted nested instructions before=%+v after=%+v", before, after)
		}
		x, y := before[0], before[1]
		if x.File != "engine/AGENTS.md" || y.File != "engine/AGENTS.md" || x.SourceID == "" || y.SourceID == "" || x.SourceID == y.SourceID {
			t.Fatalf("combine sources collided: %+v %+v", x, y)
		}
	})

	t.Run("source prefix maps nested scopes to execution paths", func(t *testing.T) {
		source := prefixMemTree(t, map[string]string{"AGENTS.md": "PFX-ROOT", "website/AGENTS.md": "PFX-WEB", "website/src/AGENTS.md": "PFX-SRC"})
		workspace, storeDir, memoryDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		prefixWriteTree(t, workspace, map[string]string{"src/app.go": "package app", "src/other.go": "package app"})
		rec := &prefixRequests{}
		built := prefixBuild(t, Config{Workspace: workspace, StoreDir: storeDir, MemoryDir: memoryDir, UserModelDir: userModelDir, TrustProject: true,
			PermissionConfigs: []string{prefixSettings(t, "source")}, HarnessInstructionSources: []HarnessSourceRegistration[prompt.InstructionAssembler]{prefixSource("source", source, "website")},
			MockProvider: rec.provider(prefixRead("r1", "src/app.go"), mockllm.TextTurn("done1"), prefixRead("r2", "src/other.go"), mockllm.TextTurn("done2"))})
		defer built.Close()
		id := harnessCreate(t, built, t.Context())
		prefixRunOK(t, built, id, "one")
		prefixRunOK(t, built, id, "two")

		requests := rec.all()
		if len(requests) != 4 {
			t.Fatalf("requests = %d, want 4", len(requests))
		}
		assertRequestsAppendOnly(t, requests)
		unmappedRootTag := `<project-instructions scope=".">`
		rootTag := prefixTag("AGENTS.md", ".")
		for i, req := range requests {
			if !reflect.DeepEqual(prefixIndices(req, "PFX-ROOT"), []int{0}) || !reflect.DeepEqual(prefixIndices(req, "PFX-WEB"), []int{1}) ||
				!strings.HasPrefix(req.Messages[0].Text, unmappedRootTag) || !strings.HasPrefix(req.Messages[1].Text, rootTag) {
				t.Fatalf("request %d: starting guidance not both turn-0 fragments at scope \".\": %+v", i, req.Messages[:2])
			}
			if want := map[bool]int{true: 1, false: 0}[i >= 1]; len(prefixIndices(req, "PFX-SRC")) != want {
				t.Fatalf("request %d: src/AGENTS.md delivered %v, want %d", i, prefixIndices(req, "PFX-SRC"), want)
			}
			if got := prefixIndices(req, "website/"); len(got) != 0 {
				t.Fatalf("request %d: source prefix leaked into model-visible text at %v", i, got)
			}
		}
		msgs := requests[1].Messages
		if last := msgs[len(msgs)-1]; !strings.HasPrefix(last.Text, prefixTag("src/AGENTS.md", "src")) || !strings.Contains(last.Text, "PFX-SRC") {
			t.Fatalf("nested scope not appended with an execution-relative path: %q", last.Text)
		}
		if len(requests[3].Messages) != len(requests[2].Messages)+2 {
			t.Fatalf("reopen re-delivered src/AGENTS.md: %+v", requests[3].Messages[len(requests[2].Messages):])
		}
		metas := persistedInstructionMetas(t, built, id)
		if len(metas) != 1 || metas[0].File != "src/AGENTS.md" || metas[0].Scope != "src" || metas[0].Directory != "website/src" {
			t.Fatalf("persisted nested instruction = %+v", metas)
		}
	})

	t.Run("revoked project admission strips persisted nested instructions", func(t *testing.T) {
		workspace, storeDir, memoryDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		prefixWriteTree(t, workspace, map[string]string{"AGENTS.md": "REV-ROOT", "engine/AGENTS.md": "REV-ENGINE", "engine/foo.go": "package foo"})
		rec := &prefixRequests{}
		cfg := func(trusted bool, provider *mockllm.Provider) Config {
			return Config{Workspace: workspace, StoreDir: storeDir, MemoryDir: memoryDir, UserModelDir: userModelDir, TrustProject: trusted, MockProvider: provider}
		}
		built := prefixBuild(t, cfg(true, rec.provider(prefixRead("r1", "engine/foo.go"),
			mockllm.ChunksTurn(mockllm.ReasoningItemChunk("provider-thinking"), mockllm.TextChunk("done1"), mockllm.DoneChunk(session.StopEndTurn)))))
		id := harnessCreate(t, built, t.Context())
		prefixRunOK(t, built, id, "one")
		if metas := persistedInstructionMetas(t, built, id); len(metas) != 1 || metas[0].File != "engine/AGENTS.md" {
			t.Fatalf("trusted run did not persist nested guidance: %+v", metas)
		}
		trusted, err := built.Service.LoadSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if last := trusted.Conversation.Messages[len(trusted.Conversation.Messages)-1]; last.Reasoning == "" {
			t.Fatalf("fixture recorded no provider replay state: %+v", last)
		}
		built.Close()

		revoked := prefixBuild(t, cfg(false, rec.provider(mockllm.TextTurn("done2"))))
		defer revoked.Close()
		prefixRunOK(t, revoked, id, "two")
		requests := rec.all()
		if len(requests) != 3 {
			t.Fatalf("requests = %d, want 3", len(requests))
		}
		if text := harnessRequestText(requests[2]); strings.Contains(text, "REV-ENGINE") || strings.Contains(text, "REV-ROOT") || strings.Contains(text, prompt.ProjectInstructionTagPrefix) {
			t.Fatalf("revoked project guidance reached the model: %s", text)
		}
		sess, err := revoked.Service.LoadSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range sess.Conversation.Messages {
			if m.Instruction != nil || strings.Contains(m.Text, "REV-ENGINE") {
				t.Fatalf("revoked nested instruction persisted: %+v", m)
			}
			if m.Reasoning != "" {
				t.Fatal("revocation kept provider replay state")
			}
		}
	})
}

// TestInitialContextTrustFlipAcrossRestart flips project trust across a cold
// restart through the real composition. Losing trust strips root AGENTS.md,
// project-tier rules, and the project-tier SOUL.md from the frozen turn-0
// context while re-assembling user-tier rules and keeping the memory index;
// gaining trust re-admits all three in canonical order ahead of the memory
// index. Either flip clears provider replay state.
func TestInitialContextTrustFlipAcrossRestart(t *testing.T) {
	for _, startTrusted := range []bool{true, false} {
		t.Run(fmt.Sprintf("trusted=%v", startTrusted), func(t *testing.T) {
			xdg, home := t.TempDir(), t.TempDir()
			fakeRulesEnv(t, xdg, home)
			fakeSoulEnv(t, xdg)
			workspace, storeDir, memoryDir, userModelDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			prefixWriteTree(t, workspace, map[string]string{"AGENTS.md": "FLIP-ROOT", projectSoulSubpath: "FLIP-PROJECT-SOUL"})
			writeProjectRule(t, workspace, "project", "# Project rule\nFLIP-PROJECT-RULE")
			writeUserRule(t, xdg, "user", "# User rule\nFLIP-USER-RULE")
			mem, err := memory.New(memoryDir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mem.Remember(t.Context(), tool.MemoryEntry{Key: "flip-memory-key", Value: "remembered"}, tool.MemoryCurrent{}); err != nil {
				t.Fatal(err)
			}
			rec := &prefixRequests{}
			build := func(trusted bool, turn mockllm.Turn) *Built {
				t.Helper()
				built, err := buildIsolated(t, t.Context(), Config{Workspace: workspace, StoreDir: storeDir, MemoryDir: memoryDir, UserModelDir: userModelDir, TrustProject: trusted,
					UseMock: true, Headless: true, NoShell: true, AllowAllTools: true, GuardrailsDisabled: true, MockProvider: rec.provider(turn)})
				if err != nil {
					t.Fatal(err)
				}
				return built
			}
			project := []string{"FLIP-ROOT", "FLIP-PROJECT-RULE", "FLIP-PROJECT-SOUL"}
			assertPrefix := func(req port.LLMRequest, trusted bool) {
				t.Helper()
				// Canonical order: root AGENTS.md, rules, soul, memory index.
				want, rules := []string{"FLIP-USER-RULE", "flip-memory-key"}, 0
				if trusted {
					want, rules = []string{"FLIP-ROOT", "FLIP-PROJECT-RULE", "FLIP-PROJECT-SOUL", "flip-memory-key"}, 1
				}
				for i, marker := range want {
					if got := prefixIndices(req, marker); len(got) != 1 || got[0] != i {
						t.Fatalf("trusted=%v: %s at %v, want turn-0 fragment %d: %+v", trusted, marker, got, i, req.Messages)
					}
				}
				if !strings.Contains(req.Messages[rules].Text, "FLIP-USER-RULE") {
					t.Fatalf("trusted=%v: user-tier rule not assembled with the rules fragment", trusted)
				}
				if !trusted {
					for _, marker := range project {
						if got := prefixIndices(req, marker); len(got) != 0 {
							t.Fatalf("untrusted request carries project-tier %s at %v", marker, got)
						}
					}
				}
			}

			first := build(startTrusted, mockllm.ChunksTurn(mockllm.ReasoningItemChunk("provider-thinking"), mockllm.TextChunk("done1"), mockllm.DoneChunk(session.StopEndTurn)))
			id := harnessCreate(t, first, t.Context())
			prefixRunOK(t, first, id, "one")
			first.Close()

			second := build(!startTrusted, mockllm.TextTurn("done2"))
			defer second.Close()
			prefixRunOK(t, second, id, "two")
			requests := rec.all()
			if len(requests) != 2 {
				t.Fatalf("requests = %d, want 2", len(requests))
			}
			assertPrefix(requests[0], startTrusted)
			assertPrefix(requests[1], !startTrusted)
			sess, err := second.Service.LoadSession(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if ic := sess.InitialContext(); !ic.Assembled || ic.ProjectAdmitted == startTrusted {
				t.Fatalf("flipped InitialContext not re-frozen under current admission: %+v", ic)
			}
			for _, m := range sess.Conversation.Messages {
				if m.Reasoning != "" || m.ReasoningItemID != "" {
					t.Fatal("trust flip kept provider replay state")
				}
			}
		})
	}
}
