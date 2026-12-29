package format

import (
	"errors"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/value"
)

// ModelSettings retains explicit prepared model controls. Nil fields intentionally
// omit upstream controls; they never inherit defaults. Assignment shares pointers
// and Options; Clone detaches them. Zero is valid and omits all controls.
// Preparation resolves preferences; consumers must not normalize or clamp
// retained settings. Options keys and values follow value.Map's contracts.
//
//dtogen:include
//dtogen:validate validateLocal
type ModelSettings struct {
	// ReasoningEffort is an optional nonempty exact UTF-8 target-native label,
	// not a universal closed vocabulary. Nil intentionally omits the control.
	ReasoningEffort *string `cbor:"r,omitempty"`
	// MaxOutputTokens is an optional positive output-token limit. Nil intentionally
	// omits the control; zero and negative values are invalid when present.
	MaxOutputTokens *int64 `cbor:"m,omitempty"`
	// Options are explicit adapter-owned controls for the enclosing
	// ModelBinding.APIFlavor, retained without interpreting keys or values. At most
	// 256 immediate entries; nil and empty are equivalent.
	Options value.Map `cbor:"o" cborlimit:"items=256"`
}

// Validate checks local control syntax and Options structure, not target support
// or provider policy.
func (v ModelSettings) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	return v.Options.Validate()
}

// --- Package-internal caller surface ---

// validateLocal checks immediate controls and bounds Options before codec
// traversal scans it.
func (v ModelSettings) validateLocal() error {
	if v.ReasoningEffort != nil && (*v.ReasoningEffort == "" || !utf8.ValidString(*v.ReasoningEffort)) {
		return errors.New("reasoning effort requires a nonempty UTF-8 label")
	}
	if v.MaxOutputTokens != nil && *v.MaxOutputTokens <= 0 {
		return errors.New("maximum output tokens must be positive")
	}
	if len(v.Options) > 256 {
		return errors.New("model options exceed schema bounds")
	}
	return nil
}
