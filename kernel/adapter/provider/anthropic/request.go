package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/value"
)

// NormalizeModelBinding validates b against this adapter's constraints and
// returns a detached copy whose Settings.Options is canonical (ModelOptions.Map:
// zero and empty option entries omitted). It rejects a binding whose APIFlavor
// is not APIFlavor, an empty Model, a missing or non-positive MaxOutputTokens,
// an unsupported ReasoningEffort, invalid options, or a thinking budget not
// below MaxOutputTokens, using the same checks as Invoke. Errors never echo
// binding values; idempotence and non-mutation follow
// modelexec.ModelPolicy.NormalizeBinding.
func NormalizeModelBinding(b session.ModelBinding) (session.ModelBinding, error) {
	if err := b.Validate(); err != nil {
		return session.ModelBinding{}, fmt.Errorf("anthropic-messages invalid model binding: %w", err)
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

// wirePolicy carries the Invoker-level wire controls that are not part of the
// logical modelrequest.Request. The zero value disables prompt caching and
// prefix-mismatch controls.
type wirePolicy struct {
	promptCacheEnabled bool
	promptCacheTTL     PromptCacheTTL
	prefixMismatch     ThinkingPrefixMismatchBehavior
}

// builtRequest is the translated request plus the per-request options that
// must accompany it (prefix-mismatch beta header and body field).
type builtRequest struct {
	params sdk.MessageNewParams
	opts   []option.RequestOption
}

// buildParams validates req and policy against this adapter's supported
// contract and translates them into stateless Messages request parameters. Any
// rejection returns a sanitized InvocationFailureLocal so Invoke can fail closed
// before network I/O.
func buildParams(req modelrequest.Request, policy wirePolicy) (builtRequest, *session.InvocationFailure) {
	if req.IsZero() {
		return builtRequest{}, localFailure("anthropic-messages request is unset")
	}

	params, opts, fail := buildSettingsParams(req)
	if fail != nil {
		return builtRequest{}, fail
	}

	system, fail := buildSystem(req)
	if fail != nil {
		return builtRequest{}, fail
	}
	params.System = system

	tools, fail := buildTools(req)
	if fail != nil {
		return builtRequest{}, fail
	}
	params.Tools = tools

	messages, fail := buildMessages(req)
	if fail != nil {
		return builtRequest{}, fail
	}
	params.Messages = messages

	if policy.promptCacheEnabled {
		stampCacheControl(&params, policy.promptCacheTTL)
	}

	return builtRequest{params: params, opts: prefixMismatchOpts(policy.prefixMismatch, opts.ThinkingMode)}, nil
}

func localFailure(explanation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       session.InvocationFailureLocal,
		Explanation: &explanation,
	}
}

// compactJSONObject validates that raw is a single JSON object and returns its
// compacted bytes, preserving key order and numeric precision.
func compactJSONObject(raw []byte) ([]byte, bool) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, false
	}
	b := compact.Bytes()
	if len(b) == 0 || b[0] != '{' {
		return nil, false
	}
	return b, true
}

// --- File-private helpers ---

// resolvedSettings is the validated provider-native form of a binding's controls.
type resolvedSettings struct {
	effort  sdk.OutputConfigEffort
	options ModelOptions
}

// validateSettings is shared by buildParams and NormalizeModelBinding so the
// pre-commit and request-time checks cannot drift; its errors are static.
func validateSettings(apiFlavor, model, effort string, hasEffort bool, maxTokens int64, hasMax bool, options value.MapView) (resolvedSettings, error) {
	if apiFlavor != APIFlavor {
		return resolvedSettings{}, errors.New("anthropic-messages request API flavor mismatch")
	}
	if model == "" {
		return resolvedSettings{}, errors.New("anthropic-messages request model is empty")
	}
	if !hasMax || maxTokens <= 0 {
		return resolvedSettings{}, errors.New("anthropic-messages max output tokens must be set and positive")
	}
	var r resolvedSettings
	if hasEffort {
		mapped, valid := mapReasoningEffort(effort)
		if !valid {
			return resolvedSettings{}, errors.New("anthropic-messages unsupported reasoning effort")
		}
		r.effort = mapped
	}
	opts, err := ParseModelOptions(options)
	if err != nil {
		return resolvedSettings{}, fmt.Errorf("anthropic-messages invalid model options: %w", err)
	}
	if opts.ThinkingMode == ThinkingModeEnabled && opts.ThinkingBudgetTokens >= maxTokens {
		return resolvedSettings{}, errors.New("anthropic-messages thinking budget must be less than max output tokens")
	}
	r.options = opts
	return r, nil
}

func buildSettingsParams(req modelrequest.Request) (sdk.MessageNewParams, ModelOptions, *session.InvocationFailure) {
	settings := req.Settings()
	effort, hasEffort := settings.ReasoningEffort()
	maxTokens, hasMax := settings.MaxOutputTokens()
	resolved, err := validateSettings(req.APIFlavor(), req.Model(),
		effort, hasEffort, maxTokens, hasMax, settings.Options())
	if err != nil {
		return sdk.MessageNewParams{}, ModelOptions{}, localFailure(err.Error())
	}
	params := sdk.MessageNewParams{Model: req.Model(), MaxTokens: maxTokens}
	if hasEffort {
		params.OutputConfig = sdk.OutputConfigParam{Effort: resolved.effort}
	}
	params.Thinking = buildThinking(resolved.options)
	return params, resolved.options, nil
}

func prefixMismatchOpts(behavior ThinkingPrefixMismatchBehavior, mode ThinkingMode) []option.RequestOption {
	if behavior == ThinkingPrefixMismatchDefault || (mode != ThinkingModeAdaptive && mode != ThinkingModeEnabled) {
		return nil
	}
	return []option.RequestOption{
		option.WithHeaderAdd("anthropic-beta", sdk.AnthropicBetaThinkingBindingControls2026_08_01),
		option.WithJSONSet("thinking.block_binding.prefix_mismatch_behavior", string(behavior)),
	}
}

// mapReasoningEffort maps a target-native effort token verbatim; anything else
// (including "none", "minimal", "auto", and empty) fails closed.
func mapReasoningEffort(token string) (sdk.OutputConfigEffort, bool) {
	e := sdk.OutputConfigEffort(token)
	switch e {
	case sdk.OutputConfigEffortLow,
		sdk.OutputConfigEffortMedium,
		sdk.OutputConfigEffortHigh,
		sdk.OutputConfigEffortXhigh,
		sdk.OutputConfigEffortMax:
		return e, true
	default:
		return "", false
	}
}

// buildThinking maps validated ModelOptions to the wire thinking config; the
// zero ThinkingMode returns the zero union, which marshals as omitted.
func buildThinking(o ModelOptions) sdk.ThinkingConfigParamUnion {
	switch o.ThinkingMode {
	case ThinkingModeAdaptive:
		return sdk.ThinkingConfigParamUnion{OfAdaptive: &sdk.ThinkingConfigAdaptiveParam{
			Display: sdk.ThinkingConfigAdaptiveDisplay(o.ThinkingDisplay),
		}}
	case ThinkingModeEnabled:
		return sdk.ThinkingConfigParamUnion{OfEnabled: &sdk.ThinkingConfigEnabledParam{
			BudgetTokens: o.ThinkingBudgetTokens,
			Display:      sdk.ThinkingConfigEnabledDisplay(o.ThinkingDisplay),
		}}
	case ThinkingModeDisabled:
		return sdk.ThinkingConfigParamUnion{OfDisabled: &sdk.ThinkingConfigDisabledParam{}}
	case ThinkingModeBetweenTools:
		return sdk.ThinkingConfigParamUnion{OfBetweenTools: &sdk.ThinkingConfigBetweenToolsParam{}}
	default:
		return sdk.ThinkingConfigParamUnion{}
	}
}

// stampCacheControl applies the breakpoints described on WithPromptCaching.
func stampCacheControl(params *sdk.MessageNewParams, ttl PromptCacheTTL) {
	cc := sdk.NewCacheControlEphemeralParam()
	cc.TTL = sdk.CacheControlEphemeralTTL(ttl)
	if n := len(params.System); n > 0 {
		params.System[n-1].CacheControl = cc
	}
	if n := len(params.Tools); n > 0 {
		params.Tools[n-1].OfTool.CacheControl = cc
	}
	params.CacheControl = cc
}

// buildSystem emits one text block per non-empty root then user instruction
// block, preserving block boundaries.
func buildSystem(req modelrequest.Request) ([]sdk.TextBlockParam, *session.InvocationFailure) {
	var out []sdk.TextBlockParam
	for _, list := range []modelrequest.ContentBlockList{req.RootInstructions(), req.UserInstructions()} {
		for i := range list.Len() {
			text, fail := extractTextParts(list.At(i).Parts())
			if fail != nil {
				return nil, fail
			}
			if text != "" {
				out = append(out, sdk.TextBlockParam{Text: text})
			}
		}
	}
	return out, nil
}

func buildTools(req modelrequest.Request) ([]sdk.ToolUnionParam, *session.InvocationFailure) {
	tools := req.Tools()
	if tools.Len() == 0 {
		return nil, nil
	}
	out := make([]sdk.ToolUnionParam, 0, tools.Len())
	for i := range tools.Len() {
		td := tools.At(i)
		if td.Name() == "" {
			return nil, localFailure("anthropic-messages tool name is empty")
		}
		schema, ok := toolInputSchema(td.ArgumentSchema().Copy())
		if !ok {
			return nil, localFailure("anthropic-messages tool argument schema must be a JSON object")
		}
		tp := sdk.ToolParam{Name: td.Name(), InputSchema: schema}
		if desc := td.Description(); desc != "" {
			tp.Description = sdk.String(desc)
		}
		out = append(out, sdk.ToolUnionParam{OfTool: &tp})
	}
	return out, nil
}

// toolInputSchema passes the whole schema object through: properties and
// required ride their typed fields and every other top-level key rides
// ExtraFields. The SDK always emits type "object", so only a redundant
// top-level "type":"object" is dropped; any other "type" is rejected.
func toolInputSchema(raw []byte) (sdk.ToolInputSchemaParam, bool) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return sdk.ToolInputSchemaParam{}, false
	}
	schema := sdk.ToolInputSchemaParam{Properties: map[string]any{}}
	var extras map[string]any
	for k, v := range obj {
		switch k {
		case "properties":
			schema.Properties = v
		case "required":
			list, ok := v.([]any)
			if !ok {
				return sdk.ToolInputSchemaParam{}, false
			}
			schema.Required = make([]string, 0, len(list))
			for _, e := range list {
				s, ok := e.(string)
				if !ok {
					return sdk.ToolInputSchemaParam{}, false
				}
				schema.Required = append(schema.Required, s)
			}
		case "type":
			if s, ok := v.(string); !ok || s != "object" {
				return sdk.ToolInputSchemaParam{}, false
			}
		default:
			if extras == nil {
				extras = map[string]any{}
			}
			extras[k] = v
		}
	}
	schema.ExtraFields = extras
	return schema, true
}

// messageBuilder coalesces consecutive User/ToolResult items into one user
// message (tool_result blocks always before user text, an API requirement) and
// consecutive Assistant items into one assistant message.
type messageBuilder struct {
	out []sdk.MessageParam
	cur *pendingMessage
}

type pendingMessage struct {
	assistant bool
	results   []sdk.ContentBlockParamUnion
	blocks    []sdk.ContentBlockParamUnion
}

func (b *messageBuilder) flush() *session.InvocationFailure {
	if b.cur == nil {
		return nil
	}
	blocks := append(b.cur.results, b.cur.blocks...)
	if len(blocks) == 0 {
		return localFailure("anthropic-messages message has no content")
	}
	if b.cur.assistant {
		b.out = append(b.out, sdk.NewAssistantMessage(blocks...))
	} else {
		b.out = append(b.out, sdk.NewUserMessage(blocks...))
	}
	b.cur = nil
	return nil
}

func (b *messageBuilder) start(assistant bool) *session.InvocationFailure {
	if b.cur != nil && b.cur.assistant == assistant {
		return nil
	}
	if assistant && b.cur == nil && len(b.out) == 0 {
		return localFailure("anthropic-messages conversation must start with a user message")
	}
	if fail := b.flush(); fail != nil {
		return fail
	}
	b.cur = &pendingMessage{assistant: assistant}
	return nil
}

func (b *messageBuilder) addEntry(entry modelrequest.ConversationItemView) *session.InvocationFailure {
	if u, ok := entry.User(); ok {
		if fail := b.start(false); fail != nil {
			return fail
		}
		text, fail := extractTextParts(u.Parts())
		if fail != nil {
			return fail
		}
		if text != "" {
			b.cur.blocks = append(b.cur.blocks, sdk.NewTextBlock(text))
		}
		return nil
	}
	if tr, ok := entry.ToolResult(); ok {
		if fail := b.start(false); fail != nil {
			return fail
		}
		block, fail := buildToolResult(tr)
		if fail != nil {
			return fail
		}
		b.cur.results = append(b.cur.results, block)
		return nil
	}
	if a, ok := entry.Assistant(); ok {
		if fail := b.start(true); fail != nil {
			return fail
		}
		blocks, fail := buildAssistantBlocks(a)
		if fail != nil {
			return fail
		}
		b.cur.blocks = append(b.cur.blocks, blocks...)
		return nil
	}
	return localFailure("anthropic-messages conversation item has no branch")
}

// buildMessages translates the conversation through messageBuilder.
func buildMessages(req modelrequest.Request) ([]sdk.MessageParam, *session.InvocationFailure) {
	conv := req.Conversation()
	if conv.Len() == 0 {
		return nil, localFailure("anthropic-messages conversation is empty")
	}
	var b messageBuilder
	for i := range conv.Len() {
		if fail := b.addEntry(conv.At(i)); fail != nil {
			return nil, fail
		}
	}
	if fail := b.flush(); fail != nil {
		return nil, fail
	}
	return b.out, nil
}

func buildToolResult(tr modelrequest.ToolResultView) (sdk.ContentBlockParamUnion, *session.InvocationFailure) {
	if tr.ProviderCallID() == "" {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages replayed tool result missing provider call ID")
	}
	parts := tr.Parts()
	content := make([]sdk.ToolResultBlockParamContentUnion, 0, parts.Len())
	for i := range parts.Len() {
		p := parts.At(i)
		if _, isMedia := p.Media(); isMedia {
			return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages media content is not supported")
		}
		text, ok := p.Text()
		if !ok {
			return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages unsupported content part")
		}
		if text != "" {
			content = append(content, sdk.ToolResultBlockParamContentUnion{OfText: &sdk.TextBlockParam{Text: text}})
		}
	}
	// modelrequest guarantees non-empty tool-result parts, so none left means
	// a corrupt view; Anthropic 400s on empty text blocks.
	if len(content) == 0 {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages replayed tool result has no text output")
	}
	block := sdk.ToolResultBlockParam{ToolUseID: tr.ProviderCallID(), Content: content}
	if tr.Outcome() == format.ToolOutcomeReturnedError {
		block.IsError = sdk.Bool(true)
	}
	return sdk.ContentBlockParamUnion{OfToolResult: &block}, nil
}

func buildAssistantBlocks(a modelrequest.AssistantMessageView) ([]sdk.ContentBlockParamUnion, *session.InvocationFailure) {
	src := a.Items()
	out := make([]sdk.ContentBlockParamUnion, 0, src.Len())
	for i := range src.Len() {
		item := src.At(i)
		private, hasPrivate := item.Private()

		if reasoning, ok := item.Reasoning(); ok {
			block, fail := buildReasoningBlock(reasoning, private, hasPrivate)
			if fail != nil {
				return nil, fail
			}
			out = append(out, block)
			continue
		}
		if hasPrivate {
			return nil, localFailure("anthropic-messages unexpected private replay data")
		}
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
				out = append(out, sdk.NewTextBlock(text))
			}
			continue
		}
		if call, ok := item.Call(); ok {
			toolUse, fail := buildToolUse(call)
			if fail != nil {
				return nil, fail
			}
			out = append(out, toolUse)
			continue
		}
		return nil, localFailure("anthropic-messages assistant item has no branch")
	}
	return out, nil
}

// buildReasoningBlock replays a captured thinking or redacted_thinking block
// from its per-item private envelope. Anything this adapter did not stamp fails
// closed: dropping or guessing would break signature verification upstream.
func buildReasoningBlock(reasoning modelrequest.ContentBlockView, private modelrequest.OpaqueProviderDataView, hasPrivate bool) (sdk.ContentBlockParamUnion, *session.InvocationFailure) {
	if !hasPrivate || private.Adapter() != Adapter || private.Version() != PrivateVersion {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages reasoning replay requires matching private data")
	}
	data := private.Data().Copy()
	if len(data) == 0 || !utf8.Valid(data) {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages reasoning private data is invalid")
	}
	switch private.Kind() {
	case PrivateKindThinking:
		text, fail := extractTextParts(reasoning.Parts())
		if fail != nil {
			return sdk.ContentBlockParamUnion{}, fail
		}
		return sdk.NewThinkingBlock(string(data), text), nil
	case PrivateKindRedactedThinking:
		if reasoning.Parts().Len() != 0 {
			return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages redacted thinking must not carry content")
		}
		return sdk.NewRedactedThinkingBlock(string(data)), nil
	default:
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages reasoning replay requires matching private data")
	}
}

// buildToolUse validates arguments as a JSON object but replays them as raw
// JSON so key order and number precision survive the round trip.
func buildToolUse(call modelrequest.ToolCallView) (sdk.ContentBlockParamUnion, *session.InvocationFailure) {
	if call.ProviderCallID() == "" {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages replayed tool call missing provider call ID")
	}
	if call.Name() == "" {
		return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages replayed tool call missing name")
	}
	args := json.RawMessage("{}")
	if call.Arguments().Len() != 0 {
		compact, ok := compactJSONObject(call.Arguments().Copy())
		if !ok {
			return sdk.ContentBlockParamUnion{}, localFailure("anthropic-messages replayed tool call arguments must be a JSON object")
		}
		args = compact
	}
	return sdk.NewToolUseBlock(call.ProviderCallID(), args, call.Name()), nil
}

func extractTextParts(parts modelrequest.ContentPartList) (string, *session.InvocationFailure) {
	var b strings.Builder
	for i := range parts.Len() {
		p := parts.At(i)
		if _, isMedia := p.Media(); isMedia {
			// Provisional (#3366): media projection is deferred to #2667.
			return "", localFailure("anthropic-messages media content is not supported")
		}
		text, ok := p.Text()
		if !ok {
			return "", localFailure("anthropic-messages unsupported content part")
		}
		b.WriteString(text)
	}
	return b.String(), nil
}
