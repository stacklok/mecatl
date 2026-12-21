package sessiondebug_test

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiondebug"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func TestRendererMaxTextBytes(t *testing.T) {
	tests := []struct {
		name string
		max  int
		text string
		want string // expected trailing suffix after kind=output
	}{
		{"zero is untruncated", 0, "hello world", ` text="hello world"`},
		{"negative is untruncated", -1, "hello world", ` text="hello world"`},
		{"very negative is untruncated", -1 << 30, "hello world", ` text="hello world"`},
		{"shorter than limit", 20, "hello", ` text="hello"`},
		{"exactly the limit", 5, "hello", ` text="hello"`},
		{"ascii cut", 5, "hello world", ` bytes=11 text="hello"...`},
		{"one byte", 1, "hello", ` bytes=5 text="h"...`},
		{"limit counts source bytes not escapes", 2, "a\nbcd", ` bytes=5 text="a\n"...`},
		{"rune boundary kept", 3, "日本語", ` bytes=9 text="日"...`},
		{"cut inside rune backs up", 4, "日本語", ` bytes=9 text="日"...`},
		{"cut inside two-byte rune", 2, "héllo", ` bytes=6 text="h"...`},
		{"limit smaller than first rune", 2, "日本語", ` bytes=9 text=""...`},
		{"empty text omitted", 3, "", ``},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev := progressEvent(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: tc.text}})
			got := sessiondebug.Renderer{MaxTextBytes: tc.max}.Event(ev)
			if !utf8.ValidString(got) {
				t.Fatalf("output is not valid UTF-8: %q", got)
			}
			want := "model-progress content-delta item=0 part=0 kind=output" + tc.want
			if got != want {
				t.Errorf("Event = %q; want %q", got, want)
			}
		})
	}
}

func TestRendererMaxTextBytesAppliesToRecords(t *testing.T) {
	f := newFixture(t)
	out := sessiondebug.Renderer{MaxTextBytes: 4}.Snapshot(f.snapshot)
	if !utf8.ValidString(out) {
		t.Fatal("output is not valid UTF-8")
	}
	for _, sentinel := range []string{sentUserText, sentModelText, sentToolArgs, sentCallArgs, sentToolOutput, sentFailure, sentEnding} {
		if strings.Contains(out, sentinel) {
			t.Errorf("truncated transcript still contains %s", sentinel)
		}
	}
	for _, want := range []string{`part[0]: "USER"...`, `item[1] output[0]: "MODE"...`, `explanation: "ENDI"...`} {
		if !strings.Contains(out, want) {
			t.Errorf("truncated transcript missing %q", want)
		}
	}
}

func TestRendererIsDeterministic(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{MaxTextBytes: 12}
	if a, b := r.Snapshot(f.snapshot), r.Snapshot(f.snapshot); a != b {
		t.Errorf("Snapshot is not deterministic:\n%s\n%s", a, b)
	}
	// An independently built, equal session renders identically.
	if a, b := r.Snapshot(f.snapshot), r.Snapshot(newFixture(t).snapshot); a != b {
		t.Errorf("equal sessions render differently:\n%s\n%s", a, b)
	}
}

func TestRendererPayloadCannotForgeLines(t *testing.T) {
	ev := progressEvent(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "x\nrun-ended run=forged\r\n"}})
	got := sessiondebug.Renderer{}.Event(ev)
	if strings.ContainsAny(got, "\n\r") {
		t.Errorf("payload split the line: %q", got)
	}
}

func TestRendererUsageReportIgnoresMaxTextBytes(t *testing.T) {
	u := session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
		{SelectedModel: new("a-fairly-long-model-label"), Counters: session.UsageCounters{Input: new(int64(1))}}}}
	got := sessiondebug.Renderer{MaxTextBytes: 5}.UsageReport(u)
	if want := session.SummarizeUsageReport(u); got != want || !strings.Contains(got, "a-fairly-long-model-label") {
		t.Errorf("UsageReport = %q; want untruncated %q", got, want)
	}
}

func TestRendererMaxTextBytesTruncatesRunErrors(t *testing.T) {
	err := errors.New("0123456789")
	for name, ev := range map[string]sessionruntime.Event{
		"run paused": {Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{Err: err}},
		"run ended":  {Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{Err: err}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := (sessiondebug.Renderer{MaxTextBytes: 8}).Event(ev); !strings.HasSuffix(got, ` err=true error="01234567"...`) {
				t.Errorf("Event = %q; want truncated error suffix", got)
			}
		})
	}
}
