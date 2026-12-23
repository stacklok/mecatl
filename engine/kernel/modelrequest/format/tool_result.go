package format

import (
	"errors"
	"unicode/utf8"

	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

// ToolOutcome is the closed logical result vocabulary; zero and unknown are invalid.
//
//dtogen:validate Validate
type ToolOutcome string

const (
	// ToolOutcomeReturnedSuccess records a returned successful execution.
	ToolOutcomeReturnedSuccess ToolOutcome = "returned-success"
	// ToolOutcomeReturnedError records a returned execution error.
	ToolOutcomeReturnedError ToolOutcome = "returned-error"
	// ToolOutcomeNotInvoked records known non-invocation.
	ToolOutcomeNotInvoked ToolOutcome = "not-invoked"
	// ToolOutcomeIndeterminate records unknown outcome with possible side effects.
	ToolOutcomeIndeterminate ToolOutcome = "indeterminate"
)

// Validate rejects unknown outcomes without reinterpreting them.
func (v ToolOutcome) Validate() error {
	switch v {
	case ToolOutcomeReturnedSuccess, ToolOutcomeReturnedError, ToolOutcomeNotInvoked, ToolOutcomeIndeterminate:
		return nil
	}
	return errors.New("unknown tool outcome")
}

// ToolResult is one logical result in requested-call order. RequestV1 checks
// response-local positional correlation; assignment shares parts and Clone detaches them.
//
//dtogen:validate validateLocal
type ToolResult struct {
	// ProviderCallID is exact UTF-8 from the original call, empty when absent.
	ProviderCallID string `cbor:"i"`
	// Outcome is required and closed; it is independent of rendered notices.
	Outcome ToolOutcome `cbor:"o"`
	// Parts preserves prepared notices and retained output order. It must be
	// non-empty and contain at least one media part or non-empty text part, so every
	// outcome (including no-output ones) carries model-visible content; nil and
	// empty are invalid. No diagnostics or execution evidence are embedded here.
	Parts []sessionformat.ContentPart `cbor:"p"`
}

// Validate checks ID, outcome and typed content, not enclosing call membership.
// Parts must be non-empty and include a media part or non-empty text part.
func (v ToolResult) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	if err := v.Outcome.Validate(); err != nil {
		return err
	}
	return (ContentBlock{Parts: v.Parts}).Validate()
}

// --- Package-internal caller surface ---

// validateLocal checks ID syntax and non-empty Parts after bounded child traversal.
func (v ToolResult) validateLocal() error {
	if !utf8.ValidString(v.ProviderCallID) {
		return errors.New("result provider call ID must be UTF-8")
	}
	for _, p := range v.Parts {
		if p.Media != nil || (p.Text != nil && *p.Text != "") {
			return nil
		}
	}
	return errors.New("tool result parts must contain non-empty content")
}
