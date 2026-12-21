package modelresilience

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// usageReport returns an active report with one bucket per input count.
func usageReport(inputs ...int64) *session.UsageReport {
	r := &session.UsageReport{State: session.UsageReportActive}
	for _, in := range inputs {
		n := in
		r.Buckets = append(r.Buckets, session.UsageBucket{Counters: session.UsageCounters{Input: &n}})
	}
	return r
}

// bucketInputs returns the Input counter of each bucket in r, or nil for a nil
// report.
func bucketInputs(t *testing.T, r *session.UsageReport) []int64 {
	t.Helper()
	if r == nil {
		return nil
	}
	if r.State != session.UsageReportActive {
		t.Fatalf("usage state = %q, want active", r.State)
	}
	out := []int64{}
	for _, b := range r.Buckets {
		out = append(out, *b.Counters.Input)
	}
	return out
}

func assertInputs(t *testing.T, r *session.UsageReport, want ...int64) {
	t.Helper()
	got := bucketInputs(t, r)
	if len(got) != len(want) {
		t.Fatalf("bucket inputs = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("bucket inputs = %v, want %v", got, want)
		}
	}
}

func TestUsageAccumulatorConcatenatesDetachedBuckets(t *testing.T) {
	var u usageAccumulator
	first, second := usageReport(1, 2), usageReport(3)
	u.add(first)
	u.add(nil)
	u.add(&session.UsageReport{State: session.UsageReportWithdrawn})
	u.add(second)
	*first.Buckets[0].Counters.Input = 100
	first.Buckets[1] = session.UsageBucket{}

	out := modelexec.Outcome{Usage: usageReport(4)}
	final := out.Usage
	u.attach(&out, true)
	assertInputs(t, out.Usage, 1, 2, 3, 4)
	*final.Buckets[0].Counters.Input = 400
	assertInputs(t, out.Usage, 1, 2, 3, 4)
}

func TestUsageAccumulatorAttach(t *testing.T) {
	t.Run("nothing active leaves usage unchanged", func(t *testing.T) {
		var u usageAccumulator
		u.add(&session.UsageReport{State: session.UsageReportWithdrawn})
		withdrawn := &session.UsageReport{State: session.UsageReportWithdrawn}
		out := modelexec.Outcome{Usage: withdrawn}
		u.attach(&out, true)
		if out.Usage != withdrawn {
			t.Fatalf("Usage = %+v, want unchanged", out.Usage)
		}
		out = modelexec.Outcome{}
		u.attach(&out, false)
		if out.Usage != nil {
			t.Fatalf("Usage = %+v, want nil", out.Usage)
		}
	})
	t.Run("earlier buckets replace nil final usage", func(t *testing.T) {
		var u usageAccumulator
		u.add(usageReport(1))
		out := modelexec.Outcome{}
		u.attach(&out, true)
		assertInputs(t, out.Usage, 1)
	})
	t.Run("present-empty usage is preserved", func(t *testing.T) {
		var u usageAccumulator
		u.add(&session.UsageReport{State: session.UsageReportActive})
		out := modelexec.Outcome{}
		u.attach(&out, true)
		assertInputs(t, out.Usage)
	})
	t.Run("already accumulated usage is not counted twice", func(t *testing.T) {
		var u usageAccumulator
		prior := modelexec.Outcome{Usage: usageReport(1)}
		u.add(usageReport(0))
		u.add(prior.Usage)
		u.attach(&prior, false)
		assertInputs(t, prior.Usage, 0, 1)
	})
}
