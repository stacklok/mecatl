package client

import (
	"context"

	tea "charm.land/bubbletea/v2"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

// The model-selection surface: plain client-owned structs mirroring the proto
// ModelInfo + ListModelsResponse, the unary RPC wrapper that maps proto → the
// structs, and the tea.Cmd constructor the ui's /models picker calls. As with the
// soul/usermodel/skills surfaces, NO proto type leaks past this file — the ui
// renders the picker purely from these plain structs.

// ModelInfo is one selectable model's listing metadata — the proto-free mirror of
// mecatlv1.ModelInfo. The ui renders the /models picker purely from these. The
// (ProviderID, ID) pair is what CreateSession ultimately carries.
type ModelInfo struct {
	ID           string // the opaque model_id sent on CreateSession
	ProviderID   string // the provider_id sent on CreateSession
	DisplayName  string // human label; falls back to ID server-side already
	Image        bool   // accepts image input
	Reasoning    bool   // emits reasoning
	ContextLimit int64  // total context window in tokens; 0 = unknown
	// PromptCached is true when mecatl ASKS the upstream to cache this
	// (provider, model) pair's conversation prefix. Mecatl arms the breakpoint
	// on Responses endpoints unless disabled for that endpoint (such as
	// chatgpt) or harness-wide via --no-prompt-cache, so false means caching
	// was not requested for this pair, not that the endpoint cannot cache.
	// Decisive for an Anthropic model, which caches only on an explicit ask;
	// for an implicit cacher the upstream may still cache regardless, which is
	// why the renderer scopes its marker (see modelCapSegments).
	PromptCached bool
	// EffortLevels are the reasoning-effort levels a session on this model sends,
	// in vocabulary order. Meaningful only when EffortLevelsKnown; then an empty
	// list means the model gets no effort. Both are zero on a server without the
	// model_effort_levels feature (Capabilities.ModelEffortLevels).
	EffortLevels      []string
	EffortLevelsKnown bool
}

// ModelSelection is the chosen (provider, model) the client sends on
// CreateSession. Proto-free; the zero value means "server default" (no
// provider_id/model_id set on the request).
type ModelSelection struct {
	ProviderID string
	ModelID    string
	// ReasoningEffort is the chosen reasoning-effort tier: "" (unset — the
	// operator default, else the provider default), "auto" (the provider default),
	// or low/medium/high/xhigh/max. It is sent
	// on CreateSession.reasoning_effort and is meaningful WITHOUT a provider/model
	// (it rides the server-default provider), so an effort-only selection is NOT
	// zero (IsZero counts it).
	ReasoningEffort string
}

// IsZero reports whether the selection is empty (⇒ the server picks its default).
// An effort-only selection is NOT zero (the client must still send it).
func (s ModelSelection) IsZero() bool {
	return s.ProviderID == "" && s.ModelID == "" && s.ReasoningEffort == ""
}

// Matches reports whether m is the model this selection names (by provider + id).
func (s ModelSelection) Matches(m ModelInfo) bool {
	return s.ProviderID == m.ProviderID && s.ModelID == m.ID
}

// SameModel reports whether s and other name the same (provider, model) pair,
// ignoring ReasoningEffort.
func (s ModelSelection) SameModel(other ModelSelection) bool {
	return s.ProviderID == other.ProviderID && s.ModelID == other.ModelID
}

// ProviderStatus is one operator-actionable provider's last live-listing
// outcome (ToolHive or openai-codex), the proto-free mirror of
// mecatlv1.ProviderStatus.
// State is "ok" | "unreachable" | "unauthorized" | "empty"; Hint is a short
// human remediation string, empty for "ok".
type ProviderStatus struct {
	ProviderID string
	State      string
	Hint       string
	// DefaultModelAutoSelected is true ONLY when this row's provider is the
	// DEFAULT provider AND the server AUTO-selected its default model (a
	// first-listed heal/probe pick, issue #262 review finding 7) — never true
	// when an operator configured --model/--default-model. Named to match the
	// wire field (default_model_auto_selected) and the server-side accessor
	// (providerRegistry.DefaultModelAutoSelected) verbatim.
	DefaultModelAutoSelected bool
	// ModelCount is the count of models this surfaced provider's last
	// successful live listing returned. 0 on empty/unreachable/unrecorded.
	// Named to match the wire field (model_count) verbatim.
	ModelCount int32
	// AvailableNotDefault is true ONLY when this intent-driven provider is
	// registered, reachable (State == "ok"), AND is NOT the active default
	// provider. Named to match the wire field (available_not_default) verbatim,
	// per the DefaultModelAutoSelected naming discipline.
	AvailableNotDefault bool
}

// ModelsMsg carries a ListModels result for the /models picker. RequestToken is
// copied from the ListModelsCmd request so the Model can reject stale catalog
// results. Err is set on failure; the picker surfaces it rather than silently
// degrading. Statuses is the (possibly empty) per-provider live-listing outcome
// list — empty for every deployment without a surfaced live-inventory provider.
type ModelsMsg struct {
	Models       []ModelInfo
	Statuses     []ProviderStatus
	RequestToken uint64
	Err          error
}

// ModelLister is the subset of *Client the ui's /models picker needs. Splitting
// it out keeps the ui injectable with a fake for offline tests; *Client satisfies
// it.
type ModelLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, []ProviderStatus, error)
}

// ListModels fetches the selectable-model inventory across AVAILABLE providers,
// (provider_id, id)-sorted (the server sorts; the client preserves that order),
// plus (issue #262) the per-provider live-listing status.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, []ProviderStatus, error) {
	resp, err := c.svc.ListModels(ctx, &mecatlv1.ListModelsRequest{})
	if err != nil {
		return nil, nil, err
	}
	return mapModels(resp), mapProviderStatuses(resp), nil
}

// mapModels maps a proto ListModelsResponse (nil-safe) to the plain structs.
func mapModels(in *mecatlv1.ListModelsResponse) []ModelInfo {
	if in == nil {
		return nil
	}
	models := in.GetModels()
	out := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		out = append(out, mapModelInfo(m))
	}
	return out
}

// mapProviderStatuses maps a proto ListModelsResponse's provider_status
// (nil-safe) to the plain structs.
func mapProviderStatuses(in *mecatlv1.ListModelsResponse) []ProviderStatus {
	if in == nil {
		return nil
	}
	rows := in.GetProviderStatus()
	out := make([]ProviderStatus, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		out = append(out, ProviderStatus{
			ProviderID:               r.GetProviderId(),
			State:                    r.GetState(),
			Hint:                     r.GetHint(),
			DefaultModelAutoSelected: r.GetDefaultModelAutoSelected(),
			ModelCount:               r.GetModelCount(),
			AvailableNotDefault:      r.GetAvailableNotDefault(),
		})
	}
	return out
}

// mapModelInfo maps one proto ModelInfo (nil-safe) to the plain struct.
func mapModelInfo(m *mecatlv1.ModelInfo) ModelInfo {
	if m == nil {
		return ModelInfo{}
	}
	return ModelInfo{
		ID:           m.GetId(),
		ProviderID:   m.GetProviderId(),
		DisplayName:  m.GetDisplayName(),
		Image:        m.GetImage(),
		Reasoning:    m.GetReasoning(),
		ContextLimit: m.GetContextLimit(),
		PromptCached: m.GetPromptCached(),
		// Clone: the slice must not alias the proto message.
		EffortLevels:      append([]string(nil), m.GetEffortLevels()...),
		EffortLevelsKnown: m.GetEffortLevelsKnown(),
	}
}

// ListModelsCmd fetches the model inventory off the update goroutine; the result
// (success or error) arrives as a ModelsMsg carrying the required request token,
// so the Model can reject stale catalog results.
func ListModelsCmd(ctx context.Context, l ModelLister, requestToken uint64) tea.Cmd {
	return func() tea.Msg {
		ms, statuses, err := l.ListModels(ctx)
		if err != nil {
			return ModelsMsg{RequestToken: requestToken, Err: err}
		}
		return ModelsMsg{Models: ms, Statuses: statuses, RequestToken: requestToken}
	}
}
