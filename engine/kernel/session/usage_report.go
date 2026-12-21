package session

import (
	"strconv"
	"strings"

	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

// UsageReport is a complete latest-replacement observation, never a delta/merge.
// Its zero Go value is invalid because state is empty; active with no measurements
// is valid unknown usage. Assignment shares the bucket slice and nested pointers;
// Clone detaches them. See format's owner-local field contracts for selected labels
// and disjointness.
type UsageReport = sessionformat.UsageReport

// UsageReportState is the closed active/withdrawn vocabulary; the empty string is invalid.
type UsageReportState = sessionformat.UsageReportState

const (
	// UsageReportActive includes the identity in effective accounting.
	UsageReportActive = sessionformat.UsageReportActive
	// UsageReportWithdrawn excludes the identity without deleting its history;
	// it requires no buckets and can later be replaced by an active report.
	UsageReportWithdrawn = sessionformat.UsageReportWithdrawn
)

// UsageBucket is producer-asserted disjoint consumption. Its zero Go value is valid
// unknown usage, not numerical zero. Assignment shares selected-label and counter
// pointers; Clone detaches them.
type UsageBucket = sessionformat.UsageBucket

// UsageCounters holds five optional nonnegative token counts. Nil differs from
// reported zero; breakdowns do not add to inclusive input/output. Assignment shares
// pointers; Clone detaches them. Its zero Go value means all measurements unknown,
// not numerical zero.
type UsageCounters = sessionformat.UsageCounters

// UsageReportView retains immutable context-free report backing for its lifetime.
// Zero has empty invalid state and no buckets. Reads and collection creation are
// O(1), borrowing backing without sibling clones; traversal is O(buckets).
// MutableClone detaches the complete report; a bucket's MutableClone detaches only
// that bucket.
//
//dtogen:include
type UsageReportView struct {
	value *sessionformat.UsageReport
}

// Summary returns the single-line diagnostic text SummarizeUsageReport produces
// for this view's report; a zero view reports state=unset buckets=0. It is
// metadata-only (state, bucket count, selected labels, token counters) and not a
// wire or parseable format.
func (v UsageReportView) Summary() string {
	if v.value == nil {
		return SummarizeUsageReport(UsageReport{})
	}
	return SummarizeUsageReport(*v.value)
}

// SummarizeUsageReport returns bounded single-line diagnostic text for r:
// "state=<state> buckets=<n>" followed by up to eight bracketed buckets, each
// listing its quoted selected route/model labels and every present token counter
// (in, out, cache-read, cache-write, reasoning); unknown values are omitted, so a
// reported zero stays distinct from unknown. An empty State prints as unset and
// an unrecognized one as a quoted label. The text is metadata-only and not a wire
// or parseable format. It does not validate r.
func SummarizeUsageReport(r UsageReport) string {
	var w summaryWriter
	switch r.State {
	case "":
		w.write("state=unset")
	case UsageReportActive, UsageReportWithdrawn:
		w.write("state=")
		w.write(string(r.State))
	default:
		w.write("state=")
		w.quoted(string(r.State))
	}
	w.count("buckets", len(r.Buckets))
	for i := range r.Buckets {
		if i == maxSummaryListed {
			w.write(" +")
			w.write(strconv.Itoa(len(r.Buckets) - maxSummaryListed))
			break
		}
		w.write(" [")
		w.write(summarizeUsageBucket(&r.Buckets[i]))
		w.writeByte(']')
	}
	return w.String()
}

// summarizeUsageBucket lists a bucket's present fields separated by single spaces.
func summarizeUsageBucket(b *UsageBucket) string {
	var w summaryWriter
	if b.SelectedRoute != nil {
		w.label("route", *b.SelectedRoute)
	}
	if b.SelectedModel != nil {
		w.label("model", *b.SelectedModel)
	}
	for _, c := range []struct {
		key string
		n   *int64
	}{
		{"in", b.Counters.Input},
		{"out", b.Counters.Output},
		{"cache-read", b.Counters.CacheRead},
		{"cache-write", b.Counters.CacheWrite},
		{"reasoning", b.Counters.Reasoning},
	} {
		if c.n != nil {
			w.field(c.key, strconv.FormatInt(*c.n, 10))
		}
	}
	return strings.TrimPrefix(w.String(), " ")
}

// UsageBucketView retains immutable context-free bucket backing for its lifetime.
// Zero has absent selected labels and unknown counters. Navigation is O(1) without
// sibling clones; MutableClone detaches only this bucket's subtree.
//
//dtogen:include
type UsageBucketView struct {
	value *sessionformat.UsageBucket
}

// UsageCountersView retains immutable counter backing for its lifetime. Zero and
// absent counters return zero, false, distinct from reported zero, true. Reads are
// O(1); MutableClone detaches all present counter pointers.
//
//dtogen:include
type UsageCountersView struct {
	value *sessionformat.UsageCounters
}
