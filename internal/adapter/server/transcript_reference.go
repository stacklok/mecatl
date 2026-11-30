package server

import (
	"errors"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// transcriptReference returns the reference a transcript read names, from its
// incarnation and tool call ID; both may be empty, but a tool call ID needs
// its incarnation, since tool call IDs repeat across conversations saved
// under one session ID. The incarnation must be one a session can have, and
// the tool call ID one the broker can record (identitybroker.ValidToolCallID).
func transcriptReference(incarnation, toolCallID string) (TranscriptReference, error) {
	ref := TranscriptReference{Incarnation: session.IncarnationID(incarnation), ToolCallID: session.ToolCallID(toolCallID)}
	switch {
	case toolCallID != "" && incarnation == "":
		return TranscriptReference{}, errors.New("tool_call_id needs the incarnation the audit record names")
	case incarnation != "" && !ref.Incarnation.Valid():
		return TranscriptReference{}, errors.New("incarnation is not a session incarnation")
	case toolCallID != "" && !identitybroker.ValidToolCallID(toolCallID):
		return TranscriptReference{}, errors.New("tool_call_id must be printable text without spaces, at most 256 bytes")
	}
	return ref, nil
}
