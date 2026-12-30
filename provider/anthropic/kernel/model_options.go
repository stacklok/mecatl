package kernel

import (
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/kernel/value"
)

// ThinkingMode selects the Anthropic Messages thinking.type control. The empty
// value omits params.Thinking so Anthropic applies the model's server default.
type ThinkingMode string

const (
	// ThinkingModeAdaptive enables model-managed adaptive thinking.
	ThinkingModeAdaptive ThinkingMode = "adaptive"
	// ThinkingModeEnabled enables manual-budget extended thinking.
	ThinkingModeEnabled ThinkingMode = "enabled"
	// ThinkingModeDisabled explicitly disables thinking.
	ThinkingModeDisabled ThinkingMode = "disabled"
	// ThinkingModeBetweenTools enables thinking between tool calls.
	ThinkingModeBetweenTools ThinkingMode = "between_tools"
)

// ThinkingDisplay selects the Anthropic Messages thinking.display control. The
// empty value omits the field so Anthropic applies its server default.
type ThinkingDisplay string

const (
	// ThinkingDisplaySummarized includes thinking text in thinking blocks.
	ThinkingDisplaySummarized ThinkingDisplay = "summarized"
	// ThinkingDisplayOmitted omits thinking text while preserving signatures.
	ThinkingDisplayOmitted ThinkingDisplay = "omitted"
)

// ModelOptions are the typed Anthropic Messages controls carried in
// session.ModelSettings.Options for bindings whose APIFlavor is APIFlavor. The
// zero value omits every control. Use Map to author settings and
// ParseModelOptions to read them; callers never hand-build option keys.
//
// Provisional: the option set grows with adapter support during #2667.
type ModelOptions struct {
	// ThinkingMode selects wire thinking.type. Empty omits thinking.
	ThinkingMode ThinkingMode
	// ThinkingBudgetTokens sets wire thinking.budget_tokens. Valid only when
	// ThinkingMode is ThinkingModeEnabled, where it must be at least 1024 and
	// strictly less than Request.Settings.MaxOutputTokens.
	ThinkingBudgetTokens int64
	// ThinkingDisplay selects wire thinking.display. Valid only when
	// ThinkingMode is ThinkingModeAdaptive or ThinkingModeEnabled.
	ThinkingDisplay ThinkingDisplay
}

// ParseModelOptions strictly decodes adapter-owned options. Unknown keys, wrong
// value types, unsupported tokens, and invalid cross-field combinations return
// an error. Missing keys are equivalent to "" (strings) or 0 (budget tokens); a
// zero or empty m returns zero ModelOptions.
func ParseModelOptions(m value.MapView) (ModelOptions, error) {
	var o ModelOptions
	for key, v := range m.All() {
		switch key {
		case thinkingModeKey:
			s, ok := v.String()
			if !ok {
				return ModelOptions{}, fmt.Errorf("anthropic-messages option %s must be a string", thinkingModeKey)
			}
			o.ThinkingMode = ThinkingMode(s)
		case thinkingBudgetTokensKey:
			n, ok := v.Int64()
			if !ok {
				return ModelOptions{}, fmt.Errorf("anthropic-messages option %s must be an integer", thinkingBudgetTokensKey)
			}
			o.ThinkingBudgetTokens = n
		case thinkingDisplayKey:
			s, ok := v.String()
			if !ok {
				return ModelOptions{}, fmt.Errorf("anthropic-messages option %s must be a string", thinkingDisplayKey)
			}
			o.ThinkingDisplay = ThinkingDisplay(s)
		default:
			return ModelOptions{}, errors.New("anthropic-messages options contain an unknown key")
		}
	}
	if err := validateModelOptions(o); err != nil {
		return ModelOptions{}, err
	}
	return o, nil
}

// Map encodes o as a fresh session.ModelSettings.Options map, omitting zero
// fields and returning nil for zero ModelOptions. It returns an error if any
// field or cross-field combination is invalid.
func (o ModelOptions) Map() (value.Map, error) {
	if err := validateModelOptions(o); err != nil {
		return nil, err
	}
	if o == (ModelOptions{}) {
		return nil, nil
	}
	m := make(value.Map, 3)
	if o.ThinkingMode != "" {
		m[thinkingModeKey] = value.String(string(o.ThinkingMode))
	}
	if o.ThinkingBudgetTokens != 0 {
		m[thinkingBudgetTokensKey] = value.Int64(o.ThinkingBudgetTokens)
	}
	if o.ThinkingDisplay != "" {
		m[thinkingDisplayKey] = value.String(string(o.ThinkingDisplay))
	}
	return m, nil
}

// --- File-private helpers ---

const (
	thinkingModeKey         = "thinking_mode"
	thinkingBudgetTokensKey = "thinking_budget_tokens"
	thinkingDisplayKey      = "thinking_display"
	minThinkingBudgetTokens = 1024
)

func validateModelOptions(o ModelOptions) error {
	if o.ThinkingMode != "" && !validThinkingMode(o.ThinkingMode) {
		return fmt.Errorf("anthropic-messages option %s has unsupported value", thinkingModeKey)
	}
	if o.ThinkingDisplay != "" && !validThinkingDisplay(o.ThinkingDisplay) {
		return fmt.Errorf("anthropic-messages option %s has unsupported value", thinkingDisplayKey)
	}
	if o.ThinkingBudgetTokens < 0 {
		return fmt.Errorf("anthropic-messages option %s must be non-negative", thinkingBudgetTokensKey)
	}
	switch o.ThinkingMode {
	case ThinkingModeEnabled:
		if o.ThinkingBudgetTokens < minThinkingBudgetTokens {
			return fmt.Errorf("anthropic-messages option %s must be at least %d when %s is enabled",
				thinkingBudgetTokensKey, minThinkingBudgetTokens, thinkingModeKey)
		}
	default:
		if o.ThinkingBudgetTokens > 0 {
			return fmt.Errorf("anthropic-messages option %s requires %s=enabled",
				thinkingBudgetTokensKey, thinkingModeKey)
		}
	}
	if o.ThinkingDisplay != "" && o.ThinkingMode != ThinkingModeAdaptive && o.ThinkingMode != ThinkingModeEnabled {
		return fmt.Errorf("anthropic-messages option %s requires %s=adaptive or enabled",
			thinkingDisplayKey, thinkingModeKey)
	}
	return nil
}

func validThinkingMode(v ThinkingMode) bool {
	switch v {
	case ThinkingModeAdaptive, ThinkingModeEnabled, ThinkingModeDisabled, ThinkingModeBetweenTools:
		return true
	default:
		return false
	}
}

func validThinkingDisplay(v ThinkingDisplay) bool {
	switch v {
	case ThinkingDisplaySummarized, ThinkingDisplayOmitted:
		return true
	default:
		return false
	}
}
