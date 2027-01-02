package openai

import (
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/kernel/value"
)

// ReasoningSummary selects the OpenAI Responses reasoning.summary detail level.
// The empty value omits the control.
type ReasoningSummary string

const (
	// ReasoningSummaryAuto lets the provider choose the summary detail level.
	ReasoningSummaryAuto ReasoningSummary = "auto"
	// ReasoningSummaryConcise requests brief reasoning summaries.
	ReasoningSummaryConcise ReasoningSummary = "concise"
	// ReasoningSummaryDetailed requests fuller reasoning summaries.
	ReasoningSummaryDetailed ReasoningSummary = "detailed"
)

// ModelOptions are the typed OpenAI Responses controls carried in
// session.ModelSettings.Options for bindings whose APIFlavor is APIFlavor. The
// zero value omits every control. Use Map to author settings and
// ParseModelOptions to read them; callers never hand-build option keys.
//
// Provisional: the option set grows with adapter support during #2667.
type ModelOptions struct {
	// ReasoningSummary requests reasoning summaries (wire reasoning.summary).
	// Empty omits the control.
	ReasoningSummary ReasoningSummary
}

// ParseModelOptions strictly decodes adapter-owned options. Unknown keys,
// non-string values, and unsupported non-empty tokens return an error. An
// explicit empty reasoning_summary is equivalent to a missing key; a zero or
// empty m returns zero ModelOptions.
func ParseModelOptions(m value.MapView) (ModelOptions, error) {
	var o ModelOptions
	for key, v := range m.All() {
		switch key {
		case reasoningSummaryKey:
			s, ok := v.String()
			if !ok {
				return ModelOptions{}, fmt.Errorf("openai-responses option %s must be a string", reasoningSummaryKey)
			}
			summary := ReasoningSummary(s)
			if summary != "" && !validReasoningSummary(summary) {
				return ModelOptions{}, fmt.Errorf("openai-responses option %s has unsupported value", reasoningSummaryKey)
			}
			o.ReasoningSummary = summary
		default:
			return ModelOptions{}, errors.New("openai-responses options contain an unknown key")
		}
	}
	return o, nil
}

// Map encodes o as a fresh session.ModelSettings.Options map, returning nil for
// zero ModelOptions. It returns an error if any field holds an unsupported value.
func (o ModelOptions) Map() (value.Map, error) {
	if o.ReasoningSummary == "" {
		return nil, nil
	}
	if !validReasoningSummary(o.ReasoningSummary) {
		return nil, fmt.Errorf("openai-responses option %s has unsupported value", reasoningSummaryKey)
	}
	return value.Map{reasoningSummaryKey: value.String(string(o.ReasoningSummary))}, nil
}

// --- File-private helpers ---

// reasoningSummaryKey mirrors the Responses API reasoning.summary parameter.
const reasoningSummaryKey = "reasoning_summary"

// validReasoningSummary accepts exactly the supported summary tokens; empty fails.
func validReasoningSummary(v ReasoningSummary) bool {
	switch v {
	case ReasoningSummaryAuto, ReasoningSummaryConcise, ReasoningSummaryDetailed:
		return true
	default:
		return false
	}
}
