package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memmemory"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/memory"
	"github.com/stacklok/mecatl/serverkit/server"
)

const (
	profileRetrievalHint = "Use SearchUserModel for omitted facts and RecallUser for an exact fact."
	profileGenericHint   = "Omitted facts are unavailable in this context."
)

func userModelRetrievalCatalog(t *testing.T) *tool.Catalog {
	t.Helper()
	cat := tool.NewCatalog()
	for _, tl := range memory.NewUserModelTools(memmemory.New()) {
		switch tl.Spec().Name {
		case memory.SearchUserModelToolName, memory.RecallUserToolName:
			cat.MustRegister(tl)
		}
	}
	if !catalogHasUserMemoryRetrieval(cat) {
		t.Fatal("fixture catalog lacks retrieval tools")
	}
	return cat
}

func renderProfileHint(t *testing.T, a prompt.InstructionAssembler) string {
	t.Helper()
	rendered, err := prompt.AssembleInitial(context.Background(), a, &session.InstructionSnapshot{}, 65536)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rendered {
		b.WriteString(r.Text)
	}
	return b.String()
}

func TestOperatorProfileCatalogRewritesWithoutMutatingShared(t *testing.T) {
	store := memmemory.New()
	for i := range prompt.DefaultOperatorProfileMaxEntries + 3 {
		rememberProfile(context.Background(), t, store, tool.MemoryEntry{Key: fmt.Sprintf("user/fact-%02d", i), Value: "v"})
	}
	withTools := userModelRetrievalCatalog(t)
	noTools := tool.NewCatalog()

	leaf := prompt.OperatorProfileAssembler{Src: store, HasRetrievalTools: true}
	nested := prompt.NewMultiAssembler(prompt.MemoryIndexAssembler{}, prompt.NewMultiAssembler(&leaf))
	shared := prompt.NewMultiAssembler(prompt.RulesAssembler{}, &nested, leaf)

	for name, base := range map[string]prompt.InstructionAssembler{
		"value":         shared,
		"pointer":       &shared,
		"bare":          leaf,
		"bare-pointer":  &leaf,
		"nested-multi":  nested,
		"nested-in-ptr": &nested,
	} {
		t.Run(name, func(t *testing.T) {
			if got := renderProfileHint(t, withOperatorProfileCatalog(base, noTools)); !strings.Contains(got, profileGenericHint) || strings.Contains(got, "SearchUserModel") {
				t.Fatalf("catalog without retrieval tools got retrieval hint: %q", got)
			}
			if got := renderProfileHint(t, withOperatorProfileCatalog(base, withTools)); !strings.Contains(got, profileRetrievalHint) {
				t.Fatalf("catalog with retrieval tools lost retrieval hint: %q", got)
			}
		})
	}

	// The shared tree is untouched after rewriting every form.
	if !leaf.HasRetrievalTools || !shared.Assemblers[2].(prompt.OperatorProfileAssembler).HasRetrievalTools {
		t.Fatal("shared leaf mutated")
	}
	if !nested.Assemblers[1].(prompt.MultiAssembler).Assemblers[0].(*prompt.OperatorProfileAssembler).HasRetrievalTools {
		t.Fatal("shared nested pointer leaf mutated")
	}
	if got := renderProfileHint(t, shared); !strings.Contains(got, profileRetrievalHint) {
		t.Fatalf("shared assembler lost retrieval hint after rewrite: %q", got)
	}

	if got := withOperatorProfileCatalog(nil, withTools); got != nil {
		t.Fatalf("nil base became %T", got)
	}
	other := prompt.RulesAssembler{}
	if got := withOperatorProfileCatalog(other, noTools); got != prompt.InstructionAssembler(other) {
		t.Fatalf("unrelated assembler rewritten: %T", got)
	}
}

// An agent-def root's catalog never carries SearchUserModel/RecallUser, so its
// frozen profile footer must not point at them; an ordinary session from the same
// Build still gets the retrieval hint.
func TestOperatorProfileFooterMatchesAgentDefRootCatalog(t *testing.T) {
	// Conventional user-level rules discovery reads HOME/XDG; keep it synthetic.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	userModelDir := t.TempDir()
	store, err := memory.New(userModelDir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range prompt.DefaultOperatorProfileMaxEntries + 3 {
		rememberProfile(context.Background(), t, store, tool.MemoryEntry{Key: fmt.Sprintf("user/fact-%02d", i), Value: "v"})
	}
	agentsDir := t.TempDir()
	writeAgentDefFrontmatterFile(t, agentsDir, "joe", "tools: [Read]\n", "DEFINITION-SCOPE-MARKER")

	var requests []port.LLMRequest
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { requests = append(requests, req) })},
		mockllm.TextTurn("def"), mockllm.TextTurn("ordinary"))
	built, err := buildIsolated(t, t.Context(), Config{
		Workspace: t.TempDir(), NoSoul: true, AgentsDirs: []string{agentsDir}, UserModelDir: userModelDir, MockProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()

	runOne := func(opts ...server.CreateSessionOption) port.LLMRequest {
		t.Helper()
		before := len(requests)
		sess, err := built.Service.CreateSessionWithProfile(t.Context(), session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, opts...)
		if err != nil {
			t.Fatal(err)
		}
		run, err := built.Service.StartRun(t.Context(), sess.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		drainRun(run)
		built.Service.FinishRun(sess.ID, run)
		if len(requests) != before+1 {
			t.Fatalf("requests=%d, want %d", len(requests), before+1)
		}
		return requests[before]
	}
	profileText := func(req port.LLMRequest) string {
		var b strings.Builder
		for _, m := range req.Messages {
			b.WriteString(m.Text)
		}
		return b.String()
	}

	def := runOne(server.WithAgentDefinitionName("joe"))
	if requestHasTool(def, memory.SearchUserModelToolName) || requestHasTool(def, memory.RecallUserToolName) {
		t.Fatal("agent-def root unexpectedly has user-model retrieval tools")
	}
	if text := profileText(def); !strings.Contains(text, "<operator-profile-data") || !strings.Contains(text, profileGenericHint) ||
		strings.Contains(text, "SearchUserModel") || strings.Contains(text, "RecallUser") {
		t.Fatalf("agent-def root profile footer not generic: %q", text)
	}

	ordinary := runOne()
	if !requestHasTool(ordinary, memory.SearchUserModelToolName) || !requestHasTool(ordinary, memory.RecallUserToolName) {
		t.Fatal("ordinary session lost user-model retrieval tools")
	}
	if text := profileText(ordinary); !strings.Contains(text, profileRetrievalHint) {
		t.Fatalf("ordinary session lost retrieval hint: %q", text)
	}
}
