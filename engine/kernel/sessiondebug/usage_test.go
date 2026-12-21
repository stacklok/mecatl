package sessiondebug_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiondebug"
)

func TestUsageReport(t *testing.T) {
	counters := session.UsageCounters{Input: new(int64(10)), Output: new(int64(5)), CacheRead: new(int64(1)),
		CacheWrite: new(int64(0)), Reasoning: new(int64(2))}
	nine := make([]session.UsageBucket, 9)
	tests := []struct {
		name string
		in   session.UsageReport
		want string
	}{
		{"unset", session.UsageReport{}, "state=unset buckets=0"},
		{"active no buckets", session.UsageReport{State: session.UsageReportActive}, "state=active buckets=0"},
		{"active unknown bucket", session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{}}}, "state=active buckets=1 []"},
		{"active one bucket", session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
			{SelectedRoute: new("route"), SelectedModel: new("model"), Counters: counters}}},
			`state=active buckets=1 [route="route" model="model" in=10 out=5 cache-read=1 cache-write=0 reasoning=2]`},
		{"active multiple buckets", session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
			{SelectedModel: new("a"), Counters: session.UsageCounters{Input: new(int64(1))}},
			{Counters: session.UsageCounters{Output: new(int64(0))}}}},
			`state=active buckets=2 [model="a" in=1] [out=0]`},
		{"active more than eight buckets", session.UsageReport{State: session.UsageReportActive, Buckets: nine},
			"state=active buckets=9 [] [] [] [] [] [] [] [] +1"},
		{"withdrawn", session.UsageReport{State: session.UsageReportWithdrawn}, "state=withdrawn buckets=0"},
		{"unknown state", session.UsageReport{State: "odd"}, `state="odd" buckets=0`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := (sessiondebug.Renderer{}).UsageReport(tc.in); got != tc.want {
				t.Errorf("UsageReport = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestUsageReportMatchesRecord proves usage records embed the same text.
func TestUsageReportMatchesRecord(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{}
	n := 0
	for rv := range f.snapshot.Records() {
		usage, ok := rv.Usage()
		if !ok {
			continue
		}
		n++
		want := r.UsageReport(usage.Report().MutableClone())
		if got := r.Record(rv); len(got) < len(want) || got[len(got)-len(want):] != want {
			t.Errorf("usage record %q does not end with %q", got, want)
		}
	}
	if n != 3 {
		t.Fatalf("fixture usage records = %d; want 3 (two active, one withdrawn)", n)
	}
}
