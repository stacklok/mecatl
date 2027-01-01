//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/internal/adapter/modeltext"
)

// Model is the package-owned projection of one picker-visible model granted
// to the signed-in ChatGPT account. It carries no credential or endpoint data.
type Model struct {
	ID                   string
	DisplayName          string
	ContextLimit         int
	InputModalities      []string
	InputModalitiesKnown bool
	Reasoning            bool
	ReasoningKnown       bool
	// ReasoningEfforts holds the effort token of each supported_reasoning_levels
	// entry, in listing order. It is meaningful only when ReasoningKnown.
	ReasoningEfforts []string
	ToolCall         bool
}

// Lister enumerates the models granted to the signed-in account.
type Lister struct {
	client *http.Client
}

// NewLister lists through policy with a bounded timeout; inference itself
// has no blanket timeout.
func NewLister(policy RequestPolicy) *Lister {
	return &Lister{client: &http.Client{
		Timeout:       modelsTimeout,
		CheckRedirect: policy.HTTPClient().CheckRedirect,
		Transport:     policy,
	}}
}

// ListModels returns picker-visible models in server order. A non-2xx
// response is a *StatusError.
func (l *Lister) ListModels(ctx context.Context) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBaseURL+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("chatgpt: build models request: %w", err)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chatgpt: fetch models: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &StatusError{Code: resp.StatusCode}
	}
	body, err := readBoundedBody(resp.Body, maxModelsBodyBytes)
	if err != nil {
		return nil, err
	}
	var envelope modelsEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, fmt.Errorf("chatgpt: models: %w", errMalformedResponse)
	}
	models := make([]Model, 0, len(envelope.Models))
	for _, wire := range envelope.Models {
		if wire.Visibility != "list" || !validModelID(wire.Slug) {
			continue
		}
		contextLimit := wire.ContextWindow
		if contextLimit <= 0 {
			contextLimit = wire.MaxContextWindow
		}
		var modalities []string
		if wire.InputModalities != nil {
			modalities = sanitizeTokens(*wire.InputModalities)
		}
		models = append(models, Model{
			ID:                   wire.Slug,
			DisplayName:          modeltext.TruncateRunes(modeltext.StripControls(wire.DisplayName), maxModelNameRunes),
			ContextLimit:         contextLimit,
			InputModalities:      modalities,
			InputModalitiesKnown: wire.InputModalities != nil,
			Reasoning:            wire.SupportedReasoningLevels != nil && len(*wire.SupportedReasoningLevels) > 0,
			ReasoningKnown:       wire.SupportedReasoningLevels != nil,
			ReasoningEfforts:     reasoningEfforts(wire.SupportedReasoningLevels),
			ToolCall:             true,
		})
	}
	return models, nil
}

// --- File-private state and helpers ---

const (
	maxModelIDRunes   = 256
	maxModelNameRunes = 512
)

type modelsEnvelope struct {
	Models []modelsWireModel `json:"models"`
}

// modelsWireModel is the accepted field subset; unknown fields are ignored.
type modelsWireModel struct {
	Slug                     string             `json:"slug"`
	DisplayName              string             `json:"display_name"`
	Visibility               string             `json:"visibility"`
	ContextWindow            int                `json:"context_window"`
	MaxContextWindow         int                `json:"max_context_window"`
	InputModalities          *[]string          `json:"input_modalities"`
	SupportedReasoningLevels *[]json.RawMessage `json:"supported_reasoning_levels"`
}

// reasoningEfforts reads the effort token from each supported_reasoning_levels
// entry, skipping entries without one.
func reasoningEfforts(levels *[]json.RawMessage) []string {
	if levels == nil {
		return nil
	}
	var efforts []string
	for _, raw := range *levels {
		var level struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(raw, &level) == nil {
			efforts = append(efforts, level.Effort)
		}
	}
	return sanitizeTokens(efforts)
}

// sanitizeTokens strips control characters from each server-supplied token,
// bounds it to maxModelIDRunes, and drops entries left empty.
func sanitizeTokens(values []string) []string {
	var out []string
	for _, v := range values {
		if v = modeltext.TruncateRunes(modeltext.StripControls(v), maxModelIDRunes); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// validModelID treats the slug as opaque: a slug that would need trimming,
// sanitization, or truncation is rejected rather than altered.
func validModelID(value string) bool {
	return value != "" &&
		utf8.RuneCountInString(value) <= maxModelIDRunes &&
		strings.TrimSpace(value) == value &&
		modeltext.StripControls(value) == value &&
		!strings.ContainsRune(value, unicode.ReplacementChar)
}
