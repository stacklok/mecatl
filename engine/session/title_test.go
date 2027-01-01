package session

import (
	"strings"
	"testing"
)

func TestSetTitleOnce(t *testing.T) {
	s := newTestSession(Limits{})
	if s.Title != "" {
		t.Fatalf("new session Title = %q, want empty", s.Title)
	}
	if s.TitleProvenance != TitleProvenanceUnknown {
		t.Fatalf("new session TitleProvenance = %q, want unknown", s.TitleProvenance)
	}
	// First genuine prompt sticks.
	s.SetTitle("Fix the flaky CI job")
	if got, want := s.Title, "Fix the flaky CI job"; got != want {
		t.Fatalf("after first SetTitle Title = %q, want %q", got, want)
	}
	if s.TitleProvenance != TitleProvenanceFirstPrompt {
		t.Fatalf("after SetTitle provenance = %q, want first-prompt", s.TitleProvenance)
	}
	// A second prompt does NOT overwrite (set-once).
	s.SetTitle("Refactor the auth layer")
	if got, want := s.Title, "Fix the flaky CI job"; got != want {
		t.Fatalf("after second SetTitle Title = %q, want %q (set-once)", got, want)
	}
	// An empty/whitespace-only text on an already-set session is a no-op.
	s.SetTitle("   ")
	if got, want := s.Title, "Fix the flaky CI job"; got != want {
		t.Fatalf("after empty SetTitle Title = %q, want %q", got, want)
	}
}

func TestSetTitleEmptyDoesNotSeed(t *testing.T) {
	s := newTestSession(Limits{})
	// An empty prompt never seeds (e.g. a multimodal-only prompt).
	s.SetTitle("")
	if s.Title != "" {
		t.Fatalf("after empty SetTitle Title = %q, want empty", s.Title)
	}
	// Whitespace-only is equivalent to empty.
	s.SetTitle("   \t\n  ")
	if s.Title != "" {
		t.Fatalf("after whitespace SetTitle Title = %q, want empty", s.Title)
	}
	// A later genuine prompt still seeds (the empty ones did not set-once).
	s.SetTitle("real prompt")
	if got, want := s.Title, "real prompt"; got != want {
		t.Fatalf("after genuine SetTitle Title = %q, want %q", got, want)
	}
}

func TestSetTitleClamps(t *testing.T) {
	s := newTestSession(Limits{})
	long := strings.Repeat("x", 200)
	s.SetTitle(long)
	// Clamped to maxTitleRunes (120) + "…".
	if got, want := s.Title, strings.Repeat("x", maxTitleRunes)+"…"; got != want {
		t.Fatalf("clamped Title len = %d, want %d (+…)", len([]rune(got)), maxTitleRunes+1)
	}
}

func TestRenameTitle(t *testing.T) {
	s := newTestSession(Limits{})
	if err := s.RenameTitle("  Operator title  "); err != nil {
		t.Fatalf("RenameTitle: %v", err)
	}
	if got, want := s.Title, "Operator title"; got != want {
		t.Fatalf("Title = %q, want %q", got, want)
	}
	if s.TitleProvenance != TitleProvenanceOperator {
		t.Fatalf("TitleProvenance = %q, want operator", s.TitleProvenance)
	}

	if err := s.RenameTitle(strings.Repeat("x", 200)); err != nil {
		t.Fatalf("RenameTitle long: %v", err)
	}
	if got, want := s.Title, strings.Repeat("x", maxTitleRunes)+"…"; got != want {
		t.Fatalf("clamped Title = %q, want %q", got, want)
	}

	if err := s.RenameTitle(" \t\n "); err == nil {
		t.Fatal("RenameTitle blank succeeded, want error")
	}
	if got, want := s.Title, strings.Repeat("x", maxTitleRunes)+"…"; got != want {
		t.Fatalf("blank rename changed Title = %q, want %q", got, want)
	}
}

func TestTitleGenerationMutationBumpsRevisionOnce(t *testing.T) {
	s := newTestSession(Limits{})
	s.ApplyTitleGeneration(TitleGenerationPending, []TitleAttempt{{ID: "attempt", Outcome: TitleAttemptDeferred}})
	if got := s.TitleRevision; got != 1 {
		t.Fatalf("TitleRevision = %d, want 1", got)
	}
	s.ApplyTitleGeneration(TitleGenerationPending, []TitleAttempt{{ID: "attempt", Outcome: TitleAttemptDeferred}})
	if got := s.TitleRevision; got != 1 {
		t.Fatalf("no-op TitleRevision = %d, want 1", got)
	}
}

func TestRestoreTitleMetadataRestoresAllMetadataAtomically(t *testing.T) {
	s := newTestSession(Limits{})
	s.SetTitle("old title")
	s.SetTitleGeneration(TitleGenerationPending)
	s.RecordTitleSourcePrompt("old source")
	s.RecordTitleAttempt(TitleAttempt{ID: "old", Outcome: TitleAttemptDeferred})

	attempts := []TitleAttempt{{ID: "attempt", Outcome: TitleAttemptInterrupted}}
	s.RestoreTitleMetadata("restored title", TitleProvenanceGenerated, 7, TitleGenerationExhausted, []string{"source"}, attempts)

	if got, want := s.Title, "restored title"; got != want {
		t.Errorf("Title = %q, want %q", got, want)
	}
	if got, want := s.TitleProvenance, TitleProvenanceGenerated; got != want {
		t.Errorf("TitleProvenance = %q, want %q", got, want)
	}
	if got, want := s.TitleRevision, uint64(7); got != want {
		t.Errorf("TitleRevision = %d, want %d", got, want)
	}
	if got, want := s.TitleGeneration, TitleGenerationExhausted; got != want {
		t.Errorf("TitleGeneration = %q, want %q", got, want)
	}
	if got, want := s.TitleSourcePrompts(), []string{"source"}; len(got) != len(want) || got[0] != want[0] {
		t.Errorf("TitleSourcePrompts = %#v, want %#v", got, want)
	}
	if got := s.TitleAttempts(); !equalTitleAttempts(got, attempts) {
		t.Errorf("TitleAttempts = %#v, want %#v", got, attempts)
	}
}

func TestTitleRevisionNoOpsDoNotAdvance(t *testing.T) {
	s := newTestSession(Limits{})
	for range maxTitleSourcePrompts {
		s.RecordTitleSourcePrompt("source")
	}
	before := s.TitleRevision
	s.RecordTitleSourcePrompt("overflow")
	if err := s.SetGeneratedTitle(" \t "); err == nil {
		t.Fatal("blank generated title succeeded")
	}
	if got := s.TitleRevision; got != before {
		t.Fatalf("no-op TitleRevision = %d, want %d", got, before)
	}
}

func TestTitleRevisionSaturatesAtMax(t *testing.T) {
	s := newTestSession(Limits{})
	s.TitleRevision = ^uint64(0)
	s.SetTitle("title")
	if got := s.TitleRevision; got != ^uint64(0) {
		t.Fatalf("TitleRevision = %d, want saturation", got)
	}
}

func TestTitleRevisionAdvancesOnlyForEffectiveMetadataMutations(t *testing.T) {
	s := newTestSession(Limits{})
	if s.TitleRevision != 0 {
		t.Fatalf("new session TitleRevision = %d, want 0", s.TitleRevision)
	}

	s.SetTitle("")
	s.SetTitle("first")
	s.SetTitle("second")
	if got := s.TitleRevision; got != 1 {
		t.Fatalf("SetTitle revision = %d, want 1", got)
	}

	if err := s.RenameTitle("first"); err != nil {
		t.Fatalf("RenameTitle: %v", err)
	}
	if err := s.RenameTitle("first"); err != nil {
		t.Fatalf("repeat RenameTitle: %v", err)
	}
	s.SetTitleGeneration(TitleGenerationDisabled)
	s.SetTitleGeneration(TitleGenerationPending)
	s.RecordTitleSourcePrompt("  ")
	s.RecordTitleSourcePrompt("source")
	s.RecordTitleAttempt(TitleAttempt{ID: "attempt", Outcome: TitleAttemptDeferred})
	if err := s.SetGeneratedTitle("generated"); err != nil {
		t.Fatalf("SetGeneratedTitle: %v", err)
	}
	if err := s.SetGeneratedTitle("generated"); err != nil {
		t.Fatalf("repeat SetGeneratedTitle: %v", err)
	}

	if got := s.TitleRevision; got != 6 {
		t.Fatalf("TitleRevision = %d, want 6", got)
	}
}

func TestClampTitle(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace-only", "   \t ", ""},
		{"short unchanged", "hello world", "hello world"},
		{"leading/trailing trimmed", "  hello  ", "hello"},
		{"exactly at limit", strings.Repeat("a", maxTitleRunes), strings.Repeat("a", maxTitleRunes)},
		{"over limit truncated", strings.Repeat("a", maxTitleRunes+1), strings.Repeat("a", maxTitleRunes) + "…"},
		{"over limit by a lot", strings.Repeat("a", 500), strings.Repeat("a", maxTitleRunes) + "…"},
		{"rune-safe (multibyte)", strings.Repeat("é", maxTitleRunes+5), strings.Repeat("é", maxTitleRunes) + "…"},
		{"multibyte under limit", "café résumé", "café résumé"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClampTitle(tc.in)
			if got != tc.want {
				t.Fatalf("ClampTitle(%q) = %q (len runes %d), want %q (len runes %d)",
					tc.in, got, len([]rune(got)), tc.want, len([]rune(tc.want)))
			}
			// Bound: never exceeds maxTitleRunes+1 (the +1 is the "…").
			if n := len([]rune(got)); n > maxTitleRunes+1 {
				t.Fatalf("ClampTitle(%q) rune len %d exceeds max %d+1", tc.in, n, maxTitleRunes)
			}
		})
	}
}

func TestIsSynthesisedSummary(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"", false},
		{"a real user prompt", false},
		{CompactionSummaryMarker, true},
		{CompactionSummaryMarker + " Earlier turns were summarised…", true},
		{Tier4SummaryMarker, true},
		{Tier4SummaryMarker + "\n## Goal\n…", true},
		{"[conversation compacted]", true},   // exact marker
		{"[earlier turns summarised]", true}, // exact marker
		{"conversation compacted", false},    // missing the leading bracket
	}
	for _, tc := range tests {
		if got := IsSynthesisedSummary(tc.text); got != tc.want {
			t.Fatalf("IsSynthesisedSummary(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestIsGenuineUserPrompt(t *testing.T) {
	tests := []struct {
		name string
		m    Message
		want bool
	}{
		{"genuine user text", NewUserMessage("fix the bug"), true},
		{"empty user text is still genuine (no summary prefix)", NewUserMessage(""), true},
		{"assistant role", NewAssistantMessage("hi", "", nil), false},
		{"system role", NewSystemMessage("sys"), false},
		{"tool role", NewToolMessage(NewToolResult("c1", "ok")), false},
		{"compaction summary marker", NewUserMessage(CompactionSummaryMarker + " …"), false},
		{"tier4 summary marker", NewUserMessage(Tier4SummaryMarker + "\n…"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGenuineUserPrompt(tc.m); got != tc.want {
				t.Fatalf("IsGenuineUserPrompt(role=%s) = %v, want %v", tc.m.Role, got, tc.want)
			}
		})
	}
}

func TestIsGenuineUserPromptExcludesHarnessProjectInstructions(t *testing.T) {
	user := func(text string, provenance UserPromptProvenance, meta *InstructionMeta) Message {
		m := NewUserMessage(text)
		m.UserPromptProvenance = provenance
		m.Instruction = meta
		return m
	}
	tag := `<project-instructions path="engine/AGENTS.md" scope="engine">body</project-instructions>`
	tests := []struct {
		name string
		msg  Message
		want bool
	}{
		{"harness with metadata", user("anything", UserPromptProvenanceHarness, &InstructionMeta{File: "engine/AGENTS.md"}), false},
		{"harness notice with metadata", user("Project instruction budget exhausted", UserPromptProvenanceHarness, &InstructionMeta{NoticeKind: InstructionNoticeContentBudget}), false},
		{"harness tag without metadata", user(tag, UserPromptProvenanceHarness, nil), true},
		{"scheduled harness delivery", user("run the nightly report", UserPromptProvenanceHarness, nil), true},
		{"principal prompt shaped like a tag", user(tag, UserPromptProvenancePrincipal, nil), true},
		{"unknown provenance prompt shaped like a tag", user(tag, UserPromptProvenanceUnknown, nil), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGenuineUserPrompt(tc.msg); got != tc.want {
				t.Fatalf("IsGenuineUserPrompt(%q) = %v, want %v", tc.msg.Text, got, tc.want)
			}
		})
	}
}

func TestSyntheticUserPromptReplay_Scenario1_GenuinePredicateRecognizesHarnessContinuations(t *testing.T) {
	const (
		gentle     = NoProgressNudgeText
		extractive = NoProgressExtractiveNudgeText
	)
	multimodal := NewUserMessageWithParts("", []Content{{Kind: MediaImage, MIMEType: "image/png", Data: []byte("pixels")}})
	tests := []struct {
		name string
		msg  Message
		want bool
	}{
		{name: "ordinary", msg: NewUserMessage("fix it"), want: true},
		{name: "empty", msg: NewUserMessage(""), want: true},
		{name: "multimodal", msg: multimodal, want: true},
		{name: "compaction", msg: NewUserMessage(CompactionSummaryMarker + " prior"), want: false},
		{name: "tier4 summary", msg: NewUserMessage(Tier4SummaryMarker + " prior"), want: false},
		{name: "gentle nudge", msg: NewUserMessage(gentle), want: false},
		{name: "extractive nudge", msg: NewUserMessage(extractive), want: false},
		{name: "background completion", msg: NewUserMessage("[harness note: 1 background subagent(s) finished: subagent-1 (end_turn). Collect each result with SubagentStatus before relying on it.]"), want: false},
		{name: "background pending", msg: NewUserMessage("[harness note: 1 background command(s) still running: shellcmd-1. Collect or wait for them with ShellStatus, cancel them, or finish — anything still running when you finish will be cancelled.]"), want: false},
		{name: "assistant", msg: NewAssistantMessage("fix it", "", nil), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGenuineUserPrompt(tc.msg); got != tc.want {
				t.Fatalf("IsGenuineUserPrompt(%q, %q) = %v, want %v", tc.msg.Role, tc.msg.Text, got, tc.want)
			}
		})
	}
}
