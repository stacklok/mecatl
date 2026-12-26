package agent

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

func TestMidRunNestedDeliveryBumpsReviewPrincipalRevision(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	for name, body := range map[string]string{"AGENTS.md": "ROOT-RULES", "engine/AGENTS.md": "ENGINE-RULES"} {
		if err := ws.Write(t.Context(), name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	e := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}})
	sess := session.New("review", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	r := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	env := testEnvironment(ws, nil)
	e.initRunInstructions(t.Context(), r, sess, env)
	e.buildRequest(t.Context(), r, sess, env)
	e.establishReviewPrincipal(r, sess)
	_, _, before := r.reviewRoot.principalSnapshotWithRevision()
	e.establishReviewPrincipal(r, sess)
	if _, _, again := r.reviewRoot.principalSnapshotWithRevision(); again != before {
		t.Fatalf("unchanged instructions bumped revision %d -> %d", before, again)
	}
	r.noteInstructionTargets(ws.Root(), session.NewToolCall("read", "Read", []byte(`{"path":"engine/file.txt"}`)))
	e.flushPendingInstructions(t.Context(), r, sess)
	facts, _, after := r.reviewRoot.principalSnapshotWithRevision()
	if after != before+1 || len(facts) != 2 || facts[1].Kind != "admitted_project_instruction" || facts[1].Ref != "instruction-1" || facts[1].PositiveVerdict {
		t.Fatalf("revision %d -> %d facts=%+v (want mid-run delivery visible with PositiveVerdict=false)", before, after, facts)
	}
	if len(r.fragments) != 1 {
		t.Fatalf("mid-run delivery mutated turn-0 fragments: %v", r.fragments)
	}
	e.flushPendingInstructions(t.Context(), r, sess) // clean: no work, no bump
	if _, _, clean := r.reviewRoot.principalSnapshotWithRevision(); clean != after {
		t.Fatalf("clean flush bumped revision %d -> %d", after, clean)
	}

	// Next run: the previously persisted nested instruction was already present
	// at run start, so it now receives PositiveVerdict=true while a newly
	// discovered nested instruction in the new run stays advisory (false), even
	// when no prior review established the review root before the mid-run write.
	if err := ws.Write(t.Context(), "sub/AGENTS.md", []byte("SUB-RULES")); err != nil {
		t.Fatal(err)
	}
	r2 := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	e.initRunInstructions(t.Context(), r2, sess, env)
	e.buildRequest(t.Context(), r2, sess, env)
	r2.noteInstructionTargets(ws.Root(), session.NewToolCall("write", "Write", []byte(`{"path":"sub/AGENTS.md","content":"SUB-RULES"}`)))
	e.flushPendingInstructions(t.Context(), r2, sess)
	facts2, _, _ := r2.reviewRoot.principalSnapshotWithRevision()
	if len(facts2) != 3 {
		t.Fatalf("run 2 facts = %+v, want 3 (root + pre-run engine + mid-run sub)", facts2)
	}
	if !facts2[0].PositiveVerdict || !facts2[1].PositiveVerdict || facts2[2].PositiveVerdict {
		t.Fatalf("run 2 PositiveVerdict = [%v %v %v], want [true true false]", facts2[0].PositiveVerdict, facts2[1].PositiveVerdict, facts2[2].PositiveVerdict)
	}
}

func TestForkChildInstructionsFollowChildAdmission(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	parent := session.New("parent", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	if err := parent.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := parent.RecordHarnessInstruction("NESTED-RULES", session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
		File:           "engine/AGENTS.md",
		Bytes:          12,
	}); err != nil {
		t.Fatal(err)
	}
	parent.ReplaceInstructionSnapshot(session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{"engine": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			{SourceID: "ws", Directory: ".", Scope: "."}:           {Examined: true, Bytes: 10},
			{SourceID: "ws", Directory: "engine", Scope: "engine"}: {Examined: true, Bytes: 12},
		},
	})
	local := testEnvironment(ws, nil)
	noFS := tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "/ws", Revision: "in-tree-v1"}, ws, memledger.New(), nil)
	for _, tc := range []struct {
		name         string
		instructions prompt.InstructionAssembler
		env          tool.Environment
		keep         bool
		visited      map[session.ExecPath]struct{}
		entries      []session.SourcePath
	}{
		{"mapped", prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, local, true, map[session.ExecPath]struct{}{"engine": {}}, []session.SourcePath{".", "engine"}},
		{"unmapped", prompt.RootAssembler{Source: ws, SourceID: "child-only", ExecPrefix: "."}, local, false, nil, nil},
		{"unscoped", fixedInstructions{}, local, false, map[session.ExecPath]struct{}{".": {}}, []session.SourcePath{"."}},
		{"instruction-less", nil, local, false, nil, nil},
		{"nofs", prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}, noFS, false, map[session.ExecPath]struct{}{".": {}}, []session.SourcePath{"."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: tc.instructions})
			history, snapshot := forkChildInstructions(child, tc.env, parentCaps{forkSession: parent}, session.CloneMessages(parent.Conversation.Messages))
			nested := 0
			for _, m := range history {
				if m.Instruction != nil {
					nested++
				}
			}
			if (nested == 1) != tc.keep || len(history) != 1+nested {
				t.Fatalf("fork history = %+v, keep=%v", history, tc.keep)
			}
			if !maps.Equal(snapshot.VisitedScopes, tc.visited) {
				t.Fatalf("fork snapshot VisitedScopes = %v, want %v", snapshot.VisitedScopes, tc.visited)
			}
			var dirs []session.SourcePath
			for key := range snapshot.Entries {
				dirs = append(dirs, key.Directory)
			}
			slices.Sort(dirs)
			if !slices.Equal(dirs, tc.entries) {
				t.Fatalf("fork snapshot entries = %v, want %v", dirs, tc.entries)
			}
		})
	}
}

func TestForkChildStrippingClearsDeeperVisitedDirectories(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	parent := session.New("parent", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	if err := parent.RecordHarnessInstruction("ENGINE-RULES", session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"},
		File:           "engine/AGENTS.md",
		Bytes:          12,
	}); err != nil {
		t.Fatal(err)
	}
	// Reading engine/sub/deep/file.txt delivered engine/AGENTS.md, so the
	// visited scope sits below the delivered scope.
	parent.ReplaceInstructionSnapshot(session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{".": {}, "engine/sub/deep": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			{SourceID: "ws", Directory: ".", Scope: "."}:           {Examined: true},
			{SourceID: "ws", Directory: "engine", Scope: "engine"}: {Examined: true, Bytes: 12},
		},
	})
	child := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.RootAssembler{Source: ws, SourceID: "child-only", ExecPrefix: "."}})
	_, snapshot := forkChildInstructions(child, testEnvironment(ws, nil), parentCaps{forkSession: parent}, session.CloneMessages(parent.Conversation.Messages))
	if !maps.Equal(snapshot.VisitedScopes, map[session.ExecPath]struct{}{".": {}}) {
		t.Fatalf("fork snapshot VisitedScopes = %v, want [.]", snapshot.VisitedScopes)
	}
}

func TestReviewPrincipalFollowsPersistedInstructionProvenance(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	e := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."}})
	sess := session.New("review", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	record := func(text, dir, sourceID, provenance string) {
		t.Helper()
		if err := sess.RecordHarnessInstruction(text, session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: sourceID, Directory: session.SourcePath(dir), Scope: session.ExecPath(dir)},
			File:           session.ExecPath(dir + "/AGENTS.md"),
			Bytes:          len(text),
			Provenance:     provenance,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, rec := range []struct{ text, dir, provenance string }{
		{"PROJECT-RULES", "engine", prompt.InstructionProvenanceProject},
		{"CUSTOM-RULES", "web", prompt.InstructionProvenanceCustom},
		{"RULES-RULES", "rules", prompt.InstructionProvenanceRules},
		{"EMPTY-RULES", "empty", ""},
		{"BOGUS-RULES", "bogus", "bogus"},
	} {
		record(rec.text, rec.dir, "ws", rec.provenance)
	}
	r := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	env := testEnvironment(ws, nil)
	e.initRunInstructions(t.Context(), r, sess, env)
	e.buildRequest(t.Context(), r, sess, env)
	// Recorded after run-start revocation so only the review-principal
	// admission check can reject it.
	record("UNADMITTED-RULES", "other", "gone", prompt.InstructionProvenanceProject)
	e.establishReviewPrincipal(r, sess)
	facts, _, _ := r.reviewRoot.principalSnapshotWithRevision()
	for _, fact := range facts {
		if fact.Statement == "UNADMITTED-RULES" {
			t.Fatalf("unadmitted persisted instruction reached principal facts: %+v", fact)
		}
	}
	want := map[string]struct {
		kind     string
		positive bool
	}{
		"PROJECT-RULES": {"admitted_project_instruction", true},
		"CUSTOM-RULES":  {"admitted_custom_instruction", false},
		"RULES-RULES":   {"admitted_rules_instruction", true},
		"EMPTY-RULES":   {"admitted_unknown_instruction", false},
		"BOGUS-RULES":   {"admitted_unknown_instruction", false},
	}
	seen := 0
	for _, fact := range facts {
		w, ok := want[fact.Statement]
		if !ok {
			continue
		}
		seen++
		if fact.Kind != w.kind || fact.PositiveVerdict != w.positive {
			t.Fatalf("fact %q = %+v, want kind %q positive %v", fact.Statement, fact, w.kind, w.positive)
		}
	}
	if seen != len(want) {
		t.Fatalf("persisted instructions missing from principal facts: %+v", facts)
	}
}

func TestBuildRequestRevokesUnadmittedInstructions(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	e := NewEngine(Deps{Catalog: tool.NewCatalog(), Instructions: prompt.RootAssembler{Source: ws, SourceID: "current", ExecPrefix: "."}})
	sess := session.New("build", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	if err := sess.RecordPrincipalPromptWithParts("task", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := sess.RecordHarnessInstruction("STALE-RULES", session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "gone", Directory: "engine", Scope: "engine"},
		File:           "engine/AGENTS.md",
		Bytes:          11,
	}); err != nil {
		t.Fatal(err)
	}
	r := &Run{diag: e.deps.Diagnostics, events: make(chan session.Event, 16), reviewRoot: newReviewRoot(nil, nil, nil), ownsReviewRoot: true}
	req := e.buildRequest(t.Context(), r, sess, testEnvironment(ws, nil))
	if strings.Contains(fmt.Sprint(req.Messages), "STALE-RULES") {
		t.Fatalf("request carried an unadmitted persisted instruction: %v", req.Messages)
	}
	if strings.Contains(fmt.Sprint(sess.Conversation.Messages), "STALE-RULES") {
		t.Fatalf("unadmitted persisted instruction not revoked: %v", sess.Conversation.Messages)
	}
}

func TestDeliveredInstructionMetaManifestProvenanceIsAuthoritative(t *testing.T) {
	spoofed := session.NewUserMessage("body")
	spoofed.Instruction = &session.InstructionMeta{
		InstructionKey: session.InstructionKey{SourceID: "ws", Directory: "engine"},
		Provenance:     prompt.InstructionProvenanceProject,
	}
	manifest := []prompt.InstructionManifest{{Kind: prompt.InstructionKind, Provenance: prompt.InstructionProvenanceCustom, SourceID: "ws", HasGuidance: true}}
	if got := deliveredInstructionMeta(spoofed, manifest, 0); got.Provenance != prompt.InstructionProvenanceCustom || got.SourceID != "ws" || got.Directory != "engine" {
		t.Fatalf("meta = %+v, want manifest provenance %q over the message's", got, prompt.InstructionProvenanceCustom)
	}
	if spoofed.Instruction.Provenance != prompt.InstructionProvenanceProject {
		t.Fatalf("deliveredInstructionMeta mutated the message metadata: %+v", spoofed.Instruction)
	}
	if got := deliveredInstructionMeta(spoofed, nil, 0); got.Provenance != prompt.InstructionProvenanceProject {
		t.Fatalf("without a manifest row meta provenance = %q, want the message's", got.Provenance)
	}

	bare := session.NewUserMessage("notice")
	row := prompt.InstructionManifest{Kind: prompt.InstructionKind, Provenance: prompt.InstructionProvenanceProject, SourceID: "ws"}
	if got := deliveredInstructionMeta(bare, []prompt.InstructionManifest{row}, 0); got.NoticeKind != session.InstructionNoticeOther || got.Provenance != prompt.InstructionProvenanceProject {
		t.Fatalf("unclassified notice meta = %+v, want NoticeKind %q", got, session.InstructionNoticeOther)
	}
	row.NoticeKind = session.InstructionNoticeUnavailable
	if got := deliveredInstructionMeta(bare, []prompt.InstructionManifest{row}, 0); got.NoticeKind != session.InstructionNoticeUnavailable {
		t.Fatalf("classified notice meta = %+v, want NoticeKind %q", got, session.InstructionNoticeUnavailable)
	}
	// Fallback synthesis preserves SourcePath vs ExecPath bases when
	// ExecPrefix != ".".
	scopedRow := prompt.InstructionManifest{
		Kind:        prompt.InstructionKind,
		Provenance:  prompt.InstructionProvenanceProject,
		SourceID:    "ws",
		Directory:   "engine",
		File:        "website/engine/AGENTS.md",
		HasGuidance: true,
	}
	if got := deliveredInstructionMeta(bare, []prompt.InstructionManifest{scopedRow}, 0); got.Directory != "website/engine" || got.Scope != "engine" || got.File != "engine/AGENTS.md" || got.Bytes != len(bare.Text) {
		t.Fatalf("synthesized meta = %+v, want Directory=website/engine Scope=engine File=engine/AGENTS.md Bytes=%d", got, len(bare.Text))
	}
	scopedRow.Omitted = true
	if got := deliveredInstructionMeta(bare, []prompt.InstructionManifest{scopedRow}, 0); got.Bytes != 0 {
		t.Fatalf("omitted synthesized meta Bytes = %d, want 0", got.Bytes)
	}
}

func TestSeedPersistedInstructionScopesDerivesSourceRelativeFile(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	r := &Run{
		targetedInstructions: true,
		instructionAssembly:  prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "website"},
	}
	engineKey := session.InstructionKey{SourceID: "ws", Directory: "website/engine", Scope: "engine"}
	emptyKey := session.InstructionKey{SourceID: "ws", Directory: "website/empty", Scope: "empty"}
	msg := session.NewUserMessage("guidance")
	msg.UserPromptProvenance = session.UserPromptProvenanceHarness
	msg.Instruction = &session.InstructionMeta{
		InstructionKey: engineKey,
		File:           "engine/AGENTS.md",
		Bytes:          8,
	}
	noFile := session.NewUserMessage("empty")
	noFile.UserPromptProvenance = session.UserPromptProvenanceHarness
	noFile.Instruction = &session.InstructionMeta{
		InstructionKey: emptyKey,
	}
	snapshot := &session.InstructionSnapshot{}
	r.seedPersistedInstructionScopes([]session.Message{msg, noFile}, snapshot)
	if len(snapshot.Entries) != 2 {
		t.Fatalf("entries=%+v", snapshot.Entries)
	}
	if got, ok := snapshot.Entries[engineKey]; !ok || got.File != "website/engine/AGENTS.md" || got.Bytes != 8 {
		t.Fatalf("seeded engine entry = %+v (ok=%v), want source-relative file and Bytes=8", got, ok)
	}
	if got, ok := snapshot.Entries[emptyKey]; !ok || got.File != "" {
		t.Fatalf("seeded empty entry = %+v (ok=%v), want empty file", got, ok)
	}
}

func TestInstructionNoticeDeliveredKeysOnTypedKind(t *testing.T) {
	existing := instructionNoticeMessage("first wording", session.InstructionNoticeContentBudget)
	existing.Instruction.SourceID, existing.Instruction.Directory = "ws", "engine"
	messages := []session.Message{session.NewUserMessage("task"), existing}
	probe := func(kind session.InstructionNoticeKind, sourceID string, dir session.SourcePath) bool {
		return instructionNoticeDelivered(messages, session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: sourceID, Directory: dir},
			NoticeKind:     kind,
		})
	}
	if !probe(session.InstructionNoticeContentBudget, "ws", "engine") {
		t.Fatal("same (SourceID, Directory, NoticeKind) must dedupe regardless of notice text")
	}
	if probe(session.InstructionNoticeUnavailable, "ws", "engine") {
		t.Fatal("a different NoticeKind in the same scope must not dedupe")
	}
	if probe(session.InstructionNoticeContentBudget, "ws", "web") || probe(session.InstructionNoticeContentBudget, "other", "engine") {
		t.Fatal("a different scope must not dedupe")
	}
}

func TestInstructionWarningsRouteByNoticeKindNotText(t *testing.T) {
	const arbitrary = "arbitrary text"
	const canonical = "Some project instruction files were omitted because the content budget was reached."
	row := func(kind session.InstructionNoticeKind) []prompt.InstructionManifest {
		return []prompt.InstructionManifest{{Kind: prompt.InstructionKind, Provenance: prompt.InstructionProvenanceProject, SourceID: "ws", NoticeKind: kind}}
	}
	warnings := func(text string, kind session.InstructionNoticeKind) []string {
		r := &Run{events: make(chan session.Event, 8)}
		messages := []session.Message{session.NewUserMessage(text)}
		(&Engine{}).warnInstructionAssembly(r, session.InstructionSnapshot{}, session.InstructionSnapshot{}, false, false, messages, row(kind))
		var got []string
		for len(r.events) > 0 {
			got = append(got, (<-r.events).Text)
		}
		return got
	}
	for _, tc := range []struct {
		kind session.InstructionNoticeKind
		want string
	}{
		{session.InstructionNoticeContentBudget, instructionContentWarning},
		{session.InstructionNoticeUnmapped, instructionUnmappedWarning},
		{session.InstructionNoticeReplacementIncomplete, instructionReplaceWarning},
	} {
		if got := warnings(arbitrary, tc.kind); len(got) != 1 || got[0] != tc.want {
			t.Fatalf("kind %q with arbitrary text: warnings = %q, want [%q]", tc.kind, got, tc.want)
		}
	}
	if got := warnings(canonical, ""); len(got) != 0 {
		t.Fatalf("canonical English text with no NoticeKind warned: %q", got)
	}
	if !instructionOmissionWarning([]session.Message{session.NewUserMessage(arbitrary)}, row(session.InstructionNoticeContentBudget)) {
		t.Fatal("ContentBudget notice with arbitrary text must be an omission warning")
	}
	if instructionOmissionWarning([]session.Message{session.NewUserMessage(canonical)}, row("")) {
		t.Fatal("canonical text without NoticeKind must not be an omission warning")
	}
}

func TestWarnLimitedProjectFragmentsByManifestNotText(t *testing.T) {
	runCheck := func(text string, row prompt.InstructionManifest) (warned, contentLimited bool) {
		diag := newInternalCapturingDiag()
		r := &Run{
			diag:             diag,
			fragments:        []session.Message{session.NewUserMessage(text)},
			fragmentManifest: []prompt.InstructionManifest{row},
		}
		contentLimited = warnLimitedProjectFragments(t.Context(), r)
		for _, rec := range diag.snapshot() {
			if rec.level == port.LevelWarn {
				warned = true
			}
		}
		return warned, contentLimited
	}
	for _, kind := range []session.InstructionNoticeKind{session.InstructionNoticeContentBudget, session.InstructionNoticeMetadataBudget} {
		warned, contentLimited := runCheck("arbitrary text", prompt.InstructionManifest{
			Kind:       prompt.InstructionKind,
			Provenance: prompt.InstructionProvenanceProject,
			SourceID:   "ws",
			NoticeKind: kind,
		})
		if !warned || contentLimited {
			t.Fatalf("notice kind %q: warned=%v contentLimited=%v, want true/false", kind, warned, contentLimited)
		}
	}
	for _, tc := range []struct {
		name             string
		partial, omitted bool
	}{
		{"partial", true, false},
		{"omitted", false, true},
	} {
		warned, contentLimited := runCheck("guidance", prompt.InstructionManifest{
			Kind:        prompt.InstructionKind,
			Provenance:  prompt.InstructionProvenanceProject,
			SourceID:    "ws",
			HasGuidance: true,
			Partial:     tc.partial,
			Omitted:     tc.omitted,
		})
		if !warned || !contentLimited {
			t.Fatalf("%s guidance row: warned=%v contentLimited=%v, want true/true", tc.name, warned, contentLimited)
		}
	}
	if warned, contentLimited := runCheck(
		"Some project instruction files were omitted because the content budget was reached.",
		prompt.InstructionManifest{Kind: prompt.InstructionKind, Provenance: prompt.InstructionProvenanceProject, SourceID: "ws"},
	); warned || contentLimited {
		t.Fatalf("canonical English text with no NoticeKind: warned=%v contentLimited=%v, want false/false", warned, contentLimited)
	}
	if warned, contentLimited := runCheck(
		"soul",
		prompt.InstructionManifest{Kind: prompt.InstructionKind, Provenance: prompt.InstructionProvenanceSoul, HasGuidance: true, Partial: true},
	); warned || contentLimited {
		t.Fatalf("non-project partial row: warned=%v contentLimited=%v, want false/false", warned, contentLimited)
	}
}

type countingInstructionAdmitter struct {
	prompt.RootAssembler
	calls map[string]int
}

func (c *countingInstructionAdmitter) AdmitPersistedInstruction(meta session.InstructionMeta) bool {
	c.calls[meta.SourceID]++
	return c.RootAssembler.AdmitPersistedInstruction(meta)
}

func TestInstructionSourceFilterMemoizesAndAdmitsGlobalNotices(t *testing.T) {
	ws := memfs.NewWorkspace("/ws")
	admitter := &countingInstructionAdmitter{
		RootAssembler: prompt.RootAssembler{Source: ws, SourceID: "ws", ExecPrefix: "."},
		calls:         map[string]int{},
	}
	if fn := instructionSourceFilter(admitter, false); fn != nil {
		t.Fatal("inactive scoped discovery returned non-nil filter")
	}
	keep := instructionSourceFilter(admitter, true)
	if keep == nil {
		t.Fatal("active scoped discovery returned nil filter")
	}
	for range 2 {
		if !keep("") {
			t.Fatal("global notice (empty sourceID) rejected under active scoped discovery")
		}
		if !keep("ws") || keep("other") {
			t.Fatal("unexpected source admission result")
		}
	}
	if admitter.calls["ws"] != 1 || admitter.calls["other"] != 1 || admitter.calls[""] != 0 {
		t.Fatalf("admitter calls = %v, want ws=1 other=1 empty=0", admitter.calls)
	}
}
