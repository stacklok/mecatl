package sessiondebug

import "github.com/stacklok/mecatl/engine/kernel/sessionruntime"

// Event renders ev as its metadata Summary line plus the payload that Summary
// omits, selected by ev.Kind as in Summary:
//   - EventCommitted adds every record of the commit, from
//     Snapshot.RecordsBetween(PrevHead, Snapshot.Head()), each rendered by
//     Record and indented two spaces; an unreadable range adds one error line;
//   - EventModelProgress appends the delta text, requested-call arguments or
//     status summary to the same line, so a stream stays one line per update;
//   - EventRunPaused and EventRunEnded append their error text, if any;
//   - every other kind, a zero Event, a missing payload and an unknown Kind
//     render as the Summary line alone.
//
// The text carries no elapsed or wall-clock time.
func (r Renderer) Event(ev sessionruntime.Event) string {
	var l lines
	l.write(ev.Summary())
	switch ev.Kind {
	case sessionruntime.EventCommitted:
		if c := ev.Committed; c != nil {
			records, err := c.Snapshot.RecordsBetween(c.PrevHead, c.Snapshot.Head())
			if err != nil {
				l.add(1, "records: <unreadable: ", r.quote(err.Error()), ">")
				break
			}
			for rv := range records {
				l.add(0, indent(r.Record(rv)))
			}
		}
	case sessionruntime.EventModelProgress:
		if m := ev.ModelProgress; m != nil {
			r.progress(&l, m)
		}
	case sessionruntime.EventRunPaused:
		if p := ev.RunPaused; p != nil && p.Err != nil {
			l.write(" error=" + r.quote(p.Err.Error()))
		}
	case sessionruntime.EventRunEnded:
		if e := ev.RunEnded; e != nil && e.Err != nil {
			l.write(" error=" + r.quote(e.Err.Error()))
		}
	}
	return l.String()
}

// progress appends the payload of m's single populated branch to the header.
func (r Renderer) progress(l *lines, m *sessionruntime.ModelProgressEvent) {
	p := m.Progress
	if d := p.ContentDelta; d != nil {
		l.write(" text=" + r.quote(d.Text))
	}
	if d := p.CallDelta; d != nil {
		l.write(" arguments=" + r.quote(string(d.Arguments)))
	}
	if s := p.Status; s != nil && s.Summary != "" {
		l.write(" summary=" + r.quote(s.Summary))
	}
}
