package sessiondebug_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiondebug"
)

func TestRecordAllKinds(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{}
	kinds := map[string]bool{}
	var got []string
	for rv := range f.snapshot.Records() {
		kinds[rv.Kind()] = true
		got = append(got, r.Record(rv))
	}
	if len(kinds) != 15 {
		t.Fatalf("fixture covered %d record kinds; want 15: %v", len(kinds), kinds)
	}
	// Every record is a header line (its Summary) plus payload lines that
	// are indented, so the transcript's top-level lines are exactly the headers.
	for i, s := range got {
		if header, _, _ := strings.Cut(s, "\n"); header != f.snapshot.RecordAt(i).Summary() {
			t.Errorf("record %d header = %q; want Summary %q", i, header, f.snapshot.RecordAt(i).Summary())
		}
	}
	if joined := strings.Join(got, "\n"); joined != wantSnapshot {
		t.Errorf("transcript mismatch\n got:\n%s\nwant:\n%s", joined, wantSnapshot)
	}
}

func TestRecordPayloadVisibility(t *testing.T) {
	out := sessiondebug.Renderer{}.Snapshot(newFixture(t).snapshot)
	for _, sentinel := range []string{sentUserText, sentModelText, sentReasoning, sentRefusal, sentRootInstr, sentUserInstr,
		sentEffective, sentToolArgs, sentCallArgs, sentToolOutput, sentToolJSON, sentResource, sentToolDiag, sentFailure,
		sentEnding, sentToolDesc} {
		if !strings.Contains(out, sentinel) {
			t.Errorf("transcript omits %s", sentinel)
		}
	}
	// Media bytes, opaque provider data, recipes and argument schemas are never rendered.
	for _, sentinel := range []string{sentMediaBytes, sentOpaque, sentRecipe, sentToolSchema} {
		if strings.Contains(out, sentinel) {
			t.Errorf("transcript leaks %s", sentinel)
		}
	}
}

func TestRecordZeroView(t *testing.T) {
	if got, want := (sessiondebug.Renderer{}).Record(session.RecordView{}), "record(unset)"; got != want {
		t.Fatalf("zero Record = %q; want %q", got, want)
	}
}

func TestRecordKeepsPayloadOnItsLine(t *testing.T) {
	f := newFixture(t)
	for rv := range f.snapshot.Records() {
		if _, ok := rv.ToolCatalog(); !ok {
			continue
		}
		out := sessiondebug.Renderer{}.Record(rv)
		// The "multi\nline" description renders escaped, on one line.
		if !strings.Contains(out, `tool "exec": "multi\nline"`) {
			t.Fatalf("catalog = %q; want escaped multi-line description", out)
		}
	}
}

func TestSnapshot(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{}
	if got := r.Snapshot(f.snapshot); got != wantSnapshot {
		t.Errorf("Snapshot mismatch\n got:\n%s\nwant:\n%s", got, wantSnapshot)
	}
	if got := r.Snapshot(session.Snapshot{}); got != "" {
		t.Errorf("zero Snapshot = %q; want empty", got)
	}
}

func TestRecordRendersProviderMedia(t *testing.T) {
	s, _ := newSession(t)
	b, err := s.BeginCommit()
	must(t, err)
	must(t, b.Create())
	run, err := b.StartRun()
	must(t, err)
	_, err = b.AddUserInput(run, session.UserInput{Parts: []session.ContentPart{{Media: &session.Media{
		Kind: session.MediaKindDocument, MIMEType: "application/pdf", Source: session.MediaSourceProvider,
		ProviderName: "prov\nname", ProviderScope: "tenant", ProviderReferenceID: "ref-1", Filename: "a.pdf"}}}})
	must(t, err)
	if result, err := s.SubmitCommit(context.Background(), b); err != nil || !result.Accepted {
		t.Fatalf("SubmitCommit = %+v, %v", result, err)
	}
	snap := s.Snapshot()
	got := sessiondebug.Renderer{}.Record(snap.RecordAt(snap.RecordCount() - 1))
	want := `  part[0]: media(document provider provider="prov\nname" reference="ref-1" mime="application/pdf" filename="a.pdf")`
	if !strings.HasSuffix(got, "\n"+want) {
		t.Errorf("Record = %q; want suffix %q", got, want)
	}
}
