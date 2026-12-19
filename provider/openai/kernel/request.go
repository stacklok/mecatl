package kernel

import (
	"encoding/json"
	"strings"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/responses"
	"github.com/openai/openai-go/v4/shared"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Outcome-specific placeholders used only when a replayed ToolResult carries no
// text parts (empty text would be rejected by strict Responses upstreams).
const (
	emptyToolOutputSuccess       = "(tool returned no output)"
	emptyToolOutputReturnedError = "(tool returned an error with no output)"
	emptyToolOutputNotInvoked    = "(tool was not invoked)"
	emptyToolOutputIndeterminate = "(tool outcome is unknown; side effects may have occurred)"
)

type contentPartList interface {
	Len() int
	At(int) modelrequest.ContentPartView
}

type contentBlockList interface {
	Len() int
	At(int) modelrequest.ContentBlockView
}

// buildParams validates req against this adapter's supported contract and
// translates it into stateless OpenAI Responses request parameters. Any
// validation rejection returns a sanitized InvocationFailureLocal so Invoke can
// fail closed before performing network I/O.
func buildParams(req modelrequest.Request) (responses.ResponseNewParams, *session.InvocationFailure) {
	if req.CID() == (modelrequest.Request{}).CID() {
		return responses.ResponseNewParams{}, localFailure("openai-responses request is unset")
	}
	if req.API() != API {
		return responses.ResponseNewParams{}, localFailure("openai-responses request API mismatch")
	}
	if req.Model() == "" {
		return responses.ResponseNewParams{}, localFailure("openai-responses request model is empty")
	}

	params := responses.ResponseNewParams{
		Model: req.Model(),
		Store: oai.Bool(false),
	}

	settings := req.Settings()
	if maxTokens, ok := settings.MaxOutputTokens(); ok {
		if maxTokens <= 0 {
			return responses.ResponseNewParams{}, localFailure("openai-responses max output tokens must be positive")
		}
		params.MaxOutputTokens = oai.Int(maxTokens)
	}
	if effort, ok := settings.ReasoningEffort(); ok {
		mapped, valid := mapReasoningEffort(effort)
		if !valid {
			return responses.ResponseNewParams{}, localFailure("openai-responses unsupported reasoning effort")
		}
		params.Reasoning.Effort = mapped
	}

	instructions, fail := buildInstructions(req)
	if fail != nil {
		return responses.ResponseNewParams{}, fail
	}
	if instructions != "" {
		params.Instructions = oai.String(instructions)
	}

	tools, fail := buildTools(req)
	if fail != nil {
		return responses.ResponseNewParams{}, fail
	}
	params.Tools = tools

	input, fail := buildInput(req)
	if fail != nil {
		return responses.ResponseNewParams{}, fail
	}
	params.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: input}

	return params, nil
}

// mapReasoningEffort maps an explicit target-native OpenAI Responses reasoning
// effort token verbatim without normalization or clamping. Unknown values
// (including empty and "auto") fail closed.
func mapReasoningEffort(token string) (shared.ReasoningEffort, bool) {
	switch token {
	case "none":
		return shared.ReasoningEffortNone, true
	case "minimal":
		return shared.ReasoningEffortMinimal, true
	case "low":
		return shared.ReasoningEffortLow, true
	case "medium":
		return shared.ReasoningEffortMedium, true
	case "high":
		return shared.ReasoningEffortHigh, true
	case "xhigh":
		return shared.ReasoningEffortXhigh, true
	case "max":
		return shared.ReasoningEffortMax, true
	default:
		return "", false
	}
}

func buildInstructions(req modelrequest.Request) (string, *session.InvocationFailure) {
	root := req.RootInstructions()
	user := req.UserInstructions()
	blocks := make([]string, 0, root.Len()+user.Len())

	for _, list := range []contentBlockList{root, user} {
		for i := range list.Len() {
			text, fail := extractTextParts(list.At(i).Parts())
			if fail != nil {
				return "", fail
			}
			if text != "" {
				blocks = append(blocks, text)
			}
		}
	}
	return strings.Join(blocks, "\n\n"), nil
}

func buildTools(req modelrequest.Request) ([]responses.ToolUnionParam, *session.InvocationFailure) {
	tools := req.Tools()
	if tools.Len() == 0 {
		return nil, nil
	}
	out := make([]responses.ToolUnionParam, 0, tools.Len())
	for i := range tools.Len() {
		td := tools.At(i)
		schemaBytes := td.ArgumentSchema().Copy()
		if len(schemaBytes) == 0 {
			return nil, localFailure("openai-responses tool argument schema must be a JSON object")
		}
		var schema map[string]any
		if err := json.Unmarshal(schemaBytes, &schema); err != nil || schema == nil {
			return nil, localFailure("openai-responses tool argument schema must be a JSON object")
		}
		fn := responses.FunctionToolParam{
			Name:       td.Name(),
			Parameters: schema,
		}
		if desc := td.Description(); desc != "" {
			fn.Description = oai.String(desc)
		}
		out = append(out, responses.ToolUnionParam{OfFunction: &fn})
	}
	return out, nil
}

func buildInput(req modelrequest.Request) (responses.ResponseInputParam, *session.InvocationFailure) {
	conv := req.Conversation()
	items := make(responses.ResponseInputParam, 0, conv.Len())
	for i := range conv.Len() {
		entry := conv.At(i)
		if u, ok := entry.User(); ok {
			text, fail := extractTextParts(u.Parts())
			if fail != nil {
				return nil, fail
			}
			items = append(items, responses.ResponseInputItemParamOfMessage(
				text, responses.EasyInputMessageRoleUser,
			))
		} else if a, ok := entry.Assistant(); ok {
			// Assistant.Private is intentionally ignored in #2896 (deferred to #2667).
			aItems, fail := buildAssistantItems(a)
			if fail != nil {
				return nil, fail
			}
			items = append(items, aItems...)
		} else if tr, ok := entry.ToolResult(); ok {
			if tr.ProviderCallID() == "" {
				return nil, localFailure("openai-responses replayed tool result missing provider call ID")
			}
			text, fail := renderToolOutput(tr.Parts(), tr.Outcome())
			if fail != nil {
				return nil, fail
			}
			fcOut := responses.ResponseInputItemParamOfFunctionCallOutput(text)
			fcOut.OfFunctionCallOutput.CallID = oai.String(tr.ProviderCallID())
			items = append(items, fcOut)
		} else {
			return nil, localFailure("openai-responses conversation item has no branch")
		}
	}
	return items, nil
}

func buildAssistantItems(a modelrequest.AssistantMessageView) (responses.ResponseInputParam, *session.InvocationFailure) {
	src := a.Items()
	out := make(responses.ResponseInputParam, 0, src.Len())
	for i := range src.Len() {
		item := src.At(i)
		block, ok := item.Output()
		if !ok {
			block, ok = item.Refusal()
		}
		if ok {
			text, fail := extractTextParts(block.Parts())
			if fail != nil {
				return nil, fail
			}
			if text != "" {
				out = append(out, responses.ResponseInputItemParamOfMessage(
					text, responses.EasyInputMessageRoleAssistant,
				))
			}
			continue
		}
		if call, ok := item.Call(); ok {
			if call.ProviderCallID() == "" {
				return nil, localFailure("openai-responses replayed tool call missing provider call ID")
			}
			fc := responses.ResponseInputItemParamOfFunctionCall(
				string(call.Arguments().Copy()),
				call.ProviderCallID(),
				call.Name(),
			)
			out = append(out, fc)
			continue
		}
		return nil, localFailure("openai-responses assistant item has no branch")
	}
	return out, nil
}

func renderToolOutput(parts contentPartList, outcome modelrequestformat.ToolOutcome) (string, *session.InvocationFailure) {
	text, fail := extractTextParts(parts)
	if fail != nil {
		return "", fail
	}
	if text == "" {
		text = toolOutputPlaceholder(outcome)
	}
	return text, nil
}

func extractTextParts(parts contentPartList) (string, *session.InvocationFailure) {
	n := parts.Len()
	if n == 0 {
		return "", nil
	}
	var b strings.Builder
	for i := range n {
		p := parts.At(i)
		if _, isMedia := p.Media(); isMedia {
			// Provisional (#2896): media projection is deferred to #2667.
			return "", localFailure("openai-responses media content is not supported")
		}
		text, ok := p.Text()
		if !ok {
			return "", localFailure("openai-responses unsupported content part")
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

func toolOutputPlaceholder(outcome modelrequestformat.ToolOutcome) string {
	switch outcome {
	case modelrequestformat.ToolOutcomeReturnedError:
		return emptyToolOutputReturnedError
	case modelrequestformat.ToolOutcomeNotInvoked:
		return emptyToolOutputNotInvoked
	case modelrequestformat.ToolOutcomeIndeterminate:
		return emptyToolOutputIndeterminate
	default:
		return emptyToolOutputSuccess
	}
}

func localFailure(explanation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       session.InvocationFailureLocal,
		Explanation: &explanation,
	}
}

func localFailureMetadata() *modelexec.FailureMetadata {
	return &modelexec.FailureMetadata{
		RetryDisposition: modelexec.RetryDispositionPermanent,
	}
}
