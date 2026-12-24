package sessiondebug

import (
	"strings"

	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// Event renders ev as a compact single- or multi-line transcript with
// session-relative scoped IDs plus the payload that Summary omits, selected by
// ev.Kind as in Summary:
//   - EventCommitted adds every record of the commit, from
//     Snapshot.RecordsBetween(PrevHead, Snapshot.Head()), each rendered by
//     Record and indented two spaces; an unreadable range adds one error line;
//   - EventModelProgress renders the branch payload inline (omitting empty text
//     or arguments, and omitting byte counts unless MaxTextBytes truncates the
//     payload), so a stream stays one line per update;
//   - EventRunPaused and EventRunEnded append their error text, if any;
//   - EventCommitStatus shortens its trailing run/request ID to session-relative
//     form;
//   - EventWorkAbandoned shortens its trailing call, request, or run ID to
//     session-relative form;
//   - every other kind, a zero Event, a missing payload and an unknown Kind
//     render as their header line alone.
//
// Only EventWorkAbandoned carries elapsed time (elapsed=<dur>, measured on the
// runtime's deterministic Clock); the text carries no wall-clock time.
func (r Renderer) Event(ev sessionruntime.Event) string {
	switch ev.Kind {
	case sessionruntime.EventCommitted:
		return r.committed(ev)
	case sessionruntime.EventModelProgress:
		if ev.ModelProgress == nil {
			return ev.Summary()
		}
		return r.modelProgress(ev.ModelProgress)
	case sessionruntime.EventProvisionalTruncated:
		if ev.ProvisionalTruncated == nil {
			return ev.Summary()
		}
		var w summaryfmt.Writer
		w.Write("provisional-truncated")
		writeShortRunRequest(&w, ev.ProvisionalTruncated.RunID, ev.ProvisionalTruncated.RequestID)
		return w.String()
	case sessionruntime.EventProvisionalDiscarded:
		if ev.ProvisionalDiscarded == nil {
			return ev.Summary()
		}
		var w summaryfmt.Writer
		w.Write("provisional-discarded")
		writeShortRunRequest(&w, ev.ProvisionalDiscarded.RunID, ev.ProvisionalDiscarded.RequestID)
		return w.String()
	case sessionruntime.EventRunStage:
		if ev.RunStage == nil {
			return ev.Summary()
		}
		var w summaryfmt.Writer
		w.Write("run-stage")
		w.Token("stage", ev.RunStage.Stage.String())
		writeShortRunRequest(&w, ev.RunStage.RunID, ev.RunStage.RequestID)
		return w.String()
	case sessionruntime.EventRunPaused:
		if ev.RunPaused == nil {
			return ev.Summary()
		}
		s := shortenTrailingRunID(ev.Summary(), ev.RunPaused.RunID)
		if ev.RunPaused.Err != nil {
			s += " error=" + r.quote(ev.RunPaused.Err.Error())
		}
		return s
	case sessionruntime.EventRunEnded:
		if ev.RunEnded == nil {
			return ev.Summary()
		}
		s := shortenTrailingRunID(ev.Summary(), ev.RunEnded.RunID)
		if ev.RunEnded.Err != nil {
			s += " error=" + r.quote(ev.RunEnded.Err.Error())
		}
		return s
	case sessionruntime.EventCommitStatus:
		if ev.CommitStatus == nil {
			return ev.Summary()
		}
		return shortenTrailingRunRequest(ev.Summary(), ev.CommitStatus.RunID, ev.CommitStatus.RequestID)
	case sessionruntime.EventWorkAbandoned:
		if ev.WorkAbandoned == nil {
			return ev.Summary()
		}
		return shortenTrailingWorkID(ev.Summary(), ev.WorkAbandoned.Work)
	default:
		return ev.Summary()
	}
}

// --- File-private helpers ---

// committed renders one EventCommitted: its summary plus every record of the
// commit, or one error line if the range is unreadable.
func (r Renderer) committed(ev sessionruntime.Event) string {
	var l lines
	l.write(ev.Summary())
	if c := ev.Committed; c != nil {
		records, err := c.Snapshot.RecordsBetween(c.PrevHead, c.Snapshot.Head())
		if err != nil {
			l.add(1, "records: <unreadable: ", r.quote(err.Error()), ">")
			return l.String()
		}
		for rv := range records {
			l.add(0, indent(r.Record(rv)))
		}
	}
	return l.String()
}

// modelProgress renders one EventModelProgress as one compact line with
// payload inline and shortened request/run ID on the right.
func (r Renderer) modelProgress(m *sessionruntime.ModelProgressEvent) string {
	p := m.Progress
	branches := 0
	for _, set := range []bool{p.ContentDelta != nil, p.CallDelta != nil, p.UsageSnapshot != nil, p.Status != nil} {
		if set {
			branches++
		}
	}
	var w summaryfmt.Writer
	w.Write("model-progress")
	switch {
	case branches != 1:
		w.Byte(' ')
		w.Write(p.Summary())
	case p.ContentDelta != nil:
		d := p.ContentDelta
		w.Write(" content-delta")
		w.Count("item", d.ItemIndex)
		w.Count("part", d.PartIndex)
		switch d.Kind {
		case session.ResponseContentOutput, session.ResponseContentReasoning, session.ResponseContentRefusal:
			w.Field("kind", string(d.Kind))
		default:
			w.Label("kind", string(d.Kind))
		}
		if r.MaxTextBytes > 0 && len(d.Text) > r.MaxTextBytes {
			w.Count("bytes", len(d.Text))
		}
		if d.Text != "" {
			w.Field("text", r.quote(d.Text))
		}
	case p.CallDelta != nil:
		d := p.CallDelta
		w.Write(" call-delta")
		w.Count("item", d.ItemIndex)
		if d.ProviderCallID != "" {
			w.Label("provider-call-id", d.ProviderCallID)
		}
		if d.Name != "" {
			w.Label("name", d.Name)
		}
		if r.MaxTextBytes > 0 && len(d.Arguments) > r.MaxTextBytes {
			w.Count("arg-bytes", len(d.Arguments))
		}
		if len(d.Arguments) > 0 {
			w.Field("arguments", r.quote(string(d.Arguments)))
		}
	case p.UsageSnapshot != nil:
		w.Write(" usage-snapshot ")
		w.Write(session.SummarizeUsageReport(*p.UsageSnapshot))
	default:
		w.Byte(' ')
		w.Write(p.Summary())
		if p.Status.Summary != "" {
			w.Field("summary", r.quote(p.Status.Summary))
		}
	}
	writeShortRunRequest(&w, m.RunID, m.RequestID)
	return w.String()
}

// shortenTrailingRunID replaces the trailing " run=<session>:run:<n>" suffix
// emitted by Event.Summary with " run=run:<n>".
func shortenTrailingRunID(summary string, runID session.RunID) string {
	return shortenTrailingID(summary, "run", runID.String())
}

// shortenTrailingWorkID replaces the trailing call, request, or run ID suffix
// emitted by Event.Summary for EventWorkAbandoned with its session-relative form.
func shortenTrailingWorkID(summary string, k sessionruntime.AbandonedWork) string {
	switch {
	case k.CallID.String() != "":
		return shortenTrailingID(summary, "call", k.CallID.String())
	case k.RequestID.String() != "":
		return shortenTrailingID(summary, "request", k.RequestID.String())
	default:
		return shortenTrailingID(summary, "run", k.RunID.String())
	}
}

// shortenTrailingID replaces a trailing " key=<full>" suffix emitted by
// Event.Summary with the session-relative form of full; an empty full or a
// missing suffix leaves summary unchanged.
func shortenTrailingID(summary, key, full string) string {
	if full == "" {
		return summary
	}
	if prefix, ok := strings.CutSuffix(summary, " "+key+"="+full); ok {
		return prefix + " " + key + "=" + shortScopedID(full)
	}
	return summary
}

// shortenTrailingRunRequest replaces the trailing run/request suffix emitted by
// Event.Summary with session-relative IDs matching writeShortRunRequest.
func shortenTrailingRunRequest(summary string, runID session.RunID, reqID session.ModelRequestID) string {
	var full, short summaryfmt.Writer
	if req := reqID.String(); req != "" {
		if run := runID.String(); run != "" && !runID.Equal(reqID.RunID()) {
			full.Field("run", run)
		}
		full.Field("request", req)
	} else if run := runID.String(); run != "" {
		full.Field("run", run)
	}
	writeShortRunRequest(&short, runID, reqID)
	if suffix := full.String(); suffix != "" {
		if prefix, ok := strings.CutSuffix(summary, suffix); ok {
			return prefix + short.String()
		}
	}
	return summary
}
