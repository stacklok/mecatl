package sessiondebug

import (
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Record renders rv as a compact metadata header (with session-relative scoped
// IDs) followed by the payload that Summary omits, one indented line per item:
//   - user input and effective input parts, instruction block parts and tool
//     catalog names with descriptions;
//   - model response content text (output, reasoning, refusal) and requested
//     calls with their arguments (compact JSON when valid, Go-quoted otherwise);
//   - tool invocation arguments as compact JSON, tool output parts and tool
//     disposition diagnostics;
//   - run-end and invocation-failure explanations.
//
// Media is summarized by kind, source, type and size, never by its bytes.
// Every other kind, a zero view and an unknown kind render as their header line
// alone; usage records therefore embed UsageReport's text.
func (r Renderer) Record(rv session.RecordView) string {
	var l lines
	l.write(recordHeader(rv))
	if v, ok := rv.UserInput(); ok {
		r.parts(&l, "part", v.Parts())
	}
	if v, ok := rv.EffectiveInput(); ok {
		r.effectiveInputs(&l, v)
	}
	if v, ok := rv.RunEnded(); ok {
		if text, ok := v.Explanation(); ok {
			l.add(1, "explanation: ", r.quote(text))
		}
	}
	if v, ok := rv.ModelResponse(); ok {
		r.modelResponse(&l, v)
	}
	if v, ok := rv.ToolInvocation(); ok {
		args, err := v.Arguments().MarshalJSON()
		if err != nil {
			l.add(1, "arguments: <unrenderable: ", r.quote(err.Error()), ">")
		} else {
			l.add(1, "arguments: ", r.jsonOrQuote(args))
		}
	}
	if v, ok := rv.ToolDisposition(); ok {
		r.toolDisposition(&l, v)
	}
	if v, ok := rv.InvocationFailure(); ok {
		if text, ok := v.Explanation(); ok {
			l.add(1, "explanation: ", r.quote(text))
		}
	}
	if v, ok := rv.UserInstructions(); ok {
		r.blocks(&l, v.Blocks())
	}
	if v, ok := rv.RootInstructions(); ok {
		r.blocks(&l, v.Blocks())
	}
	if v, ok := rv.ToolCatalog(); ok {
		tools := v.Tools()
		for i := range tools.Len() {
			tool := tools.At(i)
			l.add(1, "tool ", r.quote(tool.Name()), ": ", r.quote(tool.Description()))
		}
	}
	return l.String()
}

// Snapshot renders every record of snap in commit order, separated by newlines
// with no trailing newline. A zero or empty snapshot renders as "".
func (r Renderer) Snapshot(snap session.Snapshot) string {
	var l lines
	for rv := range snap.Records() {
		if l.len() > 0 {
			l.writeByte('\n')
		}
		l.write(r.Record(rv))
	}
	return l.String()
}

// --- File-private helpers ---

// recordHeader renders rv's top line for transcripts: session-relative scoped
// IDs (omitting the repeating "<session>:" prefix) and without redundant name
// lists that are immediately expanded below.
func recordHeader(rv session.RecordView) string {
	var w summaryfmt.Writer
	if v, ok := rv.UserInput(); ok {
		w.Write("user-input")
		w.Field("id", shortScopedID(v.ID().String()))
		w.Count("parts", v.Parts().Len())
		return w.String()
	}
	if v, ok := rv.RunStarted(); ok {
		w.Write("run-started")
		w.Field("id", shortScopedID(v.ID().String()))
		return w.String()
	}
	if v, ok := rv.RunEnded(); ok {
		return runEndedHeader(v)
	}
	if v, ok := rv.ModelRequest(); ok {
		w.Write("model-request")
		w.Field("id", shortScopedID(v.ID().String()))
		if retry, ok := v.RetryOf(); ok {
			w.Field("retry-of", shortScopedID(retry.String()))
		}
		return w.String()
	}
	if v, ok := rv.ModelResponse(); ok {
		return modelResponseHeader(v)
	}
	if v, ok := rv.ToolInvocation(); ok {
		w.Write("tool-invocation")
		w.Field("call", shortScopedID(v.CallID().String()))
		w.Label("name", v.Name())
		if n := v.Prerequisites().Len(); n > 0 {
			w.Count("prerequisites", n)
		}
		return w.String()
	}
	if v, ok := rv.ToolDisposition(); ok {
		return toolDispositionHeader(v)
	}
	if v, ok := rv.Usage(); ok {
		return usageHeader(v)
	}
	if v, ok := rv.InvocationFailure(); ok {
		w.Write("invocation-failure")
		w.Field("request", shortScopedID(v.RequestID().String()))
		w.Field("class", string(v.Class()))
		return w.String()
	}
	if v, ok := rv.EffectiveInput(); ok {
		w.Write("effective-input")
		w.Field("run", shortScopedID(v.RunID().String()))
		w.Count("inputs", v.Inputs().Len())
		return w.String()
	}
	if v, ok := rv.ToolCatalog(); ok {
		w.Write("tool-catalog")
		w.Field("session", v.SessionID().String())
		w.Count("tools", v.Tools().Len())
		return w.String()
	}
	return rv.Summary()
}

func runEndedHeader(v session.RunEndedView) string {
	var w summaryfmt.Writer
	w.Write("run-ended")
	w.Field("run", shortScopedID(v.RunID().String()))
	w.Field("reason", string(v.Reason()))
	if v.BulkToolCloseout() {
		w.Field("bulk-tool-closeout", "true")
	}
	if capture, ok := v.Capture(); ok {
		w.Field("capture-request", shortScopedID(capture.RequestID().String()))
	}
	return w.String()
}

func modelResponseHeader(v session.ModelResponseView) string {
	var w summaryfmt.Writer
	w.Write("model-response")
	w.Field("request", shortScopedID(v.RequestID().String()))
	w.Field("terminal", string(v.Terminal()))
	if reason, ok := v.ProviderStopReason(); ok {
		w.Label("stop-reason", reason)
	}
	parts := 0
	for _, item := range v.Items().All() {
		if content, ok := item.Content(); ok {
			parts += content.Parts().Len()
		}
	}
	calls := v.CallCount()
	if parts == 0 && calls == 0 {
		w.Count("items", 0)
		return w.String()
	}
	if parts > 0 {
		w.Count("parts", parts)
	}
	if calls > 0 {
		w.Count("calls", calls)
	}
	return w.String()
}

func toolDispositionHeader(v session.ToolDispositionView) string {
	var w summaryfmt.Writer
	w.Write("tool-disposition")
	w.Field("call", shortScopedID(v.CallID().String()))
	if returned, ok := v.Returned(); ok {
		w.Field("outcome", "returned")
		w.Field("status", string(returned.Status()))
		w.Field("capture", string(returned.Output().Capture()))
		w.Count("parts", returned.Output().Parts().Len())
	} else if notInvoked, ok := v.NotInvoked(); ok {
		w.Field("outcome", "not-invoked")
		w.Field("reason", string(notInvoked.Reason()))
	} else if ind, ok := v.Indeterminate(); ok {
		w.Field("outcome", "indeterminate")
		w.Field("reason", string(ind.Reason()))
		w.Field("capture", string(ind.Output().Capture()))
		w.Count("parts", ind.Output().Parts().Len())
	}
	return w.String()
}

func usageHeader(v session.UsageView) string {
	var w summaryfmt.Writer
	w.Write("usage")
	w.Field("id", shortScopedID(v.ID().String()))
	if def, ok := v.Definition(); ok {
		w.Label("purpose", def.Purpose())
		if request, ok := def.RequestID(); ok {
			if run, ok := def.RunID(); ok && !run.Equal(request.RunID()) {
				w.Field("run", shortScopedID(run.String()))
			}
			w.Field("request", shortScopedID(request.String()))
		} else if run, ok := def.RunID(); ok {
			w.Field("run", shortScopedID(run.String()))
		}
	}
	w.Byte(' ')
	w.Write(v.Report().Summary())
	return w.String()
}

// parts adds one "<label>[i]: <part>" line per content part.
func (r Renderer) parts(l *lines, label string, parts session.ContentPartList) {
	for i := range parts.Len() {
		l.add(1, label, "[", strconv.Itoa(i), "]: ", r.part(parts.At(i)))
	}
}

// part renders a text part as its quoted text and a media part as a summary.
func (r Renderer) part(p session.ContentPartView) string {
	if text, ok := p.Text(); ok {
		return r.quote(text)
	}
	if m, ok := p.Media(); ok {
		return r.media(m)
	}
	return "<empty part>"
}

// media summarizes m without its inline bytes.
func (r Renderer) media(m session.MediaView) string {
	s := "media(" + string(m.Kind()) + " " + string(m.Source())
	switch m.Source() {
	case session.MediaSourceInline:
		s += " bytes=" + strconv.Itoa(m.InlineData().Len())
	case session.MediaSourceRemote:
		s += " uri=" + r.quote(m.RemoteURI())
	case session.MediaSourceProvider:
		s += " provider=" + r.quote(m.ProviderName()) + " reference=" + r.quote(m.ProviderReferenceID())
	}
	for _, f := range []struct{ key, val string }{
		{"mime", m.MIMEType()}, {"filename", m.Filename()}, {"title", m.Title()},
	} {
		if f.val != "" {
			s += " " + f.key + "=" + r.quote(f.val)
		}
	}
	return s + ")"
}

// effectiveInputs adds each input as a user-input reference or inline content.
func (r Renderer) effectiveInputs(l *lines, v session.EffectiveInputView) {
	inputs := v.Inputs()
	for i := range inputs.Len() {
		input, n := inputs.At(i), strconv.Itoa(i)
		if id, ok := input.UserInputID(); ok {
			l.add(1, "input[", n, "]: user-input ", shortScopedID(id.String()))
		}
		if inline, ok := input.Inline(); ok {
			l.add(1, "input[", n, "]: inline actor=", r.quote(string(inline.Actor())),
				" purpose=", r.quote(string(inline.Purpose())), " source=", r.quote(inline.Source().Description()))
			r.parts(l, "input["+n+"] part", inline.Parts())
		}
	}
}

// blocks adds the parts of each instruction block under its quoted key.
func (r Renderer) blocks(l *lines, blocks session.InstructionBlockList) {
	for i := range blocks.Len() {
		block := blocks.At(i)
		r.parts(l, "block "+r.quote(block.Key())+" part", block.Parts())
	}
}

// modelResponse adds content parts under "item[i] <kind>" and calls with their
// compact JSON (or Go-quoted) arguments.
func (r Renderer) modelResponse(l *lines, v session.ModelResponseView) {
	items := v.Items()
	for i := range items.Len() {
		item, n := items.At(i), strconv.Itoa(i)
		if content, ok := item.Content(); ok {
			r.parts(l, "item["+n+"] "+string(content.Kind()), content.Parts())
		}
		if call, ok := item.Call(); ok {
			l.add(1, "item[", n, "] call id=", r.quote(call.ProviderCallID()), " name=", r.quote(call.Name()),
				" arguments=", r.jsonOrQuote(call.Arguments().Copy()))
		}
	}
}

// toolDisposition adds the retained output of a returned or indeterminate
// outcome and the optional diagnostic.
func (r Renderer) toolDisposition(l *lines, v session.ToolDispositionView) {
	if returned, ok := v.Returned(); ok {
		r.toolOutput(l, returned.Output())
	}
	if indeterminate, ok := v.Indeterminate(); ok {
		r.toolOutput(l, indeterminate.Output())
	}
	if diagnostic, ok := v.Diagnostic(); ok {
		l.add(1, "diagnostic: ", r.quote(diagnostic))
	}
}

// toolOutput adds one "output[i]" line per retained output part.
func (r Renderer) toolOutput(l *lines, output session.ToolOutputView) {
	parts := output.Parts()
	for i := range parts.Len() {
		part, label := parts.At(i), "output["+strconv.Itoa(i)+"]"
		if content, ok := part.Content(); ok {
			l.add(1, label, ": ", r.part(content))
		}
		if data, ok := part.JSON(); ok {
			l.add(1, label, " json: ", r.jsonOrQuote(data.Copy()))
		}
		if link, ok := part.ResourceLink(); ok {
			l.add(1, label, " resource-link: ", r.resource(link))
		}
		if embedded, ok := part.Resource(); ok {
			s := r.resource(embedded.Resource())
			if text, ok := embedded.Text(); ok {
				s += " text=" + r.quote(text)
			}
			if blob, ok := embedded.Blob(); ok {
				s += " blob-bytes=" + strconv.Itoa(blob.Len())
			}
			l.add(1, label, " resource: ", s)
		}
	}
}

// resource renders a resource reference's URI and present optional labels.
func (r Renderer) resource(v session.ToolResourceView) string {
	s := "uri=" + r.quote(v.URI())
	for _, f := range []struct {
		key string
		get func() (string, bool)
	}{{"name", v.Name}, {"title", v.Title}, {"mime", v.MIMEType}} {
		if val, ok := f.get(); ok {
			s += " " + f.key + "=" + r.quote(val)
		}
	}
	return s
}
