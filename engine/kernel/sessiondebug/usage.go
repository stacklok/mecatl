package sessiondebug

import "github.com/stacklok/mecatl/engine/kernel/session"

// UsageReport renders u as "state=<unset|active|withdrawn> buckets=<n>" followed
// by bracketed buckets listing selected route/model labels and every reported
// token counter; an unknown counter is omitted, so a reported zero stays
// distinct. It is the same text session.SummarizeUsageReport produces, and the
// one Record embeds for usage records. It carries no free-form payload, so it
// ignores MaxTextBytes, and lists at most eight buckets followed by "+N".
func (Renderer) UsageReport(u session.UsageReport) string {
	return session.SummarizeUsageReport(u)
}
