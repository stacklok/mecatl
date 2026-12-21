package session_test

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestSummarizeUsageReport(t *testing.T) {
	full := session.UsageBucket{SelectedRoute: new("route"), SelectedModel: new("model"), Counters: session.UsageCounters{
		Input: new(int64(10)), Output: new(int64(20)), CacheRead: new(int64(3)), CacheWrite: new(int64(0)), Reasoning: new(int64(7))}}
	var many []session.UsageBucket
	for i := range 10 {
		many = append(many, session.UsageBucket{Counters: session.UsageCounters{Input: new(int64(i))}})
	}
	for name, tc := range map[string]struct {
		report session.UsageReport
		want   string
	}{
		"zero":                {session.UsageReport{}, "state=unset buckets=0"},
		"active empty":        {session.UsageReport{State: session.UsageReportActive}, "state=active buckets=0"},
		"withdrawn":           {session.UsageReport{State: session.UsageReportWithdrawn}, "state=withdrawn buckets=0"},
		"unknown bucket":      {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{}}}, "state=active buckets=1 []"},
		"full bucket":         {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{full}}, `state=active buckets=1 [route="route" model="model" in=10 out=20 cache-read=3 cache-write=0 reasoning=7]`},
		"model only":          {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{SelectedModel: new("m")}}}, `state=active buckets=1 [model="m"]`},
		"reported zero":       {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{Counters: session.UsageCounters{Output: new(int64(0))}}}}, "state=active buckets=1 [out=0]"},
		"two buckets":         {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{full, {Counters: session.UsageCounters{Input: new(int64(1))}}}}, `state=active buckets=2 [route="route" model="model" in=10 out=20 cache-read=3 cache-write=0 reasoning=7] [in=1]`},
		"bounded bucket list": {session.UsageReport{State: session.UsageReportActive, Buckets: many}, "state=active buckets=10 [in=0] [in=1] [in=2] [in=3] [in=4] [in=5] [in=6] [in=7] +2"},
		"newline label":       {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{SelectedRoute: new("a\nb\r\u2028c")}}}, `state=active buckets=1 [route="a\nb\r\u2028c"]`},
		"long label":          {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{SelectedModel: new(strings.Repeat("é", 100))}}}, `state=active buckets=1 [model="` + strings.Repeat("é", 32) + `"...]`},
		// Byte 64 lands inside a 2-byte rune, so the cut backs off to byte 63.
		"mid-rune label":    {session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{SelectedModel: new("a" + strings.Repeat("é", 40))}}}, `state=active buckets=1 [model="a` + strings.Repeat("é", 31) + `"...]`},
		"unknown state":     {session.UsageReport{State: "bad\nstate"}, `state="bad\nstate" buckets=0`},
		"withdrawn payload": {session.UsageReport{State: session.UsageReportWithdrawn, Buckets: []session.UsageBucket{{Counters: session.UsageCounters{Input: new(int64(1))}}}}, "state=withdrawn buckets=1 [in=1]"},
	} {
		t.Run(name, func(t *testing.T) {
			got := session.SummarizeUsageReport(tc.report)
			if got != tc.want {
				t.Fatalf("SummarizeUsageReport = %q; want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("summary is not valid UTF-8: %q", got)
			}
			if strings.ContainsAny(got, "\n\r\u2028") {
				t.Fatalf("summary spans lines: %q", got)
			}
		})
	}
}

func TestUsageReportViewSummary(t *testing.T) {
	if got, want := (session.UsageReportView{}).Summary(), "state=unset buckets=0"; got != want {
		t.Fatalf("zero view = %q; want %q", got, want)
	}
	snap := summaryFixture(t).snapshot
	seen := 0
	for record := range snap.Records() {
		usage, ok := record.Usage()
		if !ok {
			continue
		}
		seen++
		report := usage.Report()
		if got, want := report.Summary(), session.SummarizeUsageReport(report.MutableClone()); got != want {
			t.Fatalf("view summary %q differs from report summary %q", got, want)
		}
	}
	if seen == 0 {
		t.Fatal("fixture has no usage records")
	}
}

func TestSummariesAreNotStringers(t *testing.T) {
	for _, v := range []any{session.RecordView{}, session.UsageReportView{}, session.UsageReport{}, session.UsageBucket{}} {
		if _, ok := v.(fmt.Stringer); ok {
			t.Errorf("%T implements fmt.Stringer; payload-bearing values must expose Summary only", v)
		}
	}
}
