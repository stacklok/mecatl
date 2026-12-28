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
	// Every record is a header line followed by indented payload lines, with
	// session-relative IDs on occurrence-scoped records.
	sidPrefix := f.snapshot.SessionID().String() + ":"
	for i, s := range got {
		header, _, _ := strings.Cut(s, "\n")
		if strings.Contains(header, sidPrefix) {
			t.Errorf("record %d header still carries full session prefix: %q", i, header)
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

func TestRecordJSONArgumentsAndFallback(t *testing.T) {
	s, sid := newSession(t)
	var req session.ModelRequestID
	submit := func(build func(b *session.SessionCommit)) {
		t.Helper()
		b, err := s.BeginCommit()
		must(t, err)
		build(b)
		if result, err := s.SubmitCommit(context.Background(), b); err != nil || !result.Accepted {
			t.Fatalf("SubmitCommit = %+v, %v", result, err)
		}
	}
	submit(func(b *session.SessionCommit) {
		must(t, b.Create())
		must(t, b.ReplaceModelBinding(sid, session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	})
	var run session.RunID
	submit(func(b *session.SessionCommit) {
		var err error
		run, err = b.StartRun()
		must(t, err)
		_, err = b.AddUserInput(run, session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}})
		must(t, err)
		view, err := b.View()
		must(t, err)
		req, err = b.AddModelRequest(run, view, session.ModelRequest{
			Recipe: session.ConstructionRecipe{Algorithm: "alg", Version: 1, Parameters: []byte("p"), Check: []byte("c")},
		})
		must(t, err)
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.AddModelResponse(req, session.ModelResponse{
			Terminal: session.ResponseTerminalNormal,
			Items: []session.ResponseItem{
				{Call: &session.RequestedCall{ProviderCallID: "c1", Name: "pretty", Arguments: []byte("{\n  \"a\": 1,\n  \"b\": \"x\\ny\"\n}")}},
				{Call: &session.RequestedCall{ProviderCallID: "c2", Name: "broken", Arguments: []byte("{not\njson")}},
				{Call: &session.RequestedCall{ProviderCallID: "c3", Name: "sep", Arguments: []byte("{\"s\":\"a\u2028b\"}")}},
			},
		}))
	})
	snap := s.Snapshot()
	rv := snap.RecordAt(snap.RecordCount() - 1)
	got := sessiondebug.Renderer{}.Record(rv)
	for _, want := range []string{
		`item[0] call id="c1" name="pretty" arguments={"a":1,"b":"x\ny"}`,
		`item[1] call id="c2" name="broken" arguments="{not\njson"`,
		`item[2] call id="c3" name="sep" arguments="{\"s\":\"a\u2028b\"}"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Record missing %q in:\n%s", want, got)
		}
	}
	// Each call line stays strictly single-line (no embedded U+2028 or CR).
	if strings.ContainsAny(got, "\r\u2028\u2029") {
		t.Errorf("Record contains raw line separator: %q", got)
	}
	// MaxTextBytes truncates compact JSON safely.
	trunc := sessiondebug.Renderer{MaxTextBytes: 8}.Record(rv)
	if !strings.Contains(trunc, `item[0] call id="c1" name="pretty" arguments="{\"a\":1,\""...`) {
		t.Errorf("truncated Record = \n%s", trunc)
	}
}
