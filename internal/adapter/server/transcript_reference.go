package server

import (
	"errors"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/session"
)

// maxReferenceBytes bounds each field of a transcript reference, which the
// caller chose.
const maxReferenceBytes = 256

// transcriptReference returns the reference a transcript read names, from its
// incarnation and tool call ID; both may be empty, but a tool call ID needs
// its incarnation, since tool call IDs repeat across conversations saved
// under one session ID. Each must be printable UTF-8 without spaces, at most
// maxReferenceBytes long.
func transcriptReference(incarnation, toolCallID string) (TranscriptReference, error) {
	if toolCallID != "" && incarnation == "" {
		return TranscriptReference{}, errors.New("tool_call_id needs the incarnation the audit record names")
	}
	for _, f := range []struct{ name, value string }{{"incarnation", incarnation}, {"tool_call_id", toolCallID}} {
		if f.value == "" {
			continue
		}
		if len(f.value) > maxReferenceBytes || !utf8.ValidString(f.value) {
			return TranscriptReference{}, errors.New(f.name + " must be valid UTF-8 of at most 256 bytes")
		}
		for _, r := range f.value {
			if r == ' ' || !unicode.IsPrint(r) {
				return TranscriptReference{}, errors.New(f.name + " must be printable text without spaces")
			}
		}
	}
	return TranscriptReference{Incarnation: session.IncarnationID(incarnation), ToolCallID: session.ToolCallID(toolCallID)}, nil
}
