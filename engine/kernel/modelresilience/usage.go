package modelresilience

import (
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// usageAccumulator concatenates the disjoint usage buckets of one Invoke's
// failed attempts in attempt order so the terminal Outcome reports the spend
// of every attempt, not only the last. It holds detached clones, so later
// mutation of an inner report cannot alter it. It is owned by one Invoke
// goroutine and is not safe for concurrent use.
type usageAccumulator struct {
	buckets []session.UsageBucket
	// active records that some added report was active, even with no buckets,
	// so present-empty usage is preserved.
	active bool
}

// add appends detached copies of r's buckets when r is an active report. Nil
// and withdrawn reports add nothing.
func (u *usageAccumulator) add(r *session.UsageReport) {
	if r == nil || r.State != session.UsageReportActive {
		return
	}
	u.active = true
	for _, bucket := range r.Buckets {
		u.buckets = append(u.buckets, bucket.Clone())
	}
}

// attach sets out.Usage to the accumulated report for a terminal Outcome.
// When includeOut is true, out's own active buckets are appended first;
// callers pass false when returning an earlier failure whose usage is already
// accumulated, so it is never counted twice. If nothing active was
// accumulated, out.Usage is left unchanged. The attached report's buckets are
// owned by out; the accumulator must not be used afterward.
func (u *usageAccumulator) attach(out *modelexec.Outcome, includeOut bool) {
	if !u.active {
		return
	}
	if includeOut {
		u.add(out.Usage)
	}
	out.Usage = &session.UsageReport{State: session.UsageReportActive, Buckets: u.buckets}
}
