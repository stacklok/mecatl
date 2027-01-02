package format

import (
	"errors"
	"unicode/utf8"
)

// ToolCall retains an original requested call, not its effective invocation.
// Name must be nonempty, matching the persisted RequestedCall contract. Assignment
// shares Arguments; Clone detaches them.
//
//dtogen:validate Validate
type ToolCall struct {
	// Name is required nonempty exact UTF-8; it may be unavailable to the session.
	Name string `cbor:"n"`
	// Arguments is opaque, including malformed/non-JSON bytes. Nil and empty are
	// equivalent. Validation must not parse, repair, or substitute these bytes.
	Arguments []byte `cbor:"a"`
}

// Validate checks a nonempty UTF-8 Name, never argument meaning.
func (v ToolCall) Validate() error {
	if len(v.Name) == 0 {
		return errors.New("call name must be nonempty")
	}
	if !utf8.ValidString(v.Name) {
		return errors.New("call name must be UTF-8")
	}
	return nil
}
