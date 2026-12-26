package modelrequest

import (
	"strings"

	"github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

// --- Package-internal caller surface ---

// project materializes owned request content from the selected immutable views.
// Final encoding validates the complete request and enforces codec limits.
func (s *chronologicalSelection) project() (format.RequestV1, error) {
	out := format.RequestV1{
		API:              s.binding.API(),
		Model:            s.binding.Model(),
		Settings:         s.binding.Settings().MutableClone(),
		RootInstructions: projectBlocks(s.root.Blocks()),
		UserInstructions: projectBlocks(s.user.Blocks()),
	}
	for i := 0; i < s.catalog.Tools().Len(); i++ {
		out.Tools = append(out.Tools, s.catalog.Tools().At(i).MutableClone())
	}
	conversation, err := s.conversation()
	if err != nil {
		return format.RequestV1{}, err
	}
	out.Conversation = conversation
	return out, nil
}

// coalesceTextParts joins adjacent text without inserting separators. Media parts
// retain their order and split text runs. Input parts are owned and are not mutated.
func coalesceTextParts(parts []sessionformat.ContentPart) []sessionformat.ContentPart {
	var out []sessionformat.ContentPart
	var text strings.Builder
	flush := func() {
		if text.Len() != 0 {
			out = append(out, textPart(text.String()))
			text.Reset()
		}
	}
	for _, part := range parts {
		if part.Text != nil {
			text.WriteString(*part.Text)
		} else {
			flush()
			out = append(out, part)
		}
	}
	flush()
	return out
}

func textPart(text string) sessionformat.ContentPart {
	return sessionformat.ContentPart{Text: &text}
}

// --- File-private helpers ---

// projectParts copies nonempty content and optionally frames an inline contribution.
func projectParts(v session.ContentPartList, frame string) []sessionformat.ContentPart {
	var out []sessionformat.ContentPart
	for i := 0; i < v.Len(); i++ {
		part := v.At(i)
		if text, ok := part.Text(); ok && text == "" {
			continue
		}
		if len(out) == 0 && frame != "" {
			out = append(out, textPart("<"+frame+">\n"))
		}
		out = append(out, part.MutableClone())
	}
	if len(out) != 0 && frame != "" {
		out = append(out, textPart("\n</"+frame+">"))
	}
	return coalesceTextParts(out)
}

func projectBlocks(v session.InstructionBlockList) []format.ContentBlock {
	var out []format.ContentBlock
	for i := 0; i < v.Len(); i++ {
		if parts := projectParts(v.At(i).Parts(), ""); len(parts) != 0 {
			out = append(out, format.ContentBlock{Parts: parts})
		}
	}
	return out
}

// conversation projects effective contributions and response/result groups in
// chronological order. Tool results follow their response in requested-call order,
// regardless of where the corresponding settlement facts occur in the source.
func (s *chronologicalSelection) conversation() ([]format.ConversationItem, error) {
	var out []format.ConversationItem
	for r := range s.source.Records() {
		if input, ok := r.EffectiveInput(); ok {
			for i := 0; i < input.Inputs().Len(); i++ {
				parts, frame, err := s.inputParts(input.Inputs().At(i))
				if err != nil {
					return nil, err
				}
				if projected := projectParts(parts, frame); len(projected) != 0 {
					out = append(out, format.ConversationItem{User: &format.UserMessage{Parts: projected}})
				}
			}
		}
		if response, ok := r.ModelResponse(); ok {
			assistant, err := s.assistant(response)
			if err != nil {
				return nil, err
			}
			if len(assistant.Items) != 0 {
				out = append(out, format.ConversationItem{Assistant: assistant})
			}
			for call := range response.Calls() {
				result, err := s.toolResult(call)
				if err != nil {
					return nil, err
				}
				out = append(out, format.ConversationItem{ToolResult: result})
			}
		}
	}
	return out, nil
}

// assistant projects a response item by item, resolving each item's envelope
// independently; reasoning is projected verbatim, only with a matched envelope.
func (s *chronologicalSelection) assistant(v session.ModelResponseView) (*format.AssistantMessage, error) {
	out := &format.AssistantMessage{}
	for i := 0; i < v.Items().Len(); i++ {
		item := v.Items().At(i)
		private, matched, err := s.privateItem(v.RequestID(), item)
		if err != nil {
			return nil, err
		}
		var owned *sessionformat.OpaqueProviderData
		if matched {
			clone := private.MutableClone()
			owned = &clone
		}
		if call, ok := item.Call(); ok {
			out.Items = append(out.Items, format.AssistantItem{Call: &format.ToolCall{ProviderCallID: call.ProviderCallID(), Name: call.Name(), Arguments: call.Arguments().Copy()}, Private: owned})
			continue
		}
		content, ok := item.Content()
		if !ok {
			continue
		}
		if content.Kind() == sessionformat.ResponseContentReasoning {
			if matched {
				out.Items = append(out.Items, format.AssistantItem{Reasoning: &format.ContentBlock{Parts: cloneParts(content.Parts())}, Private: owned})
			}
			continue
		}
		parts := projectParts(content.Parts(), "")
		if len(parts) == 0 && !matched {
			continue
		}
		block := &format.ContentBlock{Parts: parts}
		if content.Kind() == sessionformat.ResponseContentRefusal {
			out.Items = append(out.Items, format.AssistantItem{Refusal: block, Private: owned})
		} else {
			out.Items = append(out.Items, format.AssistantItem{Output: block, Private: owned})
		}
	}
	return out, nil
}

// cloneParts copies every part, including empty text, without joining text.
func cloneParts(v session.ContentPartList) []sessionformat.ContentPart {
	var out []sessionformat.ContentPart
	for i := 0; i < v.Len(); i++ {
		out = append(out, v.At(i).MutableClone())
	}
	return out
}
