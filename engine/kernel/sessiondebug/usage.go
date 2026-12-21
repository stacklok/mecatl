package sessiondebug

import "github.com/stacklok/mecatl/engine/kernel/session"

// UsageReport renders u as "state=<unset|active|withdrawn>" followed by
// "buckets=<n>" when empty or truncated past eight entries, then bracketed
// buckets listing selected route/model labels, present input/output counters,
// and non-zero optional breakdown counters. It is the same text
// session.SummarizeUsageReport produces, and the one Record embeds for usage
// records. It carries no free-form payload, so it ignores MaxTextBytes, and
// lists at most eight buckets followed by "+N".
func (Renderer) UsageReport(u session.UsageReport) string {
	return session.SummarizeUsageReport(u)
}
