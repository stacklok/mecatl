package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/responses"
	"github.com/openai/openai-go/v4/shared"

	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/value"
)

// NormalizeModelBinding validates b against this adapter's constraints and
// returns a detached copy whose Settings.Options is canonical (ModelOptions.Map:
// zero and empty option entries omitted). It rejects a binding whose APIFlavor
// is not APIFlavor, an empty Model, a non-positive MaxOutputTokens, an
// unsupported ReasoningEffort, or invalid options, using the same checks as
// Invoke. Errors never echo binding values; idempotence and non-mutation follow
// modelexec.ModelPolicy.NormalizeBinding.
func NormalizeModelBinding(b session.ModelBinding) (session.ModelBinding, error) {
	if err := b.Validate(); err != nil {
		return session.ModelBinding{}, fmt.Errorf("openai-responses invalid model binding: %w", err)
	}
	s := b.Settings
	var effort string
	if s.ReasoningEffort != nil {
		effort = *s.ReasoningEffort
	}
	var maxTokens int64
	if s.MaxOutputTokens != nil {
		maxTokens = *s.MaxOutputTokens
	}
	resolved, err := validateSettings(b.APIFlavor, b.Model,
		effort, s.ReasoningEffort != nil, maxTokens, s.MaxOutputTokens != nil, value.BorrowMap(s.Options))
	if err != nil {
		return session.ModelBinding{}, err
	}
	out := b.Clone()
	if out.Settings.Options, err = resolved.options.Map(); err != nil {
		return session.ModelBinding{}, err
	}
	return out, nil
}

// --- Package-internal caller surface ---

// buildParams validates req against this adapter's supported contract and
// translates it into stateless OpenAI Responses request parameters. Any
// validation rejection returns a sanitized InvocationFailureLocal so Invoke can
// fail closed before performing network I/O.
func buildParams(req modelrequest.Request) (responses.ResponseNewParams, *session.InvocationFailure) {
	if req.IsZero() {
		return responses.ResponseNewParams{}, localFailure("openai-responses request is unset")
	}
	settings := req.Settings()
	effort, hasEffort := settings.ReasoningEffort()
	maxTokens, hasMax := settings.MaxOutputTokens()
	resolved, err := validateSettings(req.APIFlavor(), req.Model(),
		effort, hasEffort, maxTokens, hasMax, settings.Options())
	if err != nil {
		return responses.ResponseNewParams{}, localFailure(err.Error())
	}

	params := responses.ResponseNewParams{
		Model: req.Model(),
		Store: oai.Bool(false),
	}
	if hasMax {
		params.MaxOutputTokens = oai.Int(maxTokens)
	}
	if hasEffort {
		params.Reasoning.Effort = resolved.effort
	}
	if resolved.options.ReasoningSummary != "" {
		params.Reasoning.Summary = shared.ReasoningSummary(resolved.options.ReasoningSummary)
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

// --- File-private helpers ---

// resolvedSettings is the validated provider-native form of a binding's controls.
type resolvedSettings struct {
	effort  shared.ReasoningEffort
	options ModelOptions
}

// validateSettings is shared by buildParams and NormalizeModelBinding so the
// pre-commit and request-time checks cannot drift; its errors are static.
func validateSettings(apiFlavor, model, effort string, hasEffort bool, maxTokens int64, hasMax bool, options value.MapView) (resolvedSettings, error) {
	if apiFlavor != APIFlavor {
		return resolvedSettings{}, errors.New("openai-responses request API flavor mismatch")
	}
	if model == "" {
		return resolvedSettings{}, errors.New("openai-responses request model is empty")
	}
	var r resolvedSettings
	if hasMax && maxTokens <= 0 {
		return resolvedSettings{}, errors.New("openai-responses max output tokens must be positive")
	}
	if hasEffort {
		mapped, valid := mapReasoningEffort(effort)
		if !valid {
			return resolvedSettings{}, errors.New("openai-responses unsupported reasoning effort")
		}
		r.effort = mapped
	}
	opts, err := ParseModelOptions(options)
	if err != nil {
		return resolvedSettings{}, fmt.Errorf("openai-responses invalid model options: %w", err)
	}
	r.options = opts
	return r, nil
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

	for _, list := range []modelrequest.ContentBlockList{root, user} {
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

// inputBuilder translates the conversation into Responses input items and owns
// the request-wide call_id bookkeeping.
type inputBuilder struct {
	// usedIDs holds every call_id emitted so far in the request: OpenAI
	// correlates function_call_output by call_id, so ids must stay unique
	// across the whole conversation.
	usedIDs map[string]struct{}
	// pendingCallIDs are the ids emitted for the latest assistant message's
	// calls; tool results pair with them positionally via resultIdx.
	pendingCallIDs []string
	resultIdx      int
}

func buildInput(req modelrequest.Request) (responses.ResponseInputParam, *session.InvocationFailure) {
	conv := req.Conversation()
	items := make(responses.ResponseInputParam, 0, conv.Len())
	b := inputBuilder{usedIDs: make(map[string]struct{})}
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
			// Logical index i (not an emitted-item index) keeps synthesized IDs stable.
			b.pendingCallIDs, b.resultIdx = b.pendingCallIDs[:0], 0
			aItems, fail := b.buildAssistantItems(a, i)
			if fail != nil {
				return nil, fail
			}
			items = append(items, aItems...)
		} else if tr, ok := entry.ToolResult(); ok {
			if b.resultIdx >= len(b.pendingCallIDs) {
				return nil, localFailure("openai-responses replayed tool result has no matching tool call")
			}
			id := b.pendingCallIDs[b.resultIdx]
			b.resultIdx++
			text, fail := renderToolOutput(tr.Parts())
			if fail != nil {
				return nil, fail
			}
			fcOut := responses.ResponseInputItemParamOfFunctionCallOutput(text)
			fcOut.OfFunctionCallOutput.CallID = oai.String(id)
			items = append(items, fcOut)
		} else {
			return nil, localFailure("openai-responses conversation item has no branch")
		}
	}
	return items, nil
}

func (b *inputBuilder) buildAssistantItems(a modelrequest.AssistantMessageView, msgIdx int) (responses.ResponseInputParam, *session.InvocationFailure) {
	src := a.Items()
	out := make(responses.ResponseInputParam, 0, src.Len())
	var turnIDs map[string]struct{}
	callIdx := 0
	for i := range src.Len() {
		item := src.At(i)
		// Reasoning replay is deferred until this adapter captures it; dropping
		// it would silently break provider replay contracts.
		if _, ok := item.Reasoning(); ok {
			return nil, localFailure("openai-responses reasoning replay is not supported")
		}
		private, hasPrivate := item.Private()
		block, ok := item.Output()
		if !ok {
			block, ok = item.Refusal()
		}
		if ok {
			if hasPrivate {
				return nil, localFailure("openai-responses unexpected private replay data")
			}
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
			if turnIDs == nil {
				turnIDs = make(map[string]struct{})
			}
			id, fail := b.replayCallID(private, hasPrivate, turnIDs, msgIdx, callIdx)
			if fail != nil {
				return nil, fail
			}
			callIdx++
			b.pendingCallIDs = append(b.pendingCallIDs, id)
			out = append(out, responses.ResponseInputItemParamOfFunctionCall(
				string(call.Arguments().Copy()),
				id,
				call.Name(),
			))
			continue
		}
		if hasPrivate {
			return nil, localFailure("openai-responses unexpected private replay data")
		}
		return nil, localFailure("openai-responses assistant item has no branch")
	}
	return out, nil
}

// replayCallID reuses the captured wire ID while unique in the request, else
// synthesizes call_mctl_<msgIdx>_<callIdx> (suffixed on collision). A malformed
// envelope, or a wire ID repeated within one assistant message, fails closed.
func (b *inputBuilder) replayCallID(private modelrequest.OpaqueProviderDataView, hasPrivate bool, turnIDs map[string]struct{}, msgIdx, callIdx int) (string, *session.InvocationFailure) {
	if hasPrivate {
		if private.Adapter() != Adapter || private.Kind() != PrivateKindFunctionCall || private.Version() != PrivateVersion {
			return "", localFailure("openai-responses tool call replay requires matching private data")
		}
		data := private.Data().Copy()
		if len(data) == 0 || !utf8.Valid(data) {
			return "", localFailure("openai-responses tool call private data is invalid")
		}
		wire := string(data)
		if _, dup := turnIDs[wire]; dup {
			return "", localFailure("openai-responses tool call private data repeats a call ID")
		}
		turnIDs[wire] = struct{}{}
		if _, used := b.usedIDs[wire]; !used {
			b.usedIDs[wire] = struct{}{}
			return wire, nil
		}
	}
	base := "call_mctl_" + strconv.Itoa(msgIdx) + "_" + strconv.Itoa(callIdx)
	id := base
	for n := 1; ; n++ {
		if _, used := b.usedIDs[id]; !used {
			break
		}
		id = base + "_" + strconv.Itoa(n)
	}
	b.usedIDs[id] = struct{}{}
	return id, nil
}

// renderToolOutput fails closed on empty output: modelrequest guarantees
// non-empty ToolResult parts, so an empty rendering means a corrupt view.
func renderToolOutput(parts modelrequest.ContentPartList) (string, *session.InvocationFailure) {
	text, fail := extractTextParts(parts)
	if fail != nil {
		return "", fail
	}
	if text == "" {
		return "", localFailure("openai-responses replayed tool result has no text output")
	}
	return text, nil
}

func extractTextParts(parts modelrequest.ContentPartList) (string, *session.InvocationFailure) {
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

func localFailure(explanation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       session.InvocationFailureLocal,
		Explanation: &explanation,
	}
}
