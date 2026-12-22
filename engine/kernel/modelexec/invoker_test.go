package modelexec_test

import (
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestNewActiveUsageReport(t *testing.T) {
	one := session.UsageBucket{SelectedModel: new("m"), Counters: session.UsageCounters{Input: new(int64(3))}}
	two := session.UsageBucket{SelectedRoute: new("r")}
	for name, buckets := range map[string][]session.UsageBucket{
		"none":     nil,
		"one":      {one},
		"multiple": {one, two, {}},
	} {
		t.Run(name, func(t *testing.T) {
			r := modelexec.NewActiveUsageReport(buckets...)
			if r == nil || r.State != session.UsageReportActive || len(r.Buckets) != len(buckets) || r.Validate() != nil {
				t.Fatalf("NewActiveUsageReport() = %+v", r)
			}
			if !slices.EqualFunc(r.Buckets, buckets, session.UsageBucket.Equal) {
				t.Fatalf("Buckets = %+v, want %+v", r.Buckets, buckets)
			}
		})
	}
}

func TestNewActiveUsageReportSharesBuckets(t *testing.T) {
	buckets := []session.UsageBucket{{}}
	r := modelexec.NewActiveUsageReport(buckets...)
	buckets[0].SelectedModel = new("shared")
	if r.Buckets[0].SelectedModel == nil {
		t.Fatal("Buckets does not share the passed backing slice")
	}
}
