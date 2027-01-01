package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// resumeWithPersistedInstructions resumes a session holding one persisted
// nested instruction per source under instructions and returns the run's model
// request text and the resulting conversation text.
func resumeWithPersistedInstructions(t *testing.T, ws *memfs.Workspace, instructions prompt.InstructionAssembler, persisted map[string]session.InstructionMeta) (string, string) {
	t.Helper()
	ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/ws", Revision: "test"}
	sess := session.New("resume", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	if err := sess.RecordPrincipalPromptWithParts("earlier", nil, nil); err != nil {
		t.Fatal(err)
	}
	for text, meta := range persisted {
		if err := sess.RecordHarnessInstruction(text, meta); err != nil {
			t.Fatal(err)
		}
	}
	sess.Conversation.Append(session.NewAssistantMessage("ok", "", nil))
	var requests []port.LLMRequest
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(r port.LLMRequest) { requests = append(requests, r) })}, mockllm.TextTurn("done"))
	engine := agent.NewEngine(agent.Deps{LLM: llm, Catalog: tool.NewCatalog(), Instructions: instructions})
	for range engine.Run(t.Context(), sess, tool.MustEnvironment(ref, ws, memledger.New(), nil), agent.RunRequest{Text: "again"}).Events() {
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	return fmt.Sprint(requests[0].Messages), fmt.Sprint(sess.Conversation.Messages)
}

func TestCombineDeselectedSourceInstructionsRevokedOnResume(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	source := func(id string) prompt.InstructionAssembler {
		return fixedInstructionAssembler{id: HarnessSourceID(id), inner: prompt.RootAssembler{Source: ws, SourceID: id, ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
	}
	persisted := map[string]session.InstructionMeta{
		"KEPT-RULES": {InstructionKey: session.InstructionKey{SourceID: "kept", Directory: "engine", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 10},
		"GONE-RULES": {InstructionKey: session.InstructionKey{SourceID: "gone", Directory: "engine", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 10},
	}
	both := policyInstructionAssembler{mode: harnessModeCombine, sources: []prompt.InstructionAssembler{source("kept"), source("gone")}}
	if !prompt.AdmitNestedInstruction(both, persisted["GONE-RULES"]) {
		t.Fatal("selected source rejected its own persisted instruction")
	}
	deselected := policyInstructionAssembler{mode: harnessModeCombine, sources: []prompt.InstructionAssembler{source("kept")}}
	request, conversation := resumeWithPersistedInstructions(t, ws, deselected, persisted)
	if strings.Contains(request, "GONE-RULES") || strings.Contains(conversation, "GONE-RULES") {
		t.Fatalf("deselected source's instruction survived: %s", conversation)
	}
	if strings.Count(request, "KEPT-RULES") != 1 || !strings.Contains(conversation, "KEPT-RULES") {
		t.Fatalf("remaining source's instruction lost: %s", request)
	}
}

func TestProjectAdmissionRevocationStripsScopedInstructions(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	meta := session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 10}
	for _, policy := range []HarnessProvenancePolicy{{Fixed: harnessProjectTier}, {PreserveAllowed: []string{harnessProjectTier}}} {
		t.Run(fmt.Sprintf("%+v", policy), func(t *testing.T) {
			fixed := fixedInstructionAssembler{id: "project", inner: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, provenance: policy, projectAdmitted: true}
			if !fixed.TargetScoped() || !prompt.AdmitNestedInstruction(fixed, meta) {
				t.Fatal("admitted project source must discover and admit its scopes")
			}
			fixed.projectAdmitted = false
			if fixed.TargetScoped() {
				t.Fatal("revoked project source still reports scoped discovery")
			}
			if fixed.AdmitsInstruction(meta) {
				t.Fatal("revoked project source admitted persisted instruction")
			}
			request, conversation := resumeWithPersistedInstructions(t, ws, fixed, map[string]session.InstructionMeta{"NESTED-RULES": meta})
			if strings.Contains(request, "NESTED-RULES") || strings.Contains(conversation, "NESTED-RULES") {
				t.Fatalf("revoked project instruction survived resume: %s", conversation)
			}
		})
	}
}

// opaqueScopedAssembler forwards to a RootAssembler behind a type that
// scopedProjectRootsOnly cannot see through.
type opaqueScopedAssembler struct{ inner prompt.RootAssembler }

func (a opaqueScopedAssembler) AssembleInitial(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.RenderedInstruction, error) {
	return a.inner.AssembleInitial(ctx, state, maxContentBytes)
}

func (a opaqueScopedAssembler) TargetScoped() bool { return a.inner.TargetScoped() }

func (a opaqueScopedAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.RenderedInstruction, error) {
	return a.inner.DiscoverScopes(ctx, directories, state, maxContentBytes)
}

func (a opaqueScopedAssembler) AdmitsInstruction(meta session.InstructionMeta) bool {
	return a.inner.AdmitsInstruction(meta)
}

func TestFixedInstructionAdmitsInstructionOwnSource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   HarnessProvenancePolicy
		admitted bool
		scope    session.ExecPath
		prov     string
		want     bool
	}{
		{"fixed project trusted root project", HarnessProvenancePolicy{Fixed: harnessProjectTier}, true, ".", prompt.InstructionProvenanceProject, true},
		{"fixed project untrusted root custom", HarnessProvenancePolicy{Fixed: harnessProjectTier}, false, ".", prompt.InstructionProvenanceCustom, false},
		{"fixed project untrusted root project", HarnessProvenancePolicy{Fixed: harnessProjectTier}, false, ".", prompt.InstructionProvenanceProject, false},
		{"fixed driver untrusted root custom", HarnessProvenancePolicy{Fixed: harnessDriverTier}, false, ".", prompt.InstructionProvenanceCustom, true},
		{"fixed driver untrusted root project rejected", HarnessProvenancePolicy{Fixed: harnessDriverTier}, false, ".", prompt.InstructionProvenanceProject, false},
		{"fixed driver untrusted nested rejected", HarnessProvenancePolicy{Fixed: harnessDriverTier}, false, "sub", prompt.InstructionProvenanceCustom, false},
		{"preserve project-only untrusted root custom rejected", HarnessProvenancePolicy{PreserveAllowed: []string{harnessProjectTier}}, false, ".", prompt.InstructionProvenanceCustom, false},
		{"preserve project-only trusted root project", HarnessProvenancePolicy{PreserveAllowed: []string{harnessProjectTier}}, true, ".", prompt.InstructionProvenanceProject, true},
		{"preserve user untrusted root custom", HarnessProvenancePolicy{PreserveAllowed: []string{harnessUserTier}}, false, ".", prompt.InstructionProvenanceCustom, true},
		{"preserve user untrusted root project rejected", HarnessProvenancePolicy{PreserveAllowed: []string{harnessUserTier}}, false, ".", prompt.InstructionProvenanceProject, false},
		{"preserve mixed untrusted root custom", HarnessProvenancePolicy{PreserveAllowed: []string{harnessProjectTier, harnessUserTier}}, false, ".", prompt.InstructionProvenanceCustom, true},
		{"preserve mixed untrusted root project rejected", HarnessProvenancePolicy{PreserveAllowed: []string{harnessProjectTier, harnessUserTier}}, false, ".", prompt.InstructionProvenanceProject, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixedInstructionAssembler{id: "src", provenance: tc.policy, projectAdmitted: tc.admitted}
			meta := session.InstructionMeta{
				InstructionKey: session.InstructionKey{SourceID: "harness:src", Directory: ".", Scope: tc.scope},
				Provenance:     tc.prov,
			}
			if got := a.AdmitsInstruction(meta); got != tc.want {
				t.Fatalf("AdmitsInstruction(%+v) = %v, want %v", meta, got, tc.want)
			}
		})
	}
}

func TestProjectAdmissionRevocationStripsOpaqueWrapperInstructions(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	meta := session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}, File: "engine/AGENTS.md", Bytes: 10}
	fixed := fixedInstructionAssembler{
		id:         "project",
		inner:      opaqueScopedAssembler{inner: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}},
		provenance: HarnessProvenancePolicy{PreserveAllowed: []string{harnessProjectTier}},
	}
	if fixed.AdmitsInstruction(meta) {
		t.Fatal("unadmitted project source admitted persisted instruction")
	}
	request, conversation := resumeWithPersistedInstructions(t, ws, fixed, map[string]session.InstructionMeta{"OPAQUE-RULES": meta})
	if strings.Contains(request, "OPAQUE-RULES") || strings.Contains(conversation, "OPAQUE-RULES") {
		t.Fatalf("revoked project instruction survived resume: %s", conversation)
	}
}

// unkeyedProjectAssembler is a custom source whose turn-0 guidance carries no
// InstructionKey of its own.
type unkeyedProjectAssembler struct{ body string }

func (a unkeyedProjectAssembler) AssembleInitial(context.Context, *session.InstructionSnapshot, int) ([]prompt.RenderedInstruction, error) {
	return []prompt.RenderedInstruction{{Meta: session.InstructionMeta{Provenance: prompt.InstructionProvenanceProject}, Text: "<project-instructions scope=\".\">\n" + a.body + "\n</project-instructions>"}}, nil
}

// TestUnkeyedSourceRootEntrySurvivesSnapshotRoundTrip pins that the root key
// fixedInstructionAssembler stamps for an unkeyed source carries a valid
// Directory, so both InitialContext and InstructionSnapshot round-trip through
// sessnap instead of failing closed.
func TestUnkeyedSourceRootEntrySurvivesSnapshotRoundTrip(t *testing.T) {
	fixed := fixedInstructionAssembler{id: "custom", inner: unkeyedProjectAssembler{body: "CUSTOM-ROOT"}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true}
	state := &session.InstructionSnapshot{}
	rendered, err := prompt.AssembleInitial(t.Context(), fixed, state, 65536)
	if err != nil {
		t.Fatal(err)
	}
	key := session.InstructionKey{SourceID: "harness:custom", Directory: ".", Scope: "."}
	if len(rendered) != 1 || rendered[0].Meta.InstructionKey != key {
		t.Fatalf("rendered = %+v, want one fragment keyed %+v", rendered, key)
	}
	want := session.InstructionEntry{Bytes: len("CUSTOM-ROOT"), Examined: true}
	state.Entries = map[session.InstructionKey]session.InstructionEntry{key: want}

	sess := session.New("unkeyed", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/ws", Revision: "test"}, session.Limits{}, time.Unix(1, 0))
	sess.RestoreInitialContext(session.InitialContext{Fragments: []session.InitialContextFragment{rendered[0].InitialContextFragment()}, ProjectAdmitted: true, Assembled: true})
	sess.ReplaceInstructionSnapshot(*state)
	snap, err := sessnap.Of(sess)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	got := restored.InstructionSnapshot()
	if entry, ok := got.Entries[key]; !ok || entry.Bytes != want.Bytes {
		t.Fatalf("restored entries = %+v, want %+v: %+v", got.Entries, key, want)
	}
	if got.MetadataBytes() != state.MetadataBytes() {
		t.Fatalf("restored MetadataBytes = %d, want %d", got.MetadataBytes(), state.MetadataBytes())
	}
}

func TestGenerationInstructionsKeepStableSourceIDAfterRestart(t *testing.T) {
	ws, lower := memfs.NewWorkspace("/ws"), memfs.NewWorkspace("/lower")
	for _, item := range []struct {
		ws         *memfs.Workspace
		path, text string
	}{
		{ws, "nested/AGENTS.md", "SELECTED-NESTED"}, {ws, "other/AGENTS.md", "SELECTED-OTHER"},
		{lower, "other/AGENTS.md", "LOWER-OTHER"},
	} {
		if err := item.ws.Write(t.Context(), item.path, []byte(item.text)); err != nil {
			t.Fatal(err)
		}
	}
	resolver, err := newHarnessCommandResolver(t.Context(), harnessKindPolicy{sources: []HarnessSourceID{"a"}, mode: harnessModeCombine}, []HarnessSourceRegistration[server.CommandSourceBinding]{{ID: "a", Scope: HarnessSourceScopePrincipal, Bind: func(context.Context, HarnessSourceScope) (server.CommandSourceBinding, func() error, error) {
		return &hcCommands{}, func() error { return nil }, nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	// lower is consulted first but has no "nested" guidance, so the selected
	// source wins replacement in the first run.
	policy := policyInstructionAssembler{mode: harnessModeReplace, sources: []prompt.InstructionAssembler{
		fixedInstructionAssembler{id: "lower", inner: prompt.RootAssembler{Source: lower, SourceID: "lower", ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true},
		fixedInstructionAssembler{id: "selected", inner: prompt.RootAssembler{Source: ws, SourceID: "selected", ExecPrefix: "."}, provenance: HarnessProvenancePolicy{Fixed: harnessProjectTier}, projectAdmitted: true},
	}}
	generation := func() (generationInstructions, func()) {
		t.Helper()
		binding, release, err := resolver.Borrow(t.Context(), "session", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return generationInstructions{harnessGeneration: binding.(*resolvedCommandBinding).generation, source: policy}, release
	}

	first, release := generation()
	run := prompt.BindRun(first)
	state := &session.InstructionSnapshot{}
	if _, err := prompt.AssembleInitial(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	delivered, err := prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"nested"}, state, 65536)
	if err != nil || len(delivered) != 1 || delivered[0].Meta.SourceID == "" || !strings.Contains(delivered[0].Text, "SELECTED-NESTED") {
		t.Fatalf("first run delivery = %v err=%v", delivered, err)
	}
	meta := delivered[0].Meta
	release()

	// A cold restart rebinds the session at a new revision with no live
	// snapshot; SourceID stays stable so persisted metadata is admitted
	// without remapping.
	resolver.Retire("session")
	if err := resolver.Activate(t.Context(), "session", nil, ""); err != nil {
		t.Fatal(err)
	}
	second, release := generation()
	defer release()
	if second.entry.revision == first.entry.revision {
		t.Fatal("restart did not change the binding revision")
	}
	run = prompt.BindRun(second)
	state = &session.InstructionSnapshot{}
	if _, err := prompt.AssembleInitial(t.Context(), run, state, 65536); err != nil {
		t.Fatal(err)
	}
	if !prompt.AdmitNestedInstruction(run, meta) {
		t.Fatalf("persisted instruction not admitted with stable SourceID (was %q)", meta.SourceID)
	}
	stale := meta
	stale.SourceID = "root:stale"
	if prompt.AdmitNestedInstruction(run, stale) {
		t.Fatal("unknown source admitted after restart")
	}
	if state.Entries == nil {
		state.Entries = map[session.InstructionKey]session.InstructionEntry{}
	}
	state.Entries[meta.InstructionKey] = session.InstructionEntry{File: session.SourcePath(meta.File), Bytes: meta.Bytes, Examined: true}
	again, err := prompt.DiscoverScopes(t.Context(), run, []session.ExecPath{"nested", "other"}, state, 65536)
	text := fmt.Sprint(again)
	if err != nil || strings.Contains(text, "SELECTED-NESTED") || !strings.Contains(text, "SELECTED-OTHER") || strings.Contains(text, "LOWER-OTHER") {
		t.Fatalf("restarted run duplicated delivery or lost the replace winner: %s err=%v", text, err)
	}
}
