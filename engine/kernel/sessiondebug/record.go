package sessiondebug

import (
	"strconv"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Record renders rv as its metadata Summary line followed by the payload that
// Summary omits, one indented line per item:
//   - user input and effective input parts, instruction block parts and tool
//     catalog names with descriptions;
//   - model response content text (output, reasoning, refusal) and requested
//     calls with their raw arguments;
//   - tool invocation arguments as JSON, tool output parts and tool disposition
//     diagnostics;
//   - run-end and invocation-failure explanations.
//
// Media is summarized by kind, source, type and size, never by its bytes.
// Every other kind, a zero view and an unknown kind render as their Summary
// line alone; usage records therefore embed UsageReport's text.
func (r Renderer) Record(rv session.RecordView) string {
	var l lines
	l.write(rv.Summary())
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
			l.add(1, "arguments: ", r.quote(string(args)))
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
			l.add(1, "input[", n, "]: user-input ", id.String())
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
// raw argument bytes.
func (r Renderer) modelResponse(l *lines, v session.ModelResponseView) {
	items := v.Items()
	for i := range items.Len() {
		item, n := items.At(i), strconv.Itoa(i)
		if content, ok := item.Content(); ok {
			r.parts(l, "item["+n+"] "+string(content.Kind()), content.Parts())
		}
		if call, ok := item.Call(); ok {
			l.add(1, "item[", n, "] call id=", r.quote(call.ProviderCallID()), " name=", r.quote(call.Name()),
				" arguments=", r.quote(string(call.Arguments().Copy())))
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
			l.add(1, label, " json: ", r.quote(string(data.Copy())))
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
